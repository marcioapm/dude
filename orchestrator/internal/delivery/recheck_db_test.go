package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// recheckWorld is ABS-49's shape: a conducted delivery parked at decide on
// a checks_unverified discharge escalation its conductor (run_cond1) holds,
// raised raisedAgo before now, and the qa_browser child run_qa the
// conductor started to re-check it, running. The real runtime ticks decide.
type recheckWorld struct {
	goldenWorld
	t   *testing.T
	ctx context.Context
	rt  *workflow.Runtime
	ref RunRef
}

func newRecheckWorld(t *testing.T, raisedAgo time.Duration) *recheckWorld {
	w := &recheckWorld{goldenWorld: newGoldenWorld(t), t: t, ctx: context.Background()}
	w.exec(t, `INSERT INTO runs (id,organization_id,project_id,task_id,attempt,status,role,kind)
		VALUES ('run_cond1',$1,'prj_g','wi_g',1,'running','conductor','agent')`)
	w.exec(t, `INSERT INTO runs (id,organization_id,project_id,task_id,attempt,status,phase,role,kind,ended_at)
		VALUES ('run_impl',$1,'prj_g','wi_g',1,'completed','implement','implementer','agent',now() - interval '1 hour')`)
	w.child("run_qa", "run_cond1")
	w.raise(time.Now().UTC().Add(-raisedAgo))
	w.rt = workflow.New(w.app, "recheck-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.rt.Register(Workflow(&Store{DB: w.app}, nil))
	w.ref = RunRef{Org: w.org, ProjectID: "prj_g", TaskID: "wi_g", RunID: "run_cond1"}
	return w
}

// child inserts a running qa_browser Run of conductor (NULL: started by no
// conductor).
func (w *recheckWorld) child(id string, conductor any) {
	w.exec(w.t, `INSERT INTO runs (id,organization_id,project_id,task_id,attempt,status,phase,role,kind,conductor_run_id)
		VALUES ($2,$1,'prj_g','wi_g',1,'running','test','qa_browser','agent',$3)`, id, conductor)
}

// raise parks the delivery at decide on the escalation, raised at.
func (w *recheckWorld) raise(at time.Time) {
	st := &State{TaskID: "wi_g", ProjectID: "prj_g", Attempt: 1, Decider: DeciderConductor, Escalation: &Escalation{
		Reason: ReasonChecksUnverified, Holder: HolderConductor, RaisedAt: &at, At: "awaitPullRequest",
		Detail: map[string]any{"discharge": true, "runId": "run_impl", "commands": []string{"browser check"}, "message": "stale evidence"}}}
	st.Escalation.Offered = st.Escalation.Actions()
	raw, _ := json.Marshal(st)
	w.exec(w.t, `DELETE FROM workflow_runs WHERE id = 'wfr_g'`)
	w.delivery(w.t, "decide", string(raw))
	w.exec(w.t, `UPDATE workflow_runs SET awaiting_signals = '["human.decision"]', wake_at = $2 WHERE id = 'wfr_g' AND organization_id = $1`, at.Add(ConductorAnswerWait))
}

// waitFor is the conductor's wait_for through OpenConductorWaitTx.
func (w *recheckWorld) waitFor(key string, linked bool, deadline string, runs ...string) (WaitOpened, error) {
	var out WaitOpened
	ask := WaitAsk{Deadline: deadline, CallKey: key, Escalation: linked}
	if len(runs) > 0 {
		ask.Conditions = []WaitCondition{{RunsEnded: runs}}
	}
	err := w.app.InOrg(w.ctx, w.org, func(tx pgx.Tx) (err error) {
		out, err = OpenConductorWaitTx(w.ctx, tx, w.ref, ask)
		return err
	})
	return out, err
}

func (w *recheckWorld) mustWait(key string, linked bool, deadline string, runs ...string) string {
	w.t.Helper()
	out, err := w.waitFor(key, linked, deadline, runs...)
	if err != nil || out.WaitID == "" {
		w.t.Fatalf("wait_for: %+v %v", out, err)
	}
	return out.WaitID
}

// sweep evaluates the wait as the syncer's evaluateWaits does.
func (w *recheckWorld) sweep(id string) bool {
	w.t.Helper()
	var ended bool
	if err := w.app.InOrg(w.ctx, w.org, func(tx pgx.Tx) (err error) {
		ended, err = EvaluateWaitTx(w.ctx, tx, w.org, "wi_g", id)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return ended
}

// due says whether decide's wake has come.
func (w *recheckWorld) due() bool {
	w.t.Helper()
	var due bool
	if err := w.owner.QueryRow(w.ctx, `SELECT COALESCE(wake_at <= now(), false) FROM workflow_runs WHERE id = 'wfr_g'`).Scan(&due); err != nil {
		w.t.Fatal(err)
	}
	return due
}

// tick wakes decide now and runs it through the runtime; then reads whether
// the escalation went to the person: held by them, the task awaiting input,
// and how many escalation question.asked there are. Its wake after.
func (w *recheckWorld) tick() (handed bool, asked int, wake *time.Time) {
	w.t.Helper()
	w.exec(w.t, `UPDATE workflow_runs SET wake_at = now() WHERE id = 'wfr_g' AND status = 'waiting'`)
	if _, err := w.rt.Tick(w.ctx, 1); err != nil {
		w.t.Fatal(err)
	}
	var holder, status string
	if err := w.owner.QueryRow(w.ctx, `SELECT COALESCE(state->'escalation'->>'holder', ''), wake_at,
		(SELECT status::text FROM tasks WHERE id = 'wi_g'),
		(SELECT count(*) FROM events WHERE task_id = 'wi_g' AND event_type = 'question.asked')
		FROM workflow_runs WHERE id = 'wfr_g'`).Scan(&holder, &wake, &status, &asked); err != nil {
		w.t.Fatal(err)
	}
	handed = holder == HolderPerson && status == "awaiting_input"
	if !handed && asked != 0 {
		w.t.Fatalf("half a handover: holder %q, task %s, %d asks", holder, status, asked)
	}
	return handed, asked, wake
}

func (w *recheckWorld) mustHold(why string) *time.Time {
	w.t.Helper()
	handed, _, wake := w.tick()
	if handed {
		w.t.Fatalf("%s: handed to the person", why)
	}
	if wake == nil {
		w.t.Fatalf("%s: held with no wake", why)
	}
	return wake
}

func (w *recheckWorld) mustHandOver(why string) {
	w.t.Helper()
	handed, asked, _ := w.tick()
	if !handed || asked != 1 {
		w.t.Fatalf("%s: handed %v, %d asks; want one handover", why, handed, asked)
	}
	// Once: a later wake asks nothing more.
	if _, asked, _ := w.tick(); asked != 1 {
		w.t.Fatalf("%s: %d asks after another wake", why, asked)
	}
}

// 1. ABS-49: past the 10-minute answer wait, a linked wait on the running
// re-check keeps the escalation with the conductor, decide looking again
// within holdRecheck. A retried call is the same wait.
func TestALinkedReCheckHoldsTheEscalationPastTheAnswerWait(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	id := w.mustWait("tool:c1", true, "4h", "run_qa")
	if again := w.mustWait("tool:c1", true, "4h", "run_qa"); again != id {
		t.Fatalf("a retried call opened %s, want %s", again, id)
	}
	before := time.Now()
	wake := w.mustHold("re-check running")
	if wake.Before(before) || wake.After(time.Now().Add(holdRecheck+time.Second)) {
		t.Fatalf("looked at again at %v, want within %s", wake, holdRecheck)
	}
	var task string
	if err := w.owner.QueryRow(w.ctx, `SELECT status::text FROM tasks WHERE id = 'wi_g'`).Scan(&task); err != nil || task == "awaiting_input" {
		t.Fatalf("task %s %v", task, err)
	}
}

// 2. The re-check ends: the sweep holds the wait, which wakes decide at once
// and the conductor (a wait wake). Silent RecheckAnswerWait after the end,
// it goes to the person once.
func TestTheConductorHasFifteenMinutesAfterTheReCheckEnds(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	id := w.mustWait("tool:c1", true, "4h", "run_qa")
	w.exec(t, `UPDATE workflow_runs SET wake_at = now() + interval '1 hour' WHERE id = 'wfr_g'`)
	w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '14 minutes' WHERE id = 'run_qa'`)
	if !w.sweep(id) {
		t.Fatal("the wait did not hold on the re-check's end")
	}
	if !w.due() {
		t.Fatal("decide not woken when the linked wait ended")
	}
	var woken int
	if err := w.owner.QueryRow(w.ctx, `SELECT count(*) FROM conductor_wakes WHERE task_id = 'wi_g' AND key = 'wait:' || $1`, id).Scan(&woken); err != nil || woken != 1 {
		t.Fatalf("the conductor's wait wake: %d %v", woken, err)
	}
	// 14 minutes after the end: within the 15, past the 10.
	w.mustHold("within the answer window")
	w.exec(t, `UPDATE runs SET ended_at = now() - interval '15 minutes 1 second' WHERE id = 'run_qa'`)
	w.mustHandOver("silent past the answer window")
}

// 2b/10. A person decides while the re-check runs or within its window: the
// escalation is settled, and no later wake hands it over.
func TestAPersonDecidesWhileTheReCheckHolds(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(map[bool]string{false: "running", true: "in the window"}[ended], func(t *testing.T) {
			w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
			id := w.mustWait("tool:c1", true, "4h", "run_qa")
			if ended {
				w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '5 minutes' WHERE id = 'run_qa'`)
				w.sweep(id)
			}
			w.mustHold("before the decision")
			if err := w.app.InOrg(w.ctx, w.org, func(tx pgx.Tx) error {
				return DecideEscalationTx(w.ctx, tx, w.org, "wi_g", EscalationDecision{Action: ActionWaive,
					Note: "The browser check is covered by the staging smoke run.", ActorType: "person", ActorID: "per_ana", Person: "per_ana"})
			}); err != nil {
				t.Fatal(err)
			}
			w.exec(t, `UPDATE runs SET ended_at = now() - interval '1 day' WHERE id = 'run_qa' AND ended_at IS NOT NULL`)
			for range 2 {
				if _, err := w.rt.Tick(w.ctx, 1); err != nil {
					t.Fatal(err)
				}
			}
			var asked int
			var open bool
			if err := w.owner.QueryRow(w.ctx, `SELECT (SELECT count(*) FROM events WHERE task_id = 'wi_g' AND event_type = 'question.asked'),
				state->'escalation' IS NOT NULL AND NOT state->'escalation' ? 'decided' FROM workflow_runs WHERE id = 'wfr_g'`).Scan(&asked, &open); err != nil {
				t.Fatal(err)
			}
			if asked != 0 || open {
				t.Fatalf("after the person's waiver: %d asks, escalation open %v", asked, open)
			}
		})
	}
}

