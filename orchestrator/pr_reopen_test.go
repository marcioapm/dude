package orchestrator_test

// A pull request closed and reopened within the close's grace goes on as if
// nothing had happened, from whatever step the delivery is at; still closed
// after it, the delivery ends as a close always ended it.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
	"github.com/marciomartins/dude/orchestrator/internal/fakelux"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// lookAgain has the delivery's wait look now, not in a few seconds.
func (w *world) lookAgain(task string) {
	w.t.Helper()
	mustExec(w.t, w.owner, `UPDATE workflow_runs SET wake_at = now(), wait_until = now()
		WHERE task_id = $1 AND wait_until IS NOT NULL`, task)
}

// closeGraceOver has the grace of every recorded close of the task's pull
// requests over, as minutes passing would.
func (w *world) closeGraceOver(task string) {
	w.t.Helper()
	mustExec(w.t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '1 hour'
		WHERE task_id = $1 AND state = 'closed' AND closed_at > now() - interval '30 minutes'`, task)
	w.lookAgain(task)
}

// closedFor syncs the close and looks at it several times within the grace.
func (w *world) closedFor(task string) {
	w.t.Helper()
	for range 4 {
		w.sync()
		w.lookAgain(task)
		w.pump()
	}
	if n := w.count(`SELECT count(*) FROM pull_requests WHERE task_id = $1 AND state = 'closed'`, task); n == 0 {
		w.t.Fatal("the close was never recorded")
	}
	w.untouched(task)
}

// reopened reopens target's pull request and lets the delivery see it.
func (w *world) reopened(task string) {
	w.t.Helper()
	w.gh.Reopen(1)
	for range 4 {
		w.sync()
		w.lookAgain(task)
		w.pump()
	}
	w.untouched(task)
}

// untouched: nothing of the delivery ended for the close, and nobody was
// told the pull request is finished.
func (w *world) untouched(task string) {
	w.t.Helper()
	if s := w.taskStatus(task); s == "aborted" || s == "done" {
		w.t.Fatalf("the task is %s\n%s", s, w.describeRuns())
	}
	if n := w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1 AND status IN ('running', 'waiting') AND attempt = 0`, task); n != 1 {
		w.t.Fatalf("%d live deliveries with no failed step, want one\n%s", n, w.describeRuns())
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND status = 'aborted'`, task); n != 0 {
		w.t.Errorf("%d Runs stopped by the close\n%s", n, w.describeRuns())
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND kind = 'pr_closed'`, task); n != 0 {
		w.t.Errorf("the conductor was told %d times that the pull request is finished", n)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.decided' AND actor_type = 'system'`, task); n != 0 {
		w.t.Errorf("%d escalations withdrawn", n)
	}
	if n := w.count(`SELECT count(*) FROM tasks WHERE project_id = $1`, w.project); n != 1 {
		w.t.Errorf("%d tasks, want the one", n)
	}
	if n := len(w.gh.Pulls()); n != 1 {
		w.t.Errorf("%d pull requests, want the one", n)
	}
}

// abortedMoves counts the task's moves to aborted.
const abortedMoves = `SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.status_changed' AND payload->>'status' = 'aborted'`

// conductedWait is a chatty conductor's delivery waiting on its pull request.
func conductedWait(t *testing.T) (*world, string) {
	w := conducting(t)
	task := w.reviewing()
	if status, out := w.chat(task, "Look after the pull request for me."); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	w.until("waiting on the pull request", func() bool { return w.waitingOnPR(task) })
	return w, task
}

// fixerAtWork is a delivery whose one pull request fixer works until its
// turn is ended; the fixer's lux run.
func fixerAtWork(t *testing.T) (w *world, task, luxID string) {
	t.Helper()
	w = newWorld(t)
	w.hangFixers()
	task = w.reviewing()
	w.gh.Comment(1, "alice", "Please rename the greeting.")
	w.until("the fixer at work", func() bool { w.sync(); return w.count(runningFixers, task) == 1 })
	return w, task, w.runningFixerLuxID(task)
}

// turnOver ends the fixer's turn and waits until dude has read it.
func (w *world) turnOver(luxID string) {
	w.t.Helper()
	w.lux.EndTurn(luxID)
	w.until("the fixer's turn over", func() bool {
		return w.count(`SELECT count(*) FROM runs WHERE lux_run_id = $1 AND turn_done_at IS NOT NULL`, luxID) == 1
	})
}

// pushesAsked counts the pushes asked of lux for its run.
func (w *world) pushesAsked(luxID string) int {
	w.t.Helper()
	return w.count(`SELECT count(*) FROM runs WHERE lux_run_id = $1 AND push_request_id IS NOT NULL`, luxID)
}

// pullsAnswer has GitHub answer status to every read of the pull request, 0
// for its own answer; the func returned changes it.
func (w *world) pullsAnswer(status int) (answer func(int)) {
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if strings.HasSuffix(r.URL.Path, "/pulls/1") {
				return status
			}
			return 0
		}
	})
	return func(next int) { w.gh.Set(func(*fakegithub.Server) { status = next }) }
}

