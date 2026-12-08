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
	"net/http"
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
	row := w.rows(`SELECT run_id, payload->>'turn' FROM events WHERE task_id = $1 AND event_type = $2 AND payload->'discharge'->>'key' = $3
		ORDER BY cursor DESC LIMIT 1`, task, delivery.EvRunChecksAsked, key)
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
		t.Fatalf("pending on %s: %d %v", id, status, out)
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
	// No reweigh: the dispatch's end alone has the delivery weigh again.
	w.until("the conductor asked again on the same ask", func() bool {
		w.supervise()
		w.sync()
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

// pendingThenEnded answers the ask pending on a running bench.yml run,
// past the ask's wait, then ends the run with conclusion and waits for
// the conductor asked again on the same ask: the ask's key.
func (w *world) pendingThenEnded(task, conclusion string) string {
	w.t.Helper()
	_, _, key := w.secondAsk(task)
	id, run := w.benchDispatched(task)
	if status, out := w.answerPending(task, key, id); status != 200 {
		w.t.Fatalf("pending on %s: %d %v", id, status, out)
	}
	w.askWaitPassed(task)
	w.noDischargeWhile(task, "pending")
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status, r.Conclusion = "completed", conclusion })
	w.until("the conductor asked again on the same ask", func() bool {
		w.supervise()
		w.sync()
		w.pump()
		return len(w.deferredWakes(task)) == 2
	})
	return key
}

// The run ends failure: the conductor rejects the check, and the reject
// goes to a person as today (checks_unverified, held by the conductor,
// then the person).
func TestAPendingCheckWhoseWorkflowFailsIsRejectedToAPerson(t *testing.T) {
	w, task := pendingWorld(t)
	key := w.pendingThenEnded(task, "failure")
	if status, out := w.answerAsk(task, key, delivery.VerdictReject, "bench.yml completed: failure"); status != 200 {
		t.Fatalf("reject: %d %v", status, out)
	}
	w.until("the checks escalation", func() bool {
		w.pump()
		return w.escalationReason(task) == delivery.ReasonChecksUnverified
	})
	w.escalationDue(task)
	w.until("the escalation with a person", func() bool { return w.taskStatus(task) == "awaiting_input" })
	if ok, detail := w.storedDeferred(task); ok || detail != deferredDetail("the conductor rejected it (bench.yml completed: failure): a person settles it") {
		t.Errorf("the deferred item: %v %q", ok, detail)
	}
	if n := w.readyEvents(task); n != 0 {
		t.Fatal("ready to merge with a deferred check rejected")
	}
}

