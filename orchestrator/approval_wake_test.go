package orchestrator_test

// A reviewer's verdict wakes a conducted delivery's conductor once: an
// approval at a head, and the move into ready to merge. Nothing merges.

import (
	"strings"
	"testing"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
)

// approvalWakes counts the task's reasons for a reviewer's approval.
func (w *world) approvalWakes(task string) int {
	return w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND starts_with(key, 'pr_approved:')`, task)
}

// readyWakes counts the task's reasons for its move into ready to merge.
func (w *world) readyWakes(task string) int {
	return w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND starts_with(key, 'ready_to_merge:')`, task)
}

// parkedConductor takes the task over in Chat and waits for its conductor
// to park after its warm period, as it had overnight.
func (w *world) parkedConductor(task string) string {
	w.t.Helper()
	w.syncer.ConductorWarm = 300 * time.Millisecond
	if status, _ := w.chat(task, "mine now"); status != 201 {
		w.t.Fatalf("take-over: %d", status)
	}
	w.until("the conductor parked", func() bool {
		_, status, pause := w.conductor(task)
		return status == "paused" && pause == "conductor"
	})
	w.syncer.ConductorWarm = time.Hour
	c, _, _ := w.conductor(task)
	return c
}

// An approval on a parked conductor's pull request, with its checks still
// pending, wakes it once with who approved, at which head, the checks, the
// mergeability and what the gate still lacks. Syncs and a webhook again
// record nothing more; a comment with no verdict records nothing; dude's
// own approval records nothing.
func TestAnApprovalWakesAParkedConductorOnce(t *testing.T) {
	w := conducting(t)
	task := w.reviewing()
	w.gh.SetChecks("pending")
	w.syncs(1)
	c := w.parkedConductor(task)
	head := w.gh.SHA(w.gh.Pull(1).Head)

	w.gh.Review(1, "jerv", "COMMENTED")
	w.gh.Review(1, "dude-bot", "APPROVED")
	w.syncs(2)
	if n := w.approvalWakes(task); n != 0 {
		t.Fatalf("%d approval reasons for a comment and dude's own approval, want 0", n)
	}

	w.gh.Review(1, "alice", "APPROVED")
	w.sync()
	if n := w.approvalWakes(task); n != 1 {
		t.Fatalf("%d approval reasons, want 1", n)
	}
	note := w.wokenWith(task, "alice approved pull request target#1 at "+head[:7])
	for _, want := range []string{"Checks: pending", "mergeable: clean", "Still short of ready to merge: checks are pending"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note does not say %q: %s", want, note)
		}
	}
	if id, _, _ := w.conductor(task); id != c {
		t.Errorf("woke conductor %s, want the parked %s", id, c)
	}
	woken := len(w.woken(task))
	w.syncs(3)
	w.webhook("pull_request_review", map[string]any{"action": "submitted",
		"repository": map[string]any{"full_name": "acme/target"}, "pull_request": map[string]any{"number": 1}})
	w.syncs(2)
	if n := w.approvalWakes(task); n != 1 {
		t.Errorf("%d approval reasons after repeated syncs and a webhook, want 1", n)
	}
	if n := len(w.woken(task)); n != woken {
		t.Errorf("woken %d more times by repeated syncs", n-woken)
	}
	if s := w.taskStatus(task); s == "done" {
		t.Errorf("the task is %s: nothing merges", s)
	}
}

// Changes requested, then approved by the same reviewer: the approval
// wakes the conductor once.
func TestChangesRequestedThenApprovedWakesOnce(t *testing.T) {
	w := conducting(t)
	task := w.reviewing()
	w.gh.SetChecks("pending")
	if status, _ := w.chat(task, "mine now"); status != 201 {
		t.Fatalf("take-over: %d", status)
	}
	w.gh.Review(1, "alice", "CHANGES_REQUESTED")
	w.syncs(2)
	if n := w.approvalWakes(task); n != 0 {
		t.Fatalf("%d approval reasons for a change request", n)
	}
	w.gh.Review(1, "alice", "APPROVED")
	w.syncs(3)
	if n := w.approvalWakes(task); n != 1 {
		t.Fatalf("%d approval reasons, want 1", n)
	}
	w.wokenWith(task, "alice approved pull request target#1")
}

// A quiet conductor and a delivery Deliver decides are not woken by an
// approval, nor by the move into ready to merge.
func TestAnApprovalWakesNoQuietOrPolicyDelivery(t *testing.T) {
	for _, how := range []string{"quiet", "policy"} {
		t.Run(how, func(t *testing.T) {
			w := conducting(t)
			task := w.reviewing()
			if how == "quiet" {
				if status, _ := w.chat(task, "mine now"); status != 201 {
					t.Fatalf("take-over: %d", status)
				}
				w.quietly(task)
			}
			w.gh.Review(1, "alice", "APPROVED")
			w.until("ready to merge", func() bool { w.sync(); return w.taskStatus(task) == "ready_to_merge" })
			w.syncs(3)
			if n, m := w.approvalWakes(task), w.readyWakes(task); n != 0 || m != 0 {
				t.Errorf("%d approval and %d ready reasons, want none", n, m)
			}
		})
	}
}

