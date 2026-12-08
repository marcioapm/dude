package delivery

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// A deferred check is a promise: the conductor passed a check not run
// because a later phase runs it (VerdictDeferred, CheckDeferred). Once the
// pull request is open at a head and its CI has reported there, that later
// phase has come: dude asks the conductor again about the deferred checks
// still outstanding (a second checks ask, its run.checks.asked carrying
// Discharge), where deferred is no longer a verdict. Backed keeps the
// promise at those heads; reject leaves it broken, for a person to settle
// (checks_unverified, as a report held after the rounds), and so does no
// answer by the ask's deadline, or no conductor deciding the delivery at
// all. The ready gate's deferred item holds only when every deferred check
// of the attempt is kept at the pull requests' heads or a person waived it.
//
// Outstanding is level-triggered from the ledger, read once per weigh
// (readDeferredTx), every judgement of the attempt's writers in cursor
// order: one that defers a check makes a promise (the union over their
// judged turns, not each Run's newest: a person's waiver of a held report,
// or a later turn that no longer lists the command, keeps no promise); a
// newer one that lists the command as kept (pass, pre-existing, waived)
// ends it, as the gate passed it. From its newest deferral only a backed
// answer at the heads, or a person's discharge waiver, keeps it.

// ChecksDischarge marks a second checks ask (and its answer): the attempt,
// the open pull requests' heads it was asked at (repository to head), and
// its key (DischargeKey), which the wake names and the answer must cite.
type ChecksDischarge struct {
	Attempt int               `json:"attempt"`
	Heads   map[string]string `json:"heads"`
	Key     string            `json:"key"`
}

// DischargeKey is the wake key of the second ask about runID's turn at
// heads in attempt: one per attempt and heads.
func DischargeKey(runID string, turn int64, attempt int, heads map[string]string) string {
	return fmt.Sprintf("%s:d%d:%s", ChecksKey(runID, turn), attempt, headsID(heads))
}

