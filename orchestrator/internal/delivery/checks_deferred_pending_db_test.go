package delivery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// pendingFixture is deferredFixture whose implementer deferred two checks
// (bench and e2e), each the conductor dispatches a workflow for on the
// task branch: wfd_bench and wfd_e2e, both bound and running.
func newPendingFixture(t *testing.T) *deferredFixture {
	f := newDeferredFixture(t)
	for i, q := range []string{
		`UPDATE events SET payload = '{"turn": 1, "verified": true, "checks": [{"command": "bench", "result": "deferred", "reason": "later"},
			{"command": "e2e", "result": "deferred", "reason": "later"}]}' WHERE id = 'evt_d_j'`,
		`INSERT INTO workflow_dispatches (id, organization_id, task_id, repository_id, workflow, ref, state, run_id)
			VALUES ('wfd_bench', $1, 'wi_d', 'repo_d', 'bench.yml', 'dude/wi_d/attempt-1', 'bound', 1),
			('wfd_e2e', $1, 'wi_d', 'repo_d', 'e2e.yml', 'dude/wi_d/attempt-1', 'bound', 2)`,
	} {
		var args []any
		if i > 0 {
			args = append(args, f.org)
		}
		f.exec(q, args...)
	}
	return f
}

// decide answers ask key as the conductor, one verdict per check in
// order ({command, verdict, dispatchId}).
func (f *deferredFixture) decide(key string, verdicts ...[3]string) error {
	ctx := context.Background()
	var checks []ConductedCheck
	for _, v := range verdicts {
		checks = append(checks, ConductedCheck{Command: v[0], Verdict: v[1], DispatchID: v[2], Reason: "because"})
	}
	return f.app.InOrg(ctx, f.org, func(tx pgx.Tx) error {
		_, err := conductDischargeTx(ctx, tx, RunRef{Org: f.org, ProjectID: "prj_d", TaskID: "wi_d", RunID: "run_c"},
			DecideChecks{RunID: "run_d", Turn: 1, Ask: key, Checks: checks}, "prj_d")
		return err
	})
}

