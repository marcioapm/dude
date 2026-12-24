package orchestrator_test

// The conductor's decisions (design: the conductor, step 3), through the
// orchestrator's real code: Chat and the API, the workflow, the syncer's
// wakes, and the conductor's own tools called with its Run's token, as its
// agent would call them.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakeagent"
	"github.com/marciomartins/dude/orchestrator/internal/fakelux"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
	"github.com/marciomartins/dude/orchestrator/internal/phases"
)

// conducting is a world whose conductor has dude's tools, stays warm for
// the test, and is woken as soon as a reason arrives.
func conducting(t *testing.T, opts ...func(*world)) *world {
	w := conductorWorld(t)
	w.withTools()
	w.syncer.ConductorWarm = time.Hour
	w.syncer.WakeWindow = 50 * time.Millisecond
	for _, o := range opts {
		o(w)
	}
	return w
}

// withoutIdleTurnWake: the world's conductor turns that end idle record no
// idle-turn wake (phases.Syncer.NoIdleTurnWake).
func withoutIdleTurnWake(w *world) { w.syncer.NoIdleTurnWake = true }

// talk is Talk it through on a task not started: its conductor, briefed,
// and the delivery parked on its first decision.
func (w *world) talk(task string) string {
	w.t.Helper()
	status, out := w.call("/internal/tasks/"+task+"/talk", map[string]any{})
	if status != 201 || out["created"] != true || out["decider"] != "conductor" {
		w.t.Fatalf("talk: %d %v", status, out)
	}
	runID, _ := out["runId"].(string)
	w.until("the conductor to answer", func() bool { return len(w.said(runID)) >= 1 })
	w.until("the start's decision", func() bool { return w.decisionAt(task) == delivery.PointStart })
	return runID
}

func (w *world) reachGate(task string) {
	w.t.Helper()
	w.talk(task)
	w.implemented(task)
	w.carriedOut(task, "start_phase", `{"phase":"simplify"}`)
	// The review of the simplifier's diff, done by agents: finishSimplifierReview finds it.
	w.agentsDone(task, "the simplifier's narrow review", func() bool { return w.decisionAt(task) == delivery.PointReviewed })
	w.finishSimplifierReview(task)
	w.until("before the pull request", func() bool { return w.decisionAt(task) == delivery.PointBeforePR })
}

// finishSimplifierReview waits for the review of the simplifier's diff at
// the delivery's heads, which runs whoever decides, and lets the conductor
// go on past it (finishReview).
func (w *world) finishSimplifierReview(task string) {
	w.t.Helper()
	w.until("after the simplifier's narrow review", func() bool {
		return w.decisionAt(task) == delivery.PointReviewed && w.count(`SELECT count(*) FROM runs r
			JOIN workflow_runs wf ON wf.task_id = r.task_id
			WHERE r.task_id = $1 AND r.phase = 'review' AND r.status = 'completed'
			AND r.review_range->>'of' = 'simplify' AND r.base_refs = wf.state->'heads'`, task) > 0
	})
	w.finishReview(task)
}

// finishReview is the conductor at a review round: each open finding
// dismissed with a reason, then next.
func (w *world) finishReview(task string) {
	w.t.Helper()
	rows, err := w.owner.Query(context.Background(), `SELECT id FROM review_findings WHERE task_id = $1 AND status = 'open'`, task)
	if err != nil {
		w.t.Fatal(err)
	}
	findings, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	for _, id := range findings {
		w.must(task, "dismiss_finding", fmt.Sprintf(`{"id":%q,"reason":"FACTORY.md is generated; the record is elsewhere"}`, id))
	}
	w.must(task, "decide", `{"action":"next"}`)
}

// decisionAt is the decision point the task's delivery is parked on for
// its conductor, "" for none.
func (w *world) decisionAt(task string) string {
	var point string
	_ = w.owner.QueryRow(context.Background(), `SELECT COALESCE(state->'decision'->>'point', '') FROM workflow_runs
		WHERE task_id = $1 AND step = 'conductorDecision' AND status = 'waiting' AND NOT state->'decision' ? 'taken'`, task).Scan(&point)
	return point
}

// decider is who decides the task's delivery, as its workflow says.
func (w *world) decider(task string) string {
	var d string
	_ = w.owner.QueryRow(context.Background(), `SELECT COALESCE(state->>'decider', 'policy') FROM workflow_runs WHERE task_id = $1
		ORDER BY created_at DESC LIMIT 1`, task).Scan(&d)
	return d
}

// conductorSpecOf is the lux spec the task's conductor was submitted with.
func (w *world) conductorSpecOf(task string) string {
	w.t.Helper()
	id, _, _ := w.conductor(task)
	w.until("the conductor on lux", func() bool { return w.luxRunOf(id) != "" })
	for _, r := range w.lux.Runs() {
		if r == nil { // forgotten (ForgetRun)
			continue
		}
		var spec lux.Spec
		_ = json.Unmarshal(r.Spec, &spec)
		if spec.Labels["dude.run"] == id {
			return string(r.Spec)
		}
	}
	w.t.Fatalf("no lux Run for the conductor %s", id)
	return ""
}

// as calls a tool as the task's conductor, with its Run's token.
func (w *world) as(task, tool, args string) (int, map[string]any) {
	w.t.Helper()
	status, body := w.callTool(w.syncer.Agent.ToolsURL, w.conductorSpecOf(task), tool, args)
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	return status, out
}

// must calls a tool as the conductor, which must accept it.
func (w *world) must(task, tool, args string) map[string]any {
	w.t.Helper()
	status, out := w.as(task, tool, args)
	if status != 200 {
		w.t.Fatalf("%s %s: %d %v", tool, args, status, out)
	}
	return out
}

// refused calls a tool as the conductor, which must refuse it saying want.
func (w *world) refused(task, tool, args, want string) {
	w.t.Helper()
	status, out := w.as(task, tool, args)
	msg, _ := out["error"].(string)
	if status != 422 || !strings.Contains(msg, want) {
		w.t.Fatalf("%s %s: %d %v, want refused saying %q", tool, args, status, out, want)
	}
}

