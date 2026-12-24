package delivery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// A pull request merged or closed on GitHub ends the delivery from whatever
// step it is at once a pull request exists. Every step that parks while the
// delivery has one also waits on pr.ended (awaitEnded), and a step woken by
// it first ends the loop when the recorded states say it is over (endable).
// awaitPullRequest is not wrapped: it reads the end itself, from either.
//
// Closed is not yet over: people close and reopen a pull request within
// moments, to run its checks again. With every one closed and none merged,
// the end waits closeGrace from the last close, then for GitHub to say they
// are still closed (endStates). Until then nothing is stopped, withdrawn,
// told or pushed (CloseUndecidedTx, HoldsPushTx).

// closeGrace is how long a delivery whose pull requests are all closed
// waits for a reopen before it ends, from the last close dude recorded.
const closeGrace = 2 * time.Minute

// closeGraceRecheck is how often the wait looks at the recorded states: a
// Wait holds every signal back, a reopen's too, and what comes after a
// reopen should not sit out the rest of the grace.
const closeGraceRecheck = 10 * time.Second

// How long past the grace GitHub refusing to say whether they are still
// closed (a token revoked, a repository gone) is asked again, and how often
// at most: then the recorded states decide, for nothing else would end the
// delivery, or let go of what waits on its end.
const (
	closeRefusedFor   = 10 * time.Minute
	closeRefusedRetry = 30 * time.Second
)

// endStates are the delivery's pull requests' states for deciding whether
// it is over: as recorded, unless all are closed and none merged. Then it is
// a Wait until closeGrace has passed, the step's signals kept unread, and
// after it the states as GitHub has them now, or as recorded once it has
// refused to say for closeRefusedFor.
func (w *steps) endStates(ctx context.Context, sc workflow.StepContext, st *State) ([]PullRequestState, error) {
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil || !allClosed(states) {
		return states, err
	}
	var last time.Time
	for _, p := range states {
		if p.ClosedAt != nil && p.ClosedAt.After(last) {
			last = *p.ClosedAt
		}
	}
	if left := time.Until(last.Add(closeGrace)); left > 0 {
		return nil, workflow.Wait{After: min(left, closeGraceRecheck), Why: "the pull request was closed: waiting for a reopen before ending"}
	}
	if w.s.SyncPullRequest == nil {
		return states, nil
	}
	var refused error
	for _, p := range states {
		if err := w.s.SyncPullRequest(ctx, sc.OrganizationID, p.ID); err != nil {
			err = fmt.Errorf("reading whether %s#%d is still closed: %w", p.Repo, p.Number, err)
			if forge.Transient(err) {
				return nil, forgeWait(err)
			}
			refused = err
		}
	}
	states, err = w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err == nil && refused != nil && allClosed(states) {
		// A Wait, not a failed attempt: with its signal unread the step is
		// runnable at once, and the attempts would be spent in a moment.
		// GitHub's own wait is kept to, but not past the last ask.
		if left := time.Until(last.Add(closeGrace + closeRefusedFor)); left > 0 {
			return nil, workflow.Wait{After: min(max(forge.RetryAfter(refused), closeRefusedRetry), left), Why: refused.Error()}
		}
	}
	return states, err
}

// allClosed says every one of states is closed, none merged.
func allClosed(states []PullRequestState) bool {
	return len(states) > 0 && countStates(states).closed == len(states)
}

// closeUndecided (SQL, over workflow_runs w) is allClosed as recorded, of a
// delivery still live to decide on it.
const closeUndecided = `(w.status IN ('running', 'waiting')
	AND EXISTS (SELECT 1 FROM pull_requests p WHERE p.task_id = w.task_id AND w.state->'pullRequestIds' ? p.id)
	AND NOT EXISTS (SELECT 1 FROM pull_requests p WHERE p.task_id = w.task_id AND w.state->'pullRequestIds' ? p.id AND p.state <> 'closed'))`