// 3. The re-check ended and no sweep has seen it yet: the window counts from
// the Run's end in runs, so decide neither pages at once nor gives more.
func TestAReCheckEndedBeforeTheSweepStillGetsItsWindow(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.mustWait("tool:c1", true, "4h", "run_qa")
	w.exec(t, `UPDATE runs SET status = 'failed', ended_at = now() - interval '2 minutes' WHERE id = 'run_qa'`)
	before := time.Now()
	wake := w.mustHold("ended, the wait still open")
	if wake.Before(before) {
		t.Fatalf("wake %v in the past", wake)
	}
	w.exec(t, `UPDATE runs SET ended_at = now() - interval '16 minutes' WHERE id = 'run_qa'`)
	w.mustHandOver("ended 16 minutes ago, unswept")
}

// 3b. m5: a re-check ended with no ended_at counts from its linked wait's
// end (or opening while open), never from now: a forced NULL does not keep
// the window open for ever.
func TestAReCheckEndedWithNoEndTimeCountsFromItsWait(t *testing.T) {
	for _, swept := range []bool{true, false} {
		t.Run(map[bool]string{true: "wait held", false: "wait open"}[swept], func(t *testing.T) {
			w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
			id := w.mustWait("tool:c1", true, "4h", "run_qa")
			w.exec(t, `UPDATE runs SET status = 'completed', ended_at = NULL WHERE id = 'run_qa'`)
			if swept && !w.sweep(id) {
				t.Fatal("the wait did not hold on the re-check's end")
			}
			// created, ended: how long ago the wait opened and ended (ended
			// is ignored while it is open).
			back := func(created, ended string) {
				w.exec(t, `UPDATE conductor_waits SET created_at = now() - $3::interval,
					ended_at = CASE WHEN ended_at IS NULL THEN NULL ELSE now() - $4::interval END WHERE id = $2 AND organization_id = $1`, id, created, ended)
			}
			if swept {
				// I2: opened 30 minutes ago, ended 5: the window counts
				// from the end, not the opening.
				back("30 minutes", "5 minutes")
				w.mustHold("5 minutes after the wait's end, 30 after its opening")
				back("30 minutes", "16 minutes")
			} else {
				back("5 minutes", "5 minutes")
				w.mustHold("5 minutes after the wait opened")
				back("16 minutes", "16 minutes")
			}
			w.mustHandOver("16 minutes after, its end time still NULL")
		})
	}
}

