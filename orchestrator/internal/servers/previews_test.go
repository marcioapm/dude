package servers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

type engineSpecLux struct {
	lux.Client
	spec lux.Spec
	key  string
}

var errEngineSubmit = errors.New("test: retry submission")

func (l *engineSpecLux) Submit(_ context.Context, spec lux.Spec, key string) (lux.Run, error) {
	l.spec, l.key = spec, key
	return lux.Run{}, errEngineSubmit
}

func TestPreviewEngineStoreSubmission(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, project := range []string{"prj_first", "prj_second"} {
		exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ($1, $2, 'P', $1, $1)`, project, org)
	}
	run := func(id, project string, number int) previewRun {
		task := "wi_" + id
		exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal) VALUES ($1, $2, $3, $4, 'T', 'G')`, task, org, project, number)
		exec(`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind, status) VALUES ($1, $2, $3, $4, 1, 'preview', 'pending')`, id, org, project, task)
		return previewRun{ID: id, Org: org, ProjectID: project, TaskID: task}
	}
	first := run("run_first", "prj_first", 1)
	otherPreview := run("run_other", "prj_first", 2)
	otherProject := run("run_other_project", "prj_second", 1)
	fake := &engineSpecLux{}
	p := &Previews{Service: &Service{DB: app, Lux: fake, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		DefaultImage: "preview-image", DefaultImageContainers: true}
	workspace := lux.Volume{Name: "workspace", Path: "/workspace", Kind: "state"}
	state := lux.Volume{Name: "engines", Path: EngineStore, Kind: "state"}
	settings := func(raw string) { exec(`UPDATE projects SET preview_settings = $1::jsonb`, raw) }
	submit := func(r previewRun, kind string) lux.Volume {
		t.Helper()
		if err := p.submit(ctx, r); !errors.Is(err, errEngineSubmit) {
			t.Fatalf("submit %s: %v", r.ID, err)
		}
		spec := fake.spec
		if kind == "" {
			if spec.Sandbox != nil || !maps.Equal(spec.Env, map[string]string{"DUDE_PREVIEW": "1"}) || !slices.Equal(spec.Volumes, []lux.Volume{workspace}) {
				t.Fatalf("non-nested spec: sandbox=%+v env=%v volumes=%+v", spec.Sandbox, spec.Env, spec.Volumes)
			}
			return lux.Volume{}
		}
		if spec.Sandbox == nil || !spec.Sandbox.NestedContainers || spec.Env["XDG_DATA_HOME"] != EngineStore ||
			len(spec.Volumes) != 2 || spec.Volumes[0] != workspace {
			t.Fatalf("nested spec: sandbox=%+v env=%v volumes=%+v", spec.Sandbox, spec.Env, spec.Volumes)
		}
		vol := spec.Volumes[1]
		if vol.Path != EngineStore || vol.Kind != kind || !lux.NameRe.MatchString(vol.Name) {
			t.Fatalf("engine volume = %+v, want kind %s at %s with a valid name", vol, kind, EngineStore)
		}
		return vol
	}
	if got := submit(first, "state"); got != state {
		t.Fatalf("missing setting: engine volume = %+v, want %+v", got, state)
	}
	settings(`{"disposableEngineStore":false}`)
	if got := submit(first, "state"); got != state {
		t.Fatalf("explicit false: engine volume = %+v, want %+v", got, state)
	}
	settings(`{"disposableEngineStore":true}`)
	initial := submit(first, "cache")
	key := fake.key
	if retry := submit(first, "cache"); retry != initial || fake.key != key {
		t.Fatalf("retry changed engine volume or submit key: %+v/%q -> %+v/%q", initial, key, retry, fake.key)
	}
	first.Generation++
	replacement := submit(first, "cache")
	if retry := submit(first, "cache"); retry != replacement {
		t.Fatalf("replacement retry changed engine volume: %+v -> %+v", replacement, retry)
	}
	seen := map[string]string{initial.Name: "initial preview"}
	for _, tc := range []struct{ what, name string }{
		{"replacement generation", replacement.Name},
		{"another preview", submit(otherPreview, "cache").Name},
		{"another project", submit(otherProject, "cache").Name},
	} {
		if existing, ok := seen[tc.name]; ok {
			t.Errorf("%s and %s share engine cache %q", tc.what, existing, tc.name)
		}
		seen[tc.name] = tc.what
	}
	p.DefaultImageContainers = false
	submit(first, "")
}