// looks has the delivery look at the close n times, with no sync.
func (w *world) looks(task string, n int) {
	w.t.Helper()
	for range n {
		w.lookAgain(task)
		w.pump()
	}
}

// goesOnWaiting: the grace is over for the delivery, which waits on its pull
// request again, nothing of it ended.
func (w *world) goesOnWaiting(task string) {
	w.t.Helper()
	w.lookAgain(task)
	w.until("waiting on the pull request", func() bool {
		return w.waitingOnPR(task) && w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1 AND wait_until IS NULL`, task) == 1
	})
	w.untouched(task)
}

// justClosed gives the delivery a pull request closed now, its pr.ended
// unread; returns the task branch's head.
func (e *editing) justClosed() string {
	e.t.Helper()
	head := e.pullRequestRow("closed")
	mustExec(e.t, e.owner, `UPDATE pull_requests SET closed_at = now() WHERE id = 'pr_edit'`)
	mustExec(e.t, e.owner, `UPDATE workflow_runs SET state = state || '{"pullRequestIds":["pr_edit"]}' WHERE task_id = $1`, e.task)
	if err := e.runtime.Signal(context.Background(), e.org, e.deliveryOf(e.task), delivery.SignalPullRequestEnded, map[string]any{}, "ended"); err != nil {
		e.t.Fatal(err)
	}
	return head
}

func TestAReopenWithinTheGraceGoesOnWaiting(t *testing.T) {
	w, task := conductedWait(t)
	w.syncs(3)
	before := w.taskStatus(task)
	w.gh.Close(1)
	w.closedFor(task)
	w.reopened(task)
	if s := w.taskStatus(task); !w.waitingOnPR(task) || s != before {
		t.Fatalf("the task is %s, was %s, waiting on its pull request\n%s", s, before, w.describeRuns())
	}
	// The same delivery takes the pull request to its end.
	w.gh.Merge(1)
	w.until("the task to finish", func() bool { w.sync(); return w.taskStatus(task) == "done" })
	w.assertEnded(task, "done")
}

// The fixer goes on through the close. Its turn over within the grace, what
// it made is not pushed; reopened, it lands on the same pull request.
func TestAReopenWithinTheGraceKeepsTheFixerAtWork(t *testing.T) {
	w, task, luxID := fixerAtWork(t)
	branch := w.gh.Pull(1).Head
	before := w.gh.SHA(branch)
	w.gh.Close(1)
	w.closedFor(task)
	w.turnOver(luxID)
	w.closedFor(task)
	if n := w.count(runningFixers, task); n != 1 {
		t.Fatalf("the fixer did not wait for the reopen\n%s", w.describeRuns())
	}
	if n := w.pushesAsked(luxID); n != 0 || w.gh.SHA(branch) != before {
		t.Fatalf("pushed for a closed pull request (%d asked)", n)
	}
	w.reopened(task)
	w.until("the fix on the pull request", func() bool { w.sync(); w.lookAgain(task); return w.gh.SHA(branch) != before })
	if n := w.fixes(task); n != 1 {
		t.Errorf("%d fixers, want the one", n)
	}
	w.untouched(task)
}

func TestAReopenWithinTheGraceKeepsTheEscalation(t *testing.T) {
	w := newWorld(t)
	task := w.reviewing()
	setPolicy(w, task, `{"maxPrFixIterations":1}`)
	w.gh.Comment(1, "alice", "Please rename the greeting.")
	w.until("the fix", func() bool { w.sync(); return w.fixes(task) == 1 && w.taskStatus(task) == "review" })
	w.gh.Comment(1, "alice", "And the farewell.")
	w.until("escalated", func() bool { w.sync(); return w.taskStatus(task) == "awaiting_input" })
	w.gh.Close(1)
	w.closedFor(task)
	w.reopened(task)
	if !w.escalationWaiting(task) || w.taskStatus(task) != "awaiting_input" || w.escalationReason(task) != "pr_loop_exhausted" {
		t.Fatalf("the person is no longer asked: %s\n%s", w.taskStatus(task), w.describeRuns())
	}
	// Their answer is carried out.
	if code, body := w.decide(w.person("owner"), task, "retry", ""); code != 200 {
		t.Fatalf("decide: %d %v", code, body)
	}
	w.until("the fix they asked for", func() bool { w.pump(); return w.fixes(task) == 2 })
}

func TestAReopenWithinTheGraceKeepsThePendingDecision(t *testing.T) {
	w := conducting(t)
	task := w.conductedFeedback()
	decisions := w.str(`SELECT state->>'decision' FROM workflow_runs WHERE task_id = $1`, task)
	w.gh.Close(1)
	w.closedFor(task)
	w.reopened(task)
	if at := w.decisionAt(task); at != delivery.PointPRFeedback {
		t.Fatalf("waiting on decision %q, want the pull request's feedback\n%s", at, w.describeRuns())
	}
	if now := w.str(`SELECT state->>'decision' FROM workflow_runs WHERE task_id = $1`, task); now != decisions {
		t.Errorf("the decision changed: %s, was %s", now, decisions)
	}
	w.must(task, "decide", `{"action":"next"}`)
	w.until("the fixer", func() bool { return w.fixes(task) == 1 })
}

// Still closed after the grace: ended once, the conductor told once. However
// many syncs read the close, the grace ends when it was to end at the first.
func TestStillClosedAfterTheGraceAbortsOnce(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	closedAt := `SELECT closed_at::text FROM pull_requests WHERE task_id = $1`
	first := w.str(closedAt, task)
	w.gh.Comment(1, "alice", "Not needed after all.")
	w.closedFor(task)
	if again := w.str(closedAt, task); again != first {
		t.Fatalf("later syncs moved the close from %s to %s", first, again)
	}
	// Two minutes on from that first close, and not before.
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '90 seconds' WHERE task_id = $1`, task)
	w.closedFor(task)
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '121 seconds' WHERE task_id = $1`, task)
	w.lookAgain(task)
	w.until("the task to end", func() bool { return w.taskStatus(task) == "aborted" })
	w.afterEnd()
	w.assertEnded(task, "aborted")
	if n := w.count(abortedMoves, task); n != 1 {
		t.Errorf("aborted %d times", n)
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND kind = 'pr_closed'`, task); n != 1 {
		t.Errorf("%d close-out reasons, want 1", n)
	}
}