// woken is what dude's notes to the task's conductor said, in order.
func (w *world) woken(task string) []string {
	w.t.Helper()
	rows, err := w.owner.Query(context.Background(), `SELECT payload->>'text' FROM events
		WHERE task_id = $1 AND event_type = 'conductor.woken' ORDER BY cursor`, task)
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// wokenWith waits for a note to the conductor saying want, and for the
// conductor to have read it: lux's read receipt for the note's input, or,
// for a conductor dude started with it, its first prompt carrying it.
func (w *world) wokenWith(task, want string) string {
	w.t.Helper()
	var note, runID, directive string
	w.until("a note saying "+want, func() bool {
		rows, err := w.owner.Query(context.Background(), `SELECT payload->>'text', run_id, COALESCE(payload->>'directiveId', '')
			FROM events WHERE task_id = $1 AND event_type = 'conductor.woken' ORDER BY cursor DESC`, task)
		if err != nil {
			w.t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var n, r, d string
			if err := rows.Scan(&n, &r, &d); err != nil {
				w.t.Fatal(err)
			}
			if strings.Contains(n, want) {
				note, runID, directive = n, r, d
				return true
			}
		}
		return false
	})
	w.until("the conductor to read it", func() bool {
		lr := w.luxRunOf(runID)
		if lr == "" {
			return false
		}
		if directive == "" {
			// Its briefing, which lux started it with.
			return w.count(`SELECT count(*) FROM runs WHERE id = $1 AND strpos(prompt, $2) > 0`, runID, note) == 1 &&
				w.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'agent.message'`, runID) > 0
		}
		for _, rec := range w.lux.Records(lr) {
			if data, _ := rec["data"].(map[string]any); rec["type"] == lux.RecordInputConsumed && data["requestId"] == directive {
				return true
			}
		}
		return false
	})
	return note
}

func (w *world) phaseRuns(task, phase string) int {
	return w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase::text = $2`, task, phase)
}

// Talk it through: a delivery decided by the conductor, waiting on the
// start, and no implementer before it says so. Then the whole of a
// conducted delivery: the spec written into the task, the implementer it
// starts, the review it asks for, a fix of the one finding, a clean review,
// and the pull request after the person answered Open.
func TestTalkItThroughToAPullRequest(t *testing.T) {
	w := conducting(t)
	task := w.task()
	conductor := w.talk(task)
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase IS NOT NULL`, task); n != 0 {
		t.Fatalf("%d phase Runs before the conductor decided anything", n)
	}
	for range 5 {
		w.pump()
	}
	if n := w.phaseRuns(task, "implement"); n != 0 {
		t.Fatalf("an implementer started without the conductor")
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.decider_changed'
		AND payload->>'to' = 'conductor'`, task); n != 1 {
		t.Errorf("%d decider changes recorded, want 1", n)
	}
	// The start wakes nobody: the person's message was the conductor's turn.
	if n := len(w.woken(task)); n != 0 {
		t.Errorf("%d notes at the start", n)
	}

	w.must(task, "update_task", `{"goal":"Say hello in Portuguese, as agreed in Chat.","acceptanceCriteria":["it says olá"]}`)
	w.must(task, "start_phase", `{"phase":"implement","note":"keep it to one file"}`)
	w.until("the implementer to run", func() bool { return w.specOf("implement") != nil })
	if p := w.specOf("implement").Workload.Prompt; p == "" {
		t.Fatal("no implementer prompt")
	}
	var conductorOf, note string
	_ = w.owner.QueryRow(context.Background(), `SELECT COALESCE(conductor_run_id, ''), COALESCE(conductor_note, '') FROM runs
		WHERE task_id = $1 AND phase = 'implement'`, task).Scan(&conductorOf, &note)
	if conductorOf != conductor || note != "keep it to one file" {
		t.Errorf("the implementer is the conductor's %q with note %q", conductorOf, note)
	}

	w.until("after implement", func() bool { return w.decisionAt(task) == delivery.PointImplemented })
	n := w.wokenWith(task, "after implement")
	if !strings.Contains(n, "implement run_") || !strings.Contains(n, "1 files changed") || strings.Contains(n, "FACTORY.md") {
		t.Errorf("the note after implement: %q", n)
	}
	w.must(task, "decide", `{"action":"next"}`)

	w.until("after the review round", func() bool { return w.decisionAt(task) == delivery.PointReviewed })
	n = w.wokenWith(task, "after a review round")
	// A conducted round's wake (step 3) names its finding at the fix bar,
	// with its one-line title, not the counts a Deliver round's line has.
	finding := w.str(`SELECT id FROM review_findings WHERE task_id = $1 AND status = 'open'`, task)
	if !strings.Contains(n, finding) ||
		w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND kind = $2`, task, delivery.WakeRound) != 1 {
		t.Errorf("the note after review: %q", n)
	}
	w.must(task, "start_phase", `{"phase":"fix"}`)
	w.until("after the fix", func() bool { return w.decisionAt(task) == delivery.PointFixed })
	w.wokenWith(task, "after a fix")
	w.must(task, "start_phase", `{"phase":"review","categories":["correctness"]}`)
	w.until("the clean round", func() bool {
		return w.decisionAt(task) == delivery.PointReviewed && w.phaseRuns(task, "review") == 2
	})
	w.must(task, "decide", `{"action":"next"}`)
	w.finishSimplifierReview(task)
	w.until("before the pull request", func() bool { return w.decisionAt(task) == delivery.PointBeforePR })

	w.refused(task, "decide", `{"action":"open_pull_request"}`, "has not been asked")
	w.must(task, "decide", `{"action":"ask_person","note":"Reviewed clean; tests ran in the implementer."}`)
	w.refused(task, "decide", `{"action":"open_pull_request"}`, "has not answered")
	if status, out := w.chat(task, "Open"); status != 200 || out["questionId"] == nil {
		t.Fatalf("answer: %d %v", status, out)
	}
	w.must(task, "decide", `{"action":"open_pull_request"}`)
	w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 })
	if w.gh.Pulls()[0].Draft {
		t.Error("Open opened a draft")
	}
	w.until("review", func() bool { return w.taskStatus(task) == "review" })
	if body := w.gh.Pulls()[0].Body; !strings.Contains(body, "it says olá") {
		t.Errorf("the pull request does not carry the agreed criteria:\n%s", body)
	}
	// Every phase Run was the conductor's, except the review of the
	// simplifier's diff, which the workflow runs whoever decides.
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase IS NOT NULL AND conductor_run_id IS NULL
		AND NOT (phase = 'review' AND review_range->>'of' = 'simplify')`, task); n != 0 {
		t.Errorf("%d phase Runs not marked the conductor's", n)
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'review' AND review_range->>'of' = 'simplify'
		AND conductor_run_id IS NULL`, task); n == 0 {
		t.Error("no review of the simplifier's diff")
	}
}

// A phase Run the conductor starts is an ordinary phase Run: a reviewer it
// starts is given the task's images with its prompt, as Deliver's are.
func TestAReviewTheConductorStartsIsGivenTheTasksImages(t *testing.T) {
	w := conducting(t)
	b := w.withImages()
	w.onModel("reviewer", "llm-review")
	task := w.task()
	w.upload(b, "att_goal", task, "goal.png", screenshot)
	w.upload(b, "att_crit", task, "evidence.png", screenshot)
	w.describe(task, "Make the page look right: ![goal.png](attachment:att_goal)", "Matches ![evidence.png](attachment:att_crit)")
	conductor := w.talk(task)
	w.implemented(task)
	w.must(task, "start_phase", `{"phase":"review","categories":["correctness"]}`)
	var review string
	w.until("the conductor's reviewer on lux", func() bool {
		_ = w.owner.QueryRow(context.Background(), `SELECT id FROM runs WHERE task_id = $1 AND phase = 'review' AND conductor_run_id = $2`,
			task, conductor).Scan(&review)
		return review != "" && w.luxRunOf(review) != ""
	})
	for _, r := range w.lux.Runs() {
		var spec lux.Spec
		_ = json.Unmarshal(r.Spec, &spec)
		if spec.Labels["dude.run"] != review {
			continue
		}
		if got := promptImages(t, r.Spec); !slices.Equal(got, []string{"goal.png", "evidence.png"}) {
			t.Errorf("the conductor's reviewer was given %v", got)
		}
		if p := r.Prompt(); !strings.Contains(p, "[Image 1: goal.png]") || !strings.Contains(p, "- Matches [Image 2: evidence.png]") {
			t.Errorf("the conductor's reviewer's prompt:\n%s", p)
		}
		return
	}
	t.Fatalf("no lux Run for the reviewer %s", review)
}

// update_task: written into the task with what it was, and refused once
// an implementer started on the attempt.
func TestUpdateTaskOnlyBeforeTheImplementer(t *testing.T) {
	w := conducting(t)
	// A real model's implementer is given the composed prompt (the
	// scripted one is given its script); the fake lux plays it alike.
	w.onModel("implementer", "claude-opus-5-5")
	task := w.task()
	w.talk(task)
	w.must(task, "update_task", `{"acceptanceCriteria":["it greets in Portuguese"]}`)
	var goal, criteria string
	_ = w.owner.QueryRow(context.Background(), `SELECT goal, acceptance_criteria::text FROM tasks WHERE id = $1`, task).Scan(&goal, &criteria)
	if goal != "Say hello" || criteria != `["it greets in Portuguese"]` {
		t.Errorf("the task is %q %s", goal, criteria)
	}
	var before string
	_ = w.owner.QueryRow(context.Background(), `SELECT payload->'before'->>'acceptanceCriteria' FROM events
		WHERE task_id = $1 AND event_type = 'task.updated'`, task).Scan(&before)
	if before != `["it greets"]` {
		t.Errorf("the event's before: %s", before)
	}
	w.must(task, "start_phase", `{"phase":"implement","note":"Use the existing greeter module."}`)
	w.until("the implementer", func() bool { return w.specOf("implement") != nil })
	if p := w.specOf("implement").Workload.Prompt; !strings.Contains(p, "it greets in Portuguese") {
		t.Errorf("the implementer's prompt lacks the agreed criterion")
	} else if !strings.Contains(p, "## From the task's conductor") || !strings.Contains(p, "Use the existing greeter module.") {
		t.Errorf("the implementer's prompt lacks the conductor's note")
	}
	w.until("after implement", func() bool { return w.decisionAt(task) == delivery.PointImplemented })
	w.refused(task, "update_task", `{"goal":"Something else entirely, now."}`, "an implementer has started")
}

// update_task re-stating a relation already there, same kind and
// direction, writes the rest and says the relation was there; another
// kind between the same two tasks still refuses the whole update.
func TestUpdateTaskRestatingARelationAppliesTheRest(t *testing.T) {
	w := conducting(t)
	task, other := w.task(), w.task()
	var key, otherKey string
	_ = w.owner.QueryRow(context.Background(), `SELECT p.key_prefix || '-' || t.number FROM tasks t JOIN projects p ON p.id = t.project_id
		WHERE t.id = $1`, task).Scan(&key)
	_ = w.owner.QueryRow(context.Background(), `SELECT p.key_prefix || '-' || t.number FROM tasks t JOIN projects p ON p.id = t.project_id
		WHERE t.id = $1`, other).Scan(&otherKey)
	conductor := w.talk(task)
	mustExec(t, w.owner, `INSERT INTO task_relations (organization_id, from_task_id, to_task_id, kind, created_by_run_id)
		VALUES ($1, $2, $3, 'blocks', $4)`, w.org, task, other, conductor)
	goalOf := func() string {
		var goal string
		_ = w.owner.QueryRow(context.Background(), `SELECT goal FROM tasks WHERE id = $1`, task).Scan(&goal)
		return goal
	}

	criteriaOf := func() []string {
		var criteria []string
		if err := w.owner.QueryRow(context.Background(), `SELECT acceptance_criteria FROM tasks WHERE id = $1`, task).Scan(&criteria); err != nil {
			t.Fatal(err)
		}
		return criteria
	}
	args, _ := json.Marshal(map[string]any{"goal": "Say hello, as the person decided.",
		"acceptanceCriteria": []string{"It greets in Portuguese."},
		"addRelations":       []map[string]string{{"kind": "blocks", "task": otherKey}}})
	out := w.must(task, "update_task", string(args))
	if got := goalOf(); got != "Say hello, as the person decided." {
		t.Errorf("the goal after a re-stated relation: %q", got)
	}
	if got := criteriaOf(); !slices.Equal(got, []string{"It greets in Portuguese."}) {
		t.Errorf("criteria after re-stated relation: %v", got)
	}
	if present, _ := out["alreadyRelated"].([]any); len(present) != 1 || present[0] != "blocks "+otherKey {
		t.Errorf("the answer does not name the relation already there: %v", out)
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "blocks "+otherKey) {
		t.Errorf("the answer's note: %q", note)
	}
	if n := w.count(`SELECT count(*) FROM task_relations WHERE from_task_id = $1 OR to_task_id = $1`, task); n != 1 {
		t.Errorf("%d edges after re-stating one", n)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.relation_added'`, task); n != 0 {
		t.Errorf("%d relation_added events for an edge already there", n)
	}

	for _, rel := range []map[string]string{{"kind": "related", "task": otherKey}, {"kind": "blocked_by", "task": otherKey}} {
		args, _ = json.Marshal(map[string]any{"goal": "Something else, with another relation.",
			"acceptanceCriteria": []string{"This must not persist."},
			"addRelations":       []map[string]string{rel}})
		w.refused(task, "update_task", string(args), key+" and "+otherKey+" are already related")
		if got := criteriaOf(); !slices.Equal(got, []string{"It greets in Portuguese."}) {
			t.Errorf("%s refused, yet criteria changed: %v", rel["kind"], got)
		}
		if got := goalOf(); got != "Say hello, as the person decided." {
			t.Errorf("%s refused, yet the goal was saved: %q", rel["kind"], got)
		}
	}
}

// taskImages are the task's images its prompt is given, in order, and
// those let go since (detached_at).
func (w *world) taskImages(task string) (prompt, letGo []string) {
	w.t.Helper()
	rows, err := w.owner.Query(context.Background(), `SELECT id, for_prompt AND attached_at IS NOT NULL, detached_at IS NOT NULL
		FROM attachments WHERE task_id = $1 ORDER BY position, id`, task)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var attached, detached bool
		if err := rows.Scan(&id, &attached, &detached); err != nil {
			w.t.Fatal(err)
		}
		if attached {
			prompt = append(prompt, id)
		}
		if detached {
			letGo = append(letGo, id)
		}
	}
	return prompt, letGo
}