// CloseUndecidedTx says the delivery's pull requests are all closed and it
// has not ended for it: whether they are finished is its to say (endStates).
func CloseUndecidedTx(ctx context.Context, tx pgx.Tx, workflowRunID string) (undecided bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs w WHERE w.id = $1 AND `+closeUndecided+`)`,
		workflowRunID).Scan(&undecided)
	return undecided, err
}

// endUnread (SQL, over workflow_runs w): pr.ended is in the delivery's
// inbox, as the grace keeps it. What waits for the delivery to decide waits
// only while this will have it decide: with no signal coming (lost with a
// crash), a held fixer would never finish and the delivery would wait on it
// for good. Not the terminal pr.feedback sent with it: only awaitPullRequest
// reads that one, and a delivery gone on to other work never does.
const endUnread = `EXISTS (SELECT 1 FROM workflow_signals s
	WHERE s.workflow_run_id = w.id AND s.consumed_at IS NULL AND s.name = '` + SignalPullRequestEnded + `')`

// closeHeld (SQL, over workflow_runs w) is closeUndecided, endUnread.
const closeHeld = `(` + closeUndecided + ` AND ` + endUnread + `)`

// pushHeld (SQL, over workflow_runs w): none of the delivery's pull requests
// is open and it has yet to read so. Merged ones count: reopened and merged
// within the grace, the writer is stopped only once the delivery's step,
// asleep for the grace, wakes.
const pushHeld = `(w.status IN ('running', 'waiting') AND ` + endUnread + `
	AND EXISTS (SELECT 1 FROM pull_requests p WHERE p.task_id = w.task_id AND w.state->'pullRequestIds' ? p.id)
	AND NOT EXISTS (SELECT 1 FROM pull_requests p WHERE p.task_id = w.task_id AND w.state->'pullRequestIds' ? p.id
		AND p.state IN ('open', 'draft')))`

// closeHeldOn (SQL, over pull_requests pr) is closeHeld of the delivery pr is of.
const closeHeldOn = `EXISTS (SELECT 1 FROM workflow_runs w WHERE w.task_id = pr.task_id
	AND w.state->'pullRequestIds' ? pr.id AND ` + closeHeld + `)`

// HoldsPushTx says nothing may be pushed to the task's branch for now: its
// delivery has yet to decide on its pull requests' end (pushHeld). Released
// by a reopen or as the delivery reads the end, so nothing that comes before
// that reading may wait for what this holds: a step's wait for a writer is
// a writerWait, and a publish is held before it is moving (ErrPublishHeld).
func HoldsPushTx(ctx context.Context, tx pgx.Tx, taskID string) (held bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs w WHERE w.task_id = $1 AND w.workflow_type = $2
		AND `+pushHeld+`)`, taskID, WorkflowType).Scan(&held)
	return held, err
}

// endable wraps a delivery step: woken by pr.ended, it ends the loop
// (endedBeforeOpening) instead of running, when none is open any more.
func (w *steps) endable(step workflow.Step) workflow.Step {
	return func(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
		if !prEnded(sc) {
			res, err := step(ctx, sc)
			if errors.As(err, new(writerWait)) {
				return w.endedForWriter(ctx, sc, res, err)
			}
			return res, err
		}
		st, err := load(sc)
		if err != nil {
			return workflow.Result{}, err
		}
		if e := st.Escalation; e != nil && e.Reason == "pull_request_closed" {
			// The person is asked, or has just decided, about these ends:
			// only a further one, which changes what they may choose, asks again.
			states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
			if err != nil {
				return workflow.Result{}, err
			}
			if e.counts() == countStates(states) {
				return step(ctx, sc)
			}
		}
		// Only with none open: a mixed end leaves the step to run, a sibling's
		// fixer at work included. The person is asked about it by
		// awaitPullRequest, from the close's terminal pr.feedback, or by the
		// question hold (holdForQuestions) when a reviewer's question holds
		// the step; a close they chose to wait past is not asked about again
		// (State.WaitedPastClosed).
		res, ended, err := w.endedBeforeOpening(ctx, sc, st)
		if err != nil || ended {
			return res, err
		}
		return step(ctx, sc)
	}
}

// writerWait is a step's Wait for a live writer of the task branch. A step
// a plain transition reached awaits no signal, so it never sees pr.ended,
// which is what the writer's held push waits on (pushHeld).
type writerWait struct{ workflow.Wait }

func (e writerWait) Unwrap() error { return e.Wait }

// endedForWriter goes on from a step's writerWait: with the writer's push
// held, the delivery ends here (endedBeforeOpening) as it would the next
// time it parked, for neither would ever go on.
func (w *steps) endedForWriter(ctx context.Context, sc workflow.StepContext, res workflow.Result, wait error) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	var held bool
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) (err error) {
		held, err = HoldsPushTx(ctx, tx, st.TaskID)
		return err
	}); err != nil {
		return workflow.Result{}, err
	}
	if held {
		if end, ended, err := w.endedBeforeOpening(ctx, sc, st); ended || err != nil {
			return end, err
		}
	}
	return res, wait
}