// The wait is the row's: another process carries it on, to the same deadline.
func TestTheCloseGraceSurvivesARestart(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	closedAt := w.str(`SELECT closed_at::text FROM pull_requests WHERE task_id = $1`, task)
	store := &delivery.Store{DB: w.app, SyncPullRequest: w.prs.Sync}
	w.runtime = workflow.New(w.app, "restarted", w.log)
	w.runtime.Register(delivery.Workflow(store, forge.Resolver{DB: w.app}))
	w.closedFor(task)
	if again := w.str(`SELECT closed_at::text FROM pull_requests WHERE task_id = $1`, task); again != closedAt {
		t.Errorf("the restart moved the close from %s to %s", closedAt, again)
	}
	w.closeGraceOver(task)
	w.until("the task to end", func() bool { return w.taskStatus(task) == "aborted" })
	w.assertEnded(task, "aborted")
}

// Merged within the grace (reopened and merged, or read late): done at once.
func TestAMergeWithinTheCloseGraceEndsAtOnce(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	w.gh.Merge(1)
	w.sync()
	w.lookAgain(task)
	w.until("the task to finish", func() bool { return w.taskStatus(task) == "done" })
	w.assertEnded(task, "done")
}

// Reopened, then closed for good: that close has its own grace, and ends
// the task.
func TestASecondCloseHasItsOwnGrace(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	w.reopened(task)
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '1 hour' WHERE task_id = $1`, task)
	w.gh.Close(1)
	w.closedFor(task)
	w.closeGraceOver(task)
	w.until("the task to end", func() bool { return w.taskStatus(task) == "aborted" })
	w.assertEnded(task, "aborted")
}

// What people say within the grace is handled after the reopen: said while
// closed (and read then), said with the reopen, or given in dude.
func TestFeedbackWithinTheCloseGraceIsHandledAfterTheReopen(t *testing.T) {
	for _, when := range []string{"while closed", "with the reopen"} {
		t.Run(when, func(t *testing.T) {
			w := newWorld(t)
			task := w.reviewing()
			w.gh.Close(1)
			w.closedFor(task)
			w.gh.Comment(1, "alice", "Please rename the greeting.")
			if when == "while closed" {
				w.closedFor(task)
				if n := w.fixes(task); n != 0 {
					t.Fatalf("%d fixers for a closed pull request", n)
				}
			}
			w.gh.Reopen(1)
			w.until("the fix", func() bool { w.sync(); w.lookAgain(task); return w.fixes(task) == 1 })
			w.until("waiting again", func() bool { w.sync(); w.lookAgain(task); return w.waitingOnPR(task) })
			w.untouched(task)
			if n := w.fixes(task); n != 1 {
				t.Errorf("%d fixers for one comment", n)
			}
		})
	}
	t.Run("in dude", func(t *testing.T) {
		w := newWorld(t)
		task := w.reviewing()
		w.gh.Close(1)
		w.closedFor(task)
		if status, out := w.feedback(w.ownedBy(task, "Ana"), task, "fb_reopen", "Please rename the greeting."); status >= 300 {
			t.Fatalf("feedback: %d %v", status, out)
		}
		w.closedFor(task)
		w.reopened(task)
		w.until("the fix", func() bool {
			return w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'fix' AND 'fb_reopen' = ANY(feedback_item_ids)`, task) > 0
		})
	})
}

