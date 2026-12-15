package orchestrator_test

// Each server of a wakeable preview is told where its siblings (itself
// included) are served: DUDE_SERVER_URL_<NAME>=<address lux reports>, its
// valid https url, else https://<its complete hostname>, none for a bare
// label; in its env before its command starts, on declare and on every
// wake, with full names and with relative labels alike.

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/lux"
	"github.com/marciomartins/dude/orchestrator/internal/servers"
)

// serverURLVars are the DUDE_SERVER_URL_* entries of env.
func serverURLVars(env map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range env {
		if strings.HasPrefix(k, "DUDE_SERVER_URL_") {
			out[k] = v
		}
	}
	return out
}

// luxURLs are the DUDE_SERVER_URL_* vars the preview's servers should
// carry, read from the hostnames lux holds for them now (the fake lux's url
// is https://<hostname>, so this is its url too).
func (w *world) luxURLs(runID string, names ...string) map[string]string {
	w.t.Helper()
	want := map[string]string{}
	for _, name := range names {
		sv, ok := w.lux.TenantServer(w.serverID(runID, name))
		if !ok || sv.Hostname == nil || *sv.Hostname == "" {
			w.t.Fatalf("%s: lux has no hostname for it (%+v)", name, sv)
		}
		want[servers.ServerURLVar(name)] = "https://" + *sv.Hostname
	}
	return want
}

// carriesURLs: every named server, as lux holds it, has exactly want as its
// DUDE_SERVER_URL_* vars.
func (w *world) carriesURLs(runID string, want map[string]string, names ...string) {
	w.t.Helper()
	for _, name := range names {
		sv, _ := w.lux.TenantServer(w.serverID(runID, name))
		if got := serverURLVars(sv.Env); !maps.Equal(got, want) {
			w.t.Errorf("%s in lux carries %v; want %v", name, got, want)
		}
	}
}

// startedWithURLs: each named server's process in lux Run luxRun started
// with exactly want as its DUDE_SERVER_URL_* vars.
func (w *world) startedWithURLs(luxRun string, want map[string]string, names ...string) {
	w.t.Helper()
	for _, name := range names {
		if got := serverURLVars(w.lux.ServerEnv(luxRun, name)); !maps.Equal(got, want) {
			w.t.Errorf("%s's process started with %v; want %v", name, got, want)
		}
	}
}

// Two autostart recipes: both servers carry both URLs, at the hostnames lux
// holds (and dude stored), from the declare on; the first wake starts each
// process with them.
func TestEveryPreviewServerIsToldItsSiblingsURLs(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("demo-man", 4000, "npm start", "demoman", nil, true)
	w.recipe("docs", 5000, "npm run docs", "docs", nil, false)
	task, runID := w.declare()
	want := w.luxURLs(runID, "web", "demo-man")
	if len(want) != 2 || want["DUDE_SERVER_URL_DEMO_MAN"] != "https://"+servers.PreviewHostname(previewDomain, "demo-man", w.previewOf(task), "") {
		t.Fatalf("want %v", want)
	}
	for _, name := range []string{"web", "demo-man"} {
		if got := w.str(`SELECT url FROM preview_servers WHERE run_id = $1 AND name = $2`, runID, name); got != want[servers.ServerURLVar(name)] {
			t.Errorf("dude stored %s for %s; lux has %s", got, name, want[servers.ServerURLVar(name)])
		}
	}
	w.carriesURLs(runID, want, "web", "demo-man")
	if sv, _ := w.lux.TenantServer(w.serverID(runID, "web")); sv.Env["PORT"] != "1" {
		t.Errorf("the recipe's own env is gone: %v", sv.Env)
	}

	// The first wake after the declare: each process starts with them.
	w.open(w.serverID(runID, "web"))
	luxRun := w.luxRuns()[0].ID
	w.until("demo-man started", func() bool { return w.lux.ServerEnv(luxRun, "demo-man") != nil })
	w.startedWithURLs(luxRun, want, "web", "demo-man")
	// The declare PATCHed each server once, its env only (the URLs), and
	// the wake had nothing left to change before starting it.
	for _, name := range []string{"web", "demo-man"} {
		id := w.serverID(runID, name)
		patchedBeforeStart(t, w.tenantCallsOf(id, 0), id, "env")
	}
}

// A hostname another preview holds: the server is made at the salted one,
// and that is the URL every server is told.
func TestASaltedHostnameIsTheURLSiblingsAreTold(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("api", 4000, "go run .", "api", nil, true)
	task, runID := w.startPreview()
	plain := servers.PreviewHostname(previewDomain, "web", w.previewOf(task), "")
	if _, err := w.previews.Lux.CreateServer(context.Background(), lux.CreateServer{Name: "web", Port: 3000,
		Hostname: plain, Wake: "request", Lifetime: "owner", Labels: map[string]string{"dude.preview": "another-preview"}}); err != nil {
		t.Fatal(err)
	}
	w.untilAsleep(runID)
	salted := servers.PreviewHostname(previewDomain, "web", w.previewOf(task), runID)
	want := w.luxURLs(runID, "web", "api")
	if want["DUDE_SERVER_URL_WEB"] != "https://"+salted {
		t.Fatalf("web is at %s; want the salted %s", want["DUDE_SERVER_URL_WEB"], salted)
	}
	w.carriesURLs(runID, want, "web", "api")
}

