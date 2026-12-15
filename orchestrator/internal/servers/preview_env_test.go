package servers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// branchForge is a GitHub that has every branch asked for, at one sha.
type branchForge struct{ gh *forge.GitHub }

func (f branchForge) For(context.Context, string) (*forge.GitHub, error) { return f.gh, nil }

func newBranchForge(t *testing.T) branchForge {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/git/ref/heads/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":{"sha":"0123456789abcdef0123456789abcdef01234567"}}`)
	}))
	t.Cleanup(srv.Close)
	return branchForge{forge.NewGitHub(forge.Credential{Auth: "pat", Secret: "ghp_test", APIBaseURL: srv.URL})}
}

// Every preview's Run, a task's or a branch's, nested or not, is marked
// DUDE_PREVIEW=1 in its env; a nested one keeps XDG_DATA_HOME as it was,
// and a non-nested one has nothing else there.
func TestEveryPreviewRunIsMarkedAsAPreview(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_env', $1, 'P', 'prj-env', 'P')`, org)
	exec(`INSERT INTO repositories (id, organization_id, project_id, name, url, default_branch)
		VALUES ('repo_env', $1, 'prj_env', 'target', 'https://github.com/acme/target.git', 'main')`, org)
	exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal) VALUES ('wi_env', $1, 'prj_env', 1, 'T', 'G')`, org)
	exec(`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind, status) VALUES ('run_task', $1, 'prj_env', 'wi_env', 1, 'preview', 'pending')`, org)
	exec(`INSERT INTO runs (id, organization_id, project_id, preview_branch, attempt, kind, status) VALUES ('run_branch', $1, 'prj_env', 'feature/x', 1, 'preview', 'pending')`, org)
	fake := &engineSpecLux{}
	p := &Previews{Service: &Service{DB: app, Lux: fake, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Forges: newBranchForge(t), DefaultImage: "preview-image"}
	for _, tc := range []struct {
		what   string
		r      previewRun
		nested bool
	}{
		{"task, not nested", previewRun{ID: "run_task", Org: org, ProjectID: "prj_env", TaskID: "wi_env"}, false},
		{"task, nested", previewRun{ID: "run_task", Org: org, ProjectID: "prj_env", TaskID: "wi_env"}, true},
		{"branch, not nested", previewRun{ID: "run_branch", Org: org, ProjectID: "prj_env", Branch: "feature/x"}, false},
		{"branch, nested", previewRun{ID: "run_branch", Org: org, ProjectID: "prj_env", Branch: "feature/x"}, true},
	} {
		p.DefaultImageContainers = tc.nested
		if err := p.submit(ctx, tc.r); !errors.Is(err, errEngineSubmit) {
			t.Fatalf("%s: submit: %v", tc.what, err)
		}
		want := map[string]string{"DUDE_PREVIEW": "1"}
		if tc.nested {
			want["XDG_DATA_HOME"] = "/home/agent/.local/share"
		}
		if !maps.Equal(fake.spec.Env, want) {
			t.Errorf("%s: Run env %v; want %v", tc.what, fake.spec.Env, want)
		}
		if tc.r.Branch != "" && (fake.spec.Git == nil || fake.spec.Git.Repositories[0].Ref != "feature/x") {
			t.Errorf("%s: not the branch's spec: %+v", tc.what, fake.spec.Git)
		}
	}
}

// wokenLux is lux as a woken preview's submit sees it: the preview's
// servers as listed (patched in place), and the submit recorded then
// refused for now, so the test reads the spec without a Run to follow.
type wokenLux struct {
	lux.Client
	mu      sync.Mutex
	servers []lux.TenantServer
	patched map[string]map[string]string
	spec    lux.Spec
}

func (l *wokenLux) ListServers(context.Context, string, ...string) ([]lux.TenantServer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]lux.TenantServer(nil), l.servers...), nil
}

func (l *wokenLux) PatchServer(_ context.Context, id string, in lux.PatchServer) (lux.TenantServer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, sv := range l.servers {
		if sv.ID == id {
			if in.Env != nil {
				l.servers[i].Env = *in.Env
				l.patched[sv.Name] = *in.Env
			}
			return l.servers[i], nil
		}
	}
	return lux.TenantServer{}, &lux.Error{Status: http.StatusNotFound}
}

func (l *wokenLux) Submit(_ context.Context, spec lux.Spec, _ string) (lux.Run, error) {
	l.spec = spec
	return lux.Run{}, errEngineSubmit
}

// A woken preview's new Run carries, in its own env, DUDE_SERVER_URL_* for
// every server the preview keeps whose address lux reports (its url, else
// its complete hostname), as its servers are told; none for a server lux
// reports only a bare label for. A recipe's own DUDE_SERVER_URL_* still
// wins in that server's env.
func TestAWokenPreviewsRunCarriesItsServersURLs(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_urls', $1, 'P', 'prj-urls', 'P')`, org)
	exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal) VALUES ('wi_urls', $1, 'prj_urls', 1, 'T', 'G')`, org)
	wanted := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	claimed := wanted.Add(time.Second)
	exec(`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind, status, wakeable, wake_wanted_at, wake_claimed_at)
		VALUES ('run_urls', $1, 'prj_urls', 'wi_urls', 1, 'preview', 'paused', true, $2, $3)`, org, wanted, claimed)
	recipe := func(name string, port int, env string) {
		exec(`INSERT INTO project_servers (project_id, organization_id, name, port, command, env, autostart_in_previews)
			VALUES ('prj_urls', $1, $2, $3, 'run', $4::jsonb, true)`, org, name, port, env)
		exec(`INSERT INTO preview_servers (run_id, organization_id, name, lux_server_id, hostname)
			VALUES ('run_urls', $1, $2, 'srv_'||$2, $2)`, org, name)
	}
	recipe("web", 3000, `[{"name":"DUDE_SERVER_URL_API","value":"http://localhost:4000"}]`)
	recipe("api", 4000, `[]`)
	recipe("docs", 5000, `[]`)
	str := func(s string) *string { return &s }
	fake := &wokenLux{patched: map[string]map[string]string{}, servers: []lux.TenantServer{
		{ID: "srv_web", Name: "web", Hostname: str("web-p-1.preview.test"), Port: 3000},
		{ID: "srv_api", Name: "api", Hostname: str("api-p-1.preview.test"), URL: str("https://api-p-1.preview.test:8443/v1"), Port: 4000},
		// A relative label lux has not resolved: no address.
		{ID: "srv_docs", Name: "docs", Hostname: str("docs-p-1"), Port: 5000},
	}}
	p := &Previews{Service: &Service{DB: app, Lux: fake, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		DefaultImage: "preview-image"}
	r := wakeRun{previewRun: previewRun{ID: "run_urls", Org: org, ProjectID: "prj_urls", TaskID: "wi_urls", Status: "paused"},
		WakeWanted: &wanted, ClaimedAt: claimed}
	if err := p.submitWoken(ctx, r); !errors.Is(err, errEngineSubmit) {
		t.Fatalf("submitWoken: %v", err)
	}
	urls := map[string]string{
		"DUDE_SERVER_URL_WEB": "https://web-p-1.preview.test",
		"DUDE_SERVER_URL_API": "https://api-p-1.preview.test:8443/v1",
	}
	want := maps.Clone(urls)
	want["DUDE_PREVIEW"] = "1"
	if !maps.Equal(fake.spec.Env, want) {
		t.Errorf("the woken preview's Run env is %v; want %v", fake.spec.Env, want)
	}
	if _, ok := fake.spec.Env["DUDE_SERVER_URL_DOCS"]; ok {
		t.Errorf("a bare label's server is in the Run env: %v", fake.spec.Env)
	}
	// Each server as reconcile made it: the recipe's own value wins for web.
	if got := fake.patched["web"]; got["DUDE_SERVER_URL_API"] != "http://localhost:4000" || got["DUDE_SERVER_URL_WEB"] != urls["DUDE_SERVER_URL_WEB"] {
		t.Errorf("web's env in lux = %v; want its recipe's DUDE_SERVER_URL_API and its own URL", got)
	}
	if got := fake.patched["api"]; !maps.Equal(got, urls) {
		t.Errorf("api's env in lux = %v; want %v", got, urls)
	}
}