// The end is GitHub's to confirm: not answering, the delivery waits and asks
// again; open there though recorded closed, it goes on.
func TestTheEndOfTheCloseGraceIsReadFromGitHub(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	answer := w.pullsAnswer(http.StatusBadGateway)
	w.closeGraceOver(task)
	w.looks(task, 7)
	w.untouched(task)
	if e := w.str(`SELECT COALESCE(last_error, '') FROM workflow_runs WHERE task_id = $1`, task); !strings.Contains(e, "still closed") {
		t.Fatalf("the delivery waits on %q, want GitHub's answer", e)
	}
	w.gh.Reopen(1)
	answer(0)
	w.goesOnWaiting(task)
}

// A review-only task waits too: its author's close and reopen leaves the
// review going, and a close that stays ends it done.
func TestAReviewOnlyTaskWaitsOutTheCloseGrace(t *testing.T) {
	w := newWorld(t)
	w.gh.SetChecks("success")
	task, n := w.reviewOnly()
	w.agentsDone(task, "dude's review", func() bool { return len(w.dudeReviews(task, n)) == 1 && w.waitingOnPR(task) })
	w.gh.Close(n)
	w.closedFor(task)
	w.reopened(task)
	if !w.waitingOnPR(task) {
		t.Fatalf("no longer waiting on the pull request\n%s", w.describeRuns())
	}
	w.gh.Close(n)
	w.closedFor(task)
	w.closeGraceOver(task)
	w.until("the task to finish", func() bool { return w.taskStatus(task) == "done" })
}

// A conductor's publish waits as a fixer's push does; the pull request open
// again, it is refused as any is past an open one.
func TestAConductorsPublishWaitsOutTheCloseGrace(t *testing.T) {
	e, _ := newCommitted(t)
	head := e.justClosed()
	id := e.publish()
	e.heldPushed(id)
	if got := e.gh.SHA(e.branch); got != head {
		t.Fatalf("the task branch moved to %s for a closed pull request", got)
	}
	mustExec(t, e.owner, `UPDATE pull_requests SET state = 'open' WHERE id = 'pr_edit'`)
	mustExec(t, e.owner, `UPDATE conductor_publishes SET next_attempt_at = now() WHERE id = $1`, id)
	if status, why := e.published(id); status != delivery.PublishRefused || !strings.Contains(why, "pull request") {
		t.Errorf("reopened, the publish is %s: %s", status, why)
	}
	if got := e.gh.SHA(e.branch); got != head {
		t.Errorf("the task branch moved to %s", got)
	}
}

// Behind its base when closed, the pull request's branch is not brought up
// to date within the grace, however the organization wants it kept.
func TestAClosedPullRequestsBranchIsNotUpdatedWithinTheGrace(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	mustExec(t, w.owner, `UPDATE forge_credentials SET settings = settings || '{"whenBehind":"update"}' WHERE organization_id = $1`, w.org)
	mustExec(t, w.owner, `UPDATE pull_requests SET mergeable_state = 'behind' WHERE task_id = $1`, task)
	before := w.updateCalls()
	w.closedFor(task)
	if n := w.updateCalls() - before; n != 0 {
		t.Errorf("GitHub was asked %d times to update a closed pull request's branch", n)
	}
}

// A conductor waiting on the pull request, for its end or its checks, is not
// told of a close that may be undone: neither within the grace nor while
// GitHub does not say whether it stands.
func TestAConductorsWaitIsNotEndedWithinTheCloseGrace(t *testing.T) {
	for _, on := range []string{"prEnded", "prChecksFinal"} {
		t.Run(on, func(t *testing.T) {
			w := conducting(t)
			task, _ := w.reviewWaitedOn()
			w.must(task, "wait_for", `{"conditions":[{"`+on+`":{"pr":"acme/target#1"}}],"deadline":"30m","note":"x"}`)
			open := `SELECT count(*) FROM conductor_waits WHERE task_id = $1 AND ended_at IS NULL`
			w.gh.Close(1)
			w.closedFor(task)
			if n := w.count(open, task); n != 1 {
				t.Fatalf("%d open waits within the grace, want 1", n)
			}
			down := http.StatusBadGateway
			w.gh.Set(func(s *fakegithub.Server) { s.Intercept = func(*http.Request) int { return down } })
			w.closeGraceOver(task)
			w.pump()
			w.pump()
			if n := w.count(open, task); n != 1 {
				t.Fatalf("%d open waits with GitHub not answering, want 1", n)
			}
			w.gh.Set(func(*fakegithub.Server) { down = 0 })
			w.reopened(task)
			if n := w.count(open, task); n != 1 {
				t.Fatalf("%d open waits after the reopen, want 1", n)
			}
		})
	}
}

// heldPushed waits for lux's push of the publish, then carries it on several
// times: it stays pushed, never reserved, and GitHub is not asked to compare.
func (e *editing) heldPushed(id string) {
	e.t.Helper()
	e.until("the publish pushed", func() bool {
		return e.count(`SELECT count(*) FROM conductor_publishes WHERE id = $1 AND status NOT IN ('requested', 'asked')`, id) == 1
	})
	before := e.compares()
	for range 5 {
		mustExec(e.t, e.owner, `UPDATE conductor_publishes SET next_attempt_at = now() WHERE id = $1`, id)
		e.pump()
	}
	if s := e.str(`SELECT status FROM conductor_publishes WHERE id = $1`, id); s != delivery.PublishPushed {
		e.t.Fatalf("the held publish is %s, want pushed", s)
	}
	if n := e.compares() - before; n != 0 {
		e.t.Errorf("GitHub was asked to compare %d times for a held publish", n)
	}
}

