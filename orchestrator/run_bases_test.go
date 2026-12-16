package orchestrator_test

import (
	"context"
	"fmt"
	"testing"
)

// childBases is the base_refs a conductor's child Run was created with.
func (w *world) childBases(child string) map[string]string {
	w.t.Helper()
	var bases map[string]string
	if err := w.owner.QueryRow(context.Background(), `SELECT base_refs FROM runs WHERE id = $1 AND source_kind = 'task_conductor'`,
		child).Scan(&bases); err != nil {
		w.t.Fatal(err)
	}
	return bases
}

// updatedUnderTheDelivery is a conducted task waiting on its open pull
// request, which dude's sync then updates with the base on GitHub (a
// merge commit GitHub makes) and records pushed, while the delivery's
// heads stay where they were: the pull request's new head and the old.
func updatedUnderTheDelivery(t *testing.T) (w *world, task, merged, stale string) {
	t.Helper()
	w = conducting(t)
	task = w.reviewing()
	if status, out := w.chat(task, "Look after the pull request for me."); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	w.until("waiting on the pull request", func() bool { return w.waitingOnPR(task) })
	branch := w.gh.Pull(1).Head
	stale = w.gh.SHA(branch)
	w.gh.AdvanceBase("main", "Someone else's work")
	w.until("GitHub's update of the branch recorded pushed", func() bool {
		w.sync()
		return w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.pushed'
			AND payload->>'from' = $2`, task, stale) == 1
	})
	merged = w.gh.SHA(branch)
	if merged == stale || w.updateCalls() == 0 {
		t.Fatalf("the branch was not updated on GitHub: %s, %d updates", merged, w.updateCalls())
	}
	if n := w.count(`SELECT count(*) FROM pull_requests WHERE task_id = $1 AND head_sha = $2`, task, merged); n != 1 {
		t.Fatalf("the pull request's head is not recorded at %s", merged)
	}
	if h := w.headOf(task, "target"); h != stale {
		t.Fatalf("the delivery's head is %s, want it still at %s for the case to stand", h, stale)
	}
	return w, task, merged, stale
}

// GitHub updated the open pull request's branch (abs#49): a tester the
// conductor starts after starts from the pull request's head, not from
// the delivery's head from before the merge.
func TestAConductorsChildStartsFromThePullRequestsHeadAfterGitHubUpdatedIt(t *testing.T) {
	w, task, merged, _ := updatedUnderTheDelivery(t)
	w.onModel("qa_browser", "fake/scripted")
	child, _ := w.must(task, "start_agent", `{"profile":"qa_browser","prompt":"Test the pull request.","key":"qa"}`)["runId"].(string)
	if got := w.childBases(child); len(got) != 1 || got["target"] != merged {
		t.Fatalf("the tester's base_refs %v, want target at the pull request's head %s", got, merged)
	}
}

// So does each Run of a cohort the conductor starts together.
func TestACohortStartsFromThePullRequestsHeadAfterGitHubUpdatedIt(t *testing.T) {
	w, task, merged, _ := updatedUnderTheDelivery(t)
	w.onModel("qa_browser", "fake/scripted")
	w.onModel("investigator", "fake/scripted")
	out := w.must(task, "start_agents", `{"key":"pair","runs":[{"profile":"qa_browser","prompt":"Test it."},
		{"profile":"investigator","prompt":"Look at it."}]}`)
	runs, _ := out["runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("start_agents: %v", out)
	}
	for _, r := range runs {
		child, _ := r.(map[string]any)["runId"].(string)
		if got := w.childBases(child); len(got) != 1 || got["target"] != merged {
			t.Errorf("cohort member %s base_refs %v, want target at %s", child, got, merged)
		}
	}
}

// The commit a caller names still wins over the pull request's head: a
// verification of the head from before GitHub's merge checks that commit.
func TestAChildsExplicitBaseWinsOverThePullRequestsHead(t *testing.T) {
	w, task, merged, stale := updatedUnderTheDelivery(t)
	w.onModel("investigator", "fake/scripted")
	child, _ := w.must(task, "verify", fmt.Sprintf(`{"commit":%q,"commands":["true"]}`, stale))["runId"].(string)
	if got := w.childBases(child); got["target"] != stale {
		t.Fatalf("the verifier's base_refs %v, want target at the commit asked, %s (not %s)", got, stale, merged)
	}
}

// With no commit named, a verification checks the pull request's head
// GitHub's update made, not the delivery's head from before it.
func TestAVerificationWithNoCommitChecksThePullRequestsHeadAfterGitHubUpdatedIt(t *testing.T) {
	w, task, merged, _ := updatedUnderTheDelivery(t)
	w.onModel("investigator", "fake/scripted")
	out := w.must(task, "verify", `{"commands":["true"]}`)
	child, _ := out["runId"].(string)
	if out["commit"] != merged {
		t.Fatalf("verify answered %v, want commit %s", out, merged)
	}
	if got := w.childBases(child); got["target"] != merged {
		t.Fatalf("the verifier's base_refs %v, want target at %s", got, merged)
	}
}

// With no pull request yet, a child starts from the delivery's heads.
func TestAChildStartsFromTheDeliverysHeadsBeforeAnyPullRequest(t *testing.T) {
	w := conducting(t)
	w.onModel("qa_browser", "fake/scripted")
	task := w.task()
	w.talk(task)
	w.implemented(task)
	head := w.headOf(task, "target")
	if head == "" || w.count(`SELECT count(*) FROM pull_requests WHERE task_id = $1`, task) != 0 {
		t.Fatalf("head %q, or a pull request already", head)
	}
	child, _ := w.must(task, "start_agent", `{"profile":"qa_browser","prompt":"Test the work.","key":"qa"}`)["runId"].(string)
	if got := w.childBases(child); len(got) != 1 || got["target"] != head {
		t.Fatalf("the tester's base_refs %v, want target at the delivery's head %s", got, head)
	}
}