// Asked again at the run's end, the conductor never answers: at the
// fresh wait's end (ChecksAnswerWait from the re-ask, not from the first
// ask, which has long passed) the ask goes to a person as today.
func TestAPendingCheckUnansweredAfterItsRunEndsGoesToAPerson(t *testing.T) {
	w, task := pendingWorld(t)
	w.pendingThenEnded(task, "success")
	// The first ask's deadline has passed; the re-ask's has not.
	w.noDischargeWhile(task, "within the re-ask's wait")
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = $2 AND payload ? 'pendingOn'
		AND (payload->>'deadline')::timestamptz > now()`, task, delivery.EvRunChecksAsked); n != 1 {
		t.Fatalf("%d re-asks with a fresh wait, want 1", n)
	}
	w.askWaitPassed(task)
	w.until("the discharge escalation", func() bool {
		w.reweigh(task)
		w.pump()
		return w.escalationReason(task) == delivery.ReasonChecksUnverified
	})
	if ok, detail := w.storedDeferred(task); ok || detail != deferredDetail("the conductor did not answer by the ask's deadline: a person settles it") {
		t.Errorf("the deferred item: %v %q", ok, detail)
	}
}

// Pending holds the ask for at most WaitMaxDeadline (24 h, the longest
// wait_for waits) from the dispatch: past it, the ask is overdue as an
// unanswered one is, though the run has not ended.
func TestAPendingCheckPastItsBoundGoesToAPerson(t *testing.T) {
	w, task := pendingWorld(t)
	_, _, key := w.secondAsk(task)
	id, _ := w.benchDispatched(task)
	if status, out := w.answerPending(task, key, id); status != 200 {
		t.Fatalf("pending: %d %v", status, out)
	}
	if n := w.count(`SELECT count(*) FROM events v, workflow_dispatches d WHERE v.task_id = $1 AND v.event_type = $2 AND d.id = $3
		AND (v.payload->'pendingUntil'->>$3::text)::timestamptz = d.dispatched_at + interval '24 hours'`,
		task, delivery.EvRunChecksConducted, id); n != 1 {
		t.Fatalf("the pending answer does not record its 24 h bound")
	}
	w.askWaitPassed(task)
	w.noDischargeWhile(task, "pending within its bound")
	// The delivery's own timer is the pending bound (no sync sees it
	// pass), not the ask's deadline, long past.
	if n := w.count(`SELECT count(*) FROM workflow_runs r, workflow_dispatches d WHERE r.task_id = $1 AND r.workflow_type = 'task.delivery'
		AND d.id = $2 AND (r.state->>'reweighAt')::timestamptz BETWEEN d.dispatched_at + interval '24 hours' AND d.dispatched_at + interval '24 hours 10 seconds'`,
		task, id); n != 1 {
		t.Fatalf("the delivery's reweighAt is not the pending bound: %s", w.str(`SELECT COALESCE(state->>'reweighAt', 'none') FROM workflow_runs
			WHERE task_id = $1 AND workflow_type = 'task.delivery'`, task))
	}
	mustExec(t, w.owner, `UPDATE events SET payload = jsonb_set(payload, ARRAY['pendingUntil', $3::text], to_jsonb(now() - interval '1 second'))
		WHERE task_id = $1 AND event_type = $2 AND payload ? 'pendingUntil'`, task, delivery.EvRunChecksConducted, id)
	w.until("the discharge escalation", func() bool {
		w.reweigh(task)
		w.pump()
		return w.escalationReason(task) == delivery.ReasonChecksUnverified
	})
}

// Pending is refused for a dispatch dude does not know, another task's,
// one on another ref, one that has ended, and with no dispatch named;
// nothing is recorded.
func TestPendingIsRefusedOnADispatchThatIsNotThisChecksRunningOne(t *testing.T) {
	w, task := pendingWorld(t)
	_, _, key := w.secondAsk(task)
	refused := func(dispatch, want string) {
		t.Helper()
		if status, out := w.answerPending(task, key, dispatch); status != 422 || !strings.Contains(fmt.Sprint(out["error"]), want) {
			t.Fatalf("pending on %q: %d %v, want refused saying %q", dispatch, status, out, want)
		}
	}
	refused("", "needs dispatchId")
	refused("wfd_nope", `"wfd_nope" is not a run_workflow dispatch of this task`)
	// Another task's running dispatch, on its own branch.
	other := w.task()
	repo := w.str(`SELECT id FROM repositories WHERE project_id = $1 LIMIT 1`, w.project)
	branch := w.str(`SELECT head_branch FROM pull_requests WHERE task_id = $1`, task)
	mustExec(t, w.owner, `INSERT INTO workflow_dispatches (id, organization_id, task_id, repository_id, workflow, ref, state, run_id)
		VALUES ('wfd_other', $1, $2, $3, 'bench.yml', $4, 'bound', 1)`, w.org, other, repo, branch)
	refused("wfd_other", `"wfd_other" is not a run_workflow dispatch of this task`)
	// This task's, running, on main.
	mustExec(t, w.owner, `INSERT INTO workflow_dispatches (id, organization_id, task_id, repository_id, workflow, ref, state, run_id)
		VALUES ('wfd_main', $1, $2, $3, 'bench.yml', 'main', 'bound', 2)`, w.org, task, repo)
	refused("wfd_main", "dispatch wfd_main ran on main, not on the task branch ("+branch+")")
	// This task's, on its branch, ended.
	id, run := w.benchDispatched(task)
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status, r.Conclusion = "completed", "success" })
	w.supervise()
	refused(id, "dispatch "+id+" has ended (completed)")
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = $2 AND payload ? 'discharge'`,
		task, delivery.EvRunChecksConducted); n != 0 {
		t.Fatalf("%d answers recorded", n)
	}
}