func (w *world) compares() int {
	n := 0
	for _, r := range w.gh.Requests() {
		if strings.Contains(r, "/compare/") {
			n++
		}
	}
	return n
}

// heldPublish is a conductor's publish held by the close of the pull request
// it is for, whose head is reviewed; the task branch's head before it.
func heldPublish(t *testing.T) (e *editing, id, before string) {
	t.Helper()
	e = conductedDirect(t)
	e.current()
	e.commit(map[string]string{"README.md": "# target\n\nthe conductor's fix\n"})
	before = e.gh.SHA(e.branch)
	e.gh.Close(1)
	e.closedFor(e.task)
	id = e.publish()
	e.heldPushed(id)
	return e, id, before
}

func TestAHeldPublishIsPublishedAfterTheReopen(t *testing.T) {
	e, id, before := heldPublish(t)
	e.reopened(e.task)
	mustExec(t, e.owner, `UPDATE conductor_publishes SET next_attempt_at = now() WHERE id = $1`, id)
	if status, why := e.published(id); status != delivery.PublishPublished {
		t.Fatalf("reopened, the publish is %s: %s", status, why)
	}
	if e.gh.SHA(e.branch) == before {
		t.Error("the task branch did not move")
	}
}

func TestAHeldPublishIsRefusedWhenThePullRequestStaysClosed(t *testing.T) {
	e, id, before := heldPublish(t)
	e.closeGraceOver(e.task)
	e.until("the task to end", func() bool { return e.taskStatus(e.task) == "aborted" })
	mustExec(t, e.owner, `UPDATE conductor_publishes SET next_attempt_at = now() WHERE id = $1 AND status = 'pushed'`, id)
	if status, _ := e.published(id); status != delivery.PublishRefused || e.gh.SHA(e.branch) != before {
		t.Errorf("the publish is %s, the task branch at %s, want refused at %s", status, e.gh.SHA(e.branch), before)
	}
	e.assertEnded(e.task, "aborted")
}

// A person's Close and Stop are not held up by a held publish.
func TestAPersonEndsATaskWithAHeldPublishAtOnce(t *testing.T) {
	for how, body := range map[string]map[string]any{"close": {"resolution": "wont_do"}, "stop": {}} {
		t.Run(how, func(t *testing.T) {
			e, id, before := heldPublish(t)
			if status, out := e.callAs(e.ownedBy(e.task, "Ana"), "/internal/tasks/"+e.task+"/"+how, body); status != 200 {
				t.Fatalf("%s: %d %v", how, status, out)
			}
			if s := e.taskStatus(e.task); s != "aborted" {
				t.Errorf("the task is %s", s)
			}
			if status, _ := e.published(id); status != delivery.PublishRefused || e.gh.SHA(e.branch) != before {
				t.Errorf("the publish is %s, the task branch at %s, want refused at %s", status, e.gh.SHA(e.branch), before)
			}
		})
	}
}

// Closed between the publish's comparison and its reservation: held there.
func TestACloseBeforeTheReservationHoldsThePublish(t *testing.T) {
	e, g, id := pausedAtCompare(t)
	before := e.justClosed()
	g.release()
	e.until("the publish carried on", func() bool {
		return e.count(`SELECT count(*) FROM conductor_publishes WHERE id = $1 AND (status <> 'pushed' OR next_attempt_at IS NOT NULL)`, id) == 1
	})
	if s := e.str(`SELECT status FROM conductor_publishes WHERE id = $1`, id); s != delivery.PublishPushed || e.gh.SHA(e.branch) != before {
		t.Fatalf("the publish is %s, want pushed", s)
	}
}

// Closed once the publish is moving, before its move is sent: it finishes.
// The delivery's end waits for a moving publish, so one held here would
// never move and the delivery never end.
func TestACloseWhileThePublishMovesLetsItFinish(t *testing.T) {
	e, sha := newCommitted(t)
	var up atomic.Bool
	e.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			// The task branch's head is read first thing while moving.
			if !up.Load() && strings.Contains(r.URL.Path, "/git/ref/heads/") {
				return http.StatusBadGateway
			}
			return 0
		}
	})
	id := e.publish()
	e.until("moving, nothing sent", func() bool {
		return e.count(`SELECT count(*) FROM conductor_publishes WHERE id = $1 AND status = 'moving' AND failures > 0
			AND moves->'target'->>'attemptedAt' IS NULL`, id) == 1
	})
	if e.justClosed() == sha {
		t.Fatal("the task branch moved before the close")
	}
	up.Store(true)
	e.due(id)
	if status, why := e.published(id); status != delivery.PublishPublished || e.gh.SHA(e.branch) != sha {
		t.Fatalf("the publish is %s: %s, the task branch at %s, want published at %s", status, why, e.gh.SHA(e.branch), sha)
	}
}