// A recipe that sets a DUDE_SERVER_URL_* itself keeps its own value; its
// siblings are told the real one.
func TestARecipesOwnServerURLWins(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("api", 4000, "go run .", "api", nil, true)
	w.editRecipe("web", "npm run dev", `[{"name":"PORT","value":"1"},{"name":"DUDE_SERVER_URL_API","value":"http://localhost:4000"}]`)
	_, runID := w.declare()
	want := w.luxURLs(runID, "web", "api")
	w.carriesURLs(runID, want, "api")
	sv, _ := w.lux.TenantServer(w.serverID(runID, "web"))
	if got := sv.Env["DUDE_SERVER_URL_API"]; got != "http://localhost:4000" {
		t.Errorf("web's DUDE_SERVER_URL_API = %q; want the recipe's", got)
	}
	if got := sv.Env["DUDE_SERVER_URL_WEB"]; got != want["DUDE_SERVER_URL_WEB"] {
		t.Errorf("web's DUDE_SERVER_URL_WEB = %q; want %q", got, want["DUDE_SERVER_URL_WEB"])
	}
	w.open(w.serverID(runID, "web"))
	if got := w.lux.ServerEnv(w.luxRuns()[0].ID, "web")["DUDE_SERVER_URL_API"]; got != "http://localhost:4000" {
		t.Errorf("web started with DUDE_SERVER_URL_API = %q; want the recipe's", got)
	}
}

// A recipe added appears in every server's env at the next wake, before
// the servers start; one removed disappears from them.
func TestASiblingAddedOrRemovedReachesTheNextWake(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("api", 4000, "go run .", "api", nil, true)
	_, runID := w.declare()
	web := w.serverID(runID, "web")
	w.carriesURLs(runID, w.luxURLs(runID, "web", "api"), "web", "api")

	mustExec(t, w.owner, `DELETE FROM project_servers WHERE project_id = $1 AND name = 'api'`, w.project)
	w.recipe("docs", 5000, "npm run docs", "docs", nil, true)
	mark := len(w.lux.TenantCalls())
	w.open(web)
	want := w.luxURLs(runID, "web", "docs")
	if _, ok := want["DUDE_SERVER_URL_API"]; ok || len(want) != 2 {
		t.Fatalf("want %v", want)
	}
	w.carriesURLs(runID, want, "web", "docs")
	patchedBeforeStart(t, w.tenantCallsOf(web, mark), web, "env")
	luxRun := w.luxRuns()[0].ID
	w.until("docs started", func() bool { return w.lux.ServerEnv(luxRun, "docs") != nil })
	w.startedWithURLs(luxRun, want, "web", "docs")
}

// A recipe lux would refuse (an LUX_* env saved before the API refused
// one) whose server is still live is left as it is, but its siblings are
// still told its URL: one added beside it at the next wake carries it, and
// the one PATCHed for that keeps it.
func TestASiblingLuxWouldRefuseIsStillToldToTheOthers(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("legacy", 4000, "go run .", "legacy", nil, true)
	_, runID := w.declare()
	web, legacy := w.serverID(runID, "web"), w.serverID(runID, "legacy")
	w.carriesURLs(runID, w.luxURLs(runID, "web", "legacy"), "web", "legacy")

	w.editRecipe("legacy", "go run .", `[{"name":"PORT","value":"1"},{"name":"LUX_TOKEN","value":"x"}]`)
	w.recipe("docs", 5000, "npm run docs", "docs", nil, true)
	mark := len(w.lux.TenantCalls())
	w.open(web)
	want := w.luxURLs(runID, "web", "legacy", "docs")
	w.carriesURLs(runID, want, "web", "docs")
	patchedBeforeStart(t, w.tenantCallsOf(web, mark), web, "env")
	for _, c := range w.tenantCallsOf(legacy, mark) {
		if strings.HasPrefix(c, "patch ") {
			t.Errorf("lux saw %q for the recipe it would refuse", c)
		}
	}
	if sv, _ := w.lux.TenantServer(legacy); sv.Env["LUX_TOKEN"] != "" {
		t.Errorf("legacy in lux took the refused env: %v", sv.Env)
	}
}