// The heads move while a check is pending: a new ask at the new heads,
// as today. The old ask and its pending are moot: an answer to it is
// refused, the old run (dispatched before the new head) is no pending at
// the new ask, and its end asks nothing again (the check stands on the
// newest ask at the heads, which no pending answered).
func TestHeadsMovingWhilePendingAskAgainAtTheNewHeads(t *testing.T) {
	w, task := pendingWorld(t)
	_, _, first := w.secondAsk(task)
	id, run := w.benchDispatched(task)
	if status, out := w.answerPending(task, first, id); status != 200 {
		t.Fatalf("pending: %d %v", status, out)
	}
	h2 := w.movedHead()
	w.until("the conductor asked again at H2", func() bool {
		w.sync()
		w.reweigh(task)
		w.pump()
		return len(w.deferredWakes(task)) == 2
	})
	_, _, second := w.secondAsk(task)
	// The new head is stamped on the database's clock, as dispatched_at
	// is: in the sync's own update, with last_polled_at.
	if n := w.count(`SELECT count(*) FROM pull_requests WHERE task_id = $1 AND head_sha = $2 AND head_seen_at = last_polled_at`, task, h2); n != 1 {
		t.Fatalf("head_seen_at of H2 is not the database's now() of the sync that saw it")
	}
	if second == first {
		t.Fatalf("one ask %s at both heads", first)
	}
	if ok, detail := w.storedDeferred(task); ok || detail != deferredDetail("the conductor is asked to keep it at this head (ask "+second+")") {
		t.Fatalf("the deferred item at H2: %v %q", ok, detail)
	}
	if status, out := w.answerAsk(task, first, delivery.VerdictBacked, "bench.yml completed"); status != 422 ||
		!strings.Contains(fmt.Sprint(out["error"]), fmt.Sprintf("ask %q is superseded", first)) {
		t.Fatalf("the answer to the old ask: %d %v", status, out)
	}
	if status, out := w.answerPending(task, second, id); status != 422 ||
		!strings.Contains(fmt.Sprint(out["error"]), "was sent before dude saw the pull request reach "+h2[:7]+": dude cannot tell that its run is at this head") {
		t.Fatalf("pending at H2 on the run at H1: %d %v", status, out)
	}
	// The old run's end asks nothing again at the new heads.
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status, r.Conclusion = "completed", "success" })
	for range 3 {
		w.supervise()
		w.sync()
		w.reweigh(task)
		w.pump()
	}
	// The old run's end was seen, and had the delivery weigh again...
	if n := w.pendingEndedSignals(task); n != 1 {
		t.Fatalf("%d pending-ended signals after the old run ended, want 1", n)
	}
	// ...which asks nothing again: the check stands on the ask at H2, not
	// on the pending answer to the ask at H1.
	if n := len(w.deferredWakes(task)); n != 2 {
		t.Fatalf("%d second asks' wakes after the old run ended, want 2", n)
	}
}

// pendingEndedSignals counts the task's delivery's signals that a
// dispatch a check is pending on has ended.
func (w *world) pendingEndedSignals(task string) int {
	return w.count(`SELECT count(*) FROM workflow_signals s JOIN workflow_runs r ON r.id = s.workflow_run_id
		WHERE r.task_id = $1 AND s.idempotency_key LIKE 'pending-ended:%'`, task)
}

// readsFailing has every read of GitHub run fail (502), or none.
func (w *world) readsFailing(run int64, on bool) {
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = nil
		if on {
			path := fmt.Sprintf("/actions/runs/%d", run)
			s.Intercept = func(r *http.Request) int {
				if strings.Contains(r.URL.Path, path) {
					return http.StatusBadGateway
				}
				return 0
			}
		}
	})
}

