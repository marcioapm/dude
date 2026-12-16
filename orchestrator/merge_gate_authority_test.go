package orchestrator_test

import (
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakeagent"
)

// mergedAfterOpen is a conducted task at the decision before the pull
// request whose owner answered Open: the gate's own question (cite false),
// or the conductor's earlier question that opens it (cite true). main then
// gains a commit (same: of a file the task changed), the tester is turned
// on with no round yet, so dude's clean merge of main is tested again, and
// the conductor decides open_pull_request. It returns the head the answer
// was given at, the merged head, and the authority's question ("" for the
// gate's).
func mergedAfterOpen(t *testing.T, w *world, task string, cite, same bool) (pre, merged, q string) {
	t.Helper()
	if cite {
		w.reachGateAnswered(task)
		q = w.authority(task)
	} else {
		w.reachGate(task)
		w.must(task, "decide", `{"action":"ask_person"}`)
		if status, out := w.chat(task, "Open"); status != 200 {
			t.Fatalf("Open: %d %v", status, out)
		}
	}
	branch := delivery.BranchFor(task, 1)
	if same {
		w.commitFileIn(w.gh.Repo, "main", "FACTORY.md", gitOut(t, w.gh.Repo, "show", branch+":FACTORY.md")+"\n", "The same file, elsewhere")
	} else {
		w.commitFileIn(w.gh.Repo, "main", "OTHER.md", "other\n", "Another task's change")
	}
	setPolicy(w, task, `{"test":true}`)
	pre = w.gh.SHA(branch)
	out := w.must(task, "decide", `{"action":"open_pull_request"}`)
	if by, _ := out["authorizedBy"].(map[string]any); cite && by["questionId"] != q {
		t.Fatalf("open_pull_request does not cite %s: %v", q, out)
	}
	w.until("dude's merge of main", func() bool {
		return w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.action'
			AND payload->>'action' = 'merge-base'`, task) == 1
	})
	return pre, w.gh.SHA(branch), q
}

// The owner's Open, then dude's clean merge of main that touched none of
// the task's files, tested again and passed: the pull request opens at the
// merged head on that answer, with no second question or decision.
func TestAnOpenAnswerHoldsAcrossDudesCleanMergeOfMain(t *testing.T) {
	for _, cite := range []bool{false, true} {
		t.Run(map[bool]string{false: "the gate's Open", true: "an earlier Open"}[cite], func(t *testing.T) {
			w := conducting(t)
			task := w.task()
			pre, merged, q := mergedAfterOpen(t, w, task, cite, false)
			if merged == pre {
				t.Fatal("main was not merged into the task branch")
			}
			w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 || w.decisionAt(task) != "" })
			if len(w.gh.Pulls()) != 1 {
				t.Fatalf("no pull request; decision at %q\n%s", w.decisionAt(task), w.describeRuns())
			}
			if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'test' AND status = 'completed'
				AND base_refs->>'target' = $2`, task, merged); n != 1 {
				t.Errorf("%d test Runs at the merged head, want 1\n%s", n, w.describeRuns())
			}
			if pr := w.gh.Pulls()[0]; w.gh.SHA(pr.Head) != merged {
				t.Errorf("the pull request is at %s, want the merged head %s", w.gh.SHA(pr.Head), merged)
			}
			wantQuestions := 1
			if cite {
				wantQuestions = 0
			}
			if n := w.gateQuestions(task); n != wantQuestions {
				t.Errorf("the gate's question asked %d times, want %d", n, wantQuestions)
			}
			if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = $2 AND payload->>'point' = $3`,
				task, delivery.EvDecisionAwaited, delivery.PointBeforePR); n != 1 {
				t.Errorf("the decision before the pull request awaited %d times, want once", n)
			}
			if cite {
				if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = $2
					AND payload->>'action' = 'open_pull_request' AND payload->'authorizedBy'->>'questionId' = $3`,
					task, delivery.EvDecisionTaken, q); n != 1 {
					t.Errorf("%d decisions citing %s, want 1", n, q)
				}
			}
		})
	}
}

// The same, but main's change is to a file the task changed: the answer
// was about other work, so the decision before the pull request comes
// again and the Open given before the merge opens nothing.
func TestAnOpenAnswerDoesNotHoldAcrossAMergeTouchingTheTasksFiles(t *testing.T) {
	w := conducting(t)
	task := w.task()
	_, merged, _ := mergedAfterOpen(t, w, task, false, true)
	w.until("the decision before the pull request again", func() bool {
		return len(w.gh.Pulls()) > 0 || w.decisionAt(task) == delivery.PointBeforePR
	})
	if len(w.gh.Pulls()) != 0 {
		t.Fatal("a pull request opened on an answer given before a merge that touched the task's file")
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'test' AND base_refs->>'target' = $2`, task, merged); n != 1 {
		t.Errorf("%d test Runs at the merged head, want 1", n)
	}
	w.refused(task, "decide", `{"action":"open_pull_request"}`, "earlier head")
}

// The same untouched merge, but its test fails a criterion: the answer
// does not carry to the merged head, and nothing opens.
func TestAnOpenAnswerDoesNotHoldWhenTheMergesTestFails(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.onModel("qa_browser", fakeagent.TestFailModel)
	pre, merged, _ := mergedAfterOpen(t, w, task, false, false)
	w.until("the failed test's decision", func() bool {
		return len(w.gh.Pulls()) > 0 || w.decisionAt(task) == delivery.PointReviewed
	})
	if len(w.gh.Pulls()) != 0 {
		t.Fatal("a pull request opened past a failing test")
	}
	if at := w.str(`SELECT COALESCE(state->'gateAt'->'heads'->>'target', '') FROM workflow_runs WHERE task_id = $1`, task); at != pre {
		t.Errorf("the gate's authorization is at %s, want still %s (the merged head is %s)", at, pre, merged)
	}
}