// asItGoes runs do once, as the delivery is about to commit a move into step:
// what happens then is met by a step a plain transition led to, which reads
// no signal.
func (w *world) asItGoes(step string, do func()) *bool {
	w.t.Helper()
	done := new(bool)
	def := delivery.Workflow(w.store, forge.Resolver{DB: w.app})
	def.BeforeCommit = func(_, _, next string) {
		if next == step && !*done {
			*done = true
			do()
		}
	}
	w.runtime = workflow.New(w.app, "watched", w.log)
	w.runtime.Register(def)
	w.apiServer.Workflow = w.runtime
	return done
}

// writer inserts a live writer of the task's, as one whose push is held.
func (w *world) writer(task string) string {
	w.t.Helper()
	id := "run_held_" + task
	mustExec(w.t, w.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role)
		VALUES ($1, $2, $3, $4, 1, 'running', 'fix', 'implementer')`, id, w.org, w.project, task)
	return id
}

// The integration of a moved base waits for a writer whose push the pull
// request's end holds: the delivery ends all the same.
func TestAnEndIsReadWhileTheIntegrationWaitsForAHeldWriter(t *testing.T) {
	for _, end := range []string{"aborted", "done"} {
		t.Run(end, func(t *testing.T) {
			w := newWorld(t)
			w.toolsWithSync()
			task := w.reviewing()
			var writer string
			into := w.asItGoes("prFix", func() {
				writer = w.writer(task)
				if end == "done" {
					w.gh.Merge(1)
				} else {
					w.gh.Close(1)
				}
				w.sync()
			})
			w.conflictOnFactory()
			w.until("the integration to start", func() bool { w.sync(); return *into })
			w.closeGraceOver(task)
			w.until("the task to end", func() bool { w.lookAgain(task); return w.taskStatus(task) == end })
			w.assertEnded(task, end)
			if s := w.str(`SELECT status::text FROM runs WHERE id = $1`, writer); s != "aborted" {
				t.Errorf("the held writer is %s", s)
			}
		})
	}
}

// Closed as the delivery goes to its fix: no fixer starts within the grace;
// reopened, the one fix does.
func TestAFixDoesNotStartWithinTheCloseGrace(t *testing.T) {
	w := newWorld(t)
	task := w.reviewing()
	into := w.asItGoes("prFix", func() { w.gh.Close(1); w.sync() })
	w.gh.Comment(1, "alice", "Please rename the greeting.")
	w.until("on its way to the fix", func() bool { w.sync(); return *into })
	w.closedFor(task)
	if n := w.fixes(task); n != 0 {
		t.Fatalf("%d fixers for a closed pull request", n)
	}
	w.gh.Reopen(1)
	w.until("the fix", func() bool { w.sync(); w.lookAgain(task); return w.fixes(task) == 1 })
}

// GitHub refusing to say whether the pull request is still closed is asked
// again, and once it says it is open the delivery goes on.
func TestARefusalAtTheEndOfTheGraceIsAskedAgain(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.closedFor(task)
	answer := w.pullsAnswer(http.StatusUnauthorized)
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '11 minutes' WHERE task_id = $1`, task)
	w.looks(task, 8)
	w.untouched(task)
	if n := w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1
		AND wait_until BETWEEN now() + interval '15 seconds' AND now() + interval '31 seconds'`, task); n != 1 {
		t.Errorf("GitHub is not asked again in 30 seconds: %s", w.str(`SELECT (wait_until - now())::text FROM workflow_runs WHERE task_id = $1`, task))
	}
	w.gh.Reopen(1)
	answer(0)
	w.goesOnWaiting(task)
}

// GitHub refusing for good: past its time the recorded close decides, and
// the held fixer is stopped, never pushed.
func TestARefusalThatStaysEndsOnTheRecordedClose(t *testing.T) {
	w := conducting(t)
	task := w.conductedFeedback()
	w.hangFixers()
	w.must(task, "decide", `{"action":"next"}`)
	w.until("the fixer at work", func() bool { return w.count(runningFixers, task) == 1 })
	luxID, branch := w.runningFixerLuxID(task), w.gh.Pull(1).Head
	before := w.gh.SHA(branch)
	w.gh.Close(1)
	w.closedFor(task)
	w.lux.EndTurn(luxID)
	w.closedFor(task)
	w.pullsAnswer(http.StatusNotFound)
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '11 minutes' WHERE task_id = $1`, task)
	w.looks(task, 8)
	w.untouched(task)
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '12 minutes' WHERE task_id = $1`, task)
	w.lookAgain(task)
	w.until("the task to end", func() bool { return w.taskStatus(task) == "aborted" })
	w.afterEnd()
	w.assertEnded(task, "aborted")
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND kind = 'pr_closed'`, task); n != 1 {
		t.Errorf("the conductor was told %d times, want 1", n)
	}
	if n := w.pushesAsked(luxID); n != 0 || w.gh.SHA(branch) != before {
		t.Errorf("the held fixer was pushed (%d asked)", n)
	}
}