// update_task writes a task's images as a person's edit does: the ones its
// text references are attached, in order of first appearance (goal, then
// criteria), one no longer referenced is let go, and a reference to an
// image that does not exist stays in the text.
func TestTheConductorsTaskUpdateAttachesTheImagesItsTextShows(t *testing.T) {
	w := conducting(t)
	b := w.withImages()
	task := w.task()
	w.upload(b, "att_crit", task, "crit.png", screenshot)
	w.upload(b, "att_goal", task, "goal.png", screenshot)
	w.talk(task)
	goal := "Make it look like ![goal.png](attachment:att_goal), not ![gone.png](attachment:att_gone)."
	args, _ := json.Marshal(map[string]any{"goal": goal, "acceptanceCriteria": []string{"Matches ![crit.png](attachment:att_crit)"}})
	w.must(task, "update_task", string(args))
	if prompt, letGo := w.taskImages(task); !slices.Equal(prompt, []string{"att_goal", "att_crit"}) || len(letGo) != 0 {
		t.Fatalf("after the first update: the prompt's %v, let go %v", prompt, letGo)
	}
	var saved string
	_ = w.owner.QueryRow(context.Background(), `SELECT goal FROM tasks WHERE id = $1`, task).Scan(&saved)
	if saved != goal {
		t.Errorf("the goal saved is %q", saved)
	}

	w.must(task, "update_task", `{"acceptanceCriteria":["Matches the mock"]}`)
	if prompt, letGo := w.taskImages(task); !slices.Equal(prompt, []string{"att_goal"}) || !slices.Equal(letGo, []string{"att_crit"}) {
		t.Errorf("after the criterion's image was removed: the prompt's %v, let go %v", prompt, letGo)
	}
	// The last image removed: none is the prompt's.
	w.must(task, "update_task", `{"goal":"Make it look like the mock, nothing else."}`)
	if prompt, letGo := w.taskImages(task); len(prompt) != 0 || !slices.Equal(letGo, []string{"att_crit", "att_goal"}) {
		t.Errorf("after every image was removed: the prompt's %v, let go %v", prompt, letGo)
	}
}

// update_task refuses an image the task may not show — another task's, one
// a message carried, more than a message may carry — and saves nothing.
func TestTheConductorsTaskUpdateRefusesImagesNotTheTasksToShow(t *testing.T) {
	w := conducting(t)
	b := w.withImages()
	task, other := w.task(), w.task()
	w.upload(b, "att_mine", task, "mine.png", screenshot)
	w.upload(b, "att_theirs", other, "theirs.png", screenshot)
	w.talk(task)
	conductorID, _, _ := w.conductor(task)
	mustExec(t, w.owner, `INSERT INTO directives (id, organization_id, task_id, run_id, text) VALUES ('dir_img', $1, $2, $3, 'see')`,
		w.org, task, conductorID)
	w.upload(b, "att_sent", task, "sent.png", screenshot)
	mustExec(t, w.owner, `UPDATE attachments SET directive_id = 'dir_img', attached_at = now() WHERE id = 'att_sent'`)
	var seven []string
	for i := range 7 {
		id := fmt.Sprintf("att_many%d", i)
		w.upload(b, id, task, id+".png", screenshot)
		seven = append(seven, "![x](attachment:"+id+")")
	}
	// 5 MiB together and one more byte.
	w.uploadSized(b, "att_big1", task, 3<<20)
	w.uploadSized(b, "att_big2", task, 2<<20+1)

	for _, c := range []struct{ goal, want string }{
		{"Mine ![mine.png](attachment:att_mine) and ![theirs.png](attachment:att_theirs).", "image att_theirs is another task's"},
		{"Mine ![mine.png](attachment:att_mine) and ![sent.png](attachment:att_sent).", "image att_sent was sent with a message"},
		{"All of them: " + strings.Join(seven, " "), "a task's text shows at most 6 images"},
		{"Big: ![a](attachment:att_big1) ![b](attachment:att_big2)", "a task's images are at most 5 MiB together"},
	} {
		args, _ := json.Marshal(map[string]any{"goal": c.goal})
		w.refused(task, "update_task", string(args), c.want)
		var goal string
		_ = w.owner.QueryRow(context.Background(), `SELECT goal FROM tasks WHERE id = $1`, task).Scan(&goal)
		if goal != "Say hello" {
			t.Errorf("%s: the goal was saved: %q", c.want, goal)
		}
		if prompt, _ := w.taskImages(task); len(prompt) != 0 {
			t.Errorf("%s: images attached %v", c.want, prompt)
		}
		if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.updated'`, task); n != 0 {
			t.Errorf("%s: %d task.updated recorded", c.want, n)
		}
	}
	if n := w.count(`SELECT count(*) FROM attachments WHERE id = 'att_sent' AND directive_id = 'dir_img' AND NOT for_prompt`); n != 1 {
		t.Error("the message's image was taken from it")
	}
}

