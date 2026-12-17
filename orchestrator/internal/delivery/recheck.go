package delivery

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
)

// RecheckAnswerWait is how long the conductor has to decide an escalation
// it holds once every Run its linked re-check wait names has ended (wait_for
// with escalation), counted from the latest of their ends. The owner chose
// it apart from ConductorAnswerWait, which still bounds everything else.
const RecheckAnswerWait = 15 * time.Minute

// holdRecheck bounds how long decide sleeps while a re-check holds the
// escalation: the wait's end nudges decide at once (nudgeRecheckedTx), but
// that nudge skips a delivery row another transaction holds, so decide
// also looks again this often.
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

// linkRecheckTx is wait_for's escalation: true, in its transaction (after
// liveConductor took the Chat lock): the task's delivery must have an open
// escalation its conductor holds, and the wait's runsEnded must name a Run
// of this conductor on this task that has not ended. Each runsEnded
// condition is marked with the escalation's identity.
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
	var runs []string
	for _, c := range conds {
		if c.Kind == condRunsEnded {
			runs = append(runs, c.Runs...)
		}
	}
	var running bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = ANY($1) AND task_id = $2 AND conductor_run_id = $3
		AND status IN ('pending', 'scheduled', 'starting', 'running', 'paused'))`, runs, ref.TaskID, ref.RunID).Scan(&running); err != nil {
		return err
	}
	if !running {
		return refuseText(rWaitEscalationNoRunningChild)
	}
	of := &recheckOf{Reason: e.Reason, RaisedAt: e.RaisedAt.UTC()}
	for i := range conds {
		if conds[i].Kind == condRunsEnded {
			conds[i].Escalation = of
		}
	}
	return nil
}

// recheckHoldTx is how long a re-check the conductor linked to e (wait_for
// with escalation) keeps e from the person; ok false when none does. Only
// the task's latest wait counts, and only while it is its live
// conductor's: one replaced, ended by its deadline or by its conductor, or
// linked to another escalation holds nothing. While the wait is open and a
// Run it names has not ended (read from runs, following restarts), it holds
// until the wait's deadline; once all of them ended (the wait open, or ended
// as held), the conductor has RecheckAnswerWait from the latest end. Both
// are capped at WaitMaxDeadline from the raise. Reads only.
func recheckHoldTx(ctx context.Context, tx pgx.Tx, taskID string, e *Escalation) (until time.Time, ok bool, err error) {
	if e == nil || e.RaisedAt == nil {
		return until, false, nil
	}
	var raw []byte
	var open bool
	var endedBy string
	var deadline time.Time
	err = tx.QueryRow(ctx, `SELECT w.conditions, w.ended_at IS NULL, COALESCE(w.ended_by, ''), w.deadline_at
		FROM conductor_waits w JOIN runs r ON r.id = w.conductor_run_id
		WHERE w.id = (SELECT id FROM conductor_waits WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1)
		  AND `+LiveConductor, taskID).Scan(&raw, &open, &endedBy, &deadline)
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
	if len(runs) == 0 {
		return until, false, nil
	}
	running := false
	var last time.Time
	for _, id := range runs {
		status, ended, err := latestRunEndTx(ctx, tx, id)
		if err != nil {
			return until, false, err
		}
		if !terminalRun(status) {
			running = true
			continue
		}
		if ended.After(last) {
			last = ended
		}
	}
	limit := e.RaisedAt.Add(WaitMaxDeadline)
	switch {
	case running && open:
		until = deadline
	case running:
		// Ended as held with a named Run still at work (wake any): the
		// re-check is not over, and no wait holds it.
		return until, false, nil
	default:
		until = last.Add(RecheckAnswerWait)
	}
	if until.After(limit) {
		until = limit
	}
	return until.UTC(), true, nil
}

// latestRunEndTx is a Run's status and end as runs keeps them, through its
// restarts (replaced_by), as the wait's own reading follows them.
func latestRunEndTx(ctx context.Context, tx pgx.Tx, id string) (string, time.Time, error) {
	var status string
	var ended *time.Time
	for range maxReplacements {
		var next *string
		if err := tx.QueryRow(ctx, `SELECT status::text, ended_at, replaced_by FROM runs WHERE id = $1`, id).
			Scan(&status, &ended, &next); err != nil {
			return "", time.Time{}, err
		}
		if next == nil {
			break
		}
		id = *next
	}
	var at time.Time
	if ended != nil {
		at = *ended
	} else if terminalRun(status) {
		// Ended with no time recorded: from now, the most it can be.
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&at); err != nil {
			return "", time.Time{}, err
		}
	}
	return status, at, nil
}

// nudgeRecheckedTx wakes the task's decide step at once when one of the
// waits ended (ids) was linked to an escalation: a hold may have ended, or
// its answer window begun. SKIP LOCKED: callers hold the Chat lock or the
// task's row, and a person's decision takes the delivery before the task,
// so this never waits on the delivery; a skipped nudge is caught by
// decide's own look again (holdRecheck).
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