// cancelLux is lux as far as ending previews goes: it records what is
// cancelled. Anything else the sweep asks of it is a test failure (the
// embedded nil Client panics).
type cancelLux struct {
	lux.Client
	mu        sync.Mutex
	cancelled []string
}

func (c *cancelLux) Cancel(_ context.Context, runID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelled = append(c.cancelled, runID)
	return nil
}

func (c *cancelLux) Cancelled() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(slices.Values(c.cancelled))
}

// A preview ends with its task — live or parked — as a person's DELETE
// would end it; and a lost one is cancelled too, since lux keeps a lost
// Run to resume.
func TestAPreviewEndsWithItsTaskAndALostOneIsCancelled(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_'||$1, $1, 'P', 'prj_'||$1, 'P')`, org)
	task := func(n int, status string) string {
		id := fmt.Sprintf("wi_%s_%s_%d", org, status, n)
		exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal, status) VALUES ($1, $2, 'prj_'||$2, $3, 'T', 'G', $4::text::task_status)`,
			id, org, n, status)
		return id
	}
	preview := func(id, taskID, status, luxState string) {
		exec(`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind, status, lux_run_id, lux_state, lux_stop_reason, dude_pause)
			VALUES ($1, $2, 'prj_'||$2, $3, 1, 'preview', $4::text::run_status, 'lux_'||$1, $5,
			        CASE WHEN $4::text = 'paused' THEN 'pause' END, CASE WHEN $4::text = 'paused' THEN 'unused' END)`,
			id, org, taskID, status, luxState)
	}
	preview("run_done", task(1, "done"), "running", "running")
	preview("run_aborted", task(2, "aborted"), "paused", "stopped")
	preview("run_lost", task(3, "review"), "completed", "lost")
	preview("run_live", task(4, "running"), "paused", "stopped")
	// Stopped previews whose lux Run lux still keeps to resume (failed,
	// succeeded) are cancelled; one lux has ended for good is not.
	preview("run_failed", task(6, "review"), "completed", "failed")
	preview("run_succeeded", task(7, "review"), "completed", "succeeded")
	preview("run_terminated", task(8, "review"), "completed", "terminated")

	fake := &cancelLux{}
	p := &Previews{Service: &Service{DB: app, Lux: fake, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	if _, err := p.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := fake.Cancelled(), []string{"lux_run_aborted", "lux_run_done", "lux_run_failed", "lux_run_lost", "lux_run_succeeded"}; !slices.Equal(got, want) {
		t.Errorf("cancelled %v, want %v", got, want)
	}
	// dude's own cancel records lux's state as cancelled; a Run lux already
	// called terminated keeps that name.
	for id, want := range map[string]string{"run_done": "completed/cancel/cancelled", "run_aborted": "completed/cancel/cancelled",
		"run_lost": "completed/cancel/cancelled", "run_live": "paused/pause/stopped", "run_failed": "completed/cancel/cancelled",
		"run_succeeded": "completed/cancel/cancelled", "run_terminated": "completed/cancel/terminated"} {
		var got string
		if err := owner.QueryRow(ctx, `SELECT status::text || '/' || COALESCE(lux_stop_reason, '') || '/' || COALESCE(lux_state, '')
			FROM runs WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	var stopped int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM events WHERE event_type = 'servers.changed' AND payload->>'change' = 'stopped'`).Scan(&stopped); err != nil {
		t.Fatal(err)
	}
	if stopped != 2 {
		t.Errorf("%d servers.changed stopped, want 2 (one per preview its task ended)", stopped)
	}
	// Done with: a second sweep asks nothing more.
	if _, err := p.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.Cancelled()); n != 5 {
		t.Errorf("a second sweep cancelled again: %v", fake.Cancelled())
	}

	// A task taken up again after the sweep read it as over keeps its
	// preview, in dude and in lux.
	retried := "wi_" + org + "_retried"
	exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal, status) VALUES ($1, $2, 'prj_'||$2, 9, 'T', 'G', 'running')`, retried, org)
	preview("run_retried", retried, "running", "running")
	if err := p.endWithTask(ctx, previewRun{ID: "run_retried", Org: org, ProjectID: "prj_" + org, TaskID: retried,
		Status: "running", LuxRunID: "lux_run_retried", LuxState: "running", TaskEnded: true}); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := owner.QueryRow(ctx, `SELECT status::text FROM runs WHERE id = 'run_retried'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "running" || len(fake.Cancelled()) != 5 {
		t.Errorf("a retried task's preview is %s; cancelled %v", status, fake.Cancelled())
	}

	// And a task that is over takes no new one.
	if _, err := p.StartPreview(ctx, org, fmt.Sprintf("wi_%s_done_1", org), ""); !isRefusal(err, 409, "task_finished") {
		t.Errorf("a preview of a finished task = %v", err)
	}
}

func TestRepeatedTaskPreviewStartReturnsOneLiveIdentity(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	for _, q := range []string{
		`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_'||$1, $1, 'P', 'prj_'||$1, 'P')`,
		`INSERT INTO tasks (id, organization_id, project_id, number, title, goal, status) VALUES ('wi_'||$1, $1, 'prj_'||$1, 1, 'T', 'G', 'running')`,
	} {
		if _, err := owner.Exec(ctx, q, org); err != nil {
			t.Fatal(err)
		}
	}
	s := &Service{DB: app}
	first, err := s.StartPreview(ctx, org, "wi_"+org, "agent_run", "agent", "")
	if err != nil || first.Run == nil {
		t.Fatalf("first start: %+v %v", first, err)
	}
	second, err := s.StartPreview(ctx, org, "wi_"+org, "agent_run", "agent", "")
	if err != nil || second.Run == nil || second.Run.ID != first.Run.ID {
		t.Fatalf("repeat start: %+v %v; first %+v", second, err, first.Run)
	}
	var previews, created int
	if err := owner.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM events WHERE event_type = 'run.created' AND task_id = 'wi_'||$1)
		FROM runs WHERE task_id = 'wi_'||$1 AND kind = 'preview'`, org).Scan(&previews, &created); err != nil {
		t.Fatal(err)
	}
	if previews != 1 || created != 1 {
		t.Fatalf("previews=%d creation events=%d; want one each", previews, created)
	}
}

func isRefusal(err error, status int, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status && e.Code == code
}

// readLux answers the reads a task's servers take: no servers, the Run as
// running.
type readLux struct{ lux.Client }

func (readLux) Get(_ context.Context, id string) (lux.Run, error) {
	return lux.Run{ID: id, State: "running"}, nil
}
func (readLux) Servers(context.Context, string) ([]lux.Server, error) { return nil, nil }

// A live preview behind a live agent run is still said, so it can be
// stopped; with the preview shown, it is not said twice.
func TestAPreviewBehindAnAgentRunIsStillSaid(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	for _, q := range []string{
		`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_'||$1, $1, 'P', 'prj_'||$1, 'P')`,
		`INSERT INTO tasks (id, organization_id, project_id, number, title, goal) VALUES ('wi_'||$1, $1, 'prj_'||$1, 1, 'T', 'G')`,
		`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind, status, lux_run_id)
			VALUES ('run_p'||$1, $1, 'prj_'||$1, 'wi_'||$1, 1, 'preview', 'paused', 'lux_p')`,
	} {
		if _, err := owner.Exec(ctx, q, org); err != nil {
			t.Fatal(err)
		}
	}
	s := &Service{DB: app, Lux: readLux{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	alone, err := s.ForTask(ctx, org, "wi_"+org)
	if err != nil {
		t.Fatal(err)
	}
	if alone.Run == nil || alone.Run.Kind != KindPreview || alone.Preview != nil {
		t.Fatalf("preview alone: run %+v, preview %+v", alone.Run, alone.Preview)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, phase, status, lux_run_id)
		VALUES ('run_a'||$1, $1, 'prj_'||$1, 'wi_'||$1, 1, 'implement', 'running', 'lux_a')`, org); err != nil {
		t.Fatal(err)
	}
	behind, err := s.ForTask(ctx, org, "wi_"+org)
	if err != nil {
		t.Fatal(err)
	}
	if behind.Run == nil || behind.Run.Kind != "agent" {
		t.Fatalf("shown %+v, want the agent's run", behind.Run)
	}
	if p := behind.Preview; p == nil || p.ID != "run_p"+org || p.LuxRunID != "lux_p" || p.State != "paused" {
		t.Errorf("preview = %+v", p)
	}
}