// weigh reads the deferred state at head and asks what is to ask, as the
// delivery's weigh does: whether it asked, and the state after.
func (f *deferredFixture) weigh(head string) (bool, *deferredState) {
	f.t.Helper()
	ctx := context.Background()
	var asked bool
	var s *deferredState
	if err := f.app.InOrg(ctx, f.org, func(tx pgx.Tx) error {
		var err error
		if s, err = readDeferredTx(ctx, tx, "wi_d", 1, true); err != nil {
			return err
		}
		asked, err = askDeferredTx(ctx, tx, f.org, "wi_d", map[string]string{"web": head}, s)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return asked, s
}

func (f *deferredFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.owner.Exec(context.Background(), q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// askedChecks are the commands of the asks keyed key, oldest first, each
// with the dispatches it was asked again at.
func (f *deferredFixture) askedChecks(key string) []string {
	f.t.Helper()
	rows, err := f.owner.Query(context.Background(), `SELECT (SELECT string_agg(c->>'command', ',') FROM jsonb_array_elements(payload->'checks') c)
		|| COALESCE(' on ' || (SELECT string_agg(p, ',') FROM jsonb_array_elements_text(payload->'pendingOn') p), '')
		FROM events WHERE task_id = 'wi_d' AND event_type = 'run.checks.asked' AND payload->'discharge'->>'key' = $1 ORDER BY cursor`, key)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// askPassed has every second ask's deadline pass.
func (f *deferredFixture) askPassed() {
	f.exec(`UPDATE events SET payload = jsonb_set(payload, '{deadline}', to_jsonb(now() - interval '1 second'))
		WHERE task_id = 'wi_d' AND event_type = 'run.checks.asked'`)
}

// nothingForAPerson: no deferred check at head needs a person.
func nothingForAPerson(t *testing.T, s *deferredState, head, when string) {
	t.Helper()
	if e := deferredEscalation(s, headsID(map[string]string{"web": head}), true); e != nil {
		t.Fatalf("%s: escalated: %v", when, e["message"])
	}
}

// Two checks pending on two dispatches. The first dispatch ends: the
// re-ask lists both checks (the newest ask of the key is the one the
// conductor answers, and it needs a verdict for each), so the conductor
// keeps the ended one and answers the other pending again on its
// still-running dispatch. The second ends: asked again, it keeps it. No
// check goes to a person, and both are kept.
func TestTwoChecksPendingOnTwoDispatchesEndingApart(t *testing.T) {
	f := newPendingFixture(t)
	key := f.ask("h1")
	if err := f.decide(key, [3]string{"bench", VerdictPending, "wfd_bench"}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
		t.Fatal(err)
	}
	f.askPassed()
	if asked, s := f.weigh("h1"); asked {
		t.Fatal("asked again with both dispatches running")
	} else {
		nothingForAPerson(t, s, "h1", "both running")
	}
	f.exec(`UPDATE workflow_dispatches SET state = 'completed', outcome = 'completed' WHERE id = 'wfd_bench'`)
	asked, s := f.weigh("h1")
	if !asked {
		t.Fatal("not asked again when wfd_bench ended")
	}
	nothingForAPerson(t, s, "h1", "wfd_bench ended")
	if got := f.askedChecks(key); len(got) != 2 || got[1] != "bench,e2e on wfd_bench" {
		t.Fatalf("the asks of %s: %q", key, got)
	}
	// Pending again on the ended dispatch is refused; on the running one,
	// with bench kept, accepted.
	var r Refusal
	if err := f.decide(key, [3]string{"bench", VerdictPending, "wfd_bench"}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); !errors.As(err, &r) {
		t.Fatalf("pending again on the ended dispatch: %v", err)
	}
	if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
		t.Fatalf("bench backed, e2e pending again on its running dispatch: %v", err)
	}
	f.askPassed()
	if asked, s := f.weigh("h1"); asked {
		t.Fatal("asked again with wfd_e2e running")
	} else {
		nothingForAPerson(t, s, "h1", "wfd_e2e running")
	}
	f.exec(`UPDATE workflow_dispatches SET state = 'completed', outcome = 'completed' WHERE id = 'wfd_e2e'`)
	if asked, _ := f.weigh("h1"); !asked {
		t.Fatal("not asked again when wfd_e2e ended")
	}
	if got := f.askedChecks(key); len(got) != 3 || got[2] != "e2e on wfd_e2e" {
		t.Fatalf("the asks of %s: %q", key, got)
	}
	if err := f.decide(key, [3]string{"e2e", VerdictBacked, ""}); err != nil {
		t.Fatalf("e2e backed: %v", err)
	}
	_, s = f.weigh("h1")
	if it := deferredItem(s, headsID(map[string]string{"web": "h1"})); !it.OK {
		t.Fatalf("the deferred item: %s", it.Detail)
	}
}

// Both dispatches end before the same weigh: one re-ask lists both checks,
// naming both dispatches, and one answer keeps both.
func TestTwoChecksPendingOnTwoDispatchesEndingTogether(t *testing.T) {
	f := newPendingFixture(t)
	key := f.ask("h1")
	if err := f.decide(key, [3]string{"bench", VerdictPending, "wfd_bench"}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
		t.Fatal(err)
	}
	f.askPassed()
	f.exec(`UPDATE workflow_dispatches SET state = 'completed', outcome = 'completed'`)
	asked, s := f.weigh("h1")
	if !asked {
		t.Fatal("not asked again when both ended")
	}
	nothingForAPerson(t, s, "h1", "both ended")
	if got := f.askedChecks(key); len(got) != 2 || got[1] != "bench,e2e on wfd_bench,wfd_e2e" {
		t.Fatalf("the asks of %s: %q", key, got)
	}
	if asked, _ := f.weigh("h1"); asked {
		t.Fatal("asked a third time")
	}
	var wake string
	if err := f.owner.QueryRow(context.Background(), `SELECT line FROM conductor_wakes WHERE task_id = 'wi_d' AND key LIKE '%:ended:%'`).
		Scan(&wake); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(wake, "Dispatches wfd_bench and wfd_e2e, which you answered deferred checks pending on, have ended") {
		t.Errorf("the re-ask's wake: %q", wake)
	}
	if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictBacked, ""}); err != nil {
		t.Fatalf("both backed: %v", err)
	}
	_, s = f.weigh("h1")
	if it := deferredItem(s, headsID(map[string]string{"web": "h1"})); !it.OK {
		t.Fatalf("the deferred item: %s", it.Detail)
	}
}

// pendingEndedSignals counts the delivery's signals that a dispatch a
// check is pending on has ended.
func (f *deferredFixture) pendingEndedSignals() int {
	return countEvents(f.t, f.owner, `SELECT count(*) FROM workflow_signals WHERE workflow_run_id = 'wf_d' AND idempotency_key LIKE 'pending-ended:%'`)
}

// A dispatch whose POST GitHub refused (failed: no workflow ran) or that
// dude ends unknown when the POST fails otherwise has ended for a check
// pending on it (were it pending while reserved): the delivery weighs
// again at once, and the weigh asks again. One that was never sent goes
// from the table, and so ends it too.
func TestADispatchEndedByItsPostEndsAPendingCheck(t *testing.T) {
	for _, c := range []struct {
		name   string
		posted bool
		err    error
	}{
		{"refused", true, &forge.Error{Status: 422, Message: "Unexpected inputs"}},
		{"unknown", true, errors.New("connection reset")},
		{"not sent", false, errors.New("no token")},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPendingFixture(t)
			f.exec(`UPDATE workflow_dispatches SET state = 'dispatching', run_id = NULL WHERE id = 'wfd_e2e'`)
			key := f.ask("h1")
			if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := f.app.InOrg(ctx, f.org, func(tx pgx.Tx) error {
				_, err := EndDispatchTx(ctx, tx, DispatchCheck{id: "wfd_e2e", ref: RunRef{Org: f.org, ProjectID: "prj_d", TaskID: "wi_d", RunID: "run_c"},
					workflow: "e2e.yml", branch: "dude/wi_d/attempt-1"}, DispatchDone{Posted: c.posted}, c.err)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if n := f.pendingEndedSignals(); n != 1 {
				t.Fatalf("%d pending-ended signals, want 1", n)
			}
			if asked, _ := f.weigh("h1"); !asked {
				t.Fatal("not asked again once the dispatch ended")
			}
		})
	}
}

// Failed reads of a pending check's run end nothing: DispatchFailedTx
// counts them up to cannot_see, and no signal says the dispatch ended.
func TestFailedSupervisorPassesEndNoPendingCheck(t *testing.T) {
	f := newPendingFixture(t)
	key := f.ask("h1")
	if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for range DispatchCannotSeeReads + 1 {
		if err := f.app.InOrg(ctx, f.org, func(tx pgx.Tx) error {
			return DispatchFailedTx(ctx, tx, f.org, "wfd_e2e", errors.New("settle failed"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n := countEvents(t, f.owner, `SELECT count(*) FROM workflow_dispatches WHERE id = 'wfd_e2e' AND outcome = 'cannot_see'`); n != 1 {
		t.Fatal("not cannot_see after the failed passes")
	}
	if n := f.pendingEndedSignals(); n != 0 {
		t.Fatalf("%d pending-ended signals after failed passes", n)
	}
	if asked, _ := f.weigh("h1"); asked {
		t.Fatal("asked again on a run dude cannot see")
	}
}

// Failed reads that make a pending check's dispatch cannot_see move its
// outcome, yet end nothing: cannot_see is no end (DispatchRow.ended), so
// no signal. The next good read, of the run completed, ends it: one.
func TestCannotSeeOfAPendingChecksRunSignalsNothing(t *testing.T) {
	f := newPendingFixture(t)
	key := f.ask("h1")
	if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	settle := func(read DispatchRead) {
		t.Helper()
		if err := f.app.InOrg(ctx, f.org, func(tx pgx.Tx) error {
			return SettleDispatchTx(ctx, tx, f.org, "wfd_e2e", read)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range DispatchCannotSeeReads {
		settle(DispatchRead{Err: errors.New("502")})
	}
	if n := countEvents(t, f.owner, `SELECT count(*) FROM workflow_dispatches WHERE id = 'wfd_e2e' AND outcome = 'cannot_see'`); n != 1 {
		t.Fatal("not cannot_see after the failed reads")
	}
	if n := f.pendingEndedSignals(); n != 0 {
		t.Fatalf("%d pending-ended signals at cannot_see", n)
	}
	settle(DispatchRead{Run: &forge.RunState{ID: 2, Attempt: 1, Status: "completed", Conclusion: "success"}})
	if n := f.pendingEndedSignals(); n != 1 {
		t.Fatalf("%d pending-ended signals once seen completed, want 1", n)
	}
}

// Pending on a dispatch in a repository the ask names no head for is
// refused, naming the repositories it asks at.
func TestPendingOnAnotherRepositorysDispatchIsRefused(t *testing.T) {
	f := newPendingFixture(t)
	f.exec(`INSERT INTO repositories (id, organization_id, project_id, name, url, default_branch) VALUES ('repo_api', $1, 'prj_d', 'api', 'git://x/api.git', 'main')`, f.org)
	f.exec(`INSERT INTO workflow_dispatches (id, organization_id, task_id, repository_id, workflow, ref, state, run_id)
		VALUES ('wfd_api', $1, 'wi_d', 'repo_api', 'e2e.yml', 'dude/wi_d/attempt-1', 'bound', 3)`, f.org)
	key := f.ask("h1")
	var r Refusal
	if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictPending, "wfd_api"}); !errors.As(err, &r) ||
		r.Msg != fmt.Sprintf(rChecksPendingOtherRepo, "wfd_api", "api", "web") {
		t.Fatalf("pending on another repository's dispatch: %v", err)
	}
}

// A completed run is read again for a while (DispatchFollowAfter): only
// the pass that saw it end signals the delivery; a re-read of it signals
// nothing (the signal row is cleared here, so a second would show).
func TestOnlyThePassThatSeesARunEndSignals(t *testing.T) {
	f := newPendingFixture(t)
	key := f.ask("h1")
	if err := f.decide(key, [3]string{"bench", VerdictBacked, ""}, [3]string{"e2e", VerdictPending, "wfd_e2e"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	settle := func(status string) {
		t.Helper()
		if err := f.app.InOrg(ctx, f.org, func(tx pgx.Tx) error {
			return SettleDispatchTx(ctx, tx, f.org, "wfd_e2e", DispatchRead{Run: &forge.RunState{ID: 2, Attempt: 1, Status: status, Conclusion: "success"}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	settle("in_progress")
	if n := f.pendingEndedSignals(); n != 0 {
		t.Fatalf("%d pending-ended signals while running", n)
	}
	settle("completed")
	if n := f.pendingEndedSignals(); n != 1 {
		t.Fatalf("%d pending-ended signals once completed, want 1", n)
	}
	f.exec(`DELETE FROM workflow_signals WHERE workflow_run_id = 'wf_d'`)
	settle("completed")
	if n := f.pendingEndedSignals(); n != 0 {
		t.Fatalf("a re-read of the completed run signalled again (%d)", n)
	}
}