// Taking over a delivered task: the first message mid-delivery hands the
// decisions to the conductor. The step running finishes, and the next
// decision is the conductor's: no reviewer until it says so.
func TestTakingOverMidDelivery(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.deliver(task)
	// The workflow alone, until the implementer exists; the syncer has not
	// run it yet.
	for w.phaseRuns(task, "implement") == 0 {
		if _, err := w.runtime.Tick(context.Background(), 10); err != nil {
			t.Fatal(err)
		}
	}
	if w.decider(task) != "policy" {
		t.Fatalf("decider before: %s", w.decider(task))
	}
	if status, out := w.chat(task, "let me steer this one"); status != 201 || out["decider"] != "conductor" {
		t.Fatalf("chat: %d %v", status, out)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.decider_changed'
		AND payload->>'from' = 'policy' AND payload->>'to' = 'conductor'`, task); n != 1 {
		t.Errorf("%d decider changes", n)
	}
	w.until("after implement", func() bool { return w.decisionAt(task) == delivery.PointImplemented })
	if n := w.phaseRuns(task, "review"); n != 0 {
		t.Fatalf("a reviewer started after the take-over")
	}
	w.wokenWith(task, "after implement")
	w.must(task, "decide", `{"action":"next"}`)
	w.until("a review", func() bool { return w.phaseRuns(task, "review") == 1 })
}

// Give decisions to the conductor, from the header's switch, on a delivery
// Deliver started and nobody wrote about: only the owner may; the step
// running keeps running, its end parks for the conductor, and the
// decision's wake starts the one conductor it has (no other start).
func TestGivingTheDecisionsToTheConductorWithNoneYet(t *testing.T) {
	w := conducting(t)
	ana, bo := w.person("Ana"), w.person("Bo")
	task := w.task()
	w.assignOwner(task, ana)
	w.deliver(task)
	for w.phaseRuns(task, "implement") == 0 {
		if _, err := w.runtime.Tick(context.Background(), 10); err != nil {
			t.Fatal(err)
		}
	}
	if status, body := w.callAs(bo, "/internal/tasks/"+task+"/decider", map[string]any{"decider": "conductor"}); status != 403 {
		t.Fatalf("a non-owner's switch: %d %v", status, body)
	}
	if w.decider(task) != "policy" {
		t.Fatalf("a refused switch changed the decider to %s", w.decider(task))
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND role = 'conductor'`, task); n != 0 {
		t.Fatalf("%d conductors before the switch", n)
	}
	if status, body := w.callAs(ana, "/internal/tasks/"+task+"/decider", map[string]any{"decider": "conductor"}); status != 200 || body["decider"] != "conductor" {
		t.Fatalf("the owner's switch: %d %v", status, body)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.decider_changed'
		AND payload->>'from' = 'policy' AND payload->>'to' = 'conductor' AND payload->>'why' = 'a person gave the decisions to the conductor'`, task); n != 1 {
		t.Errorf("%d decider changes recorded", n)
	}
	w.until("after implement", func() bool { return w.decisionAt(task) == delivery.PointImplemented })
	if n := w.phaseRuns(task, "implement"); n != 1 {
		t.Errorf("%d implementers: the switch restarted the step", n)
	}
	if n := w.phaseRuns(task, "review"); n != 0 {
		t.Fatalf("a reviewer started after the switch")
	}
	w.wokenWith(task, "after implement")
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND role = 'conductor'`, task); n != 1 {
		t.Errorf("%d conductors started for the decision", n)
	}
}

// Let it finish quietly: the conductor goes on deciding, quiet. The start
// it waited on goes on at once, its implementer with no conductor turn;
// the conductor decides each later point, and the pull request opens by
// the task's choice with no question. A later message keeps it quiet: it
// was handed back.
func TestLetItFinishQuietly(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.talk(task)
	if status, out := w.call("/internal/tasks/"+task+"/decider", map[string]any{"decider": "policy"}); status != 200 || out["voice"] != "quiet" {
		t.Fatalf("hand back: %d %v", status, out)
	}
	if d, v := w.decider(task), w.voice(task); d != "conductor" || v != "quiet" {
		t.Fatalf("handed back: decider %s voice %q", d, v)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.decider_changed'
		AND payload->>'to' = 'conductor' AND payload->>'voice' = 'quiet'`, task); n != 1 {
		t.Errorf("%d changes to quiet recorded", n)
	}
	w.until("the implementer, with no conductor turn at the start", func() bool { return w.phaseRuns(task, "implement") == 1 })
	w.decidedQuietly(task, "the pull request, the conductor deciding quietly", func() bool { return len(w.gh.Pulls()) == 1 })
	if n := w.count(`SELECT count(*) FROM questions WHERE task_id = $1`, task); n != 0 {
		t.Errorf("%d questions on a delivery finished quietly", n)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = $2
		AND payload->>'point' IN ('start', 'before_pull_request') AND payload->>'kind' IS NULL
		AND occurred_at > (SELECT min(occurred_at) FROM events WHERE task_id = $1 AND event_type = 'task.decider_changed' AND payload->>'voice' = 'quiet')`,
		task, delivery.EvDecisionAwaited); n != 0 {
		t.Errorf("the quiet conductor was asked %d times at the start or the pull request", n)
	}
	if status, out := w.chat(task, "anything left?"); status != 200 || out["decider"] != "conductor" {
		t.Errorf("a later message: %d %v", status, out)
	}
	if v := w.voice(task); v != "quiet" {
		t.Errorf("voice after a later message on a delivery handed back: %q", v)
	}
}

// A merged or closed task's conductor is read-only: Chat does not hand it
// the decisions, and each of its decisions is refused, offering a
// follow-up task instead.
func TestAFinishedTasksConductorIsReadOnly(t *testing.T) {
	for _, end := range []string{"merged", "closed"} {
		t.Run(end, func(t *testing.T) {
			w := conducting(t)
			task, _ := w.delivered()
			w.until("review", func() bool { return w.taskStatus(task) == "review" })
			if end == "merged" {
				w.gh.Merge(1)
			} else {
				w.gh.Close(1)
			}
			w.until("the task to end", func() bool {
				w.sync()
				w.closeGraceOver(task)
				return w.taskStatus(task) == "done" || w.taskStatus(task) == "aborted"
			})
			if status, out := w.chat(task, "please change the greeting"); status != 201 || out["decider"] != "policy" {
				t.Fatalf("chat: %d %v", status, out)
			}
			for _, call := range [][2]string{{"start_phase", `{"phase":"fix"}`}, {"decide", `{"action":"next"}`},
				{"update_task", `{"goal":"A goal long enough to be one."}`}, {"dismiss_finding", `{"id":"fnd_x","reason":"no"}`}} {
				w.refused(task, call[0], call[1], "follow-up task")
			}
			// The world numbers its tasks by hand; the project's counter
			// is what an agent's create_task takes the next from.
			mustExec(t, w.owner, `UPDATE projects SET next_task_number = 100 WHERE id = $1`, w.project)
			w.must(task, "create_task", `{"title":"Change the greeting","goal":"A follow-up asked for in Chat after merge."}`)
			if n := w.count(`SELECT count(*) FROM tasks t JOIN runs r ON r.id = t.created_by_run_id WHERE r.task_id = $1`, task); n != 1 {
				t.Errorf("the follow-up is not linked to the task: %d", n)
			}
		})
	}
}

// The pull request gate: an answer at an older head opens nothing, and
// Draft opens a draft.
func TestThePullRequestGateFollowsTheHead(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.reachGate(task)
	w.must(task, "decide", `{"action":"ask_person"}`)
	w.chat(task, "Open")
	// Another round moves the head.
	w.must(task, "start_phase", `{"phase":"simplify"}`)
	w.finishSimplifierReview(task)
	w.until("before the pull request again", func() bool {
		return w.decisionAt(task) == delivery.PointBeforePR && w.phaseRuns(task, "simplify") == 2
	})
	w.refused(task, "decide", `{"action":"open_pull_request"}`, "earlier head")
	w.must(task, "decide", `{"action":"ask_person"}`)
	w.chat(task, "Show me the diff")
	w.refused(task, "decide", `{"action":"open_pull_request"}`, "not Open or Draft")
	w.must(task, "decide", `{"action":"ask_person"}`)
	w.chat(task, "Draft")
	w.must(task, "decide", `{"action":"open_pull_request"}`)
	w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 })
	if !w.gh.Pulls()[0].Draft {
		t.Error("Draft opened a pull request ready for review")
	}
}