// prEnded says whether the signals carry pr.ended.
func prEnded(sc workflow.StepContext) bool {
	return slices.ContainsFunc(sc.Signals, func(s workflow.Signal) bool { return s.Name == SignalPullRequestEnded })
}

// awaitEnded is the definition's Recheck: recheck's, then pr.ended added to
// any signals a step parks on while the delivery has a pull request, the
// conductor's decision recheck parks on included.
func (w *steps) awaitEnded(ctx context.Context, tx pgx.Tx, sc workflow.StepContext, res workflow.Result) (workflow.Result, bool, error) {
	next, changed, err := w.recheck(ctx, tx, sc, res)
	if err != nil {
		return next, changed, err
	}
	if !changed {
		next = res
	}
	if len(next.AwaitSignals) == 0 || slices.Contains(next.AwaitSignals, SignalPullRequestEnded) {
		return next, changed, nil
	}
	st, ok := next.State.(*State)
	if !ok {
		// A result that keeps the state: the one the step claimed.
		if st, err = load(sc); err != nil {
			return next, changed, err
		}
	}
	if len(st.PullRequestIDs) == 0 {
		return next, changed, nil
	}
	next.AwaitSignals = append(slices.Clip(next.AwaitSignals), SignalPullRequestEnded)
	return next, true, nil
}

type prCounts struct{ open, merged, closed int }

func countStates(states []PullRequestState) prCounts {
	var c prCounts
	for _, p := range states {
		switch p.State {
		case forge.StateMerged:
			c.merged++
		case forge.StateClosed:
			c.closed++
		default:
			c.open++
		}
	}
	return c
}

// counts reads a pull_request_closed escalation's detail as pullRequestEnded wrote it.
func (e *Escalation) counts() prCounts {
	open, _ := e.detail("open")
	merged, _ := e.detail("merged")
	closed, _ := e.detail("closed")
	return prCounts{int(open), int(merged), int(closed)}
}

// closedNotWaitedPast says p is closed and the person did not choose to
// wait past it (WaitedPastClosed): a close they have not been asked about.
func (st *State) closedNotWaitedPast(p PullRequestState) bool {
	return p.State == forge.StateClosed && !slices.Contains(st.WaitedPastClosed, p.ID)
}

// closedBeyondWait says one of states is closedNotWaitedPast.
func (st *State) closedBeyondWait(states []PullRequestState) bool {
	return slices.ContainsFunc(states, st.closedNotWaitedPast)
}

// waitPastClosed records the pull requests closed now as ones the person
// chose to wait past.
func (st *State) waitPastClosed(states []PullRequestState) {
	for _, p := range states {
		if st.closedNotWaitedPast(p) {
			st.WaitedPastClosed = append(st.WaitedPastClosed, p.ID)
		}
	}
}

// heldPullRequestEnded ends the delivery (endLoop) when its pull requests'
// recorded states say the loop is over: none open, or one closed that the
// person has not waited past (a person's decision). Merged ones beside open
// ones are not an end: the rest are still to be reviewed.
func (w *steps) heldPullRequestEnded(ctx context.Context, sc workflow.StepContext, st *State) (workflow.Result, bool, error) {
	if len(st.PullRequestIDs) == 0 {
		return workflow.Result{}, false, nil
	}
	states, err := w.endStates(ctx, sc, st)
	if err != nil {
		return workflow.Result{}, false, err
	}
	if c := countStates(states); c.open > 0 && !st.closedBeyondWait(states) {
		return workflow.Result{}, false, nil
	}
	return w.endLoop(ctx, sc, st, states)
}

// endedBeforeOpening ends the delivery (endLoop) when none of its pull
// requests is open as recorded, whether or not pr.ended was ever sent: no
// pull request is opened and no fix promoted past the loop's end. A mixed
// end a person chose to wait on still has one open, so it is not asked again.
func (w *steps) endedBeforeOpening(ctx context.Context, sc workflow.StepContext, st *State) (workflow.Result, bool, error) {
	if len(st.PullRequestIDs) == 0 {
		return workflow.Result{}, false, nil
	}
	states, err := w.endStates(ctx, sc, st)
	if err != nil || countStates(states).open > 0 {
		return workflow.Result{}, false, err
	}
	res, _, err := w.endLoop(ctx, sc, st, states)
	return res, true, err
}

