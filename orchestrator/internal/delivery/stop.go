package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// Stopping a task's live work: a person's abort of one Run, their Stop of
// the whole task, and Close or Archive, which stop what is live before the
// task ends. Kept Runs (keep) are stopped and held in lux for a resume
// (phases.Syncer.end); the others are let go.

// liveStatus (SQL, over runs): a Run not yet ended.
const liveStatus = `status IN ('pending', 'scheduled', 'starting', 'running', 'paused')`

// LockLiveWorkTx takes the task's Chat lock and its live conductor's row,
// the order a conductor's children and Chat take them in, before the
// caller locks the delivery and the task (LockEscalationTx). Returns the
// live conductor, "" for none. The conductor NO KEY UPDATE, as lockChildTx
// takes a child's parent: a child's follower re-checks its foreign keys to
// the conductor (KEY SHARE) while the caller waits for that child's row.
func LockLiveWorkTx(ctx context.Context, tx pgx.Tx, taskID string) (string, error) {
	if err := LockChat(ctx, tx, taskID); err != nil {
		return "", err
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT r.id FROM runs r WHERE r.task_id = $1 AND `+LiveConductor+`
		AND r.source_kind IS NULL FOR NO KEY UPDATE`, taskID).Scan(&id)
	if db.IsNotFound(err) {
		return "", nil
	}
	return id, err
}

// StopPhaseRunsTx aborts the task's live phase Runs, and runID with them
// when given. It selects by task, not attempt: a phase Run still live on an
// older attempt is stopped with the current one's. What they never read
// fails. With keep, each lux has is kept to resume. Returns the Runs
// aborted.
func StopPhaseRunsTx(ctx context.Context, tx pgx.Tx, org, projectID, taskID, runID, reason string, keep bool) ([]string, error) {
	rows, err := tx.Query(ctx, `UPDATE runs SET status = 'aborted', control = 'abort', control_requested_at = now(),
		control_reason = $3, ended_at = now(), keep = $4 AND lux_run_id IS NOT NULL
		WHERE (id = $1 OR task_id = $2 AND kind = 'agent' AND phase IS NOT NULL) AND source_kind IS NULL AND `+liveStatus+`
		RETURNING id`, runID, taskID, db.Nullable(reason), keep)
	if err != nil {
		return nil, err
	}
	aborted, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, id := range aborted {
		if err := FailUnreadTx(ctx, tx, RunRef{Org: org, ProjectID: projectID, TaskID: taskID, RunID: id}, time.Time{}, UnreadRunAborted); err != nil {
			return nil, err
		}
	}
	return aborted, nil
}

// AbortConductorTx ends the task's conductor as aborted: its publishes
// that moved nothing are refused (ErrPublishMoving while one moves the
// task branch). With keep, lux keeps it for a resume to go on with the
// same conversation; without, the next message in Chat starts another.
// Its children are the caller's (StopChildrenTx, or let go as its parent
// ended).
func AbortConductorTx(ctx context.Context, tx pgx.Tx, ref RunRef, reason string, keep bool) error {
	if _, err := tx.Exec(ctx, `SELECT id FROM runs WHERE id = $1 FOR NO KEY UPDATE`, ref.RunID); err != nil {
		return err
	}
	if err := RefuseUnmovedTx(ctx, tx, ref, "your conductor was stopped before it was published"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE runs SET status = 'aborted', control = 'abort', control_requested_at = now(),
		control_reason = $2, ended_at = now(), keep = $3 AND lux_run_id IS NOT NULL WHERE id = $1`,
		ref.RunID, db.Nullable(reason), keep)
	return err
}