// The pull request's fix rounds bound the conductor's start_phase fix; its
// decide next goes on to Deliver's step, which escalates pr_loop_exhausted
// to the conductor; review rounds and fix attempts do not bound it
// (TestNoReviewRoundBoundRefusesAConductedLoop).
func TestTheBoundsRefuseTheConductor(t *testing.T) {
	t.Run("pull request fix rounds", func(t *testing.T) {
		w := conducting(t)
		task := w.task()
		w.deliver(task)
		setPolicy(w, task, `{"maxPrFixIterations":1}`)
		w.until("review", func() bool { return len(w.gh.Pulls()) == 1 && w.taskStatus(task) == "review" })
		w.chat(task, "I'll take it from here")
		w.gh.Comment(1, "alice", "Please rename the greeting.")
		w.until("feedback to decide on", func() bool { w.sync(); return w.decisionAt(task) == delivery.PointPRFeedback })
		w.wokenWith(task, "pull request feedback")
		w.must(task, "start_phase", `{"phase":"fix"}`)
		w.directFixReviewed(task)
		w.gh.Comment(1, "alice", "And the farewell.")
		w.until("feedback again", func() bool { w.sync(); return w.decisionAt(task) == delivery.PointPRFeedback })
		w.refused(task, "start_phase", `{"phase":"fix"}`, "1 of 1 this review round")
		w.must(task, "decide", `{"action":"wait","note":"asking Márcio first"}`)
		w.until("waiting on the pull request", func() bool { return w.taskStatus(task) == "review" })
	})
	t.Run("the organization's fix rounds per pull request", func(t *testing.T) {
		w := conducting(t)
		mustExec(t, w.owner, `UPDATE forge_credentials SET settings = settings || '{"fixRoundsPerPr":1}' WHERE organization_id = $1`, w.org)
		task := w.task()
		w.deliver(task)
		// The per-review budget is not what stops it: plenty left.
		setPolicy(w, task, `{"maxPrFixIterations":9}`)
		w.until("review", func() bool { return len(w.gh.Pulls()) == 1 && w.taskStatus(task) == "review" })
		w.chat(task, "I'll take it from here")
		w.gh.Comment(1, "alice", "Please rename the greeting.")
		w.until("feedback to decide on", func() bool { w.sync(); return w.decisionAt(task) == delivery.PointPRFeedback })
		w.must(task, "start_phase", `{"phase":"fix"}`)
		w.directFixReviewed(task)
		w.gh.Comment(1, "alice", "And the farewell.")
		w.until("feedback again", func() bool { w.sync(); return w.decisionAt(task) == delivery.PointPRFeedback })
		w.refused(task, "start_phase", `{"phase":"fix"}`, "the organization's bound")
		// decide next is Deliver's step, which escalates at the bound: the
		// conductor holds it, and no fixer is started past the bound.
		w.must(task, "decide", `{"action":"next"}`)
		w.until("pr_loop_exhausted with the conductor", func() bool {
			return w.escalationReason(task) == "pr_loop_exhausted" && w.taskStatus(task) == "running"
		})
		if n := w.fixes(task); n != 1 {
			t.Errorf("%d fixer Runs, want the one within the bound", n)
		}
		w.wokenWith(task, "Escalation: pr loop exhausted")
		// Its retry needs its reason; with one, another fix runs.
		w.refused(task, "decide_escalation", `{"action":"retry","note":" "}`, "needs your reason")
		w.must(task, "decide_escalation", `{"action":"retry","note":"Alice's farewell comment is new and small: one more fix converges."}`)
		w.until("the retried fix", func() bool { w.sync(); return w.fixes(task) == 2 })
		if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.decided'
			AND payload->>'reason' = 'pr_loop_exhausted' AND payload->>'action' = 'retry' AND payload->>'by' = 'conductor'`, task); n != 1 {
			t.Errorf("%d conductor retries recorded, want 1", n)
		}
	})
}

// setPolicy changes the policy of the task's delivery, as a project's
// would have set it at the start.
// directFixReviewed waits for a pull request fix the conductor started to
// reach the pull request, decides its narrow review round on (a conducted
// loop parks after each), and waits until the delivery waits on the pull
// request again.
func (w *world) directFixReviewed(task string) {
	w.t.Helper()
	w.until("the fix's review", func() bool { return w.fixes(task) == 1 && w.decisionAt(task) == delivery.PointReviewed })
	w.must(task, "decide", `{"action":"next"}`)
	// The simplifier runs on the reviewed fix (the default policy's); its
	// commit's review is the conductor's round too.
	w.until("waiting on the pull request again", func() bool {
		if w.decisionAt(task) == delivery.PointReviewed {
			w.must(task, "decide", `{"action":"next"}`)
		}
		s := w.taskStatus(task)
		return w.waitingOnPR(task) && (s == "review" || s == "ready_to_merge")
	})
}

func setPolicy(w *world, task, patch string) {
	mustExec(w.t, w.owner, `UPDATE workflow_runs SET state = jsonb_set(state, '{policy}', state->'policy' || $2::jsonb)
		WHERE task_id = $1`, task, patch)
}

// dismiss_finding: the finding is left as it is, its reason shown, and the
// review round it blocked is clear.
func TestDismissAFinding(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.talk(task)
	w.implemented(task)
	w.must(task, "decide", `{"action":"next"}`)
	w.until("round 1", func() bool { return w.decisionAt(task) == delivery.PointReviewed })
	var id string
	_ = w.owner.QueryRow(context.Background(), `SELECT id FROM review_findings WHERE task_id = $1`, task).Scan(&id)
	// The round's wake reached the conductor before the dismissal: it is in
	// the conversation a replacement's briefing replays.
	w.wokenWith(task, "Review round 1")
	w.refused(task, "dismiss_finding", `{"id":"`+id+`","reason":"  "}`, "say why")
	w.must(task, "dismiss_finding", `{"id":"`+id+`","reason":"FACTORY.md is generated; the record is elsewhere"}`)
	var status, note string
	_ = w.owner.QueryRow(context.Background(), `SELECT status::text, resolution_note FROM review_findings WHERE id = $1`, id).Scan(&status, &note)
	if status != "accepted" || !strings.Contains(note, "FACTORY.md is generated") {
		t.Errorf("the finding is %s: %q", status, note)
	}
	// Who left it so reaches both readers: the findings tool, listed and
	// by id, and a replacement conductor's briefing. A person's acceptance
	// still reads as theirs.
	mustExec(t, w.owner, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, severity, title, status,
			resolution_note)
		SELECT 'fnd_p_'||$1, organization_id, task_id, run_id, category, 'low', 'P', 'accepted', 'fine as it is'
		FROM review_findings WHERE id = $2`, task, id)
	settled := func(out map[string]any) map[string]string {
		got := map[string]string{}
		fs, _ := out["findings"].([]any)
		for _, f := range fs {
			m, _ := f.(map[string]any)
			got[m["id"].(string)], _ = m["settled"].(string)
		}
		return got
	}
	list := settled(w.must(task, "findings", `{}`))
	if !strings.HasPrefix(list[id], "dismissed by the conductor: FACTORY.md is generated") || list["fnd_p_"+task] != "accepted by a person" {
		t.Errorf("the findings list says %v", list)
	}
	byID := w.must(task, "findings", `{"ids":["`+id+`"]}`)
	if s := settled(byID)[id]; !strings.HasPrefix(s, "dismissed by the conductor") || strings.Contains(s, "person") || strings.Contains(s, "fixed") {
		t.Errorf("the finding by id says %q", s)
	}
	if err := w.app.InOrg(context.Background(), w.org, func(tx pgx.Tx) error {
		b, err := delivery.Briefing(context.Background(), tx, task, "run_next", "", "hello")
		if err != nil {
			return err
		}
		for _, l := range strings.Split(b, "\n") {
			switch {
			case strings.Contains(l, id) && !strings.Contains(l, "dismissed by the conductor: FACTORY.md is generated"):
				t.Errorf("the briefing's line: %q", l)
			case strings.Contains(l, "fnd_p_"+task) && !strings.Contains(l, "accepted by a person"):
				t.Errorf("the briefing's line for a person's: %q", l)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// What the policy would do now: the round is clear, on to simplify.
	w.must(task, "decide", `{"action":"next"}`)
	w.until("simplify", func() bool { return w.phaseRuns(task, "simplify") == 1 })
	if n := w.phaseRuns(task, "fix"); n != 0 {
		t.Errorf("a fix ran for a dismissed finding")
	}
}

// An escalation reaches the conductor first, without a person ask; the
// owner may nevertheless override it from the banner.
func TestAnEscalationGoesToAPersonAndWakesTheConductor(t *testing.T) {
	w := conducting(t)
	scripted := w.lux.Decide
	w.lux.Decide = func(spec map[string]any) fakelux.Behaviour {
		if labels, _ := spec["labels"].(map[string]any); labels["dude.phase"] == "implement" {
			return fakelux.Behaviour{Crash: true}
		}
		return scripted(spec)
	}
	task := w.task()
	w.talk(task)
	w.must(task, "start_phase", `{"phase":"implement"}`)
	w.until("the escalation", func() bool { return w.escalationReason(task) == "implement_failed" })
	n := w.wokenWith(task, "Escalation: implement failed")
	w.conductorHeld(task)
	if !strings.Contains(n, "Decide non-person-only actions directly") || !strings.Contains(n, "decide_escalation") {
		t.Errorf("note: %q", n)
	}
	w.refused(task, "decide", `{"action":"next"}`, "decide it with decide_escalation")
	if status, out := w.callAs(w.person("owner"), "/internal/tasks/"+task+"/decide", map[string]string{"action": "stop"}); status != 200 {
		t.Fatalf("the person's decision: %d %v", status, out)
	}
}

// The scripted conductor carries out the tool calls a message names
// ("tool: NAME {json}"), in its first turn and later ones: what the e2e
// suites drive its decisions with.
func TestTheScriptedConductorDecidesWhatItIsTold(t *testing.T) {
	w := conducting(t)
	task := w.task()
	status, out := w.chat(task, "Plan it with me.\ntool: update_task {\"acceptanceCriteria\":[\"it says olá\"]}")
	if status != 201 || out["decider"] != "conductor" {
		t.Fatalf("chat: %d %v", status, out)
	}
	w.until("the criteria written", func() bool {
		return w.count(`SELECT count(*) FROM tasks WHERE id = $1 AND acceptance_criteria = '["it says olá"]'`, task) == 1
	})
	w.until("the start's decision", func() bool { return w.decisionAt(task) == delivery.PointStart })
	w.chat(task, "Go.\ntool: start_phase {\"phase\":\"implement\"}")
	w.until("the implementer", func() bool { return w.phaseRuns(task, "implement") == 1 })
}

// sweep runs the syncer once, as one tick of its loop.
func (w *world) sweep() {
	w.t.Helper()
	if _, err := w.syncer.Sweep(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

// reason records a reason to wake the task's conductor, created at age ago
// by the database's clock.
func (w *world) reason(task, key, line string, age time.Duration) {
	w.t.Helper()
	ctx := context.Background()
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.RecordWakeTx(ctx, tx, w.org, task, "decision", key, line)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	mustExec(w.t, w.owner, `UPDATE conductor_wakes SET created_at = now() - make_interval(secs => $3) WHERE task_id = $1 AND key = $2`,
		task, key, age.Seconds())
}

// Coalesced: reasons arriving within the window are one note, one turn.
// The window slides with the newest: an old first reason and a fresh one
// wait; aged, the latest delivers one note carrying all.
func TestWakesArrivingTogetherAreOneNote(t *testing.T) {
	w := conducting(t)
	w.syncer.WakeWindow = 15 * time.Second
	task := w.task()
	w.talk(task)
	w.reason(task, "test:a", "reason a", time.Minute)
	w.reason(task, "test:b", "reason b", 30*time.Second)
	w.reason(task, "test:c", "reason c", 0)
	for range 3 {
		w.sweep()
	}
	if n := len(w.woken(task)); n != 0 {
		t.Fatalf("woken %d times within the window of the newest reason", n)
	}
	mustExec(t, w.owner, `UPDATE conductor_wakes SET created_at = now() - interval '20 seconds' WHERE task_id = $1 AND key = 'test:c'`, task)
	w.sweep()
	if n := len(w.woken(task)); n != 1 {
		t.Fatalf("%d notes once the newest aged past the window, want 1", n)
	}
	note := w.wokenWith(task, "3 things")
	for _, r := range []string{"reason a", "reason b", "reason c"} {
		if !strings.Contains(note, r) {
			t.Errorf("the note lacks %q: %q", r, note)
		}
	}
	for range 3 {
		w.sweep()
	}
	if n := len(w.woken(task)); n != 1 {
		t.Errorf("%d notes, want 1", n)
	}
	id, _, _ := w.conductor(task)
	if n := w.count(`SELECT count(*) FROM directives WHERE run_id = $1`, id); n != 1 {
		t.Errorf("%d directives for the conductor, want one turn", n)
	}
}

// A conductor mid-turn is not interrupted: the reasons wait for its turn
// to end, then arrive as one note.
func TestAConductorMidTurnHearsItsReasonsAfter(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.talk(task)
	id, _, _ := w.conductor(task)
	mustExec(t, w.owner, `UPDATE runs SET turn_done_at = NULL WHERE id = $1`, id)
	w.reason(task, "test:mid", "while busy", time.Minute)
	for range 3 {
		w.sweep()
	}
	if n := len(w.woken(task)); n != 0 {
		t.Fatalf("woken mid-turn")
	}
	mustExec(t, w.owner, `UPDATE runs SET turn_done_at = now() WHERE id = $1`, id)
	w.sweep()
	if n := len(w.woken(task)); n != 1 {
		t.Fatalf("%d notes once the turn ended, want 1", n)
	}
	w.wokenWith(task, "while busy")
}

// In a conducted world the idle-turn backstop is on: the scripted
// conductor answers dude's decision wake in prose and opens nothing, and is
// woken once for it.
func TestAConductorAnsweringADecisionWakeInProseIsWokenOnceForIt(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.talk(task)
	ctx := context.Background()
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.RecordWakeTx(ctx, tx, w.org, task, "decision", "test:decide", "the decision waiting")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	w.wokenWith(task, "the decision waiting")
	idle := "You ended your turn with nothing that will wake you"
	w.wokenWith(task, idle)
	for range 3 {
		w.pump()
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND kind = $2`, task, delivery.WakeIdleTurn); n != 1 {
		t.Errorf("%d idle_turn wakes, want 1", n)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'conductor.woken'
		AND strpos(payload->>'text', $2) > 0`, task, idle); n != 1 {
		t.Errorf("%d idle_turn notes, want 1", n)
	}
}

// A wake note lux fails before the conductor read it gives its reasons
// back: the next sweep tells the conductor again. A note the conductor
// read is never told twice, even if a failure is reported after.
func TestAFailedWakeNoteIsToldAgain(t *testing.T) {
	// The scripted conductor answers wakes in prose, and this test counts wake notes.
	w := conducting(t, withoutIdleTurnWake)
	task := w.task()
	conductor := w.talk(task)
	w.lux.InputGate = make(chan struct{})
	ctx := context.Background()
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.RecordWakeTx(ctx, tx, w.org, task, "decision", "test:lost", "the note lux lost")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var first string
	w.until("the first note", func() bool {
		_ = w.owner.QueryRow(ctx, `SELECT COALESCE(payload->>'directiveId', '') FROM events WHERE task_id = $1
			AND event_type = 'conductor.woken' ORDER BY cursor LIMIT 1`, task).Scan(&first)
		return first != "" && w.count(`SELECT count(*) FROM directives WHERE id = $1 AND sent_at IS NOT NULL`, first) == 1
	})
	w.lux.FailInput(w.luxRunOf(conductor), first, "the agent stopped before reading it")
	w.until("the note again", func() bool { return len(w.woken(task)) == 2 })
	notes := w.woken(task)
	if !strings.Contains(notes[1], "the note lux lost") {
		t.Errorf("the second note: %q", notes[1])
	}
	close(w.lux.InputGate)
	w.wokenWith(task, "the note lux lost")
	for range 3 {
		w.pump()
	}
	if n := len(w.woken(task)); n != 2 {
		t.Errorf("%d notes, want the failed one and its retelling", n)
	}

	// Read, then reported failed: the read wins, nothing is told again.
	// wokenWith saw lux's read receipt; dude records it as delivered on a
	// later sync of the conductor's records.
	var second string
	_ = w.owner.QueryRow(ctx, `SELECT payload->>'directiveId' FROM events WHERE task_id = $1 AND event_type = 'conductor.woken'
		ORDER BY cursor DESC LIMIT 1`, task).Scan(&second)
	w.until("the second note delivered", func() bool {
		return w.count(`SELECT count(*) FROM directives WHERE id = $1 AND delivered_at IS NOT NULL`, second) == 1
	})
	mustExec(t, w.owner, `UPDATE directives SET failed_at = now() WHERE id = $1 AND delivered_at IS NOT NULL`, second)
	if n := w.count(`SELECT count(*) FROM directives WHERE id = $1 AND delivered_at IS NOT NULL AND failed_at IS NOT NULL`, second); n != 1 {
		t.Fatalf("the read note is not both delivered and failed")
	}
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error { return delivery.RequeueWakesTx(ctx, tx, second) }); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND delivered_at IS NULL`, task); n != 0 {
		t.Errorf("%d reasons pending again after the conductor read their note", n)
	}
	mustExec(t, w.owner, `UPDATE conductor_wakes SET created_at = now() - interval '1 minute' WHERE task_id = $1`, task)
	w.sweep()
	if n := len(w.woken(task)); n != 2 {
		t.Errorf("%d notes after a failure reported for a read one, want 2", n)
	}
}

// A wake note in flight when the task is closed, failed by lux afterwards,
// gives nothing back: the Close settled its reasons, and no conductor is
// started or woken for the closed task.
func TestAWakeNoteFailedAfterTheCloseIsNotToldAgain(t *testing.T) {
	w := conducting(t)
	task := w.task()
	ana := w.ownedBy(task, "Ana")
	conductor := w.talk(task)
	w.lux.InputGate = make(chan struct{})
	t.Cleanup(func() { close(w.lux.InputGate) })
	ctx := context.Background()
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.RecordWakeTx(ctx, tx, w.org, task, "decision", "test:in-flight", "the note in flight")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var note string
	w.until("the note sent", func() bool {
		_ = w.owner.QueryRow(ctx, `SELECT COALESCE(payload->>'directiveId', '') FROM events WHERE task_id = $1
			AND event_type = 'conductor.woken' ORDER BY cursor LIMIT 1`, task).Scan(&note)
		return note != "" && w.count(`SELECT count(*) FROM directives WHERE id = $1 AND sent_at IS NOT NULL`, note) == 1
	})
	if status, body := w.callAs(ana, "/internal/tasks/"+task+"/close", map[string]any{"resolution": "wont_do"}); status != 200 {
		t.Fatalf("close: %d %v", status, body)
	}
	w.lux.FailInput(w.luxRunOf(conductor), note, "the agent stopped before reading it")
	w.until("the note's failure recorded", func() bool {
		return w.count(`SELECT count(*) FROM directives WHERE id = $1 AND failed_at IS NOT NULL`, note) == 1
	})
	mustExec(t, w.owner, `UPDATE conductor_wakes SET created_at = now() - interval '1 minute' WHERE task_id = $1`, task)
	for range 3 {
		w.sweep()
		w.pump()
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND delivered_at IS NULL`, task); n != 0 {
		t.Errorf("%d reasons pending again on the closed task", n)
	}
	if got := w.conductorRuns(task); len(got) != 1 {
		t.Errorf("conductors %v on the closed task, want only %s", got, conductor)
	}
	if n := len(w.woken(task)); n != 1 {
		t.Errorf("%d notes, want only the one in flight at the Close", n)
	}
}

// noteInFlight records a reason on a talked-through task and waits for its
// wake note to be sent to the conductor, held by lux's InputGate: the
// note's directive.
func (w *world) noteInFlight(task, line string) string {
	w.t.Helper()
	w.lux.InputGate = make(chan struct{})
	w.t.Cleanup(func() { close(w.lux.InputGate) })
	ctx := context.Background()
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.RecordWakeTx(ctx, tx, w.org, task, "decision", "test:in-flight", line)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	var note string
	w.until("the note sent", func() bool {
		_ = w.owner.QueryRow(ctx, `SELECT COALESCE(payload->>'directiveId', '') FROM events WHERE task_id = $1
			AND event_type = 'conductor.woken' ORDER BY cursor LIMIT 1`, task).Scan(&note)
		return note != "" && w.count(`SELECT count(*) FROM directives WHERE id = $1 AND sent_at IS NOT NULL`, note) == 1
	})
	return note
}

// A wake note in flight at the Close, failed by lux after the task was
// reopened, gives nothing back either: the Close ended its reasons, and the
// reopened task is briefed afresh on its next delivery.
func TestAWakeNoteFailedAfterTheReopenIsNotToldAgain(t *testing.T) {
	w := conducting(t)
	task := w.task()
	ana := w.ownedBy(task, "Ana")
	conductor := w.talk(task)
	note := w.noteInFlight(task, "the note in flight")
	if status, body := w.callAs(ana, "/internal/tasks/"+task+"/close", map[string]any{"resolution": "wont_do"}); status != 200 {
		t.Fatalf("close: %d %v", status, body)
	}
	if status, body := w.callAs(ana, "/internal/tasks/"+task+"/reopen", map[string]any{}); status != 200 {
		t.Fatalf("reopen: %d %v", status, body)
	}
	w.lux.FailInput(w.luxRunOf(conductor), note, "the agent stopped before reading it")
	w.until("the note's failure recorded", func() bool {
		return w.count(`SELECT count(*) FROM directives WHERE id = $1 AND failed_at IS NOT NULL`, note) == 1
	})
	mustExec(t, w.owner, `UPDATE conductor_wakes SET created_at = now() - interval '1 minute' WHERE task_id = $1`, task)
	for range 3 {
		w.sweep()
		w.pump()
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND delivered_at IS NULL`, task); n != 0 {
		t.Errorf("%d reasons pending again on the reopened task", n)
	}
	if got := w.conductorRuns(task); len(got) != 1 {
		t.Errorf("conductors %v on the reopened task, want only %s", got, conductor)
	}
	if n := len(w.woken(task)); n != 1 {
		t.Errorf("%d notes, want only the one in flight at the Close", n)
	}
}

// Stop and start over handed to Deliver with a wake note in flight: the
// stopped conductor's unread note is failed by the stop itself, and its
// reasons stay attempt 1's. No conductor is started with them: attempt 2
// is its conductor's, quietly (policy on the wire), whose first turn is
// its own decision's, not attempt 1's reasons. Attempt 2's implementer
// works on, so it has no decision of its own: a conductor started, a
// reason pending or a note told after the start over could only be attempt
// 1's.
func TestAWakeNoteFailedByStartingOverIsNotToldAgain(t *testing.T) {
	w := conducting(t)
	w.onModel("implementer", fakeagent.HangModel)
	task := w.task()
	ana := w.ownedBy(task, "Ana")
	conductor := w.talk(task)
	note := w.noteInFlight(task, "the note in flight")
	if out := w.stop(ana, task, map[string]any{"andRestart": true, "decider": "policy"}); out["attempt"] != float64(2) || out["decider"] != "policy" {
		t.Fatalf("stop and start over answered %v", out)
	}
	w.until("the unread note failed by the stop", func() bool {
		return w.count(`SELECT count(*) FROM directives WHERE id = $1 AND failed_at IS NOT NULL`, note) == 1
	})
	w.until("attempt 2's implementer at work", func() bool {
		return w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND attempt = 2 AND phase = 'implement'
			AND status = 'running' AND lux_state = 'running'`, task) == 1
	})
	mustExec(t, w.owner, `UPDATE conductor_wakes SET created_at = now() - interval '1 minute' WHERE task_id = $1`, task)
	for range 3 {
		w.sweep()
		w.pump()
	}
	if n := w.count(`SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND delivered_at IS NULL`, task); n != 0 {
		t.Errorf("%d of attempt 1's reasons pending again after the start over", n)
	}
	if got := w.conductorRuns(task); len(got) != 1 {
		t.Errorf("conductors %v after starting over to Deliver, want only attempt 1's %s", got, conductor)
	}
	if n := len(w.woken(task)); n != 1 {
		t.Errorf("%d notes, want only the one in flight at the stop", n)
	}
	// Policy on the wire, for a delivery whose person never accepted
	// Deliver's defaults, is a quiet conductor: every delivery has one.
	if d := w.str(`SELECT COALESCE(state->>'decider', 'policy') || '/' || COALESCE(state->>'voice', '') FROM workflow_runs
		WHERE task_id = $1 ORDER BY created_at DESC LIMIT 1`, task); d != "conductor/quiet" {
		t.Errorf("attempt 2 is decided by %s, want its conductor, quietly", d)
	}
}

// A conductor lux ended for good mid-turn, with no turn end seen,
// does not hold the task's live slot against a decision's note: its
// replacement is started with the note, no person's message needed.
func TestAWakeReplacesAConductorWhoseContainerStopped(t *testing.T) {
	w := conducting(t)
	task := w.task()
	first := w.talk(task)
	mustExec(t, w.owner, `UPDATE runs SET turn_done_at = NULL, lux_state = 'terminated' WHERE id = $1`, first)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.RecordWakeTx(ctx, tx, w.org, task, "decision", "test:stopped", "decide after the stop")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// One sweep's transaction, read before any other: the one that ends the
	// stopped conductor must start its replacement with the note itself. A
	// later sweep would also start one, and hide a sweep that kept the ended
	// conductor as its recipient.
	mustExec(t, w.owner, `UPDATE conductor_wakes SET created_at = now() - interval '1 minute' WHERE task_id = $1`, task)
	var woke string
	if err := w.app.InOrg(ctx, w.org, func(tx pgx.Tx) error {
		if err := delivery.LockChat(ctx, tx, task); err != nil {
			return err
		}
		var err error
		woke, err = delivery.WakeConductorTx(ctx, tx, w.org, task, 15)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var replacement string
	if err := w.owner.QueryRow(ctx, `SELECT id FROM runs WHERE task_id = $1 AND role = 'conductor' AND id <> $2
		AND status IN ('pending', 'scheduled', 'starting', 'running', 'paused')`, task, first).Scan(&replacement); err != nil {
		t.Fatalf("no live replacement right after the sweep that ended the stopped conductor: %v", err)
	}
	if woke != replacement {
		t.Errorf("the sweep woke %q, want its replacement %q (the stopped conductor was %q)", woke, replacement, first)
	}
	w.wokenWith(task, "decide after the stop")
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'chat.message'`, task); n != 1 {
		t.Errorf("%d chat messages: the replacement needed a person", n)
	}
}

// A conductor replaced after its call was authenticated, before the tool
// ran, cannot take its successor's decision: its call is refused, and the
// decision waits for the new one.
func TestASupersededConductorDecidesNothing(t *testing.T) {
	w := conducting(t)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	tools := httptest.NewServer((&agenttools.Server{DB: w.app, Log: w.log, BeforeCall: func(tool string) {
		if tool == "start_phase" {
			once.Do(func() { close(paused); <-resume })
		}
	}}).Handler())
	t.Cleanup(tools.Close)
	w.syncer.Agent.ToolsURL = tools.URL
	task := w.task()
	w.talk(task)
	oldSpec := w.conductorSpecOf(task)
	first, _, _ := w.conductor(task)
	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		status, body := w.callTool(tools.URL, oldSpec, "start_phase", `{"phase":"implement"}`)
		done <- result{status, body}
	}()
	<-paused
	// Meanwhile its container stops, and the next message replaces it.
	mustExec(t, w.owner, `UPDATE runs SET lux_state = 'terminated' WHERE id = $1`, first)
	if status, out := w.chat(task, "are you there?"); status != 201 {
		t.Fatalf("chat: %d %v", status, out)
	}
	if second, _, _ := w.conductor(task); second == first {
		t.Fatal("no replacement conductor")
	}
	close(resume)
	r := <-done
	if r.status != 422 || !strings.Contains(r.body, "no longer this task's conductor") {
		t.Fatalf("the replaced conductor's call: %d %s", r.status, r.body)
	}
	for range 3 {
		w.pump()
	}
	if w.decisionAt(task) != delivery.PointStart || w.phaseRuns(task, "implement") != 0 {
		t.Errorf("the replaced conductor took the decision")
	}
}

// A take-over that commits while a step's mechanics run, between the
// step's claim and its transition: the decision that step reaches is the
// conductor's, not the policy's it read when it was claimed.
func TestATakeOverWhileAStepRunsTakesItsDecision(t *testing.T) {
	for _, c := range []struct{ step, point, nextPhase string }{
		{"awaitImplement", delivery.PointImplemented, "review"},
		{"awaitReview", delivery.PointReviewed, "fix"},
		{"awaitFix", delivery.PointFixed, "review"},
		{"test", delivery.PointBeforePR, ""},
		{"awaitPullRequest", delivery.PointPRFeedback, "fix"},
	} {
		t.Run(c.step, func(t *testing.T) {
			w := conducting(t)
			task := w.task()
			var once sync.Once
			def := delivery.Workflow(&delivery.Store{DB: w.app}, forge.Resolver{DB: w.app})
			def.BeforeCommit = func(_, step, next string) {
				if step == c.step && next != step {
					once.Do(func() {
						if status, out := w.chat(task, "I'll take it from here"); status != 201 || out["decider"] != "conductor" {
							t.Errorf("chat: %d %v", status, out)
						}
					})
				}
			}
			w.runtime.Register(def)
			w.deliver(task)
			before := 0
			if c.step == "awaitPullRequest" {
				// The feedback arrives on the open pull request; its fixes
				// before are the review loop's.
				w.until("review", func() bool { return len(w.gh.Pulls()) == 1 && w.taskStatus(task) == "review" })
				before = w.phaseRuns(task, c.nextPhase)
				w.gh.Comment(1, "alice", "Please rename the greeting.")
				w.until(c.point, func() bool { w.sync(); return w.decisionAt(task) == c.point })
			} else if c.nextPhase != "" {
				w.until("the step", func() bool { return w.decider(task) == "conductor" })
				before = w.phaseRuns(task, c.nextPhase)
			}
			w.until(c.point, func() bool { return w.decisionAt(task) == c.point })
			for range 3 {
				w.pump()
			}
			if c.nextPhase != "" && w.phaseRuns(task, c.nextPhase) != before {
				t.Errorf("a %s Run started without the conductor's decision", c.nextPhase)
			}
			if c.step != "awaitPullRequest" && len(w.gh.Pulls()) != 0 {
				t.Errorf("a pull request opened without the conductor's decision")
			}
			w.wokenWith(task, "Decision waiting")
		})
	}
}

// stepTo advances the task's delivery one workflow step at a time, the
// syncer running between, until it is about to run step.
func (w *world) stepTo(task, step string) {
	w.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var at string
		_ = w.owner.QueryRow(ctx, `SELECT step FROM workflow_runs WHERE task_id = $1`, task).Scan(&at)
		if at == step {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the delivery never reached %s (at %s)\n%s", step, at, w.describeRuns())
		}
		if _, err := w.runtime.Tick(ctx, 1); err != nil {
			w.t.Fatal(err)
		}
		if _, err := w.syncer.Sweep(ctx); err != nil {
			w.t.Fatal(err)
		}
		if _, err := phases.NotifyFinished(ctx, w.app, func(ctx context.Context, org, wf, runID, status, key string) error {
			return w.runtime.Signal(ctx, org, wf, delivery.SignalPhaseFinished, map[string]string{"runId": runID, "status": status}, key)
		}); err != nil {
			w.t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The pull request gate holds at the opening itself: a policy delivery
// that chose to open, taken over before it did, parks at the gate and
// asks; Draft carries to the opening.
func TestATakeOverBeforeTheOpeningAsksFirst(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.deliver(task)
	w.stepTo(task, "openPullRequest")
	if status, out := w.chat(task, "hold on before it opens"); status != 201 || out["decider"] != "conductor" {
		t.Fatalf("chat: %d %v", status, out)
	}
	w.until("the gate", func() bool { return w.decisionAt(task) == delivery.PointBeforePR })
	if n := len(w.gh.Pulls()); n != 0 {
		t.Fatalf("%d pull requests opened after the take-over", n)
	}
	w.refused(task, "decide", `{"action":"open_pull_request"}`, "has not been asked")
	w.must(task, "decide", `{"action":"ask_person"}`)
	w.chat(task, "Draft")
	w.must(task, "decide", `{"action":"open_pull_request"}`)
	w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 })
	if !w.gh.Pulls()[0].Draft {
		t.Error("Draft opened a pull request ready for review")
	}
}

// Let Deliver finish it at the gate: refused while the person has not
// answered Open or Draft, unless they confirm Deliver opens it now.
func TestHandingBackAtTheGateNeedsTheOpening(t *testing.T) {
	w := conducting(t)
	task := w.task()
	w.reachGate(task)
	if status, out := w.handBack(task, map[string]any{"decider": "policy"}); status != 409 || !gateRefused(out) {
		t.Fatalf("hand-back with the gate unasked: %d %v", status, out)
	}
	w.must(task, "decide", `{"action":"ask_person"}`)
	w.chat(task, "Show me the diff")
	if status, out := w.handBack(task, map[string]any{"decider": "policy"}); status != 409 || !gateRefused(out) {
		t.Fatalf("hand-back after Show me the diff: %d %v", status, out)
	}
	for range 3 {
		w.pump()
	}
	if w.decider(task) != "conductor" || len(w.gh.Pulls()) != 0 {
		t.Fatalf("a refused hand-back changed the delivery: decider %s, %d pull requests", w.decider(task), len(w.gh.Pulls()))
	}
	if status, out := w.handBack(task, map[string]any{"decider": "policy", "openPullRequest": true}); status != 200 {
		t.Fatalf("confirmed hand-back: %d %v", status, out)
	}
	w.until("the pull request", func() bool { return len(w.gh.Pulls()) == 1 })
}