// closedBeforeOpening is endedBeforeOpening for pull requests all closed
// alone: a step that posts, opens or asks on them waits out the grace too,
// while work past a merged one still gets a pull request of its own.
func (w *steps) closedBeforeOpening(ctx context.Context, sc workflow.StepContext, st *State) (workflow.Result, bool, error) {
	if len(st.PullRequestIDs) == 0 {
		return workflow.Result{}, false, nil
	}
	states, err := w.endStates(ctx, sc, st)
	if err != nil || !allClosed(states) {
		return workflow.Result{}, false, err
	}
	res, _, err := w.endLoop(ctx, sc, st, states)
	return res, true, err
}

// endLoop ends the pull request loop wherever the delivery stands: the
// task's live phase Runs aborted, a
// decision pending for the conductor dropped, an escalation waiting on a
// person withdrawn; then the outcome is pullRequestEnded's.
func (w *steps) endLoop(ctx context.Context, sc workflow.StepContext, st *State, states []PullRequestState) (workflow.Result, bool, error) {
	c := countStates(states)
	why, action := "the pull request was merged", "done"
	if c.closed > 0 {
		why, action = "the pull request was closed", "stop"
	}
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		// The delivery's row and the task's before the Runs, as Stop takes
		// them; the escalation is read under that lock, so a person's
		// decision committed meanwhile is not withdrawn after it.
		_, d, err := LockEscalationTx(ctx, tx, st.TaskID)
		if err != nil {
			return err
		}
		if _, err := StopPhaseRunsTx(ctx, tx, sc.OrganizationID, st.ProjectID, st.TaskID, "", why, false); err != nil {
			return err
		}
		if st.Decision != nil {
			// Not yet told, the conductor is not asked for a decision nobody waits on.
			if _, err := tx.Exec(ctx, `UPDATE conductor_wakes SET delivered_at = now()
				WHERE task_id = $1 AND key = $2 AND delivered_at IS NULL`,
				st.TaskID, fmt.Sprintf("%s:decision:%d", sc.WorkflowRunID, st.Decisions)); err != nil {
				return err
			}
		}
		if d != nil && d.WorkflowID == sc.WorkflowRunID && d.State.Escalation != nil && d.State.Escalation.Decided == nil {
			return withdrawEscalationTx(ctx, tx, sc, st, d.State.Escalation, action, "forge",
				"Withdrawn: "+why+" on GitHub, which ends the delivery.")
		}
		return nil
	}); err != nil {
		return workflow.Result{}, true, err
	}
	if st.Decision != nil {
		// Each decision's wake is its own: a later one must not reuse this key.
		st.Decision = nil
		st.Decisions++
	}
	st.Escalation, st.Directed, st.Integration, st.FixRange, st.PRFixAfter = nil, nil, nil, nil, nil
	st.SimplifyRetried = false
	st.PendingRunIDs, st.ReviewRunIDs, st.PRFeedback, st.QuestionsHeld = nil, nil, nil, false
	res, finished, err := w.pullRequestEnded(ctx, sc, st, states)
	if res.State == nil {
		// Ended here, the delivery keeps nothing it was waiting on.
		res.State = st
	}
	return res, finished, err
}

// withdrawEscalationTx records that the escalation waits on nobody now, as
// ChecksFinishedTx records one the checks settled: decided by the system
// (task.decided by actorID, with note, which ends the banner), the
// conductor's questions about it closed, a failed Run kept to resume let
// go.
func withdrawEscalationTx(ctx context.Context, tx pgx.Tx, sc workflow.StepContext, st *State, e *Escalation, action, actorID, note string) error {
	if err := closeEscalationQuestionsTx(ctx, tx, sc.OrganizationID, st.ProjectID, st.TaskID,
		EscalationKey(sc.WorkflowRunID, st.Escalations),
		EscalationDecision{Action: action, ActorType: ledger.ActorSystem, ActorID: actorID}, false, ""); err != nil {
		return err
	}
	if err := ReleaseKeptTx(ctx, tx, st.TaskID); err != nil {
		return err
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{Type: EvTaskDecided, OrganizationID: sc.OrganizationID, ProjectID: st.ProjectID,
		TaskID: st.TaskID, ActorType: ledger.ActorSystem, ActorID: actorID, Source: ledger.SourceOrchestrator,
		CorrelationID: st.TaskID, Payload: map[string]any{"reason": e.Reason, "action": action, "note": note}})
	return err
}