// With PreviewRelative dude sends lux bare labels, and lux answers with the
// complete addresses it resolved: both servers carry both URLs exactly as
// lux reports them, PATCHed on declare before either starts, and each
// process starts with them.
func TestARelativePreviewUsesLuxServerURLs(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	enabled := true
	w.lux.Previews = &enabled
	w.previews.PreviewDomain = ""
	w.previews.PreviewRelative = true
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("api", 4000, "go run .", "api", nil, true)
	_, runID := w.declare()
	want := w.luxURLs(runID, "web", "api")
	for _, name := range []string{"web", "api"} {
		sv, _ := w.lux.TenantServer(w.serverID(runID, name))
		if sv.URL == nil || *sv.URL != want[servers.ServerURLVar(name)] || !strings.HasSuffix(*sv.Hostname, "."+previewDomain) {
			t.Fatalf("%s: lux reports url %v, hostname %v; want %v", name, sv.URL, sv.Hostname, want)
		}
	}
	if len(want) != 2 {
		t.Fatalf("want %v", want)
	}
	w.carriesURLs(runID, want, "web", "api")
	for _, name := range []string{"web", "api"} {
		id := w.serverID(runID, name)
		if calls := w.tenantCallsOf(id, 0); !slices.Contains(calls, "patch "+id+" env") {
			t.Errorf("lux saw %v for %s; want its env PATCHed on declare", calls, name)
		}
	}

	w.open(w.serverID(runID, "web"))
	luxRun := w.luxRuns()[0].ID
	w.until("api started", func() bool { return w.lux.ServerEnv(luxRun, "api") != nil })
	w.startedWithURLs(luxRun, want, "web", "api")
	for _, name := range []string{"web", "api"} {
		id := w.serverID(runID, name)
		patchedBeforeStart(t, w.tenantCallsOf(id, 0), id, "env")
	}
}

// bareLabelLux reports every server as lux would were it to answer with its
// relative label only: a bare hostname and no url.
type bareLabelLux struct{ lux.Client }

func bare(sv lux.TenantServer) lux.TenantServer {
	if sv.Hostname != nil {
		label, _, _ := strings.Cut(*sv.Hostname, ".")
		sv.Hostname = &label
	}
	sv.URL = nil
	return sv
}

func (c bareLabelLux) CreateServer(ctx context.Context, in lux.CreateServer) (lux.TenantServer, error) {
	sv, err := c.Client.CreateServer(ctx, in)
	return bare(sv), err
}

func (c bareLabelLux) GetServer(ctx context.Context, id string) (lux.TenantServer, error) {
	sv, err := c.Client.GetServer(ctx, id)
	return bare(sv), err
}

func (c bareLabelLux) ListServers(ctx context.Context, hostname string, labels ...string) ([]lux.TenantServer, error) {
	list, err := c.Client.ListServers(ctx, hostname, labels...)
	for i := range list {
		list[i] = bare(list[i])
	}
	return list, err
}

// A relative preview whose lux reports no complete address (a bare label,
// no url): dude guesses no suffix, so no server carries a URL and none is
// PATCHed for one.
func TestARelativePreviewWithBareLabelsSetsNoServerURLs(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	enabled := true
	w.lux.Previews = &enabled
	w.previews.PreviewDomain = ""
	w.previews.PreviewRelative = true
	w.previews.Lux = bareLabelLux{w.previews.Lux}
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("api", 4000, "go run .", "api", nil, true)
	_, runID := w.declare()
	w.carriesURLs(runID, map[string]string{}, "web", "api")
	for _, c := range w.lux.TenantCalls() {
		if strings.HasPrefix(c, "patch ") {
			t.Errorf("lux saw %q; nothing should be patched", c)
		}
	}
	w.open(w.serverID(runID, "web"))
	luxRun := w.luxRuns()[0].ID
	w.until("api started", func() bool { return w.lux.ServerEnv(luxRun, "api") != nil })
	w.startedWithURLs(luxRun, map[string]string{}, "web", "api")
}

// The woken preview's Run carries the same URLs in its own env, beside
// DUDE_PREVIEW=1, so init and exec sessions see them too; a server whose
// recipe sets one of them itself still starts with the recipe's value, as
// lux puts a server's own env over the Run's.
func TestAWokenPreviewsRunEnvCarriesTheURLs(t *testing.T) {
	w := newWorld(t)
	w.wakeable()
	w.luxsWakeTimeout()
	w.recipe("web", 3000, "npm run dev", "", nil, true)
	w.recipe("api", 4000, "go run .", "api", nil, true)
	w.editRecipe("web", "npm run dev", `[{"name":"PORT","value":"1"},{"name":"DUDE_SERVER_URL_API","value":"http://localhost:4000"}]`)
	_, runID := w.declare()
	urls := w.luxURLs(runID, "web", "api")
	w.open(w.serverID(runID, "web"))
	luxRun := w.luxRuns()[0]
	spec := submitted(t, luxRun)
	if got := serverURLVars(spec.Env); !maps.Equal(got, urls) || spec.Env["DUDE_PREVIEW"] != "1" {
		t.Errorf("the Run's env is %v; want DUDE_PREVIEW=1 and %v", spec.Env, urls)
	}
	w.until("api started", func() bool { return w.lux.ServerEnv(luxRun.ID, "api") != nil })
	if got := w.lux.ServerEnv(luxRun.ID, "web")["DUDE_SERVER_URL_API"]; got != "http://localhost:4000" {
		t.Errorf("web started with DUDE_SERVER_URL_API = %q; want the recipe's over the Run's", got)
	}
	w.startedWithURLs(luxRun.ID, urls, "api")
	if got := w.lux.ServerEnv(luxRun.ID, "api")["DUDE_PREVIEW"]; got != "1" {
		t.Errorf("api started with DUDE_PREVIEW = %q", got)
	}
}
