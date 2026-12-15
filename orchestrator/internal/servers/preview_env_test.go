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
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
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
