package orchestrator_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakeagent"
)

// mergedAfterOpen takes a conducted task to Open at the decision before the
// pull request (cite: by the conductor's earlier question), moves main (same:
// in a file the task changed; test: with the tester on), and decides
// open_pull_request so dude merges main. It returns the heads before and
// after the merge and the cited question.
func mergedAfterOpen(t *testing.T, w *world, task, choice string, cite, same, test bool) (pre, merged, q string) {
	t.Helper()
	if cite {
		w.reachGateAnswered(task)
		q = w.authority(task)
	} else {
		w.reachGate(task)
		w.must(task, "decide", `{"action":"ask_person"}`)
		if status, out := w.chat(task, choice); status != 200 {
			t.Fatalf("%s: %d %v", choice, status, out)
		}
	}
	branch := delivery.BranchFor(task, 1)
	if same {
		w.commitFileIn(w.gh.Repo, "main", "FACTORY.md", gitOut(t, w.gh.Repo, "show", branch+":FACTORY.md")+"\n", "The same file, elsewhere")
	} else {
		w.commitFileIn(w.gh.Repo, "main", "OTHER.md", "other\n", "Another task's change")
	}
	if test {
		setPolicy(w, task, `{"test":true}`)
	}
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
	for _, c := range []struct {
		name, choice string
		cite, test   bool
	}{
		{"gate Open", "Open", false, true},
		{"gate Draft", "Draft", false, true},
		{"cited Open", "Open", true, true},
		{"no test required", "Open", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := conducting(t)
			task := w.task()
			pre, merged, q := mergedAfterOpen(t, w, task, c.choice, c.cite, false, c.test)
			if merged == pre {
				t.Fatal("main was not merged into the task branch")
			}
			w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 || w.decisionAt(task) != "" })
			if len(w.gh.Pulls()) != 1 {
				t.Fatalf("no pull request; decision at %q\n%s", w.decisionAt(task), w.describeRuns())
			}
			wantTests := 0
			if c.test {
				wantTests = 1
			}
			if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'test' AND status = 'completed'
				AND base_refs->>'target' = $2`, task, merged); n != wantTests {
				t.Errorf("%d completed test Runs at the merged head, want %d\n%s", n, wantTests, w.describeRuns())
			}
			draft := c.choice == "Draft"
			if pr := w.gh.Pulls()[0]; w.gh.SHA(pr.Head) != merged || pr.Draft != draft {
				t.Errorf("forge PR head/draft = %s/%v, want %s/%v", w.gh.SHA(pr.Head), pr.Draft, merged, draft)
			}
			state := "open"
			if draft {
				state = "draft"
			}
			w.until("the recorded PR", func() bool {
				return w.count(`SELECT count(*) FROM pull_requests WHERE task_id = $1 AND head_sha = $2 AND state::text = $3`, task, merged, state) == 1
			})
			wantQuestions := 1
			if c.cite {
				wantQuestions = 0
			}
			if n := w.gateQuestions(task); n != wantQuestions {
				t.Errorf("the gate's question asked %d times, want %d", n, wantQuestions)
			}
			if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = $2 AND payload->>'point' = $3`,
				task, delivery.EvDecisionAwaited, delivery.PointBeforePR); n != 1 {
				t.Errorf("the decision before the pull request awaited %d times, want once", n)
			}
			if c.cite {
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
	_, merged, _ := mergedAfterOpen(t, w, task, "Open", false, true, true)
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

// A test-only settlement never authorizes publication. Force the failed
// retest to the existing fix bound so Accept, like Waive, keeps the head.
func TestAnOpenAnswerDoesNotHoldAfterSettlingTheMergesTest(t *testing.T) {
	for _, c := range []struct{ name, model, reason, action, verdict string }{
		{"waive criterion", fakeagent.TestBlockedModel, delivery.ReasonTestBlocked, "waive", "blocked/waived"},
		{"accept failure", fakeagent.TestFailModel, delivery.ReasonTestFailedCriteria, "accept", "fail/accepted"},
		{"waive finding alone", "fake/scripted", delivery.ReasonTestBlocked, "waive", "pass"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := conducting(t)
			task := w.task()
			w.onModel("qa_browser", c.model)
			if c.action == "waive" {
				w.gated(func(step, next string) {
					if step != "awaitTest" || next != "testVerdict" {
						return
					}
					if c.verdict == "pass" {
						mustExec(t, w.owner, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, severity, title, description)
							SELECT 'fnd_merge_env', organization_id, task_id, id, 'acceptance', 'high', 'Test environment: one check could not run', 'Blocked'
							FROM runs WHERE task_id = $1 AND phase = 'test'`, task)
					} else {
						// Isolate the criterion veto from the findings-only veto.
						mustExec(t, w.owner, `DELETE FROM review_findings WHERE task_id = $1 AND title LIKE 'Test environment:%'`, task)
					}
				}).Store(true)
			}
			pre, merged, _ := mergedAfterOpen(t, w, task, "Open", false, false, true)
			if c.action == "accept" {
				mustExec(t, w.owner, `UPDATE workflow_runs SET state = state || jsonb_build_object('testFixRounds', $2::int) WHERE task_id = $1`, task, delivery.MaxTestFixRounds)
			}
			w.until("the merged test escalation", func() bool { return w.escalationReason(task) == c.reason })
			owner := w.ownedBy(task, "Ana")
			if code, out := w.decide(owner, task, c.action, "Checked by hand."); code != 200 {
				t.Fatalf("%s: %d %v", c.action, code, out)
			}
			w.mergeGateHeld(task, pre)
			if got := strings.Join(w.verdicts(task), ","); !strings.Contains(got, c.verdict) {
				t.Fatalf("want %s at the merged head %s, got %s", c.verdict, merged, got)
			}
		})
	}
}

func (w *world) mergeGateHeld(task, pre string) {
	w.t.Helper()
	w.until("another before-PR decision or a pull request", func() bool {
		return len(w.gh.Pulls()) != 0 || w.decisionAt(task) == delivery.PointBeforePR
	})
	if len(w.gh.Pulls()) != 0 || w.mergeGateHead(task) != pre {
		w.t.Fatalf("authorization moved or a PR opened: gate at %s, want %s; %d pulls", w.mergeGateHead(task), pre, len(w.gh.Pulls()))
	}
}

func (w *world) mergeGateHead(task string) string {
	return w.str(`SELECT COALESCE(state->'gateAt'->'heads'->>'target', '') FROM workflow_runs WHERE task_id = $1`, task)
}

// BeforeCommit runs after the passing verdict and forge measurement, but
// before the transition's transaction. Changes made here must be seen.
func TestMergeGateRechecksAfterMeasurement(t *testing.T) {
	for _, change := range []string{"open question", "newer answer", "owner instruction", "new finding", "missing verdict", "new Draft", "stop", "pull request choice", "voided authority"} {
		t.Run(change, func(t *testing.T) {
			w := conducting(t)
			task := w.task()
			var hit atomic.Bool
			var owner, pre string
			armed := w.gated(func(step, next string) {
				if step != "testVerdict" || next != "openPullRequest" || hit.Swap(true) {
					return
				}
				switch change {
				case "open question", "newer answer":
					w.must(task, "ask_person", `{"question":"Should we hold off opening?"}`)
					if change == "newer answer" {
						if code, out := w.chatAs(task, owner, "Hold off on opening."); code != 200 {
							t.Errorf("answer: %d %v", code, out)
						}
					}
				case "owner instruction":
					if code, out := w.chatAs(task, owner, "Do not open the pull request."); code != 200 {
						t.Errorf("instruction: %d %v", code, out)
					}
				case "new finding":
					mustExec(t, w.owner, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, severity, title, description)
						SELECT 'fnd_merge_new', organization_id, task_id, id, 'correctness', 'high', 'New regression', 'Needs a fix'
						FROM runs WHERE task_id = $1 AND phase = 'review' ORDER BY created_at DESC LIMIT 1`, task)
				case "missing verdict":
					mustExec(t, w.owner, `DELETE FROM acceptance_verdicts WHERE task_id = $1`, task)
				case "new Draft":
					mustExec(t, w.owner, `UPDATE workflow_runs SET state = jsonb_set(state, '{gateAt,draft}', 'true') WHERE task_id = $1`, task)
				case "stop":
					if code, out := w.postAsPerson("/internal/tasks/"+task+"/stop", owner, map[string]any{"note": "Stop before publication"}); code != 200 {
						t.Errorf("stop: %d %v", code, out)
					}
				case "pull request choice":
					if err := w.app.InOrg(context.Background(), w.org, func(tx pgx.Tx) error {
						_, err := delivery.SetPullRequestChoiceTx(context.Background(), tx, w.org, task, delivery.PullRequestDraft,
							delivery.Actor{ActorType: "human", ActorID: owner, Person: owner})
						return err
					}); err != nil {
						t.Errorf("choice: %v", err)
					}
				case "voided authority":
					mustExec(t, w.owner, `UPDATE workflow_runs SET state = jsonb_set(state, '{openAuthority,voided}',
						jsonb_build_object('why', 'Voided before the carry', 'at', now())) WHERE task_id = $1`, task)
				}
			})
			pre, _, _ = mergedAfterOpen(t, w, task, "Open", change == "voided authority", false, true)
			owner = w.ownerPerson("Ana")
			w.taskOwners(task, owner)
			armed.Store(true)
			if change == "stop" {
				w.until("the stale transition to return after Stop", func() bool { return hit.Load() })
				if s := w.taskStatus(task); s != "aborted" || w.mergeGateHead(task) != pre || len(w.gh.Pulls()) != 0 {
					t.Fatalf("Stop did not fence the carry: status %s, gate %s, pulls %d", s, w.mergeGateHead(task), len(w.gh.Pulls()))
				}
			} else {
				w.mergeGateHeld(task, pre)
				if change == "new Draft" && w.str(`SELECT state->'gateAt'->>'draft' FROM workflow_runs WHERE task_id = $1`, task) != "true" {
					t.Fatal("the transition clobbered the newer Draft")
				}
			}
			if !hit.Load() {
				t.Fatal("the passing retest never reached the transition hook")
			}
		})
	}
}