// StopChildrenTx aborts every live child the task's conductors started
// (AbortChildTx). Returns them.
func StopChildrenTx(ctx context.Context, tx pgx.Tx, taskID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM runs WHERE task_id = $1 AND source_kind = 'task_conductor'
		AND child_stop_reason IS NULL AND `+liveStatus+` ORDER BY created_at, id`, taskID)
	if err != nil {
		return nil, err
	}
	children, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, id := range children {
		if err := AbortChildTx(ctx, tx, taskID, id); err != nil {
			return nil, err
		}
	}
	return children, nil
}

// Stopped is what StopAllTx stopped, and the task as it locked it.
type Stopped struct {
	ProjectID, TaskStatus string
	// The task's latest delivery, its row locked; nil for none.
	Delivery *Delivery
	// The conductor stopped, "" for none; its children; the phase Runs.
	Conductor           string
	Children, PhaseRuns []string
}

// All is every Run stopped: the phase Runs, the conductor, its children.
func (s Stopped) All() []string {
	out := slices.Clone(s.PhaseRuns)
	if s.Conductor != "" {
		out = append(out, s.Conductor)
	}
	return append(out, s.Children...)
}

// StopAllTx stops every live Run of the task, whatever its attempt — its
// phase Runs, its conductor and the conductors' children — and withholds
// its fixers' held answers (settleHeldOnEndTx), for a person's
// Stop (keep: the phase Runs and the conductor kept to resume) or Close and
// Archive (nothing kept).
// Locks as the writers it races take them: the Chat and the conductor's
// row (lockChild's prefix), the delivery and the task (LockEscalationTx),
// then the phase Runs (RestartRunTx's order after the task) and each child.
// A restart's replacement and a child, inserted referencing the conductor,
// take Chat first, which serialises them with this.
// locked, when given, runs once the delivery and task are locked and before
// anything stops: a refusal there stops nothing, and what it closes is
// closed while the Runs are still live.
func StopAllTx(ctx context.Context, tx pgx.Tx, org, taskID, reason string, keep bool, locked func(Stopped) error) (Stopped, error) {
	var out Stopped
	if err := tx.QueryRow(ctx, `SELECT project_id FROM tasks WHERE id = $1`, taskID).Scan(&out.ProjectID); err != nil {
		return out, err
	}
	conductor, err := LockLiveWorkTx(ctx, tx, taskID)
	if err != nil {
		return out, err
	}
	if _, out.Delivery, err = LockEscalationTx(ctx, tx, taskID); err != nil {
		return out, err
	}
	if err := tx.QueryRow(ctx, `SELECT status::text FROM tasks WHERE id = $1`, taskID).Scan(&out.TaskStatus); err != nil {
		return out, err
	}
	if locked != nil {
		if err := locked(out); err != nil {
			return out, err
		}
	}
	if out.PhaseRuns, err = StopPhaseRunsTx(ctx, tx, org, out.ProjectID, taskID, "", reason, keep); err != nil {
		return out, err
	}
	if out.Children, err = StopChildrenTx(ctx, tx, taskID); err != nil {
		return out, err
	}
	// No later step posts the fixers' held answers: withheld, under the
	// Chat lock taken above, while the conductor is still live to be told.
	if err := settleHeldOnEndTx(ctx, tx, org, taskID, withheldStopped, nil); err != nil {
		return out, err
	}
	if conductor != "" {
		if err := AbortConductorTx(ctx, tx, RunRef{Org: org, ProjectID: out.ProjectID, TaskID: taskID, RunID: conductor}, reason, keep); err != nil {
			return out, err
		}
		out.Conductor = conductor
	}
	return out, nil
}

// NotInProgressError is a Stop of a task that is not in progress (InProgress).
type NotInProgressError struct{ TaskID, Status string }

func (e NotInProgressError) Error() string {
	return fmt.Sprintf("task %s is %s: only a task in progress can be stopped", e.TaskID, e.Status)
}

// InProgress says a task is between its start and its end, with a delivery
// going on: what Stop stops. With queued, a queued task with a live
// delivery (parked on a blocker added after its start) is too: a
// supersede stops it, a person's Stop does not.
func InProgress(status string, d *Delivery, queued bool) bool {
	if d == nil || !d.Live() || Ended(status) {
		return false
	}
	return !NotStarted(status) || queued && status == "queued"
}

// WireDecider is who decides a delivery, as /stop and /recover say it:
// conductor for a chatty conductor, policy for a quiet one or Deliver's.
func WireDecider(st *State) string {
	if st.Decider == DeciderConductor && st.Voice != VoiceQuiet {
		return DeciderConductor
	}
	return DeciderPolicy
}

// StopTaskTx is a person's Stop of a task in progress: every live Run
// stopped and kept to resume, the delivery halted where it stands, the
// task aborted for why, each Run's end recorded (run.aborted) as by, by
// the actor. Refused with NotInProgressError before anything stops. Its
// Stop (the API's and a chat card's), and a supersede of a task by another
// on the same branch (queued: a queued task with a live delivery is
// stopped too). Returns what it stopped and the delivery's decider.
func StopTaskTx(ctx context.Context, tx pgx.Tx, org, taskID, note, why, by, actorType, actorID string, queued bool) (Stopped, string, error) {
	stopped, err := StopAllTx(ctx, tx, org, taskID, note, true, func(locked Stopped) error {
		if !InProgress(locked.TaskStatus, locked.Delivery, queued) {
			return NotInProgressError{TaskID: taskID, Status: locked.TaskStatus}
		}
		return StopEscalationTx(ctx, tx, org, locked.Delivery, actorType, actorID)
	})
	if err != nil {
		return stopped, "", err
	}
	d := stopped.Delivery
	decider := WireDecider(&d.State)
	if _, err := SetTaskStatusTx(ctx, tx, org, stopped.ProjectID, taskID, "", "aborted", why); err != nil {
		return stopped, "", err
	}
	if err := HaltDeliveryTx(ctx, tx, org, d, stopped.Conductor, why, actorType, actorID); err != nil {
		return stopped, "", err
	}
	for _, id := range stopped.All() {
		if _, err := ledger.Append(ctx, tx, ledger.Event{Type: "run.aborted", OrganizationID: org, ProjectID: stopped.ProjectID, TaskID: taskID,
			RunID: id, ActorType: actorType, ActorID: actorID, Source: ledger.SourceOrchestrator, CorrelationID: taskID,
			Payload: map[string]any{"reason": db.Nullable(note), "by": by}}); err != nil {
			return stopped, "", err
		}
	}
	return stopped, decider, nil
}

// HaltDeliveryTx stops the task's live delivery for a person's Stop, so a
// pick-up can carry it on (Recover): the conductor stopped with it named
// (Halt), an escalation waiting on a person stopped (StopEscalationTx, if
// the caller has not already), and the workflow aborted. The caller holds
// the delivery's row (LoadDelivery).
func HaltDeliveryTx(ctx context.Context, tx pgx.Tx, org string, d *Delivery, conductor, why, actorType, actorID string) error {
	if err := StopEscalationTx(ctx, tx, org, d, actorType, actorID); err != nil {
		return err
	}
	st := d.State
	st.Halt = &Halt{Conductor: conductor}
	if len(st.PendingRunIDs) == 0 {
		st.Halt.At = d.Step
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET state = $2::jsonb WHERE id = $1`, d.WorkflowID, raw); err != nil {
		return err
	}
	d.State = st
	return workflow.AbortTx(ctx, tx, d.WorkflowID, why)
}

// StopEscalationTx decides an escalation waiting on a person as Stop does:
// the conductor's questions about it closed with decision stop, and it is
// kept as where the delivery stopped (State.Stopped), in d.State for the
// caller to write. Before the conductor stops: its end cancels its open
// questions with no decision recorded.
func StopEscalationTx(ctx context.Context, tx pgx.Tx, org string, d *Delivery, actorType, actorID string) error {
	e := d.State.Escalation
	if e == nil || e.Decided != nil {
		return nil
	}
	if err := closeEscalationQuestionsTx(ctx, tx, org, d.State.ProjectID, d.State.TaskID, EscalationKey(d.WorkflowID, d.State.Escalations),
		EscalationDecision{Action: "stop", ActorType: actorType, ActorID: actorID, Halting: true}, false, ""); err != nil {
		return err
	}
	d.State.Stopped, d.State.Escalation = e, nil
	return nil
}
