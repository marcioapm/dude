package phases

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
)

// oomWorld is a harnessWorld whose Run is a correctness reviewer on
// Standard (2 CPUs, 8 GiB), mid-turn, in a delivery waiting on it at
// awaitReview; the organization also has Large (16 GiB) and, when more,
// XL (32 GiB). resumed makes it a next round that went on from run_p<org>.
func oomWorld(t *testing.T, more, resumed bool) *harnessWorld {
	t.Helper()
	w := newHarnessWorld(t)
	w.s.Lux = &eventsLux{}
	t.Cleanup(w.s.Stop)
	q := []string{
		// The organization's seeded Standard, under an id the test knows.
		`UPDATE machine_sizes SET id = 'msz_std'||$1 WHERE organization_id = $1 AND name = 'Standard'`,
		`INSERT INTO machine_sizes (id, organization_id, name, cpus, memory_mib, disk_gib, is_default)
			VALUES ('msz_l'||$1, $1, 'Large', 4, 16384, 40, false)`,
		`UPDATE runs SET phase = 'review', role = 'reviewer', category = 'correctness',
			machine = jsonb_build_object('sizeId', 'msz_std'||$1, 'name', 'Standard', 'cpus', 2, 'memoryMiB', 8192, 'diskGiB', 20, 'poolId', null, 'pool', null, 'from', 'default')
			WHERE id = 'run_'||$1`,
		`INSERT INTO workflow_runs (id, organization_id, workflow_type, idempotency_key, status, step, state, task_id)
			VALUES ('wfr_'||$1, $1, 'task.delivery', 'delivery:'||$1, 'waiting', 'awaitReview',
				jsonb_build_object('taskId', 'wi_'||$1, 'attempt', 1, 'pendingRunIds', jsonb_build_array('run_'||$1),
					'reviewRunIds', jsonb_build_array('run_'||$1)), 'wi_'||$1)`,
	}
	if more {
		q = append(q, `INSERT INTO machine_sizes (id, organization_id, name, cpus, memory_mib, disk_gib) VALUES ('msz_xl'||$1, $1, 'XL', 8, 32768, 80)`)
	}
	if resumed {
		q = append(q, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, phase, role, category, status, ended_at)
			VALUES ('run_p'||$1, $1, 'prj_'||$1, 'wi_'||$1, 1, 'review', 'reviewer', 'correctness', 'completed', now())`,
			`INSERT INTO events (id, organization_id, event_type, run_id, task_id, actor_type, actor_id, source, payload)
			VALUES ('ev_p'||$1, $1, 'agent.message', 'run_p'||$1, 'wi_'||$1, 'agent', 'run_p'||$1, 'test', '{"text":"Reviewed it"}')`,
			`UPDATE runs SET continues_run_id = 'run_p'||$1, continues_how = 'resume' WHERE id = 'run_'||$1`)
	}
	for _, s := range q {
		mustOwner(t, w, s, w.run.Org)
	}
	w.run.Phase, w.run.Role, w.run.Category, w.run.LuxRunID = "review", "reviewer", "correctness", "lrun_1"
	w.restart()
	return w
}

// oomKill is lux's memory.oom_kill for placement epoch.
func (w *harnessWorld) oomKill(epoch, count int) {
	w.t.Helper()
	w.luxFrame(epoch, evLuxOOMKill, map[string]any{"count": count, "limitBytes": 8 << 30})
	w.saveTr()
}

// saveTr saves what the translator holds, as a batch's end does.
func (w *harnessWorld) saveTr() {
	w.t.Helper()
	if err := w.s.DB.InOrg(context.Background(), w.run.Org, func(tx pgx.Tx) error { return w.tr.save(context.Background(), tx, "", 0) }); err != nil {
		w.t.Fatal(err)
	}
}

// oomOutcome is what became of the Run: its status and error, its
// replacement (and the replacement's size and restart note), the task's
// raise for reviewer, how many run.oom.resized and run.failed it has.
type oomOutcome struct {
	status, errText, newRun, newSize, note, raise string
	resized, failed                               int
}

func (w *harnessWorld) oomOutcome(id string) oomOutcome {
	w.t.Helper()
	var o oomOutcome
	if err := w.owner.QueryRow(context.Background(), `SELECT r.status::text, COALESCE(r.error, ''), COALESCE(r.replaced_by, ''),
			COALESCE(n.restart_note, ''), COALESCE(t.agent_machines->'reviewer'->>'sizeId', ''),
			(SELECT count(*) FROM events WHERE run_id = r.id AND event_type = $2),
			(SELECT count(*) FROM events WHERE run_id = r.id AND event_type = 'run.failed')
		FROM runs r JOIN tasks t ON t.id = r.task_id LEFT JOIN runs n ON n.id = r.replaced_by WHERE r.id = $1`, id, EvRunOOMResized).
		Scan(&o.status, &o.errText, &o.newRun, &o.note, &o.raise, &o.resized, &o.failed); err != nil {
		w.t.Fatal(err)
	}
	return o
}

// sweepOnce has the sweep take the Run up, as advance does.
func (w *harnessWorld) sweepOnce() {
	w.t.Helper()
	if _, err := w.s.advance(context.Background(), w.swept()); err != nil {
		w.t.Fatal(err)
	}
}

// escalationAfter is the delivery's settle: the failed reviewers' errors as
// review_failed's detail reads them (EndedUnfinished).
func (w *harnessWorld) endedErrors() []string {
	w.t.Helper()
	rows, err := w.owner.Query(context.Background(), `SELECT COALESCE(error, status::text) FROM runs
		WHERE task_id = $1 AND status IN ('failed', 'aborted') AND replaced_by IS NULL ORDER BY created_at`, w.run.TaskID)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// A reviewer the OOM killer took mid-turn (the agent's process exits and
// lux says memory.oom_kill, in either order, within heldWait) is not
// failed: the sweep replaces it in its slot on the next larger size by
// memory, the task's reviewer raised to it, the resize recorded, and the
// new Run told why in one line. A next round's replacement keeps its
// predecessor's conversation, as any replacement of one does.
func TestAReviewerOutOfMemoryIsRetriedOnTheNextLargerSize(t *testing.T) {
	for _, tc := range []struct {
		name          string
		killFirst     bool
		resumed       bool
		wantReplaysOf bool
	}{
		{"the turn's end, then the kill", false, false, false},
		{"the kill, then the turn's end", true, false, false},
		{"a next round", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := oomWorld(t, true, tc.resumed)
			if tc.killFirst {
				w.oomKill(1, 1)
				w.feed(processExited)
			} else {
				w.feed(processExited)
				w.oomKill(1, 1)
			}
			if o := w.oomOutcome(w.run.ID); o.status != "running" || o.failed != 0 {
				t.Fatalf("before the sweep: %+v; want held, running, not failed", o)
			}
			// The kill is the exit's reason, not a kill the agent lived through.
			if warned := ofType(w.events(), evAgentWarning); len(warned) != 0 {
				t.Errorf("warned %v", warned)
			}
			w.sweepOnce()
			o := w.oomOutcome(w.run.ID)
			if o.status != "aborted" || o.newRun == "" || o.failed != 0 || o.resized != 1 {
				t.Fatalf("%+v; want aborted, replaced, not failed, one run.oom.resized", o)
			}
			// The next larger by memory, not the largest.
			if o.raise != "msz_l"+w.run.Org {
				t.Errorf("the task's reviewer raise is %q, want Large", o.raise)
			}
			if !strings.Contains(o.note, "ran out of memory on Standard (8 GiB); you now run on Large (4 CPUs · 16 GiB · 40 GiB)") {
				t.Errorf("the new Run is told %q", o.note)
			}
			var payload map[string]any
			var how string
			if err := w.owner.QueryRow(context.Background(), `SELECT e.payload, COALESCE(n.continues_how, '') FROM events e, runs n
				WHERE e.run_id = $1 AND e.event_type = $2 AND n.id = e.payload->>'newRunId'`, w.run.ID, EvRunOOMResized).Scan(&payload, &how); err != nil {
				t.Fatal(err)
			}
			if payload["runId"] != w.run.ID || payload["newRunId"] != o.newRun || payload["role"] != "reviewer" {
				t.Errorf("run.oom.resized %v", payload)
			}
			if from, _ := payload["from"].(map[string]any); from["name"] != "Standard" {
				t.Errorf("from %v", payload["from"])
			}
			if (how == "replay") != tc.wantReplaysOf {
				t.Errorf("the new Run continues how %q", how)
			}
			// The new Run of the role in the task is given the raise.
			var raised delivery.Raises
			if err := w.owner.QueryRow(context.Background(), `SELECT agent_machines FROM tasks WHERE id = $1`, w.run.TaskID).Scan(&raised); err != nil {
				t.Fatal(err)
			}
			sizes := delivery.Sizes{ByID: map[string]delivery.Machine{
				"msz_std" + w.run.Org: {SizeID: "msz_std" + w.run.Org, Name: "Standard", MemoryMiB: 8192},
				"msz_l" + w.run.Org:   {SizeID: "msz_l" + w.run.Org, Name: "Large", MemoryMiB: 16384}}, Default: "msz_std" + w.run.Org}
			if m, _ := sizes.ForRole("reviewer", raised, nil, nil); m.Name != "Large" || m.From != "task" {
				t.Errorf("a reviewer of the task now runs on %s from %s, want Large from task", m.Name, m.From)
			}
		})
	}
}

// The replacement on the larger size runs out of memory too: no second
// resize, it fails in oom's words naming both sizes, and the delivery's
// review_failed detail reads that error.
func TestASecondOutOfMemoryOnTheLargerSizeFailsNamingBothSizes(t *testing.T) {
	w := oomWorld(t, true, false)
	w.feed(processExited)
	w.oomKill(1, 1)
	w.sweepOnce()
	first := w.oomOutcome(w.run.ID)
	// The replacement, as the submit gives it the raised size.
	mustOwner(t, w, `UPDATE runs SET status = 'running', lux_run_id = 'lrun_2', lux_state = 'running', agent_busy_at = now(),
		machine = jsonb_build_object('sizeId', 'msz_l'||organization_id, 'name', 'Large', 'cpus', 4, 'memoryMiB', 16384, 'diskGiB', 40, 'from', 'task')
		WHERE id = $1`, first.newRun)
	w.run.ID, w.run.LuxRunID = first.newRun, "lrun_2"
	w.restart()
	w.feed(processExited)
	w.oomKill(1, 1)
	w.sweepOnce()
	o := w.oomOutcome(first.newRun)
	if o.status != "failed" || o.newRun != "" || o.resized != 0 || o.failed != 1 {
		t.Fatalf("%+v; want failed once, not replaced or resized", o)
	}
	want := "the agent ran out of memory: Large (16 GiB) was not enough; it had been moved up from Standard, which ran out of memory too; the agent's turn failed: session/prompt: process exited (137)"
	if o.errText != want {
		t.Errorf("error %q\nwant  %q", o.errText, want)
	}
	if p := w.failedWith(); p["luxStop"] != "oom" || !equalAny(p["sizes"], []string{"Standard", "Large"}) {
		t.Errorf("run.failed %v; want luxStop oom, sizes Standard and Large", p)
	}
	if errs := w.endedErrors(); len(errs) != 1 || errs[0] != want {
		t.Errorf("what review_failed reads: %q", errs)
	}
}

func equalAny(v any, want []string) bool {
	got, _ := json.Marshal(v)
	exp, _ := json.Marshal(want)
	return string(got) == string(exp)
}

// No larger size than the Run's (Standard is not the largest only for
// CPUs, and none has more memory): it fails at once on the sweep, saying so.
func TestAnOutOfMemoryWithNoLargerSizeFailsAtOnce(t *testing.T) {
	w := oomWorld(t, false, false)
	// Large's memory is the Run's: a size larger only in CPUs is no help.
	mustOwner(t, w, `UPDATE machine_sizes SET memory_mib = 8192 WHERE id = 'msz_l'||$1`, w.run.Org)
	w.feed(processExited)
	w.oomKill(1, 1)
	w.sweepOnce()
	o := w.oomOutcome(w.run.ID)
	if o.status != "failed" || o.newRun != "" || o.resized != 0 || o.raise != "" {
		t.Fatalf("%+v; want failed, no resize, no raise", o)
	}
	if want := "the agent ran out of memory: Standard (8 GiB) was not enough; no larger size can take it; the agent's turn failed: session/prompt: process exited (137)"; o.errText != want {
		t.Errorf("error %q, want %q", o.errText, want)
	}
}

// A memory.oom_kill with no broken turn (a test's child killed, the agent
// alive) is a warning on the Run's record once the agent is seen alive (a
// turn that ends well, or its next turn): not before, when the agent's own
// exit could still follow it. The Run goes on, held for nothing. The
// agent's process exiting much later is not this kill's.
func TestAnOutOfMemoryKillTheAgentLivedThroughIsOnlyAWarning(t *testing.T) {
	w := oomWorld(t, true, false)
	w.oomKill(1, 1)
	if warned := ofType(w.events(), evAgentWarning); len(warned) != 0 {
		t.Fatalf("warned before the agent was seen alive: %v", warned)
	}
	w.feed(map[string]any{"type": "lux.activity", "data": map[string]any{"activity": "busy"}})
	if warned := ofType(w.events(), evAgentWarning); len(warned) != 1 || !strings.Contains(warned[0].Payload["message"].(string), "killed for running out of memory") {
		t.Fatalf("agent.warning %v", warned)
	}
	// A count already read is not said again.
	w.oomKill(1, 1)
	if warned := ofType(w.events(), evAgentWarning); len(warned) != 0 {
		t.Errorf("the same kill warned again: %v", warned)
	}
	w.sweepOnce()
	if o := w.oomOutcome(w.run.ID); o.status != "running" || o.failed != 0 || o.newRun != "" {
		t.Fatalf("%+v; want running", o)
	}
	// Past heldWait, an exit is lux's to explain again.
	mustOwner(t, w, `UPDATE runs SET harness_state = jsonb_set(harness_state, '{oomKill,at}', to_jsonb(now() - interval '5 minutes')) WHERE id = $1`, w.run.ID)
	w.restart()
	w.feed(processExited)
	var held bool
	if err := w.owner.QueryRow(context.Background(), `SELECT harness_state ? 'brokenTurn' AND NOT harness_state ? 'oomHeld' FROM runs WHERE id = $1`, w.run.ID).Scan(&held); err != nil || !held {
		t.Fatalf("an exit long after the kill: held for lux's reason %v (%v)", held, err)
	}
}

// A memory.oom_kill of an earlier placement is not this one's: a turn
// broken in placement 2 stays held for lux's reason, and nothing is warned.
func TestAnOutOfMemoryKillOfAnEarlierPlacementIsIgnored(t *testing.T) {
	w := oomWorld(t, true, false)
	w.feedAt(2, processExited)
	w.oomKill(1, 3)
	if warned := ofType(w.events(), evAgentWarning); len(warned) != 0 {
		t.Errorf("warned for an earlier placement: %v", warned)
	}
	var broken, held bool
	if err := w.owner.QueryRow(context.Background(), `SELECT harness_state ? 'brokenTurn', harness_state ? 'oomHeld' FROM runs WHERE id = $1`,
		w.run.ID).Scan(&broken, &held); err != nil {
		t.Fatal(err)
	}
	if !broken || held {
		t.Fatalf("broken %v, held for a resize %v; want still held for lux's reason only", broken, held)
	}
	// And a kill of epoch 1 read before the exit of epoch 2 explains nothing.
	w2 := oomWorld(t, true, false)
	w2.oomKill(1, 1)
	w2.feedAt(2, processExited)
	if err := w2.owner.QueryRow(context.Background(), `SELECT harness_state ? 'oomHeld' FROM runs WHERE id = $1`, w2.run.ID).Scan(&held); err != nil || held {
		t.Fatalf("a kill of placement 1 explained an exit in placement 2: held %v (%v)", held, err)
	}
}

// A conductor whose agent the OOM killer took is said to have run out of
// memory, and is handled as any talker's failed turn (parked), with no
// resize and no raise.
func TestATalkersOutOfMemoryIsSaidButNotResized(t *testing.T) {
	w := talkerWorld(t, "conductor")
	w.s.Lux = &eventsLux{}
	t.Cleanup(w.s.Stop)
	mustOwner(t, w, `UPDATE machine_sizes SET id = 'msz_std'||$1 WHERE organization_id = $1 AND name = 'Standard'`, w.run.Org)
	mustOwner(t, w, `INSERT INTO machine_sizes (id, organization_id, name, cpus, memory_mib, disk_gib, is_default)
		VALUES ('msz_l'||$1, $1, 'Large', 4, 16384, 40, false)`, w.run.Org)
	mustOwner(t, w, `UPDATE runs SET machine = jsonb_build_object('sizeId', 'msz_std'||organization_id, 'name', 'Standard', 'cpus', 2,
		'memoryMiB', 8192, 'diskGiB', 20, 'from', 'default') WHERE id = $1`, w.run.ID)
	w.restart()
	w.oomKill(1, 1)
	w.feed(processExited)
	failed := ofType(w.events(), "run.failed")
	if len(failed) != 1 || !strings.HasPrefix(failed[0].Payload["error"].(string), "the agent ran out of memory: Standard (8 GiB) was not enough; ") {
		t.Fatalf("run.failed %v", failed)
	}
	var raised, held bool
	if err := w.owner.QueryRow(context.Background(), `SELECT t.agent_machines <> '{}', r.harness_state ? 'oomHeld'
		FROM runs r JOIN tasks t ON t.id = r.task_id WHERE r.id = $1`, w.run.ID).Scan(&raised, &held); err != nil {
		t.Fatal(err)
	}
	if raised || held {
		t.Errorf("a conductor was raised %v / held for a resize %v", raised, held)
	}
	if warned := ofType(w.events(), evAgentWarning); len(warned) != 0 {
		t.Errorf("warned %v", warned)
	}
}

// The common order for a talker: its turn fails on the agent's exit, then
// lux's memory.oom_kill is read. Its failure is said without memory first
// (it is not held), then the kill says it ran out of memory, as that
// failure's reason; nothing says a process in its container was killed,
// and nothing is resized.
func TestATalkersOutOfMemoryReadAfterItsTurnFailedIsSaid(t *testing.T) {
	w := talkerWorld(t, "conductor")
	w.s.Lux = &eventsLux{}
	t.Cleanup(w.s.Stop)
	mustOwner(t, w, `UPDATE runs SET machine = jsonb_build_object('sizeId', 'x', 'name', 'Standard', 'cpus', 2,
		'memoryMiB', 8192, 'diskGiB', 20, 'from', 'default') WHERE id = $1`, w.run.ID)
	w.restart()
	w.feed(processExited)
	w.oomKill(1, 1)
	evs := w.events()
	warned := ofType(evs, evAgentWarning)
	if len(warned) != 1 || warned[0].Payload["message"] != "the agent ran out of memory: Standard (8 GiB) was not enough; that is why its turn failed" {
		t.Fatalf("agent.warning %v", warned)
	}
	if n := len(ofType(evs, "run.failed")); n != 1 {
		t.Errorf("%d run.failed, want 1", n)
	}
	var raised, held bool
	if err := w.owner.QueryRow(context.Background(), `SELECT t.agent_machines <> '{}', r.harness_state ? 'oomHeld'
		FROM runs r JOIN tasks t ON t.id = r.task_id WHERE r.id = $1`, w.run.ID).Scan(&raised, &held); err != nil {
		t.Fatal(err)
	}
	if raised || held {
		t.Errorf("a conductor was raised %v / held for a resize %v", raised, held)
	}
}

// A conductor whose container lux killed for memory (exited oom, then
// failed) ends as any talker lux ended, in oom's words: never held for a
// resize, and nothing raised.
func TestATalkersContainerOutOfMemoryIsNotResized(t *testing.T) {
	w := talkerWorld(t, "conductor")
	w.s.Lux = &eventsLux{}
	t.Cleanup(w.s.Stop)
	mustOwner(t, w, `INSERT INTO machine_sizes (id, organization_id, name, cpus, memory_mib, disk_gib) VALUES ('msz_l'||$1, $1, 'Large', 4, 16384, 40)`, w.run.Org)
	mustOwner(t, w, `UPDATE runs SET machine = jsonb_build_object('sizeId', 'x', 'name', 'Standard', 'cpus', 2,
		'memoryMiB', 8192, 'diskGiB', 20, 'from', 'default') WHERE id = $1`, w.run.ID)
	w.restart()
	w.luxFrame(1, "exited", map[string]any{"reason": "oom"})
	w.saveTr()
	w.luxSays(1, "failed", "killed: out of memory")
	var status, errText string
	var raised, held bool
	if err := w.owner.QueryRow(context.Background(), `SELECT r.status::text, COALESCE(r.error, ''), t.agent_machines <> '{}', r.harness_state ? 'oomHeld'
		FROM runs r JOIN tasks t ON t.id = r.task_id WHERE r.id = $1`, w.run.ID).Scan(&status, &errText, &raised, &held); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || errText != "the agent ran out of memory: Standard (8 GiB) was not enough" || raised || held {
		t.Errorf("status %s %q, raised %v, held %v; want failed in oom's words, nothing raised or held", status, errText, raised, held)
	}
}

// lux ends the Run (failed, exit code 137) after the agent's turn broke and
// before its memory.oom_kill is read, as lux sends them when the agent is
// the workload: the broken turn is still held for heldWait, the kill then
// resizes it, and nothing is warned. Without a kill it fails once heldWait
// is over, in the words it fails in today.
func TestAnOutOfMemoryKillReadAfterLuxEndedTheRunStillResizes(t *testing.T) {
	w := oomWorld(t, true, false)
	w.feed(processExited)
	w.luxSays(1, "failed", "exit code 137")
	if o := w.oomOutcome(w.run.ID); o.status != "running" || o.failed != 0 {
		t.Fatalf("lux ended the Run: %+v; want still held", o)
	}
	w.oomKill(1, 1)
	w.sweepOnce()
	if o := w.oomOutcome(w.run.ID); o.status != "aborted" || o.newRun == "" || o.resized != 1 || o.failed != 0 {
		t.Fatalf("%+v; want replaced on Large, not failed", o)
	}
	if warned := ofType(w.events(), evAgentWarning); len(warned) != 0 {
		t.Errorf("warned %v", warned)
	}

	w2 := oomWorld(t, true, false)
	w2.feed(processExited)
	w2.luxSays(1, "failed", "exit code 137")
	if o := w2.oomOutcome(w2.run.ID); o.status != "running" || o.failed != 0 {
		t.Fatalf("lux ended the Run: %+v; want still held", o)
	}
	mustOwner(t, w2, `UPDATE runs SET harness_state = jsonb_set(harness_state, '{brokenTurn,at}', to_jsonb(now() - interval '5 minutes')) WHERE id = $1`, w2.run.ID)
	w2.sweepOnce()
	o := w2.oomOutcome(w2.run.ID)
	if want := "the agent's turn failed: session/prompt: process exited (137); then its run ended: exit code 137"; o.status != "failed" || o.errText != want || o.failed != 1 {
		t.Fatalf("%+v; want failed once with %q", o, want)
	}
	// A kill read once the Run has ended is not warned on it.
	w2.restart()
	w2.oomKill(1, 1)
	if warned := ofType(w2.events(), evAgentWarning); len(warned) != 0 {
		t.Errorf("warned on an ended Run: %v", warned)
	}
}

// The kill, then the turn's end, then lux ending the Run before the sweep
// takes it up: the hold for the resize stands, and the Run is resized.
func TestAnOutOfMemoryHoldOutlastsLuxEndingTheRun(t *testing.T) {
	w := oomWorld(t, true, false)
	w.oomKill(1, 1)
	w.feed(processExited)
	w.luxSays(1, "failed", "exit code 137")
	if o := w.oomOutcome(w.run.ID); o.status != "running" || o.failed != 0 {
		t.Fatalf("lux ended the Run: %+v; want still held", o)
	}
	w.sweepOnce()
	if o := w.oomOutcome(w.run.ID); o.status != "aborted" || o.newRun == "" || o.resized != 1 || o.failed != 0 {
		t.Fatalf("%+v; want replaced on Large, not failed", o)
	}
}

// A correctness and a security reviewer of the round both run out of
// memory on Standard: each is replaced on Large, the reviewer's raise
// written once (by the first) and nothing failed. One of them then runs
// out of memory on Large: it fails naming both sizes, as a second step of
// its own slot.
func TestTwoReviewersOutOfMemoryOnOneSizeAreBothResized(t *testing.T) {
	w := oomWorld(t, true, false)
	first := w.run
	sib := "run_s" + w.run.Org
	mustOwner(t, w, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, phase, role, category, status, lux_run_id, lux_state, agent_busy_at, machine)
		SELECT 'run_s'||$1, $1, 'prj_'||$1, 'wi_'||$1, 1, 'review', 'reviewer', 'security', 'running', 'lrun_s', 'running', now(), machine
		FROM runs WHERE id = 'run_'||$1`, w.run.Org)
	mustOwner(t, w, `UPDATE workflow_runs SET state = jsonb_set(jsonb_set(state, '{pendingRunIds}', state->'pendingRunIds' || to_jsonb('run_s'||$1)),
		'{reviewRunIds}', state->'reviewRunIds' || to_jsonb('run_s'||$1)) WHERE id = 'wfr_'||$1`, w.run.Org)
	ooms := func(id, luxID string) {
		w.run.ID, w.run.Category, w.run.LuxRunID = id, "", luxID
		w.restart()
		w.feed(processExited)
		w.oomKill(1, 1)
		w.sweepOnce()
	}
	ooms(first.ID, first.LuxRunID)
	ooms(sib, "lrun_s")
	var raisedBy string
	if err := w.owner.QueryRow(context.Background(), `SELECT agent_machines->'reviewer'->>'askedBy' FROM tasks WHERE id = $1`, w.run.TaskID).Scan(&raisedBy); err != nil {
		t.Fatal(err)
	}
	if raisedBy != first.ID {
		t.Errorf("the reviewer's raise was written by %s, want once, by %s", raisedBy, first.ID)
	}
	var news []string
	for _, id := range []string{first.ID, sib} {
		o := w.oomOutcome(id)
		if o.status != "aborted" || o.newRun == "" || o.resized != 1 || o.failed != 0 || o.raise != "msz_l"+w.run.Org ||
			!strings.Contains(o.note, "you now run on Large") {
			t.Fatalf("%s: %+v; want replaced on Large, not failed", id, o)
		}
		news = append(news, o.newRun)
	}
	// The security reviewer's replacement runs out of memory on Large.
	mustOwner(t, w, `UPDATE runs SET status = 'running', lux_run_id = 'lrun_s2', lux_state = 'running', agent_busy_at = now(),
		machine = jsonb_build_object('sizeId', 'msz_l'||organization_id, 'name', 'Large', 'cpus', 4, 'memoryMiB', 16384, 'diskGiB', 40, 'from', 'task')
		WHERE id = $1`, news[1])
	ooms(news[1], "lrun_s2")
	o := w.oomOutcome(news[1])
	if o.status != "failed" || o.resized != 0 || !strings.Contains(o.errText, "Large (16 GiB) was not enough; it had been moved up from Standard, which ran out of memory too") {
		t.Fatalf("%+v; want failed naming Standard and Large", o)
	}
}

