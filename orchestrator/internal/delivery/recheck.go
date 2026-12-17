package delivery

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
)

// RecheckAnswerWait is how long the conductor has to decide an escalation
// it holds once every Run of its linked re-check has ended, counted from
// the latest end. The owner chose it apart from ConductorAnswerWait.
const RecheckAnswerWait = 15 * time.Minute

// holdRecheck is how often decide looks again while a re-check holds: the
// wait's end nudges decide (nudgeRecheckedTx), but the nudge skips a
// locked delivery row.
const holdRecheck = time.Minute

// recheckOf is an escalation's identity, as a linked wait records it: its
// reason and when it was raised. One settled and raised again is another.
type recheckOf struct {
	Reason   string    `json:"reason"`
	RaisedAt time.Time `json:"raisedAt"`
}

func (r *recheckOf) is(e *Escalation) bool {
	return r != nil && e != nil && e.RaisedAt != nil && r.Reason == e.Reason && r.RaisedAt.Equal(*e.RaisedAt)
}

// terminalRun is a Run status that will not change by itself.
func terminalRun(status string) bool {
	return status == "completed" || status == "failed" || status == "aborted"
}

// linkRecheckTx is wait_for's escalation: true, run after liveConductor
// took the Chat lock. It refuses unless the conductor holds the task's open
// escalation and every runsEnded Run, as restarted now, is one this
// conductor started on this task, at least one still running; then it
// marks each runsEnded condition with the escalation's identity.
func linkRecheckTx(ctx context.Context, tx pgx.Tx, ref RunRef, conds []waitCond) error {
	d, err := ReadDelivery(ctx, tx, ref.TaskID)
	if err != nil {
		return err
	}
	var e *Escalation
	if d != nil {
		e = d.State.Escalation
	}
	if e == nil || e.Decided != nil || e.HeldBy() != HolderConductor || e.RaisedAt == nil {
		return refuseText(rWaitEscalationNotHeld)
	}
	of := &recheckOf{Reason: e.Reason, RaisedAt: e.RaisedAt.UTC()}
	running := false
	for i := range conds {
		if conds[i].Kind != condRunsEnded {
			continue
		}
		for _, id := range conds[i].Runs {
			r, err := currentRunTx(ctx, tx, id)
			if db.IsNotFound(err) {
				return refuseText(rWaitEscalationNoRunningChild)
			}
			if err != nil {
				return err
			}
			if r.taskID != ref.TaskID || r.conductor != ref.RunID {
				return refuseText(rWaitEscalationNoRunningChild)
			}
			running = running || !terminalRun(r.status)
		}
		conds[i].Escalation = of
	}
	if !running {
		return refuseText(rWaitEscalationNoRunningChild)
	}
	return nil
}