func TestEndedOrFallsBackNeverToNow(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	fb := at.Add(-time.Hour)
	if got := (currentRun{status: "completed", ended: &at}).endedOr(fb); !got.Equal(at) {
		t.Fatalf("recorded end: %v", got)
	}
	if got := (currentRun{status: "completed"}).endedOr(fb); !got.Equal(fb) {
		t.Fatalf("NULL end: %v, want the fallback %v", got, fb)
	}
}

// 4. Only a linked wait holds, and only by the Runs it names.
func TestOnlyTheLinkedWaitsOwnRunsHold(t *testing.T) {
	t.Run("unlinked", func(t *testing.T) {
		w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
		w.mustWait("tool:c1", false, "4h", "run_qa")
		w.mustHandOver("a wait without escalation on a running child")
	})
	t.Run("another child", func(t *testing.T) {
		w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
		w.child("run_other", "run_cond1")
		w.mustWait("tool:c1", true, "4h", "run_qa")
		w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '16 minutes' WHERE id = 'run_qa'`)
		w.mustHandOver("the named re-check over, another child running")
	})
}

// 5. A new wait_for without the link replaces the linked one: decide is
// woken, and past the answer wait hands over at once.
func TestAnUnlinkedWaitEndsTheHold(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.mustWait("tool:c1", true, "4h", "run_qa")
	w.mustHold("linked")
	w.exec(t, `UPDATE workflow_runs SET wake_at = now() + interval '1 hour' WHERE id = 'wfr_g'`)
	w.mustWait("tool:c2", false, "30m")
	if !w.due() {
		t.Fatal("decide not woken when the linked wait was replaced")
	}
	w.mustHandOver("replaced by an unlinked wait")
}

// 5b. The linked wait reached its deadline with the re-check still running:
// the hold is over, and a re-check that ends after it earns no window.
func TestALinkedWaitsDeadlineEndsTheHold(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	id := w.mustWait("tool:c1", true, "4h", "run_qa")
	w.exec(t, `UPDATE conductor_waits SET deadline_at = now() - interval '1 second' WHERE task_id = 'wi_g'`)
	w.exec(t, `UPDATE workflow_runs SET wake_at = now() + interval '1 hour' WHERE id = 'wfr_g'`)
	if !w.sweep(id) {
		t.Fatal("the wait did not end at its deadline")
	}
	if !w.due() {
		t.Fatal("decide not woken when the linked wait reached its deadline")
	}
	w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() WHERE id = 'run_qa'`)
	w.mustHandOver("the linked wait's deadline passed")
}

// 5c. m1: the open linked wait is the one read, even when a wait it
// replaced was created after it (clocks across transactions overlap).
func TestTheOpenLinkedWaitIsNotShadowedByAnOlderOne(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	old := w.mustWait("tool:c1", true, "4h", "run_qa")
	open := w.mustWait("tool:c2", true, "4h", "run_qa")
	w.exec(t, `UPDATE conductor_waits SET created_at = (SELECT created_at FROM conductor_waits WHERE id = $2) - interval '1 second'
		WHERE id = $3 AND organization_id = $1`, old, open)
	w.mustHold("the open linked wait, created before the one it replaced")
}

// 5d. F1: the 15 minutes are the conductor's to keep. Once the linked wait
// ended as held, an unlinked wait (a timer, CI) opened inside the window
// leaves it standing: no handover before end+15m, one after.
func TestAnUnlinkedWaitAfterTheReCheckEndedKeepsTheWindow(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	id := w.mustWait("tool:c1", true, "4h", "run_qa")
	w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '5 minutes' WHERE id = 'run_qa'`)
	if !w.sweep(id) {
		t.Fatal("the wait did not hold on the re-check's end")
	}
	w.mustWait("tool:c2", false, "30m")
	var open, endedBy string
	if err := w.owner.QueryRow(w.ctx, `SELECT (SELECT id FROM conductor_waits WHERE task_id = 'wi_g' AND ended_at IS NULL),
		(SELECT ended_by FROM conductor_waits WHERE id = $1)`, id).Scan(&open, &endedBy); err != nil || open == id || endedBy != WaitHeld {
		t.Fatalf("an unlinked wait open, the linked one held: open %s, linked ended %q %v", open, endedBy, err)
	}
	w.mustHold("an unlinked wait inside the window")
	w.exec(t, `UPDATE runs SET ended_at = now() - interval '14 minutes 50 seconds' WHERE id = 'run_qa'`)
	w.mustHold("just inside the window")
	w.exec(t, `UPDATE runs SET ended_at = now() - interval '15 minutes 1 second' WHERE id = 'run_qa'`)
	w.mustHandOver("past the window, the unlinked wait still open")
}

// 5e. A newer linked wait supersedes an older one that ended as held: the
// new one's Runs decide, not the old window.
func TestANewerLinkedWaitSupersedesAnOlderHeldOne(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	id := w.mustWait("tool:c1", true, "4h", "run_qa")
	w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '5 minutes' WHERE id = 'run_qa'`)
	if !w.sweep(id) {
		t.Fatal("the older wait did not hold on its re-check's end")
	}
	w.child("run_qa2", "run_cond1")
	newer := w.mustWait("tool:c2", true, "4h", "run_qa2")
	w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '16 minutes' WHERE id = 'run_qa2'`)
	if !w.sweep(newer) {
		t.Fatal("the newer wait did not hold on its re-check's end")
	}
	// Both ended as held: only recency tells them apart. The older one's
	// window (5 minutes in) would hold; the newer one's is over.
	var held int
	if err := w.owner.QueryRow(w.ctx, `SELECT count(*) FROM conductor_waits WHERE task_id = 'wi_g' AND ended_by = $1`, WaitHeld).Scan(&held); err != nil || held != 2 {
		t.Fatalf("%d waits ended as held %v, want 2", held, err)
	}
	w.mustHandOver("the newer linked wait's re-check ended 16 minutes ago")
}

// 6. A link is to one escalation: re-raised (another raisedAt), the old
// wait holds nothing.
func TestALinkHoldsNoOtherEscalation(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.mustWait("tool:c1", true, "4h", "run_qa")
	w.raise(time.Now().UTC().Add(-ConductorAnswerWait - 2*time.Minute))
	w.mustHandOver("re-raised")
}

// 7. A re-check that never ends holds at most WaitMaxDeadline from the raise.
func TestAReCheckHoldsAtMostADay(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.mustWait("tool:c1", true, "4h", "run_qa")
	wfState := func(at time.Time) {
		w.exec(t, `UPDATE workflow_runs SET state = jsonb_set(state, '{escalation,raisedAt}', to_jsonb($2::text)) WHERE id = 'wfr_g' AND organization_id = $1`, at.Format(time.RFC3339Nano))
		w.exec(t, `UPDATE conductor_waits SET conditions = jsonb_set(conditions, '{0,escalation,raisedAt}', to_jsonb($2::text)) WHERE task_id = 'wi_g' AND organization_id = $1`, at.Format(time.RFC3339Nano))
	}
	wfState(time.Now().UTC().Add(-WaitMaxDeadline + time.Hour))
	w.mustHold("23 hours in")
	wfState(time.Now().UTC().Add(-WaitMaxDeadline - time.Second))
	w.mustHandOver("a day in, the re-check still running")
}

// 8. The conductor failed, or has no model, while it held: handed over at
// once. One that ended otherwise (completed) with its wait left open holds
// nothing either: only the live conductor's wait counts.
func TestAFailedConductorHandsOverWhileHeld(t *testing.T) {
	for _, how := range []string{"failed", "no_model", "completed"} {
		t.Run(how, func(t *testing.T) {
			w := newRecheckWorld(t, time.Minute)
			if how == "completed" {
				w.raise(time.Now().UTC().Add(-ConductorAnswerWait - time.Minute))
			}
			w.mustWait("tool:c1", true, "4h", "run_qa")
			switch how {
			case "failed":
				w.exec(t, `UPDATE runs SET status = 'failed', ended_at = now() WHERE id = 'run_cond1'`)
			case "no_model":
				w.exec(t, `UPDATE workflow_runs SET state = state || '{"voice":"quiet"}' WHERE id = 'wfr_g'`)
			case "completed":
				w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() WHERE id = 'run_cond1'`)
			}
			w.mustHandOver("conductor " + how)
		})
	}
}