// The move into ready to merge wakes the conductor once, saying so; the
// task stays ready to merge and nothing merges. Out and back in at the
// same head is not news again.
func TestReadyToMergeWakesTheConductorOnce(t *testing.T) {
	w := conducting(t)
	task := w.reviewing()
	if status, _ := w.chat(task, "mine now"); status != 201 {
		t.Fatalf("take-over: %d", status)
	}
	c, _, _ := w.conductor(task)
	w.until("the conductor's turn", func() bool { return len(w.said(c)) > 0 })
	w.gh.Review(1, "alice", "APPROVED")
	w.until("ready to merge", func() bool { w.sync(); return w.taskStatus(task) == "ready_to_merge" })
	w.syncs(3)
	if n := w.readyWakes(task); n != 1 {
		t.Fatalf("%d ready-to-merge reasons, want 1", n)
	}
	w.wokenWith(task, "target#1 is ready to merge: the ready gate passes at target#1@")
	if s := w.taskStatus(task); s != "ready_to_merge" {
		t.Errorf("the task is %s, want ready_to_merge", s)
	}
	if st := w.gh.Pull(1).State; st != "open" {
		t.Errorf("the pull request is %s: nothing merges", st)
	}
}

// A draft marked ready and approved in the same sync wakes the conductor
// once: the move between open states closes nothing out, and the
// approval, which only that sync reads, is not dropped.
func TestADraftMarkedReadyAndApprovedInOneSyncWakesOnce(t *testing.T) {
	w := conducting(t)
	task := w.reviewing()
	w.gh.SetChecks("pending")
	if status, _ := w.chat(task, "mine now"); status != 201 {
		t.Fatalf("take-over: %d", status)
	}
	pr := w.gh.Pull(1)
	w.gh.Set(func(*fakegithub.Server) { pr.Draft = true })
	w.syncs(2)
	if st := w.ids(`SELECT state::text FROM pull_requests WHERE task_id = $1`, task); len(st) != 1 || st[0] != "draft" {
		t.Fatalf("pull request state %v, want draft", st)
	}
	w.gh.Set(func(*fakegithub.Server) { pr.Draft = false })
	w.gh.Review(1, "alice", "APPROVED")
	w.syncs(3)
	if n := w.approvalWakes(task); n != 1 {
		t.Fatalf("%d approval reasons, want 1", n)
	}
	w.wokenWith(task, "alice approved pull request target#1")
}

// A pull request synced closed, then reopened and approved in one sync,
// wakes the conductor once: the reopen, a move back to an open state,
// closes nothing out, and the approval, which only that sync reads, is not
// dropped. The closed sync is not pumped: a delivery that weighs the close
// first aborts the task, and an ended task's pull request wakes nobody.
func TestAReopenedAndApprovedPullRequestWakesOnce(t *testing.T) {
	w := conducting(t)
	task := w.reviewing()
	w.gh.SetChecks("pending")
	if status, _ := w.chat(task, "mine now"); status != 201 {
		t.Fatalf("take-over: %d", status)
	}
	pr := w.gh.Pull(1)
	w.gh.Set(func(*fakegithub.Server) { pr.State = "closed" })
	w.sync()
	if st := w.ids(`SELECT state::text FROM pull_requests WHERE task_id = $1`, task); len(st) != 1 || st[0] != "closed" {
		t.Fatalf("pull request state %v, want closed", st)
	}
	w.gh.Set(func(*fakegithub.Server) { pr.State = "open" })
	w.gh.Review(1, "alice", "APPROVED")
	w.syncs(3)
	if st := w.ids(`SELECT state::text FROM pull_requests WHERE task_id = $1`, task); len(st) != 1 || st[0] != "open" {
		t.Fatalf("pull request state %v, want open", st)
	}
	if n := w.approvalWakes(task); n != 1 {
		t.Fatalf("%d approval reasons, want 1 (task %s)", n, w.taskStatus(task))
	}
	w.wokenWith(task, "alice approved pull request target#1")
}

// An adopted pull request's approvals given before it was taken over are
// recorded with it: no sync wakes the conductor for them. One given after
// wakes it once.
func TestAnAdoptedPullRequestsEarlierApprovalWakesNobody(t *testing.T) {
	w := conducting(t)
	w.gh.SetChecks("pending")
	n := w.gh.OpenAsPerson("alice", "feature/greet", "main", "Greet")
	w.gh.Review(n, "bo", "APPROVED")
	wi := w.adopted("pr", n, "feature/greet", "main", delivery.ModeReview)
	if status, out := w.call("/internal/tasks/"+wi+"/talk", map[string]any{}); status != 201 {
		t.Fatalf("talk: %d %v", status, out)
	}
	w.until("its first decision", func() bool { return w.decisionAt(wi) != "" })
	w.syncs(3)
	if k := w.approvalWakes(wi); k != 0 {
		t.Fatalf("%d approval reasons for an approval given before the adoption, want 0", k)
	}
	w.gh.Review(n, "cy", "APPROVED")
	w.syncs(3)
	if k := w.approvalWakes(wi); k != 1 {
		t.Fatalf("%d approval reasons for an approval given after, want 1", k)
	}
}

// A review-only task's conductor is not woken by an approval: dude
// delivered nothing there, and it is never ready to merge.
func TestAnApprovalWakesNoReviewOnlyConductor(t *testing.T) {
	w := conducting(t)
	w.gh.SetChecks("pending")
	wi, n := w.adoptedConducted(delivery.ModeReviewOnly)
	w.syncs(2)
	w.gh.Review(n, "cy", "APPROVED")
	w.syncs(3)
	if k := w.approvalWakes(wi); k != 0 {
		t.Fatalf("%d approval reasons on a review-only task, want 0", k)
	}
}