// recheckHoldTx is until when the conductor's re-check linked to e keeps e
// from the person; ok false when none does. Reads only.
//
// Only the live conductor's latest linked wait counts, the open one first:
// it holds while open, or after it ended as held (an unlinked wait opened
// since leaves that window standing). Replaced, ended by deadline or by its
// conductor, or linked to another escalation, it holds nothing. Only Runs
// of the wait's conductor count: while one runs and the wait is open, it
// holds to the wait's deadline; once all ended, RecheckAnswerWait from the
// latest end. Either is capped at WaitMaxDeadline from the raise.
func recheckHoldTx(ctx context.Context, tx pgx.Tx, taskID string, e *Escalation) (until time.Time, ok bool, err error) {
	if e == nil || e.RaisedAt == nil {
		return until, false, nil
	}
	var raw []byte
	var open bool
	var endedBy, conductor string
	var deadline, since time.Time
	err = tx.QueryRow(ctx, `SELECT w.conditions, w.ended_at IS NULL, COALESCE(w.ended_by, ''), w.deadline_at, w.conductor_run_id,
		COALESCE(w.ended_at, w.created_at)
		FROM conductor_waits w JOIN runs r ON r.id = w.conductor_run_id
		WHERE w.task_id = $1 AND `+LiveConductor+`
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(w.conditions) c WHERE c ? 'escalation')
		ORDER BY (w.ended_at IS NULL) DESC, w.created_at DESC, w.id DESC LIMIT 1`, taskID).
		Scan(&raw, &open, &endedBy, &deadline, &conductor, &since)
	if db.IsNotFound(err) {
		return until, false, nil
	}
	if err != nil {
		return until, false, err
	}
	if !open && endedBy != WaitHeld {
		return until, false, nil
	}
	var conds []waitCond
	if err := json.Unmarshal(raw, &conds); err != nil {
		return until, false, err
	}
	var runs []string
	for _, c := range conds {
		if c.Kind == condRunsEnded && c.Escalation.is(e) {
			runs = append(runs, c.Runs...)
		}
	}
	running, counted := false, false
	var last time.Time
	for _, id := range runs {
		r, err := currentRunTx(ctx, tx, id)
		if err != nil {
			return until, false, err
		}
		if r.conductor != conductor {
			continue
		}
		counted = true
		if !terminalRun(r.status) {
			running = true
			continue
		}
		if ended := r.endedOr(since); ended.After(last) {
			last = ended
		}
	}
	if !counted {
		return until, false, nil
	}
	limit := e.RaisedAt.Add(WaitMaxDeadline)
	switch {
	case running && open:
		until = deadline
	case running:
		// Ended as held with a named Run still at work: no wait holds it.
		return until, false, nil
	default:
		until = last.Add(RecheckAnswerWait)
	}
	if until.After(limit) {
		until = limit
	}
	return until.UTC(), true, nil
}

// currentRun is a Run as runs keeps it now, through its restarts.
type currentRun struct {
	status, taskID, conductor string
	ended                     *time.Time
}

// endedOr is when the terminal Run ended, or fallback (its linked wait's
// end, or opening while open) when runs recorded none: never now(), which
// would restart the window on every look.
func (r currentRun) endedOr(fallback time.Time) time.Time {
	if r.ended != nil {
		return *r.ended
	}
	return fallback
}

// currentRunTx is Run id as it is now, following its restarts
// (replaced_by) as the wait's own reading does.
func currentRunTx(ctx context.Context, tx pgx.Tx, id string) (currentRun, error) {
	var r currentRun
	for range maxReplacements {
		var next *string
		if err := tx.QueryRow(ctx, `SELECT status::text, ended_at, replaced_by, COALESCE(task_id, ''), COALESCE(conductor_run_id, '')
			FROM runs WHERE id = $1`, id).Scan(&r.status, &r.ended, &next, &r.taskID, &r.conductor); err != nil {
			return currentRun{}, err
		}
		if next == nil {
			break
		}
		id = *next
	}
	return r, nil
}

// nudgeRecheckedTx wakes decide at once when one of the ended waits (ids)
// was linked: a hold may have ended, or its answer window begun. SKIP
// LOCKED: callers hold the Chat lock or the task's row, while a person's
// decision locks the delivery before the task; holdRecheck catches a
// skipped nudge.
func nudgeRecheckedTx(ctx context.Context, tx pgx.Tx, taskID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var linked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conductor_waits w, jsonb_array_elements(w.conditions) c
		WHERE w.id = ANY($1) AND c ? 'escalation')`, ids).Scan(&linked); err != nil || !linked {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET wake_at = now() WHERE id IN (
		SELECT id FROM workflow_runs WHERE task_id = $1 AND workflow_type = $2 AND status = 'waiting' AND step = 'decide'
		  AND state->'escalation'->>'holder' = 'conductor' AND NOT state->'escalation' ? 'decided'
		  AND (wake_at IS NULL OR wake_at > now())
		FOR UPDATE SKIP LOCKED)`, taskID, WorkflowType)
	return err
}