// 9. escalation: true is refused unless the conductor holds an open
// escalation, and its runsEnded names a running Run it started.
func TestALinkedWaitIsRefusedWithoutAHeldEscalationOrARunningChild(t *testing.T) {
	refused := func(w *recheckWorld, want string, runs ...string) {
		t := w.t
		t.Helper()
		_, err := w.waitFor("tool:r", true, "1h", runs...)
		var r Refusal
		if !errors.As(err, &r) || r.Msg != want {
			t.Fatalf("refusal %v, want %q", err, want)
		}
		var n int
		if err := w.owner.QueryRow(w.ctx, `SELECT count(*) FROM conductor_waits`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%d waits opened", n)
		}
	}
	t.Run("held by the person", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.exec(t, `UPDATE workflow_runs SET state = jsonb_set(state, '{escalation,holder}', '"person"') WHERE id = 'wfr_g'`)
		refused(w, rWaitEscalationNotHeld, "run_qa")
	})
	t.Run("decided", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.exec(t, `UPDATE workflow_runs SET state = jsonb_set(state, '{escalation,decided}', '{"action":"waive"}') WHERE id = 'wfr_g'`)
		refused(w, rWaitEscalationNotHeld, "run_qa")
	})
	t.Run("no escalation", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.exec(t, `UPDATE workflow_runs SET state = state - 'escalation' WHERE id = 'wfr_g'`)
		refused(w, rWaitEscalationNotHeld, "run_qa")
	})
	t.Run("no runs", func(t *testing.T) {
		refused(newRecheckWorld(t, time.Minute), rWaitEscalationNoRunningChild)
	})
	t.Run("ended child", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() WHERE id = 'run_qa'`)
		refused(w, rWaitEscalationNoRunningChild, "run_qa")
	})
	t.Run("not its child", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.child("run_stray", nil)
		refused(w, rWaitEscalationNoRunningChild, "run_stray")
	})
	// B1: every Run named must be this conductor's, not just one of them.
	t.Run("a phase run", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.exec(t, `INSERT INTO runs (id,organization_id,project_id,task_id,attempt,status,phase,role,kind)
			VALUES ('run_phase',$1,'prj_g','wi_g',1,'running','review','reviewer','agent')`)
		refused(w, rWaitEscalationNoRunningChild, "run_phase")
	})
	t.Run("the conductor itself", func(t *testing.T) {
		refused(newRecheckWorld(t, time.Minute), rWaitEscalationNoRunningChild, "run_cond1")
	})
	t.Run("a child and a stray", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.child("run_stray", nil)
		refused(w, rWaitEscalationNoRunningChild, "run_qa", "run_stray")
	})
	t.Run("a child and the conductor itself", func(t *testing.T) {
		refused(newRecheckWorld(t, time.Minute), rWaitEscalationNoRunningChild, "run_qa", "run_cond1")
	})
	t.Run("a child restarted by another conductor", func(t *testing.T) {
		w := newRecheckWorld(t, time.Minute)
		w.child("run_qa2", nil)
		w.exec(t, `UPDATE runs SET status = 'aborted', ended_at = now(), replaced_by = 'run_qa2' WHERE id = 'run_qa'`)
		refused(w, rWaitEscalationNoRunningChild, "run_qa")
	})
}

// B-1: a re-check waits for all its Runs. wake any would end it as held
// with a named Run still running, and the hold would then hand over: the
// combination is refused before anything is written.
func TestALinkedWaitWithWakeAnyIsRefused(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.child("run_qa2", "run_cond1")
	err := w.app.InOrg(w.ctx, w.org, func(tx pgx.Tx) error {
		_, err := OpenConductorWaitTx(w.ctx, tx, w.ref, WaitAsk{Deadline: "4h", CallKey: "tool:any", Escalation: true, Wake: "any",
			Conditions: []WaitCondition{{RunsEnded: []string{"run_qa"}}, {RunsEnded: []string{"run_qa2"}}}})
		return err
	})
	var r Refusal
	if !errors.As(err, &r) || r.Msg != rWaitEscalationWakeAny {
		t.Fatalf("refusal %v, want %q", err, rWaitEscalationWakeAny)
	}
	var n int
	if err := w.owner.QueryRow(w.ctx, `SELECT count(*) FROM conductor_waits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d waits opened %v", n, err)
	}
}