// "Cannot see" is no end: three failed reads of a run still going mark
// the dispatch cannot_see, and the run keeps going. The check pending on
// it is not asked again nor escalated, and pending on it is still taken;
// no signal says it ended. The run is seen again, then completes: then
// dude asks again, once.
func TestAPendingCheckWhoseRunDudeCannotSeeStillWaits(t *testing.T) {
	w, task := pendingWorld(t)
	_, _, key := w.secondAsk(task)
	id, run := w.benchDispatched(task)
	w.readsFailing(run, true)
	for range delivery.DispatchCannotSeeReads {
		w.supervise()
	}
	if o := w.str(`SELECT COALESCE(outcome, '') FROM workflow_dispatches WHERE id = $1`, id); o != delivery.DispatchCannotSee {
		t.Fatalf("the dispatch's outcome after %d failed reads: %q", delivery.DispatchCannotSeeReads, o)
	}
	if status, out := w.answerPending(task, key, id); status != 200 {
		t.Fatalf("pending on a run dude cannot see: %d %v", status, out)
	}
	w.askWaitPassed(task)
	w.noDischargeWhile(task, "pending on a run dude cannot see")
	if n := len(w.deferredWakes(task)); n != 1 {
		t.Fatalf("%d second asks' wakes while the run cannot be seen, want 1", n)
	}
	if n := w.pendingEndedSignals(task); n != 0 {
		t.Fatalf("%d pending-ended signals while the run cannot be seen", n)
	}
	w.readsFailing(run, false)
	w.supervise()
	if n := w.pendingEndedSignals(task); n != 0 {
		t.Fatalf("%d pending-ended signals with the run in progress", n)
	}
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status, r.Conclusion = "completed", "success" })
	w.until("the conductor asked again on the same ask", func() bool {
		w.supervise()
		w.sync()
		w.pump()
		return len(w.deferredWakes(task)) == 2
	})
	w.supervise()
	if n := w.pendingEndedSignals(task); n != 1 {
		t.Fatalf("%d pending-ended signals after the run completed, want 1", n)
	}
}

// Pending after the ask's deadline, once the discharge escalation is
// raised: it settles that escalation as a late backed answer does (no
// person need settle a check whose run is still going), the task is back
// in review, and the run's end asks the conductor again as before.
func TestALatePendingAnswerSettlesTheDischargeEscalation(t *testing.T) {
	w, task := pendingWorld(t)
	_, _, key := w.secondAsk(task)
	id, run := w.benchDispatched(task)
	w.overdueDischarge(task)
	if status, out := w.answerPending(task, key, id); status != 200 {
		t.Fatalf("the late pending answer: %d %v", status, out)
	}
	w.until("the escalation settled", func() bool {
		w.pump()
		return w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1 AND workflow_type = 'task.delivery' AND state ? 'escalation'`, task) == 0
	})
	if got := w.str(`SELECT COALESCE(string_agg(payload->>'action' || ': ' || (payload->>'note'), ' | '), '') FROM events
		WHERE task_id = $1 AND event_type = 'task.decided'`, task); !strings.HasPrefix(got, "resolved: Resolved by the conductor's answer: every deferred check not kept") ||
		!strings.Contains(got, "is pending on a workflow run still going") {
		t.Errorf("the escalation's settling: %q", got)
	}
	if s := w.taskStatus(task); s != "review" {
		t.Errorf("the task is %s once settled, want review", s)
	}
	for range 4 {
		w.sync()
		w.supervise()
		w.reweigh(task)
		w.pump()
	}
	if n := w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1 AND workflow_type = 'task.delivery' AND state ? 'escalation'`, task); n != 0 {
		t.Fatal("escalated again while pending")
	}
	if raised, asked := w.dischargeRaised(task); raised != 1 || asked != 0 {
		t.Errorf("%d discharge escalations raised, %d asked of a person, want 1 and 0", raised, asked)
	}
	w.gh.UpdateWorkflowRun(run, func(r *fakegithub.WorkflowRun) { r.Status, r.Conclusion = "completed", "success" })
	w.until("the conductor asked again on the same ask", func() bool {
		w.supervise()
		w.sync()
		w.pump()
		return len(w.deferredWakes(task)) == 2
	})
	if status, out := w.answerAsk(task, key, delivery.VerdictBacked, "dispatch "+id+" of bench.yml completed: success"); status != 200 {
		t.Fatalf("backed: %d %v", status, out)
	}
	w.untilReady(task, "ready to merge once kept")
}