// An approval first read by the sync that reads the close, or given while
// closed: the conductor is told of it once, after the reopen.
func TestAnApprovalWithTheCloseIsToldOnceAfterTheReopen(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Review(1, "bob", "APPROVED")
	w.syncs(2)
	if n := w.approvalWakes(task); n != 1 {
		t.Fatalf("told %d times of the approval before the close", n)
	}
	w.gh.Review(1, "alice", "APPROVED")
	w.gh.Close(1)
	w.closedFor(task)
	if n := w.approvalWakes(task); n != 1 {
		t.Fatalf("told %d times within the grace, want bob's alone", n)
	}
	w.reopened(task)
	w.syncs(3)
	if n := w.approvalWakes(task); n != 2 {
		t.Errorf("told %d times after the reopen, want bob's and alice's once each", n)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.reviewed'
		AND payload->'reviews' @> '[{"login":"alice"}]'`, task); n != 1 {
		t.Errorf("alice's approval is in the activity %d times, want 1", n)
	}
	if n := w.count(`SELECT count(*) FROM pull_requests WHERE task_id = $1 AND reviews_json::text LIKE '%untold%'`, task); n != 0 {
		t.Error("the approval is still stored as untold")
	}
}

// Reopened and merged within the grace, read while the delivery's step still
// sleeps: the fixer's push stays held until the step wakes and stops it.
func TestAMergeWithinTheGraceDoesNotLetAHeldPushGo(t *testing.T) {
	w, task, luxID := fixerAtWork(t)
	w.gh.Close(1)
	w.closedFor(task)
	w.turnOver(luxID)
	mustExec(t, w.owner, `UPDATE workflow_runs SET wake_at = now() + interval '1 hour', wait_until = now() + interval '1 hour' WHERE task_id = $1`, task)
	w.gh.Reopen(1)
	w.gh.Merge(1)
	w.sync()
	w.wantPRState(task, "merged")
	for range 6 {
		w.pump()
	}
	if n := w.pushesAsked(luxID); n != 0 {
		t.Fatal("pushed for a merged pull request")
	}
	w.lookAgain(task)
	w.until("the task to finish", func() bool { return w.taskStatus(task) == "done" })
	w.assertEnded(task, "done")
}

// The close recorded and its signal lost, as by a crash between the two: the
// fixer is not held for a decision nobody will make, and its end ends the task.
func TestACloseWhoseSignalWasLostStillEnds(t *testing.T) {
	w, task, luxID := fixerAtWork(t)
	w.gh.Close(1)
	w.sync()
	w.wantPRState(task, "closed")
	mustExec(t, w.owner, `DELETE FROM workflow_signals WHERE consumed_at IS NULL
		AND workflow_run_id IN (SELECT id FROM workflow_runs WHERE task_id = $1)`, task)
	w.closeGraceOver(task)
	w.lux.EndTurn(luxID)
	w.until("the task to end", func() bool { w.lookAgain(task); return w.taskStatus(task) == "aborted" })
	w.assertEnded(task, "aborted")
}

// The same signal lost to a delivery waiting on its pull request, which then
// never decides on the close: a conductor's wait on it is met by the close
// as recorded, not held for that decision.
func TestAConductorsWaitIsMetByACloseWhoseSignalWasLost(t *testing.T) {
	for _, on := range []string{"prEnded", "prChecksFinal"} {
		t.Run(on, func(t *testing.T) {
			w := conducting(t)
			task, _ := w.reviewWaitedOn()
			w.must(task, "wait_for", `{"conditions":[{"`+on+`":{"pr":"acme/target#1"}}],"deadline":"30m","note":"x"}`)
			w.gh.Close(1)
			w.sync()
			w.wantPRState(task, "closed")
			mustExec(t, w.owner, `DELETE FROM workflow_signals WHERE consumed_at IS NULL
				AND workflow_run_id IN (SELECT id FROM workflow_runs WHERE task_id = $1)`, task)
			w.until("the conductor's wait met", func() bool {
				return w.count(`SELECT count(*) FROM conductor_waits WHERE task_id = $1 AND ended_by = $2`, task, delivery.WaitHeld) == 1
			})
			// By the recorded close alone: the delivery has not ended on it.
			w.untouched(task)
		})
	}
}

// Only pr.ended reached the delivery waiting on its pull request, the
// terminal pr.feedback sent after it lost, as by a crash between the two.
func TestACloseToldByItsEndAloneAbortsTheTask(t *testing.T) {
	w, task := conductedWait(t)
	w.gh.Close(1)
	w.sync()
	w.wantPRState(task, "closed")
	mustExec(t, w.owner, `DELETE FROM workflow_signals WHERE consumed_at IS NULL AND name = $2
		AND workflow_run_id IN (SELECT id FROM workflow_runs WHERE task_id = $1)`, task, delivery.SignalPRFeedback)
	if n := w.count(`SELECT count(*) FROM workflow_signals s JOIN workflow_runs w ON w.id = s.workflow_run_id
		WHERE w.task_id = $1 AND w.step = 'awaitPullRequest' AND s.consumed_at IS NULL AND s.name = $2`,
		task, delivery.SignalPullRequestEnded); n != 1 {
		t.Fatalf("%d pr.ended unread by the wait on the pull request, want 1\n%s", n, w.describeRuns())
	}
	w.closeGraceOver(task)
	w.until("the task to end", func() bool { w.lookAgain(task); return w.taskStatus(task) == "aborted" })
	w.assertEnded(task, "aborted")
}

// Two pull requests closed: the grace is counted from the last close.
func TestTheGraceCountsFromTheLastClose(t *testing.T) {
	w := newWorld(t)
	task := w.reviewingTwo()
	w.hangFixers()
	w.gh.Comment(1, "alice", "Please rename the greeting.")
	w.until("the fixer at work", func() bool { w.sync(); return w.count(runningFixers, task) == 1 })
	still := func(when string) {
		t.Helper()
		for range 4 {
			w.sync()
			w.lookAgain(task)
			w.pump()
		}
		if n := w.count(runningFixers, task); n != 1 || w.taskStatus(task) == "aborted" {
			t.Fatalf("%s: %d fixers at work, the task %s\n%s", when, n, w.taskStatus(task), w.describeRuns())
		}
	}
	w.gh.Close(1)
	still("one closed")
	mustExec(t, w.owner, `UPDATE pull_requests SET closed_at = now() - interval '1 hour' WHERE task_id = $1 AND state = 'closed'`, task)
	w.web.Close(1)
	still("the other closed")
	w.web.Reopen(1)
	still("reopened")
	w.web.Close(1)
	still("closed again")
	w.closeGraceOver(task)
	w.until("the task to end", func() bool { return w.taskStatus(task) == "aborted" })
	w.afterEnd()
	w.assertEnded(task, "aborted")
}

// Closed as the fix's round is done, then reopened: its reviewers are asked
// again, as they would have been.
func TestAReopenAsTheFixIsDoneAsksTheReviewersAgain(t *testing.T) {
	w := newWorld(t)
	task := w.reviewing()
	into := w.asItGoes("prFixDone", func() { w.gh.Close(1); w.sync() })
	w.gh.ReviewSaying(1, "alice", "CHANGES_REQUESTED", "Please rename the greeting.")
	w.until("the fix done", func() bool { w.sync(); return *into })
	w.closedFor(task)
	if n := len(w.reviewRequests()); n != 0 {
		t.Fatalf("%d review requests on a closed pull request", n)
	}
	w.reopened(task)
	w.until("waiting on the pull request", func() bool { return w.waitingOnPR(task) })
	if got := fmt.Sprint(w.reviewRequests()); !strings.Contains(got, "alice") {
		t.Errorf("review requests after the reopen: %s, want alice", got)
	}
}

// Merged as the fix's round is done, the fix having changed web, which has no
// pull request: only a close ends the delivery there, so web gets its own.
func TestWorkPastAMergedPullRequestGetsItsOwn(t *testing.T) {
	w := newWorld(t)
	scripted := w.lux.Decide
	w.lux.Decide = func(spec map[string]any) fakelux.Behaviour {
		b := scripted(spec)
		switch labels, _ := spec["labels"].(map[string]any); labels["dude.phase"] {
		case "fix":
			b.Commit = map[string]string{"web:FIX.md": "fix\n"}
		case "simplify":
			b.Commit = nil
		}
		return b
	}
	task := w.reviewing()
	mustExec(t, w.owner, `INSERT INTO repositories (id, organization_id, project_id, name, url, default_branch)
		VALUES ($1, $2, $3, 'web', 'git://127.0.0.1/acme/web.git', 'main')`, "repo_web_"+w.org, w.org, w.project)
	mustExec(t, w.owner, `INSERT INTO task_repositories (organization_id, task_id, repository_id, access)
		VALUES ($1, $2, $3, 'write')`, w.org, task, "repo_web_"+w.org)
	into := w.asItGoes("prFixDone", func() {
		w.gh.Merge(1)
		w.sync()
		w.wantPRState(task, "merged")
	})
	w.gh.Comment(1, "alice", "Please rename the greeting on web too.")
	w.until("past the merge, waiting or ended", func() bool {
		w.sync()
		return *into && (w.waitingOnPR(task) || w.taskStatus(task) == "done")
	})
	if n := len(w.web.Pulls()); n != 1 {
		t.Fatalf("%d pull requests on web, want its own; the task is %s\n%s", n, w.taskStatus(task), w.describeRuns())
	}
	w.syncs(3)
	if !w.waitingOnPR(task) {
		t.Fatalf("the task is %s, want waiting on web's pull request\n%s", w.taskStatus(task), w.describeRuns())
	}
	w.web.Merge(1)
	w.until("the task to finish", func() bool { w.sync(); return w.taskStatus(task) == "done" })
	w.assertEnded(task, "done")
}
