package orchestrator_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
	"github.com/marciomartins/dude/orchestrator/internal/redact"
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

// watchingPR returns the exact tracked pull request of a parked delivery.
func watchingPR(t *testing.T) (*world, string, string, string) {
	t.Helper()
	w := conducting(t)
	task := w.reviewing()
	if status, out := w.chat(task, "Look after the pull request for me."); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	w.until("waiting on the pull request", func() bool { return w.waitingOnPR(task) })
	var id string
	if err := w.owner.QueryRow(context.Background(), `SELECT pr.id FROM pull_requests pr JOIN workflow_runs wf ON wf.task_id=pr.task_id
		WHERE pr.task_id=$1 AND pr.repository_id=$2 AND pr.number=1 AND wf.state->'pullRequestIds' ? pr.id`, task, w.repoID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return w, task, id, w.gh.Pull(1).Head
}

// updatedUnderTheDelivery runs real reconciliation and Sync for GitHub's Update branch.
func updatedUnderTheDelivery(t *testing.T) (w *world, task, merged, stale string) {
	t.Helper()
	w, task, pr, branch := watchingPR(t)
	stale = w.gh.SHA(branch)
	w.gh.AdvanceBase("main", "Someone else's work")
	w.until("GitHub's update of the branch recorded pushed", func() bool {
		w.sync()
		return w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.pushed'
			AND payload->>'from' = $2 AND payload->>'number' = '1'`, task, stale) == 1
	})
	merged = w.gh.SHA(branch)
	if merged == stale || w.updateCalls() == 0 {
		t.Fatalf("the branch was not updated on GitHub: %s, %d updates", merged, w.updateCalls())
	}
	w.assertRecordedPR(task, pr, merged)
	if h := w.headOf(task, "target"); h != stale {
		t.Fatalf("the delivery's head is %s, want it still at %s for the case to stand", h, stale)
	}
	return w, task, merged, stale
}

func (w *world) assertRecordedPR(task, id, head string) {
	w.t.Helper()
	if n := w.count(`SELECT count(*) FROM pull_requests WHERE id=$1 AND task_id=$2 AND repository_id=$3 AND number=1 AND head_sha=$4`, id, task, w.repoID, head); n != 1 {
		w.t.Fatalf("PR %s #1 not recorded at %s", id, head)
	}
}

func (w *world) assertChildPin(child, task, checkout, workflow string) {
	w.t.Helper()
	if got := w.childBases(child); len(got) != 1 || got["target"] != checkout {
		w.t.Fatalf("child %s base_refs %v, want %s", child, got, checkout)
	}
	w.until("child submitted to Lux", func() bool { return w.luxRunOf(child) != "" })
	spec := w.specOfRun(child)
	if spec.Git == nil || len(spec.Git.Repositories) != 1 || spec.Git.Repositories[0].Ref != checkout {
		w.t.Fatalf("child %s Lux checkout %+v, want %s", child, spec.Git, checkout)
	}
	if got := w.headOf(task, "target"); got != workflow {
		w.t.Fatalf("workflow head changed to %s, want %s", got, workflow)
	}
}

// callBaseTool measures just the HTTP call, not the workflow/phase pumping
// that conductorSpecOf does to find the token.
func (w *world) callBaseTool(task, tool, args string, compares ...string) map[string]any {
	w.t.Helper()
	spec := w.conductorSpecOf(task)
	start := len(w.gh.Requests())
	status, body := w.callTool(w.syncer.Agent.ToolsURL, spec, tool, args)
	if status != 200 {
		w.t.Fatalf("%s: %d %s", tool, status, body)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatal(err)
	}
	var got []string
	for _, req := range w.gh.Requests()[start:] {
		if spec, ok := strings.CutPrefix(req, "GET /repos/acme/target/compare/"); ok && !strings.HasPrefix(spec, "main...") {
			// The Sync in BeforeCall also compares the PR against main.
			got = append(got, spec)
		}
	}
	if !reflect.DeepEqual(got, compares) {
		w.t.Fatalf("ancestry compares %v, want %v", got, compares)
	}
	return out
}

// GitHub updated the open pull request's branch (abs#49): a tester the
// conductor starts after starts from the pull request's head, not from
// the delivery's head from before the merge.
func TestAConductorsChildStartsFromThePullRequestsHeadAfterGitHubUpdatedIt(t *testing.T) {
	w, task, merged, stale := updatedUnderTheDelivery(t)
	w.onModel("qa_browser", "fake/scripted")
	child := w.callBaseTool(task, "start_agent", `{"profile":"qa_browser","prompt":"Test the pull request.","key":"qa"}`, stale+"..."+merged)["runId"].(string)
	w.assertChildPin(child, task, merged, stale)
}

// So does each Run of a cohort the conductor starts together.
func TestACohortStartsFromThePullRequestsHeadAfterGitHubUpdatedIt(t *testing.T) {
	w, task, merged, stale := updatedUnderTheDelivery(t)
	w.onModel("qa_browser", "fake/scripted")
	w.onModel("investigator", "fake/scripted")
	// Simulate an observation changing after the first slot's INSERT. A
	// second admission read would reject the old evidence and pin stale.
	mustExec(t, w.owner, `CREATE FUNCTION move_pr_after_child() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN IF NEW.parent_run_id IS NOT NULL AND NEW.phase='test' THEN
		UPDATE pull_requests SET head_sha = repeat('d',40) WHERE task_id=NEW.task_id;
	END IF; RETURN NEW; END $$`)
	mustExec(t, w.owner, `CREATE TRIGGER move_pr_after_child AFTER INSERT ON runs FOR EACH ROW EXECUTE FUNCTION move_pr_after_child()`)
	out := w.callBaseTool(task, "start_agents", `{"key":"pair","runs":[{"profile":"qa_browser","prompt":"Test it."},
		{"profile":"investigator","prompt":"Look again."}]}`, stale+"..."+merged)
	if w.count(`SELECT count(*) FROM pull_requests WHERE task_id=$1 AND head_sha=repeat('d',40)`, task) != 1 {
		t.Fatal("the PR did not move between cohort slots")
	}
	mustExec(t, w.owner, `UPDATE pull_requests SET head_sha=$2 WHERE task_id=$1`, task, merged)
	runs, _ := out["runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("start_agents: %v", out)
	}
	for _, r := range runs {
		child, _ := r.(map[string]any)["runId"].(string)
		w.assertChildPin(child, task, merged, stale)
	}
}

// The commit a caller names still wins over the pull request's head: a
// verification of the head from before GitHub's merge checks that commit.
func TestAChildsExplicitBaseWinsOverThePullRequestsHead(t *testing.T) {
	w, task, _, stale := updatedUnderTheDelivery(t)
	w.onModel("investigator", "fake/scripted")
	// Pin main explicitly, distinct from both the workflow and the PR.
	main := w.gh.SHA("main")
	if main == stale {
		t.Fatal("explicit commit equals the workflow pin")
	}
	child := w.callBaseTool(task, "verify", fmt.Sprintf(`{"commit":%q,"commands":["true"]}`, main))["runId"].(string)
	w.assertVerifyPin(child, main)
	w.assertChildPin(child, task, main, stale)
}

// With no commit named, a verification checks the pull request's head
// GitHub's update made, not the delivery's head from before it.
func TestAVerificationWithNoCommitChecksThePullRequestsHeadAfterGitHubUpdatedIt(t *testing.T) {
	w, task, merged, stale := updatedUnderTheDelivery(t)
	w.onModel("investigator", "fake/scripted")
	out := w.must(task, "verify", `{"commands":["true"]}`)
	child, _ := out["runId"].(string)
	if out["commit"] != merged {
		t.Fatalf("verify answered %v, want commit %s", out, merged)
	}
	w.assertVerifyPin(child, merged)
	w.assertChildPin(child, task, merged, stale)
}

func (w *world) assertVerifyPin(child, sha string) {
	w.t.Helper()
	var repo, commit, prompt string
	if err := w.owner.QueryRow(context.Background(), `SELECT child_capabilities->'verify'->>'repo',
		child_capabilities->'verify'->>'commit', child_prompt FROM runs WHERE id=$1`, child).Scan(&repo, &commit, &prompt); err != nil {
		w.t.Fatal(err)
	}
	if repo != "target" || commit != sha || !strings.Contains(prompt, sha) {
		w.t.Fatalf("verify saved %s at %s with prompt %q; want target at %s", repo, commit, prompt, sha)
	}
}

func TestChildBaseAncestryAfterRealSync(t *testing.T) {
	for _, mode := range []string{"rewind", "diverged", "unknown", "skipped intermediate", "untracked", "ambiguous", "moved after compare"} {
		t.Run(mode, func(t *testing.T) {
			w, task, pr, branch := watchingPR(t)
			w.onModel("investigator", "fake/scripted")
			ancestor := w.gh.CommitOnTop(branch, "person's first push")
			w.syncPR(task, "target")
			w.assertRecordedPR(task, pr, ancestor)
			base := w.gh.CommitOnTop(branch, "person's intermediate push")
			// Simulate the workflow's direct forge read independently of Sync.
			mustExec(t, w.owner, `UPDATE workflow_runs SET state=jsonb_set(state,'{heads,target}',to_jsonb($2::text)) WHERE task_id=$1`, task, base)
			if mode == "rewind" {
				w.syncPR(task, "target")
				w.assertRecordedPR(task, pr, base)
			}
			if mode == "rewind" || mode == "diverged" {
				if out, err := exec.Command("git", "-C", w.gh.Repo, "update-ref", "refs/heads/"+branch, ancestor).CombinedOutput(); err != nil {
					t.Fatalf("rewind: %v: %s", err, out)
				}
			}
			observed := ancestor
			if mode != "rewind" {
				observed = w.gh.CommitOnTop(branch, "person's final push")
			}
			w.syncPR(task, "target")
			w.assertRecordedPR(task, pr, observed)
			if mode == "unknown" {
				// The recorded SHA no longer resolves on the forge.
				observed = strings.Repeat("d", 40)
				mustExec(t, w.owner, `UPDATE pull_requests SET head_sha=$2 WHERE id=$1`, pr, observed)
			}
			want := base
			if mode == "skipped intermediate" {
				want = observed
				if n := w.count(`SELECT count(*) FROM events WHERE task_id=$1 AND event_type='pull_request.pushed' AND payload->>'from'=$2`, task, base); n != 0 {
					t.Fatal("Sync recorded the intermediate SHA")
				}
			}
			var moved string
			if mode == "moved after compare" {
				tools := httptest.NewServer((&agenttools.Server{DB: w.app, Log: w.log, Forges: forge.Resolver{DB: w.app}, BeforeCall: func(tool string) {
					if tool == "start_agent" {
						moved = w.gh.CommitOnTop(branch, "push between preflight and admission")
						if err := w.prs.Sync(context.Background(), w.org, pr); err != nil {
							t.Error(err)
						}
					}
				}}).Handler())
				t.Cleanup(tools.Close)
				w.syncer.Agent.ToolsURL = tools.URL
			}
			compares := []string{base + "..." + observed}
			if mode == "untracked" || mode == "ambiguous" {
				// A second open row for the same branch can survive an older attempt.
				mustExec(t, w.owner, `INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id,
					number, url, head_branch, base_branch, head_sha, title, state)
					SELECT 'pr_sibling', organization_id, project_id, task_id, repository_id,
					2, url || '/sibling', head_branch, base_branch, $2, title, 'open' FROM pull_requests WHERE id=$1`, pr, observed)
				if mode == "untracked" {
					mustExec(t, w.owner, `UPDATE workflow_runs SET state=state-'pullRequestIds' WHERE task_id=$1`, task)
				} else {
					mustExec(t, w.owner, `UPDATE workflow_runs SET state=jsonb_set(state,'{pullRequestIds}',state->'pullRequestIds' || '["pr_sibling"]') WHERE task_id=$1`, task)
				}
				compares = nil
			}
			id := w.callBaseTool(task, "start_agent", `{"profile":"investigator"}`, compares...)["runId"].(string)
			if mode == "moved after compare" {
				if moved == "" || moved == observed {
					t.Fatal("the PR did not move between preflight and admission")
				}
				w.assertRecordedPR(task, pr, moved)
			}
			w.assertChildPin(id, task, want, base)
		})
	}
}

// assertChildCheckoutEvent checks the observed fake-Lux checkout, not just
// the Git ref submitted in the spec.
func (w *world) assertChildCheckoutEvent(child, sha string) {
	w.t.Helper()
	w.until("child's Lux checkout in the ledger", func() bool {
		return w.count(`SELECT count(*) FROM events WHERE run_id=$1 AND event_type='git.checkout'
			AND payload->>'repo'='target' AND payload->>'ref'=$2 AND payload->>'base'=$2`, child, sha) == 1
	})
}

func TestChildBasePrereadTimeoutFallsBackWhileToolContextIsLive(t *testing.T) {
	w, task, pr, branch := watchingPR(t)
	w.onModel("investigator", "fake/scripted")
	base := w.headOf(task, "target")
	advanced := w.gh.CommitOnTop(branch, "push before a slow compare")
	w.syncPR(task, "target")
	w.assertRecordedPR(task, pr, advanced)

	done := make(chan struct{}, 1)
	fake := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/target/compare/"+base+"..."+advanced {
			t.Error("unexpected request to stalled forge")
			http.NotFound(rw, r)
			return
		}
		<-r.Context().Done()
		done <- struct{}{}
	}))
	t.Cleanup(fake.Close)
	tools := (&agenttools.Server{DB: w.app, Log: w.log, Forges: ghForges{
		gh: forge.NewGitHub(forge.Credential{APIBaseURL: fake.URL}),
	}}).Handler()
	var spec lux.Spec
	if err := json.Unmarshal([]byte(w.conductorSpecOf(task)), &spec); err != nil {
		t.Fatal(err)
	}
	// Shorter than the forge client's HTTP timeout, but longer than the
	// preread's budget. Without the budget, the stall consumes this deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tools/start_agent",
		strings.NewReader(`{"profile":"investigator","key":"slow-compare"}`))
	req.Header.Set("Authorization", toolsAuth(spec))
	res := httptest.NewRecorder()
	tools.ServeHTTP(res, req)
	if res.Code != http.StatusOK || ctx.Err() != nil {
		t.Fatalf("tool status %d, parent context %v, response %s", res.Code, ctx.Err(), res.Body)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("compare was not canceled within the preread")
	}
	var out struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil || out.RunID == "" {
		t.Fatalf("missing child Run ID: %v: %s", err, res.Body)
	}
	w.assertChildPin(out.RunID, task, base, base)
	w.assertChildCheckoutEvent(out.RunID, base)
}

func TestChildBasePrereadUsesRedactedReplayKey(t *testing.T) {
	w, task, pr, branch := watchingPR(t)
	w.onModel("investigator", "fake/scripted")
	base := w.headOf(task, "target")
	parent, _, _ := w.conductor(task)
	const name = "TEST_ROTATED_KEY"
	const key = "synthetic-child-key-rotation-fixture"
	w.secret(name, "synthetic-previous-value-fixture")
	// The conductor does not receive project secrets. Record a name as a
	// fixture so the real redactor reads its current value on rotation.
	mustExec(t, w.owner, `UPDATE runs SET project_secret_names=ARRAY[$2::text] WHERE id=$1`, parent, name)
	args := fmt.Sprintf(`{"profile":"investigator","key":%q}`, key)
	first := w.callBaseTool(task, "start_agent", args)["runId"].(string)
	w.assertChildPin(first, task, base, base)

	advanced := w.gh.CommitOnTop(branch, "push before key rotation")
	w.syncPR(task, "target")
	w.assertRecordedPR(task, pr, advanced)
	w.secret(name, key)
	storedKey := func(k string) string {
		encoded, _ := json.Marshal([]string{"task_conductor", parent, k})
		return "child:" + string(encoded)
	}
	marker := redact.Marker(name)
	if w.count(`SELECT count(*) FROM runs WHERE id=$1 AND creation_key=$2`, first, storedKey(key)) != 1 ||
		w.count(`SELECT count(*) FROM runs WHERE task_id=$1 AND creation_key=$2`, task, storedKey(marker)) != 0 {
		t.Fatal("want a raw replay hit and a redacted key miss before the call")
	}
	fresh := w.callBaseTool(task, "start_agent", args, base+"..."+advanced)["runId"].(string)
	if fresh == first || w.count(`SELECT count(*) FROM runs WHERE id=$1 AND creation_key=$2`, fresh, storedKey(marker)) != 1 {
		t.Fatal("admission did not create a fresh child under the redacted key")
	}
	w.assertChildPin(fresh, task, advanced, base)
	if replay := w.callBaseTool(task, "start_agent", args)["runId"]; replay != fresh {
		t.Fatalf("redacted replay returned %v, want %s", replay, fresh)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE run_id=$1 AND event_type='agent.tool.dude'
		AND payload->>'tool'='start_agent' AND payload->'arguments'->>'key'=$2 AND payload->'result'->>'runId'=$3`, parent, marker, fresh); n != 2 {
		t.Fatalf("want two redacted receipts for the fresh child, got %d", n)
	}
	for _, req := range w.gh.Requests() {
		if strings.Contains(req, key) {
			t.Fatal("synthetic fixture value reached the forge")
		}
	}
	// When the value is no longer redacted, the original key still replays
	// the original child, not the fresh child or the advanced PR pin.
	w.secret(name, "synthetic-previous-value-fixture")
	if replay := w.callBaseTool(task, "start_agent", args)["runId"]; replay != first {
		t.Fatalf("original replay returned %v, want %s", replay, first)
	}
	w.assertChildPin(first, task, base, base)
}

func TestVerifyKeyReplayDescribesOriginalRunAfterSync(t *testing.T) {
	w, task, pr, branch := watchingPR(t)
	w.onModel("investigator", "fake/scripted")
	w.verifierHangingAfterAPass()
	base := w.headOf(task, "target")
	original := w.gh.CommitOnTop(branch, "push before the first verification")
	w.syncPR(task, "target")
	w.assertRecordedPR(task, pr, original)
	if original == base {
		t.Fatal("original verify target must differ from the workflow pin")
	}
	const args = `{"key":"original","commands":["true"]}`
	first := w.callBaseTool(task, "verify", args, base+"..."+original)
	child := first["runId"].(string)
	w.assertVerifyPin(child, original)
	w.assertChildPin(child, task, original, base)
	w.assertChildCheckoutEvent(child, original)
	advanced := w.gh.CommitOnTop(branch, "advance before replay")
	w.syncPR(task, "target")
	w.assertRecordedPR(task, pr, advanced)
	replay := w.callBaseTool(task, "verify", args)
	if !reflect.DeepEqual(replay, first) || replay["repo"] != "target" || replay["commit"] != original {
		t.Fatalf("first %v, replay %v, want the original target %s", first, replay, original)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id=$1 AND event_type='agent.tool.dude'
		AND payload->>'tool'='verify' AND payload->'result'->>'runId'=$2 AND payload->'result'->>'repo'='target'
		AND payload->'result'->>'commit'=$3`, task, child, original); n != 2 {
		t.Fatalf("want two accurate verify receipts, got %d", n)
	}
	w.assertVerifyPin(child, original)
	w.assertChildPin(child, task, original, base)
	w.assertChildCheckoutEvent(child, original)
	w.must(task, "start_agent", `{"key":"not-verifier","profile":"investigator"}`)
	w.refused(task, "verify", `{"key":"not-verifier"}`, "not a verifier")
	status, out := w.restartChild(child)
	if status != 200 {
		t.Fatalf("restart: %d %v", status, out)
	}
	replacement := out["runId"].(string)
	w.assertVerifyPin(replacement, original)
	w.assertChildPin(replacement, task, original, base)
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