// B1, defence in depth: a linked wait whose named Runs are not (or no
// longer) its conductor's holds by none of them, whatever opened it.
func TestOnlyTheConductorsOwnRunsHoldALinkedWait(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.child("run_stray", nil)
	w.mustWait("tool:c1", true, "4h", "run_qa")
	w.mustHold("its own child running")
	// The stray, running, written into the link as if admitted; the
	// conductor's own child ended long ago.
	w.exec(t, `UPDATE conductor_waits SET conditions = jsonb_set(conditions, '{0,runs}', '["run_qa","run_stray","run_cond1"]') WHERE task_id = 'wi_g'`)
	w.exec(t, `UPDATE runs SET status = 'completed', ended_at = now() - interval '16 minutes' WHERE id = 'run_qa'`)
	w.mustHandOver("only non-children still running")
}

func TestOnlyNonChildrenNamedHoldNothing(t *testing.T) {
	w := newRecheckWorld(t, ConductorAnswerWait+time.Minute)
	w.child("run_stray", nil)
	w.mustWait("tool:c1", true, "4h", "run_qa")
	w.exec(t, `UPDATE conductor_waits SET conditions = jsonb_set(conditions, '{0,runs}', '["run_stray"]') WHERE task_id = 'wi_g'`)
	w.mustHandOver("a link naming no child of its conductor")
}