// headsID names a set of heads: the same heads, the same name.
func headsID(heads map[string]string) string {
	h := sha256.New()
	for _, repo := range slices.Sorted(maps.Keys(heads)) {
		fmt.Fprintf(h, "%s=%s;", repo, heads[repo])
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// deferredCheck is one deferred check of the attempt: the newest writer
// judgement that deferred it (its Run and turn), the command and the
// conductor's reason.
type deferredCheck struct {
	RunID, ProjectID string
	Turn             int64
	Command, Reason  string
}

// dischargeAnswer is the conductor's answer about one check at a second
// ask: its verdict and reason.
type dischargeAnswer struct {
	Verdict, Reason string
}

// dischargeAsk is one second ask: its key, the Run and turn it is about,
// its deadline, whether that has passed (on the database's clock) and
// whether it is answered (a verdict other than pending).
type dischargeAsk struct {
	Key, RunID        string
	Turn              int64
	Deadline          time.Time
	Overdue, Answered bool
}

// pendingAnswer is a pending verdict at a second ask: the check waits on
// a run_workflow dispatch still running when it was given. The ask it
// answered (its cursor) is not overdue for that check until the dispatch
// ends, when dude asks again on the same key (reaskPendingTx), or until
// Until (the dispatch's start plus WaitMaxDeadline, the longest wait_for
// waits) passes, when it is overdue as an unanswered ask is.
type pendingAnswer struct {
	Dispatch  string
	AskCursor int64
	Until     time.Time
	// Ended: the dispatch has ended (DispatchRow.ended; cannot_see is no
	// end) or is gone; Overdue: Until has passed.
	Ended, Overdue bool
}

// deferredState is where each deferred check of the attempt stands, read
// once (readDeferredTx). Every map but asks is by command, and holds only
// what happened since the command's newest deferral.
type deferredState struct {
	checks []deferredCheck
	// attempt: the attempt read, which a second ask names.
	attempt int
	// conducted: a live conductor decides the delivery.
	conducted bool
	// The latest answer; the heads it was backed at; the asks about it
	// by heads (their cursor, a key of asks); a person's waiver.
	latest map[string]dischargeAnswer
	backed map[string]map[string]bool
	asked  map[string]map[string]int64
	waived map[string]bool
	asks   map[int64]*dischargeAsk
	// pending: the newest pending verdict on the check, while it is the
	// latest said about it.
	pending map[string]pendingAnswer
}

func newDeferredState() *deferredState {
	return &deferredState{latest: map[string]dischargeAnswer{}, backed: map[string]map[string]bool{},
		asked: map[string]map[string]int64{}, waived: map[string]bool{}, asks: map[int64]*dischargeAsk{},
		pending: map[string]pendingAnswer{}}
}

// deferredRead (SQL, $1 the task, $2 its attempt): the
// attempt's writer judgements (each may defer a check, or keep one a
// judgement before deferred), and every second ask, answer and discharge
// waiver, oldest first. One arm per event type, each a literal so generic
// plans can prove the partial indexes' predicates
// (events_run_checks_settled_idx, _asked_idx, _decided_idx) and never scan
// a Run's every event.
const deferredRead = `WITH r AS (SELECT id, phase, COALESCE(project_id, '') AS project_id FROM runs WHERE task_id = $1 AND attempt = $2)
	SELECT e.event_type, e.cursor, e.run_id, r.project_id, e.payload, false FROM r JOIN events e ON e.run_id = r.id
		WHERE e.event_type = 'run.checks.judged' AND r.phase IN ('implement','fix','simplify')
	UNION ALL
	SELECT e.event_type, e.cursor, e.run_id, r.project_id, e.payload, COALESCE((e.payload->>'deadline')::timestamptz <= now(), true)
		FROM r JOIN events e ON e.run_id = r.id WHERE e.event_type = 'run.checks.asked' AND e.payload ? 'discharge'
	UNION ALL
	SELECT e.event_type, e.cursor, e.run_id, r.project_id, e.payload, false FROM r JOIN events e ON e.run_id = r.id
		WHERE e.event_type = 'run.checks.conducted' AND e.payload ? 'discharge'
	UNION ALL
	SELECT e.event_type, e.cursor, e.run_id, r.project_id, e.payload, false FROM r JOIN events e ON e.run_id = r.id
		WHERE e.event_type = 'run.checks.decided' AND e.payload ? 'discharge' AND e.payload->>'action' = '` + ActionWaive + `'
	ORDER BY 2`

// readDeferredTx reads where the attempt's deferred checks stand; conducted
// says a live conductor decides the delivery.
func readDeferredTx(ctx context.Context, tx pgx.Tx, taskID string, attempt int, conducted bool) (*deferredState, error) {
	rows, err := tx.Query(ctx, deferredRead, taskID, attempt)
	if err != nil {
		return nil, err
	}
	s := newDeferredState()
	s.conducted, s.attempt = conducted, attempt
	at := map[string]int{}
	var typ, runID, projectID string
	var cursor int64
	var raw []byte
	var overdue bool
	_, err = pgx.ForEachRow(rows, []any{&typ, &cursor, &runID, &projectID, &raw, &overdue}, func() error {
		var p struct {
			Turn     int64     `json:"turn"`
			Deadline time.Time `json:"deadline"`
			// An ask's and an answer's ChecksDischarge; a waiver's true.
			Discharge json.RawMessage `json:"discharge"`
			Checks    []struct {
				Command, Result, Reason, Verdict, Evidence, DispatchID string
			} `json:"checks"`
			AskCursor int64    `json:"askCursor"`
			Commands  []string `json:"commands"`
			// An answer's pending dispatches, each with how long it may
			// hold the ask (pendingUntil).
			PendingUntil map[string]time.Time `json:"pendingUntil"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil
		}
		var dis ChecksDischarge
		_ = json.Unmarshal(p.Discharge, &dis)
		heads := headsID(dis.Heads)
		switch typ {
		case EvRunChecksJudged:
			for _, c := range p.Checks {
				command := strings.TrimSpace(c.Command)
				switch c.Result {
				case CheckDeferred:
					// A deferral is a new promise: what kept an older one
					// does not keep it.
					s.drop(at, command)
					at[command] = len(s.checks)
					s.checks = append(s.checks, deferredCheck{RunID: runID, ProjectID: projectID, Turn: p.Turn, Command: command, Reason: c.Reason})
				case CheckPass, CheckPreexisting, CheckWaived:
					// A newer judgement that keeps the command (run and
					// passed, as the gate passes any) ends its promise.
					s.drop(at, command)
				}
				// Any other result, or a judgement that does not list the
				// command, changes nothing.
			}
		case EvRunChecksAsked:
			s.asks[cursor] = &dischargeAsk{Key: dis.Key, RunID: runID, Turn: p.Turn, Deadline: p.Deadline, Overdue: overdue}
			for _, c := range p.Checks {
				command := strings.TrimSpace(c.Command)
				if s.asked[command] == nil {
					s.asked[command] = map[string]int64{}
				}
				s.asked[command][heads] = cursor
			}
		case EvRunChecksConducted:
			answers := make([]ConductedCheck, len(p.Checks))
			for i, v := range p.Checks {
				answers[i] = ConductedCheck{Command: v.Command, Verdict: v.Verdict, Reason: v.Reason, DispatchID: v.DispatchID}
			}
			s.answer(p.AskCursor, heads, answers, p.PendingUntil)
		case EvRunChecksDecided:
			for _, c := range p.Commands {
				s.waived[strings.TrimSpace(c)] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, readPendingTx(ctx, tx, s)
}

// answer applies the conductor's answer to the ask at askCursor, at the
// heads named heads: each check's verdict is the latest said about it,
// and a newer verdict replaces an older pending one (a pending answer is
// the latest said, or none). until: each pending dispatch's bound. An
// answer with a check pending answers the ask only once its dispatch
// ends and the conductor is asked again (or its bound passes): the ask
// is still open.
func (s *deferredState) answer(askCursor int64, heads string, checks []ConductedCheck, until map[string]time.Time) {
	anyPending := false
	for _, v := range checks {
		anyPending = anyPending || v.Verdict == VerdictPending
	}
	if a := s.asks[askCursor]; a != nil && !anyPending {
		a.Answered = true
	}
	for _, v := range checks {
		command := strings.TrimSpace(v.Command)
		s.latest[command] = dischargeAnswer{v.Verdict, v.Reason}
		delete(s.pending, command)
		switch v.Verdict {
		case VerdictPending:
			s.pending[command] = pendingAnswer{Dispatch: v.DispatchID, AskCursor: askCursor, Until: until[v.DispatchID]}
		case VerdictBacked:
			if s.backed[command] == nil {
				s.backed[command] = map[string]bool{}
			}
			s.backed[command][heads] = true
		}
	}
}

// readPendingTx reads, for each check pending on a dispatch, whether that
// dispatch has ended (a terminal outcome, or no longer followed toward
// one) and whether the bound its answer recorded has passed, both on the
// database's clock.
func readPendingTx(ctx context.Context, tx pgx.Tx, s *deferredState) error {
	if len(s.pending) == 0 {
		return nil
	}
	var ids []string
	for _, p := range s.pending {
		ids = append(ids, p.Dispatch)
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return err
	}
	ended := map[string]bool{}
	rows, err := tx.Query(ctx, `SELECT id, state, COALESCE(outcome, '') FROM workflow_dispatches WHERE id = ANY($1)`, ids)
	if err != nil {
		return err
	}
	var d DispatchRow
	if _, err := pgx.ForEachRow(rows, []any{&d.ID, &d.State, &d.Outcome}, func() error {
		ended[d.ID] = d.ended()
		return nil
	}); err != nil {
		return err
	}
	for command, p := range s.pending {
		// A dispatch gone from the table holds nothing.
		end, ok := ended[p.Dispatch]
		p.Ended = end || !ok
		p.Overdue = !now.Before(p.Until)
		s.pending[command] = p
	}
	return nil
}

// drop ends command's promise, if any (at: each command's index in
// s.checks), and forgets what was said about it since its deferral.
func (s *deferredState) drop(at map[string]int, command string) {
	delete(s.latest, command)
	delete(s.backed, command)
	delete(s.asked, command)
	delete(s.waived, command)
	delete(s.pending, command)
	i, ok := at[command]
	if !ok {
		return
	}
	s.checks = slices.Delete(s.checks, i, i+1)
	delete(at, command)
	for k, j := range at {
		if j > i {
			at[k] = j - 1
		}
	}
}

// Where an outstanding deferred check stands at the heads read.
const (
	deferredKept     = "kept"
	deferredRejected = "rejected"
	// deferredOverdue: asked at these heads, unanswered past the ask's
	// deadline.
	deferredOverdue = "overdue"
	// deferredPerson: no conductor decides the delivery to keep it.
	deferredPerson = "person"
	deferredAsked  = "asked"
	deferredToAsk  = "to ask"
	// deferredPending: answered pending at the ask at these heads, its
	// dispatch still running and within its bound: not overdue.
	deferredPending = "pending"
	// deferredReask: answered pending, and its dispatch has ended: the
	// conductor is to be asked again on the same ask (askDeferredTx).
	deferredReask = "reask"
)

// standing is where check stands at heads.
func (s *deferredState) standing(c deferredCheck, heads string) string {
	last, answered := s.latest[c.Command]
	switch {
	case s.waived[c.Command]:
		// A person waived it at a discharge escalation.
		return deferredKept
	case answered && last.Verdict == VerdictReject:
		return deferredRejected
	case s.backed[c.Command][heads]:
		return deferredKept
	case !s.conducted:
		// Whatever was asked before the delivery left its conductor,
		// no conductor will answer it now.
		return deferredPerson
	}
	if cursor, ok := s.asked[c.Command][heads]; ok {
		// Pending on the newest ask at these heads: the ask waits on the
		// dispatch, not on its deadline. Once asked again (a newer ask),
		// that ask's deadline holds.
		if p, ok := s.pending[c.Command]; ok && p.AskCursor == cursor {
			switch {
			case p.Ended:
				return deferredReask
			case p.Overdue:
				return deferredOverdue
			}
			return deferredPending
		}
		if a := s.asks[cursor]; a != nil && a.Overdue && !a.Answered {
			return deferredOverdue
		}
		return deferredAsked
	}
	return deferredToAsk
}

// deadline is the earliest time a check at heads stops waiting on the
// conductor: an unanswered ask's deadline, or a pending answer's bound;
// zero for none.
func (s *deferredState) deadline(heads string) time.Time {
	var at time.Time
	for _, c := range s.checks {
		var t time.Time
		switch s.standing(c, heads) {
		case deferredAsked:
			if a := s.asks[s.asked[c.Command][heads]]; a != nil {
				t = a.Deadline
			}
		case deferredPending:
			t = s.pending[c.Command].Until
		}
		if !t.IsZero() && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	return at
}

// outstanding are the deferred checks not kept at heads.
func (s *deferredState) outstanding(heads string) []deferredCheck {
	var out []deferredCheck
	for _, c := range s.checks {
		if s.standing(c, heads) != deferredKept {
			out = append(out, c)
		}
	}
	return out
}

// deferredItemMax bounds a reason quoted in the gate's deferred item.
const deferredItemMax = 200

// deferredItem is the deferred item from s at the heads named id: no
// deferred check of the attempt outstanding there. Its detail names each
// one: its command, the conductor's reason for deferring it, and where it
// stands.
func deferredItem(s *deferredState, id string) GateItem {
	open := s.outstanding(id)
	if len(open) == 0 {
		if len(s.checks) == 0 {
			return GateItem{Key: ReadyDeferred, OK: true, Detail: "no check deferred"}
		}
		return GateItem{Key: ReadyDeferred, OK: true, Detail: fmt.Sprintf("%d deferred check(s) kept", len(s.checks))}
	}
	parts := make([]string, len(open))
	for i, c := range open {
		var stands string
		switch s.standing(c, id) {
		case deferredRejected:
			stands = "the conductor rejected it (" + clip(oneLine(cmp.Or(s.latest[c.Command].Reason, "no reason given")), deferredItemMax) +
				"): a person settles it"
		case deferredOverdue:
			stands = "the conductor did not answer by the ask's deadline: a person settles it"
		case deferredPerson:
			stands = "no conductor decides this delivery: a person settles it"
		case deferredAsked:
			stands = "the conductor is asked to keep it at this head"
			if a := s.asks[s.asked[c.Command][id]]; a != nil && a.Key != "" {
				stands += " (ask " + a.Key + ")"
			}
		case deferredPending:
			stands = "pending on dispatch " + s.pending[c.Command].Dispatch + ", still running: the conductor is asked again when it ends"
		case deferredReask:
			stands = "dispatch " + s.pending[c.Command].Dispatch + " has ended: the conductor is asked again"
		default:
			stands = "the conductor is asked once CI has reported at the head"
		}
		parts[i] = fmt.Sprintf("%q (deferred: %s) — %s", c.Command, clip(oneLine(cmp.Or(c.Reason, "no reason given")), deferredItemMax), stands)
	}
	return GateItem{Key: ReadyDeferred, Detail: fmt.Sprintf("%d deferred check(s) not kept: %s", len(open), strings.Join(parts, "; "))}
}

var checksDeferredWake = mustTemplate("wakes/checks-deferred")

// askDeferredTx asks the task's conductor, once per attempt and heads, to
// keep the deferred checks s has still to ask about at heads (the open
// pull requests' heads, each with CI reported): a second checks ask on the
// newest Run that deferred one, its wake keyed DischargeKey and naming
// that key, which the answer cites. A check the conductor rejected, or
// already asked about at these heads, is not asked again. It marks s
// asked. Returns whether it asked now.
func askDeferredTx(ctx context.Context, tx pgx.Tx, org, taskID string, heads map[string]string, s *deferredState) (bool, error) {
	if !s.conducted {
		return false, nil
	}
	reasked, err := reaskPendingTx(ctx, tx, org, taskID, heads, s)
	if err != nil {
		return false, err
	}
	id := headsID(heads)
	var ask []deferredCheck
	var anchor deferredCheck
	for _, c := range s.checks {
		if s.standing(c, id) == deferredToAsk {
			ask = append(ask, c)
			anchor = c // checks are oldest deferral first: the newest is last
		}
	}
	if len(ask) == 0 {
		return reasked, nil
	}
	key := DischargeKey(anchor.RunID, anchor.Turn, s.attempt, heads)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE run_id = $1 AND event_type = 'run.checks.asked'
		AND payload->'discharge'->>'key' = $2)`, anchor.RunID, key).Scan(&exists); err != nil || exists {
		return reasked, err
	}
	asked := ChecksAsked{Turn: anchor.Turn, Discharge: &ChecksDischarge{Attempt: s.attempt, Heads: heads, Key: key}}
	for _, c := range ask {
		asked.Check = append(asked.Check, Check{Command: c.Command, Result: CheckDeferred, Evidence: c.Reason})
	}
	if err := recordDischargeAskTx(ctx, tx, org, taskID, anchor, &asked, key); err != nil {
		return false, err
	}
	// Marked asked, as the next read would read it (cursor -1: this ask).
	s.asks[-1] = &dischargeAsk{Key: key, RunID: anchor.RunID, Turn: anchor.Turn, Deadline: asked.Deadline}
	for _, c := range ask {
		if s.asked[c.Command] == nil {
			s.asked[c.Command] = map[string]int64{}
		}
		s.asked[c.Command][id] = -1
	}
	return true, nil
}

// recordDischargeAskTx records a second ask (asked, its Deadline set
// here) and its wake, keyed wakeKey.
func recordDischargeAskTx(ctx context.Context, tx pgx.Tx, org, taskID string, anchor deferredCheck, asked *ChecksAsked, wakeKey string) error {
	// The ask's wait: unanswered past it, a person is asked
	// (deferredEscalation).
	if err := tx.QueryRow(ctx, `SELECT now() + make_interval(secs => $1)`, ChecksAnswerWait.Seconds()).Scan(&asked.Deadline); err != nil {
		return err
	}
	raw, _ := json.Marshal(asked)
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	ref := RunRef{Org: org, ProjectID: anchor.ProjectID, TaskID: taskID, RunID: anchor.RunID}
	if _, err := ledger.Append(ctx, tx, ref.Event(EvRunChecksAsked, ledger.ActorSystem, payload)); err != nil {
		return err
	}
	dispatches, err := conductorMayTx(ctx, tx, org, taskID, "run_workflow")
	if err != nil {
		return err
	}
	_, err = RecordWakeTx(ctx, tx, org, taskID, WakeChecks, wakeKey, deferredWakeLine(anchor, *asked, dispatches))
	return err
}

// reaskPendingTx asks the conductor again, on the same ask (its key and
// heads, the pull requests' heads now), once a dispatch a check of that
// key was answered pending on has ended (deferredReask): a new
// run.checks.asked of that key, naming the ended dispatches (PendingOn),
// with a fresh ChecksAnswerWait from now, and its wake. It lists every
// check of the key still outstanding at these heads (asked, pending or
// reask), not only those whose dispatch ended: the conductor answers the
// newest ask of a key (conductDischargeTx), which must name them all, and
// answers pending again for those whose dispatch still runs. Once per key
// and dispatch: pending is not taken twice for one dispatch. It marks s
// asked.
func reaskPendingTx(ctx context.Context, tx pgx.Tx, org, taskID string, heads map[string]string, s *deferredState) (bool, error) {
	id := headsID(heads)
	type group struct {
		ask    *dischargeAsk
		checks []deferredCheck
		ended  []string
	}
	var order []string
	byKey := map[string]*group{}
	for _, c := range s.checks {
		st := s.standing(c, id)
		if st != deferredReask && st != deferredAsked && st != deferredPending {
			continue
		}
		a := s.asks[s.asked[c.Command][id]]
		if a == nil || a.Key == "" {
			continue
		}
		g := byKey[a.Key]
		if g == nil {
			g = &group{ask: a}
			byKey[a.Key] = g
			order = append(order, a.Key)
		}
		g.checks = append(g.checks, c)
		if d := s.pending[c.Command].Dispatch; st == deferredReask && !slices.Contains(g.ended, d) {
			g.ended = append(g.ended, d)
		}
	}
	reasked := false
	for _, key := range order {
		g := byKey[key]
		a := g.ask
		var ended []string
		for _, d := range g.ended {
			again, err := askedAgainAtTx(ctx, tx, taskID, key, d)
			if err != nil {
				return false, err
			}
			if !again {
				ended = append(ended, d)
			}
		}
		if len(ended) == 0 {
			continue
		}
		anchor := g.checks[len(g.checks)-1]
		anchor.RunID, anchor.Turn = a.RunID, a.Turn
		asked := ChecksAsked{Turn: a.Turn, Discharge: &ChecksDischarge{Attempt: s.attempt, Heads: heads, Key: key}, PendingOn: ended}
		for _, c := range g.checks {
			asked.Check = append(asked.Check, Check{Command: c.Command, Result: CheckDeferred, Evidence: c.Reason})
		}
		if err := recordDischargeAskTx(ctx, tx, org, taskID, anchor, &asked, key+":ended:"+strings.Join(ended, ",")); err != nil {
			return false, err
		}
		// Marked asked again, as the next read would read it.
		cursor := int64(-2 - len(s.asks))
		s.asks[cursor] = &dischargeAsk{Key: key, RunID: a.RunID, Turn: a.Turn, Deadline: asked.Deadline}
		for _, c := range g.checks {
			s.asked[c.Command][id] = cursor
		}
		reasked = true
	}
	return reasked, nil
}

// deferredWakeLine is the second ask's wake: the Run, turn and ask to
// answer, the heads, and one line per check with the conductor's own
// reason for deferring it. Asked again at a pending dispatch's end, it
// names the dispatch.
// Pending is offered only to a conductor that may dispatch (run_workflow).
func deferredWakeLine(anchor deferredCheck, asked ChecksAsked, dispatches bool) string {
	type check struct{ Command, Reason string }
	checks := make([]check, len(asked.Check))
	for i, c := range asked.Check {
		checks[i] = check{oneLine(c.Command), clip(oneLine(cmp.Or(c.Evidence, "no reason given")), deferredItemMax)}
	}
	var heads []string
	for _, repo := range slices.Sorted(maps.Keys(asked.Discharge.Heads)) {
		heads = append(heads, repo+" at "+short(asked.Discharge.Heads[repo]))
	}
	return render(checksDeferredWake, struct {
		RunID, Heads, Ask, Wait, PendingOn string
		Ended                              int
		Dispatches                         bool
		Turn                               int64
		Checks                             []check
	}{anchor.RunID, strings.Join(heads, ", "), asked.Discharge.Key, ChecksWaitWords(), strings.Join(asked.PendingOn, " and "),
		len(asked.PendingOn), dispatches, anchor.Turn, checks})
}

// deliveryHeadsTx is the task's delivery (nil for none) and the heads of
// its open or draft pull requests (State.PullRequestIDs) by repository,
// the last in created_at, id order winning, as the weigh reads them
// (gateHeads): the heads a second ask must be at to be answered. Another
// pull request of the task, say an earlier attempt's left open, is not
// the delivery's.
func deliveryHeadsTx(ctx context.Context, tx pgx.Tx, taskID string) (*Delivery, map[string]string, error) {
	d, err := ReadDelivery(ctx, tx, taskID)
	if err != nil || d == nil {
		return d, map[string]string{}, err
	}
	rows, err := tx.Query(ctx, `SELECT r.name, COALESCE(pr.head_sha, '') FROM pull_requests pr
		JOIN repositories r ON r.id = pr.repository_id
		WHERE pr.id = ANY($1) AND pr.state IN ('open', 'draft') ORDER BY pr.created_at, pr.id`, d.State.PullRequestIDs)
	if err != nil {
		return nil, nil, err
	}
	heads := map[string]string{}
	var repo, head string
	_, err = pgx.ForEachRow(rows, []any{&repo, &head}, func() error {
		heads[repo] = head
		return nil
	})
	return d, heads, err
}

// dischargeAnsweredSQL (SQL, on the ask's event a): the conductor answered
// the second ask a. A pending answer leaves it open (deferredState.answer).
const dischargeAnsweredSQL = `EXISTS (SELECT 1 FROM events v WHERE v.run_id = a.run_id AND v.event_type = 'run.checks.conducted'
	AND (v.payload->>'askCursor')::bigint = a.cursor AND NOT v.payload->'checks' @> '[{"verdict":"` + VerdictPending + `"}]')`

// openDischargeTx is the second ask about runID's turn the conductor has
// not answered, the one at the pull requests' heads first (the one an
// answer is taken for), else the newest; nil for none.
func openDischargeTx(ctx context.Context, tx pgx.Tx, taskID, runID string, turn int64) (*ChecksAsked, error) {
	_, heads, err := deliveryHeadsTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	at, _ := json.Marshal(heads)
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT a.payload FROM events a WHERE a.run_id = $1 AND a.event_type = 'run.checks.asked'
		AND (a.payload->>'turn')::bigint = $2 AND a.payload ? 'discharge' AND NOT `+dischargeAnsweredSQL+`
		ORDER BY a.payload->'discharge'->'heads' = $3::jsonb DESC, a.cursor DESC LIMIT 1`, runID, turn, string(at)).Scan(&raw)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	asked := &ChecksAsked{}
	return asked, json.Unmarshal(raw, asked)
}

// conductDischargeTx records the conductor's answer to the second ask its
// key names (in.Ask; asked again at a pending dispatch's end, the newest
// ask of that key): each deferred check backed (kept at that ask's heads,
// and no others), rejected, or pending on a running dispatch
// (checkPendingTx). An ask is answerable only while its heads are the
// delivery's pull requests' heads (deliveryHeadsTx), as evidence at other
// heads keeps nothing at these; heads that move away and back make the old
// ask answerable again. A pending answer leaves the ask open: backed or
// reject still answers it. The delivery weighs readiness again; a
// rejected check holds the gate until a person settles it.
func conductDischargeTx(ctx context.Context, tx pgx.Tx, ref RunRef, in DecideChecks, projectID string) (int64, error) {
	var raw []byte
	var askCursor int64
	var answered bool
	err := tx.QueryRow(ctx, `SELECT a.payload, a.cursor, `+dischargeAnsweredSQL+`
		FROM events a WHERE a.run_id = $1 AND a.event_type = 'run.checks.asked' AND a.payload->'discharge'->>'key' = $2
			AND (a.payload->>'turn')::bigint = $3 ORDER BY a.cursor DESC LIMIT 1`,
		in.RunID, strings.TrimSpace(in.Ask), in.Turn).Scan(&raw, &askCursor, &answered)
	if err == pgx.ErrNoRows {
		return 0, refusef(rChecksNoSuchAsk, in.Ask)
	}
	if err != nil {
		return 0, err
	}
	asked := &ChecksAsked{}
	if err := json.Unmarshal(raw, asked); err != nil {
		return 0, err
	}
	d, heads, err := deliveryHeadsTx(ctx, tx, ref.TaskID)
	if err != nil {
		return 0, err
	}
	switch {
	case !maps.Equal(heads, asked.Discharge.Heads):
		return 0, refusef(rChecksAskSuperseded, in.Ask)
	case answered:
		return 0, refuseText(rChecksNotWaiting)
	}
	if err := checkVerdicts(asked, in); err != nil {
		return 0, err
	}
	payload := map[string]any{"turn": in.Turn, "checks": in.Checks,
		"discharge": asked.Discharge, "askCursor": askCursor, "conductorRunId": ref.RunID}
	until := map[string]time.Time{}
	for i := range in.Checks {
		c := &in.Checks[i]
		if c.Verdict != VerdictPending {
			c.DispatchID = ""
			continue
		}
		c.DispatchID = strings.TrimSpace(c.DispatchID)
		at, err := checkPendingTx(ctx, tx, ref.TaskID, asked, d, *c)
		if err != nil {
			return 0, err
		}
		until[c.DispatchID] = at
	}
	if len(until) > 0 {
		payload["pendingUntil"] = until
	}
	writer := ref
	writer.RunID, writer.ProjectID = in.RunID, projectID
	ev := writer.Event(EvRunChecksConducted, ledger.ActorAgent, payload)
	ev.ActorID = ref.RunID
	if _, err := ledger.Append(ctx, tx, ev); err != nil {
		return 0, err
	}
	var cursor int64
	if err := tx.QueryRow(ctx, `SELECT max(cursor) FROM events WHERE run_id = $1 AND event_type = 'run.checks.conducted'`, in.RunID).Scan(&cursor); err != nil {
		return 0, err
	}
	// A late answer still counts: a discharge escalation raised at the
	// ask's deadline is weighed again at once (decide, dischargeKeptTx),
	// and settled if nothing is left for a person.
	if waitsAtDecide(d) && d.State.Escalation.discharge() {
		if err := workflow.SignalTx(ctx, tx, ref.Org, d.WorkflowID, SignalHumanDecision, nil, fmt.Sprintf("deferred:%d", cursor)); err != nil {
			return 0, err
		}
	}
	return cursor, GateItemSettledTx(ctx, tx, ref.Org, ref.TaskID, fmt.Sprintf("deferred:%d", cursor))
}

// checkPendingTx checks a pending verdict at a second ask (asked): it
// names a run_workflow dispatch of this task (c.DispatchID), on the task
// branch of a repository the ask names heads for, dispatched since that
// pull request's head was first seen (a run started before it ran an
// older head), that has not ended, and that this ask's key was not already
// answered pending on. It returns how long the pending answer may hold the
// ask: WaitMaxDeadline from the dispatch, the longest wait_for waits on it.
func checkPendingTx(ctx context.Context, tx pgx.Tx, taskID string, asked *ChecksAsked, d *Delivery, c ConductedCheck) (time.Time, error) {
	if c.DispatchID == "" {
		return time.Time{}, refusef(rChecksPendingNoDispatch, c.Command)
	}
	var w DispatchRow
	var seen *time.Time
	err := tx.QueryRow(ctx, `SELECT r.name, d.ref, d.state, COALESCE(d.outcome, ''), d.dispatched_at,
			(SELECT max(pr.head_seen_at) FROM pull_requests pr WHERE pr.task_id = d.task_id AND pr.repository_id = d.repository_id
				AND pr.state IN ('open', 'draft'))
		FROM workflow_dispatches d JOIN repositories r ON r.id = d.repository_id WHERE d.id = $1 AND d.task_id = $2`,
		c.DispatchID, taskID).Scan(&w.Repo, &w.Ref, &w.State, &w.Outcome, &w.At, &seen)
	if db.IsNotFound(err) {
		return time.Time{}, refusef(rChecksPendingNoSuchDispatch, c.DispatchID)
	}
	if err != nil {
		return time.Time{}, err
	}
	head, inAsk := asked.Discharge.Heads[w.Repo]
	branch := ""
	if d != nil {
		branch = d.Branch(taskID)
	}
	switch {
	case !inAsk:
		return time.Time{}, refusef(rChecksPendingOtherRepo, c.DispatchID, w.Repo, strings.Join(slices.Sorted(maps.Keys(asked.Discharge.Heads)), ", "))
	case branch == "" || w.Ref != branch:
		return time.Time{}, refusef(rChecksPendingNotAtHeads, c.DispatchID, w.Ref, branch)
	case seen != nil && w.At.Before(*seen):
		return time.Time{}, refusef(rChecksPendingOlderHead, c.DispatchID, short(head))
	case w.ended():
		// cannot_see is no end: dude cannot read the run now, which may
		// still be going.
		return time.Time{}, refusef(rChecksPendingEnded, c.DispatchID, cmp.Or(w.Outcome, w.State))
	}
	// Pending once per dispatch: refused when dude already asked this key
	// again at that dispatch's end. A re-ask at another dispatch's end
	// lists the checks still pending on this one, answered pending again.
	again, err := askedAgainAtTx(ctx, tx, taskID, asked.Discharge.Key, c.DispatchID)
	if err != nil {
		return time.Time{}, err
	}
	if again {
		return time.Time{}, refusef(rChecksPendingAgain, c.DispatchID)
	}
	return w.At.Add(WaitMaxDeadline), nil
}

// askedAgainAtTx: dude already asked key again at dispatch's end (a
// run.checks.asked of key whose pendingOn names it).
func askedAgainAtTx(ctx context.Context, tx pgx.Tx, taskID, key, dispatch string) (bool, error) {
	var again bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r JOIN events a ON a.run_id = r.id WHERE r.task_id = $1
		AND a.event_type = 'run.checks.asked' AND a.payload->'discharge'->>'key' = $2 AND a.payload->'pendingOn' ? $3)`,
		taskID, key, dispatch).Scan(&again)
	return again, err
}

// dischargeKeptTx says the open discharge escalation needs no person any
// more: read from the stored gate facts as the weigh reads them (the
// delivery's pull requests prIDs still open), every deferred check of the
// attempt is kept at their heads (a backed answer there, however late),
// or every one not kept is pending on a dispatch still running
// (deferredPending: a pending answer, however late). why says so, for the
// record.
func dischargeKeptTx(ctx context.Context, tx pgx.Tx, taskID string, prIDs []string) (kept bool, why string, err error) {
	if len(prIDs) == 0 {
		// None of the delivery's: nil would read every pull request of the task.
		return false, "", nil
	}
	c, err := CheckReadyGateTx(ctx, tx, taskID, prIDs)
	// Still open, as weighReadiness weighs them.
	open := slices.DeleteFunc(c.PRs, func(p GateFacts) bool { return p.State == forge.StateMerged || p.State == forge.StateClosed })
	if err != nil || c.deferred == nil || len(open) == 0 {
		return false, "", err
	}
	id := headsID(gateHeads(open))
	// A check answered pending on a dispatch still running (however late)
	// needs no person now either: dude asks the conductor again when it
	// ends, and that ask's deadline, or the pending bound, holds.
	var pending []deferredCheck
	for _, ch := range c.deferred.outstanding(id) {
		if c.deferred.standing(ch, id) != deferredPending {
			return false, "", nil
		}
		pending = append(pending, ch)
	}
	if len(pending) > 0 {
		return true, fmt.Sprintf("Resolved by the conductor's answer: every deferred check not kept at the pull requests' heads (%s) is pending on a workflow run still going, "+
			"and dude asks the conductor again when it ends, so no person need settle it now.", strings.Join(deferredCommands(pending), ", ")), nil
	}
	if len(c.deferred.checks) == 0 {
		return true, "Resolved: no deferred check is outstanding any more (a later turn ran it and the checks gate passed it), so no person need settle it.", nil
	}
	return true, fmt.Sprintf("Resolved by the conductor's answer: every deferred check (%s) is kept at the pull requests' heads, so no person need settle it.",
		strings.Join(deferredCommands(c.deferred.checks), ", ")), nil
}

// deferredCommands are the checks' commands, quoted.
func deferredCommands(checks []deferredCheck) []string {
	out := make([]string, len(checks))
	for i, c := range checks {
		out[i] = fmt.Sprintf("%q", clip(oneLine(c.Command), escalatedItemMax))
	}
	return out
}

// deferredEscalation is the escalation's detail for the deferred checks
// only a person can settle now at heads (id): the conductor rejected them,
// left the ask unanswered past its deadline, or no conductor decides the
// delivery (once due: the heads recorded and CI reported there); nil for
// none. The escalation is checks_unverified, as a report held after the
// rounds: a person waives (or stops); there is no writer's turn to send
// back, so no retry (Escalation.discharge). Once waived, the checks are
// kept, so it is raised once.
func deferredEscalation(s *deferredState, id string, due bool) map[string]any {
	var anchor deferredCheck
	var commands []string
	var unverified []UnverifiedCheck
	var lines []string
	// The open asks the checks wait on, past their deadline: when every
	// check not kept here is one of theirs, a backed answer settles the
	// escalation (dischargeKeptTx needs none outstanding). Any other check
	// not kept, escalated or still asked, is one of the others.
	var asks []DischargeOpenAsk
	others := false
	for _, c := range s.checks {
		var why, line string
		st := s.standing(c, id)
		others = others || st != deferredKept && st != deferredOverdue
		switch st {
		case deferredRejected:
			why = clip(oneLine(cmp.Or(s.latest[c.Command].Reason, "no reason given")), escalatedItemMax)
			line = "deferred, then rejected by the conductor once the pull request was open: " + why
		case deferredOverdue:
			if a := s.asks[s.asked[c.Command][id]]; a != nil && a.Key != "" {
				if o := (DischargeOpenAsk{a.RunID, a.Turn, a.Key}); !slices.Contains(asks, o) {
					asks = append(asks, o)
				}
			} else {
				others = true
			}
			why = "the conductor did not answer the ask to keep it by its deadline"
			line = "deferred, then " + why
		case deferredPerson:
			if !due {
				continue
			}
			why = "no conductor decides this delivery to keep it"
			line = "deferred (" + clip(oneLine(cmp.Or(c.Reason, "no reason given")), escalatedItemMax) + "), and " + why
		default:
			continue
		}
		anchor = c
		commands = append(commands, c.Command)
		unverified = append(unverified, UnverifiedCheck{clip(oneLine(c.Command), escalatedItemMax), why})
		lines = append(lines, fmt.Sprintf("- %s: %s", c.Command, line))
	}
	if len(commands) == 0 {
		return nil
	}
	detail := map[string]any{"runId": anchor.RunID, "rounds": 0, "discharge": true, "commands": commands, "unverified": unverified,
		"message": "Deferred checks not kept:\n" + strings.Join(lines, "\n")}
	if len(asks) > 0 && !others {
		detail["asks"] = asks
	}
	return detail
}

// DischargeOpenAsk is a second checks ask a discharge escalation's checks
// wait on, unanswered past its deadline: answered backed at the current
// heads, it settles the escalation (dischargeKeptTx), so the conductor's
// escalation wake names it.
type DischargeOpenAsk struct {
	RunID string `json:"runId"`
	Turn  int64  `json:"turn"`
	Key   string `json:"key"`
}

// discharge says a checks_unverified escalation is of deferred checks only
// a person can settle once the pull request is open (deferredEscalation),
// not of a writer's held report.
func (e *Escalation) discharge() bool {
	if e == nil || e.Reason != ReasonChecksUnverified {
		return false
	}
	var d struct {
		Discharge bool `json:"discharge"`
	}
	e.decode(&d)
	return d.Discharge
}