// The reviewer's raise is already XL (an agent asked for it): a reviewer
// out of memory on Standard is replaced, and the raise stays XL.
func TestAnOutOfMemoryResizeNeverLowersTheRolesRaise(t *testing.T) {
	w := oomWorld(t, true, false)
	mustOwner(t, w, `UPDATE tasks SET agent_machines = jsonb_build_object('reviewer', jsonb_build_object('sizeId', 'msz_xl'||organization_id,
		'askedBy', 'someone', 'reason', 'asked', 'at', now())) WHERE id = 'wi_'||$1`, w.run.Org)
	w.feed(processExited)
	w.oomKill(1, 1)
	w.sweepOnce()
	if o := w.oomOutcome(w.run.ID); o.status != "aborted" || o.resized != 1 || o.raise != "msz_xl"+w.run.Org {
		t.Fatalf("%+v; want replaced, the raise still XL", o)
	}
}

// lux's pools, or the lux Run, cannot be read when the sweep takes up a
// Run held for its resize: nothing is chosen blind. The Run stays held, to
// be retried later, and is resized once lux answers.
func TestAnOutOfMemoryResizeWaitsForLuxsPools(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*eventsLux)
	}{
		{"pools", func(l *eventsLux) { l.poolsErr = errors.New("lux is down") }},
		{"the Run", func(l *eventsLux) { l.getErr = errors.New("lux is down") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := oomWorld(t, true, false)
			l := w.s.Lux.(*eventsLux)
			tc.set(l)
			w.feed(processExited)
			w.oomKill(1, 1)
			w.sweepOnce()
			if o := w.oomOutcome(w.run.ID); o.status != "running" || o.newRun != "" || o.failed != 0 {
				t.Fatalf("%+v; want still held", o)
			}
			if n := w.count(`SELECT count(*) FROM runs WHERE id = $1 AND retry_due_at > now() AND harness_state ? 'oomHeld'`, w.run.ID); n != 1 {
				t.Fatalf("not held for a retry later")
			}
			l.poolsErr, l.getErr = nil, nil
			mustOwner(t, w, `UPDATE runs SET retry_due_at = NULL, next_attempt_at = NULL WHERE id = $1`, w.run.ID)
			w.sweepOnce()
			if o := w.oomOutcome(w.run.ID); o.status != "aborted" || o.resized != 1 {
				t.Fatalf("%+v; want replaced once lux answers", o)
			}
		})
	}
}

// lux's own exited with reason oom (the container itself killed) is
// retried once on the next larger size too.
func TestAContainerOutOfMemoryExitIsRetriedOnce(t *testing.T) {
	w := oomWorld(t, true, false)
	w.feed(processExited)
	w.luxFrame(1, "exited", map[string]any{"reason": "oom"})
	w.saveTr()
	w.sweepOnce()
	if o := w.oomOutcome(w.run.ID); o.status != "aborted" || o.newRun == "" || o.resized != 1 || o.raise != "msz_l"+w.run.Org {
		t.Fatalf("%+v; want replaced on Large", o)
	}
}
