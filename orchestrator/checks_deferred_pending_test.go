package orchestrator_test

// A deferred check whose workflow is still running at the second checks
// ask (prod ABS-43, 2026-12-08): the conductor dispatched the nightly the
// check names, the nightly takes far longer than the ask's wait, and dude
// asked a person to settle a check that was legitimately still running.
// Now the conductor answers it pending, naming the running dispatch: the
// ask is not overdue while the dispatch runs, and when it ends dude asks
// the conductor again on the same ask, with a fresh wait from that end.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakeagent"
	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
)

// benchWorkflow is the deferred check's manual workflow: dispatch only.
const benchWorkflow = "name: Bench\non:\n  workflow_dispatch:\njobs: {}\n"

// pendingWorld is deferredWorld whose repository has the deferred check's
// workflow (bench.yml) on main before the task branches from it, so the
// conductor can dispatch it on the task branch without moving its head.
// It returns the task once the conductor is asked to keep the check.
func pendingWorld(t *testing.T) (*world, string) {
	w := defaultsConducting(t)
	w.onModel("implementer", fakeagent.ChecksDeferredModel)
	w.gh.CommitFiles("main", "bench", map[string]string{".github/workflows/" + fakeagent.DeferredWorkflow: benchWorkflow})
	w.gh.SetChecks("success")
	task := w.task()
	w.deliverByAPI(task)
	w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 })
	w.until("the delivery waits on its pull request", func() bool {
		w.sync()
		w.pump()
		return w.waitingOnPR(task)
	})
	w.untilAsked(task)
	return w, task
}

// benchDispatched has the conductor dispatch bench.yml on the task branch
// and the supervisor bind its run, still running: the dispatch's id and
// GitHub run id.
func (w *world) benchDispatched(task string) (string, int64) {
	w.t.Helper()
	id := w.dispatched(task, `{"workflow":"`+fakeagent.DeferredWorkflow+`"}`)
	w.supervise()
	var run int64
	w.until("the dispatch bound to its run", func() bool {
		w.supervise()
		run = int64(w.count(`SELECT COALESCE(run_id, 0) FROM workflow_dispatches WHERE id = $1 AND state = 'bound'`, id))
		return run != 0
	})
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status = "in_progress" })
	w.supervise()
	return id, run
}

// answerPending answers the second ask key names as the conductor: the
// deferred check pending on dispatch.
func (w *world) answerPending(task, key, dispatch string) (int, map[string]any) {
	w.t.Helper()
	row := w.rows(`SELECT run_id, payload->>'turn' FROM events WHERE task_id = $1 AND event_type = $2 AND payload->'discharge'->>'key' = $3`,
		task, delivery.EvRunChecksAsked, key)
	if len(row) != 1 {
		w.t.Fatalf("%d second asks keyed %s", len(row), key)
	}
	return w.as(task, "decide_checks", fmt.Sprintf(`{"runId":%q,"turn":%s,"ask":%q,"checks":[{"command":%q,"verdict":"pending","reason":"bench.yml is still running","dispatchId":%q}],"missing":{"verdict":"none","reason":"not asked"}}`,
		row[0][0], row[0][1], key, fakeagent.DeferredCommand, dispatch))
}

// askWaitPassed has the task's second asks' wait (ChecksAnswerWait from
// the ask) pass, as ten minutes would.
func (w *world) askWaitPassed(task string) {
	w.t.Helper()
	mustExec(w.t, w.owner, `UPDATE events SET payload = jsonb_set(payload, '{deadline}', to_jsonb(now() - interval '1 second'))
		WHERE task_id = $1 AND event_type = $2 AND payload ? 'discharge'`, task, delivery.EvRunChecksAsked)
}

// noDischargeWhile weighs the gate again and again: no discharge
// escalation is raised, nor a person asked.
func (w *world) noDischargeWhile(task, what string) {
	w.t.Helper()
	for range 4 {
		w.sync()
		w.supervise()
		w.reweigh(task)
		w.pump()
	}
	if raised, asked := w.dischargeRaised(task); raised+asked != 0 {
		w.t.Fatalf("%s: %d discharge escalations raised, %d asked of a person (%s)", what, raised, asked, w.escalationReason(task))
	}
}

// The incident: the conductor dispatches bench.yml for the deferred check
// at the second ask, and the run outlives the ask's wait. Answered
// pending on that dispatch, the ask is not overdue: no checks_unverified,
// and the pull request stays not ready. The run ends success: dude wakes
// the conductor on the same ask, it answers backed citing the run, and
// the task is ready to merge.
func TestADeferredCheckPendingOnARunningWorkflowWaitsForIt(t *testing.T) {
	w, task := pendingWorld(t)
	_, _, key := w.secondAsk(task)
	id, run := w.benchDispatched(task)
	if status, out := w.answerPending(task, key, id); status != 200 {
		t.Logf("pending on %s: %d %v", id, status, out)
	}
	w.askWaitPassed(task)
	w.noDischargeWhile(task, "the workflow still running past the ask's wait")
	if n := w.readyEvents(task); n != 0 {
		t.Fatal("ready to merge with the deferred check's workflow still running")
	}
	if ok, detail := w.storedDeferred(task); ok || !strings.Contains(detail, id) {
		t.Fatalf("the deferred item while pending: %v %q", ok, detail)
	}
	// The run ends: the conductor is asked again on the same ask.
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status, r.Conclusion = "completed", "success" })
	w.until("the conductor asked again on the same ask", func() bool {
		w.supervise()
		w.sync()
		w.reweigh(task)
		w.pump()
		return len(w.deferredWakes(task)) == 2
	})
	if _, _, again := w.secondAsk(task); again != key {
		t.Fatalf("asked again on %s, want the same ask %s", again, key)
	}
	wakes := w.deferredWakes(task)
	if !strings.Contains(wakes[1], "ask "+key) || !strings.Contains(wakes[1], id) {
		t.Errorf("the wake at the dispatch's end: %q", wakes[1])
	}
	// Pending again on the same dispatch is refused.
	if status, out := w.answerPending(task, key, id); status != 422 {
		t.Fatalf("pending twice on %s: %d %v", id, status, out)
	}
	if status, out := w.answerAsk(task, key, delivery.VerdictBacked, "dispatch "+id+" of bench.yml completed: success"); status != 200 {
		t.Fatalf("backed: %d %v", status, out)
	}
	w.untilReady(task, "ready to merge once kept")
	if ok, detail := w.storedDeferred(task); !ok || detail != "1 deferred check(s) kept" {
		t.Errorf("the deferred item once kept: %v %q", ok, detail)
	}
	if raised, asked := w.dischargeRaised(task); raised+asked != 0 {
		t.Errorf("%d/%d discharge escalations", raised, asked)
	}
}
