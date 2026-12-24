package delivery

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ids"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// A conductor's wait (wait_for, conductor_waits): what it waits on — Runs
// of its task ending, a pull request's checks becoming final on a head —
// and a deadline every wait has. One open wait per task: a new one
// replaces it. The phase syncer evaluates open waits each sweep
// (EvaluateWaitTx) and, once one holds or its deadline passes, records one
// wake reason (kind WakeWait, key "wait:<id>") and ends it in the same
// transaction. It reads only what dude already keeps: Runs' statuses and
// pull_requests, which webhooks and the reconciler keep fresh. Nothing
// else is woken or held back by it: dude's own wakes come as they do.

// WakeWait is the conductor_wakes kind for a conductor's wait that held or
// reached its deadline.
const WakeWait = "wait"

// Ledger events of a wait, on the conductor's Run. Payloads:
// {waitId, conditions, wake, deadlineAt} and {waitId, by, held, of}.
const (
	EvConductorWaiting   = "conductor.waiting"
	EvConductorWaitEnded = "conductor.wait_ended"
)

// Bounds of a wait.
const (
	WaitMinDeadline   = time.Minute
	WaitMaxDeadline   = 24 * time.Hour
	WaitMaxConditions = 8
	WaitMaxRuns       = 8
	// An after condition waits at least this long: a shorter one is a
	// deadline.
	WaitMinAfter  = 30 * time.Minute
	WaitNoteMax   = 500
	waitLineChars = 2000
)

// How a wait ended (conductor_waits.ended_by).
const (
	WaitHeld           = "held"
	WaitDeadline       = "deadline"
	WaitReplaced       = "replaced"
	WaitTaskEnded      = "task_ended"
	WaitConductorEnded = "conductor_ended"
)

// WaitCondition is one condition as the conductor names it: exactly one
// of its fields.
type WaitCondition struct {
	RunsEnded     []string     `json:"runsEnded,omitempty"`
	PRChecksFinal *PRChecksAsk `json:"prChecksFinal,omitempty"`
	// A workflow run_workflow dispatched (its dispatchId) reached a
	// terminal outcome: completed, unknown, or dude cannot see it. One
	// GitHub refused (failed) is refused: nothing ran.
	WorkflowEnded string `json:"workflowEnded,omitempty"`
	// A time passed since the wait opened: a Go duration, from
	// WaitMinAfter, before the wait's deadline.
	After string `json:"after,omitempty"`
	// Another task on this task's epic changing: its status moving, or it
	// being stopped or closed.
	SiblingTask *SiblingTaskAsk `json:"siblingTask,omitempty"`
	// Any pull request the organisation's GitHub can read being merged or
	// closed.
	PREnded *PREndedAsk `json:"prEnded,omitempty"`
	// A URL's response status matching, or not matching, a status.
	URL *URLAsk `json:"url,omitempty"`
}

// PREndedAsk names a pull request (owner/repo#123, repo#123 or #123 in this
// task's project) and how it is waited on to end: merged, closed (without
// merging) or any (the default).
type PREndedAsk struct {
	PR  string `json:"pr"`
	How string `json:"how,omitempty"`
}

// How a pull request is waited on to end.
const (
	PREndedMerged = "merged"
	PREndedClosed = "closed"
	PREndedAny    = "any"
)

// URLAsk names a public http(s) URL and the status its response is waited
// on to have: a code (200) or a class (2xx, 5xx), 2xx by default; Not
// waits for it not to have it (a timeout or a connection error included).
type URLAsk struct {
	URL    string `json:"url"`
	Status string `json:"status,omitempty"`
	Not    bool   `json:"not,omitempty"`
}

// SiblingTaskAsk names a task on this task's epic (its key or id) and what
// it is waited on to become (SiblingBecomes); none for any change.
type SiblingTaskAsk struct {
	Task    string   `json:"task"`
	Becomes []string `json:"becomes,omitempty"`
}

// What a sibling task is waited on to become. started is a move to running
// from anything else; stopped and closed are a task.stopped and a
// task.closed event; the rest are a move to that status. Each counts only
// after the wait opened: a task already there waits for a change.
const (
	BecomesStarted      = "started"
	BecomesStopped      = "stopped"
	BecomesReview       = "review"
	BecomesReadyToMerge = "ready_to_merge"
	BecomesAwaitHuman   = "awaiting_human"
	BecomesDone         = "done"
	BecomesFailed       = "failed"
	BecomesAborted      = "aborted"
	BecomesClosed       = "closed"
)

// SiblingBecomes are the becomes values, in the order they are listed.
var SiblingBecomes = []string{BecomesStarted, BecomesStopped, BecomesReview, BecomesReadyToMerge, BecomesAwaitHuman,
	BecomesDone, BecomesFailed, BecomesAborted, BecomesClosed}

// EvTaskStopped is a person's Stop of a task (api/stop.go, supersede.go).
const EvTaskStopped = "task.stopped"

// PRChecksAsk names a pull request (12, #12, repo#12) and the head its
// checks are waited on at: a full SHA, or "" for its head now.
type PRChecksAsk struct {
	PR   string `json:"pr"`
	Head string `json:"head,omitempty"`
}

// WaitAsk is a wait_for call.
type WaitAsk struct {
	Conditions []WaitCondition
	// "all" (or "") or "any".
	Wake     string
	Deadline string
	Note     string
	// The tool call's id: a retried call is the same wait.
	CallKey string
	// This wait is the conductor's re-check of the escalation it holds now
	// (wait_for's escalation): its runsEnded Runs, children of this
	// conductor, hold the escalation from the person while they run
	// (recheckHoldTx).
	Escalation bool
	// The reads of pull requests dude does not track that prEnded
	// conditions name, made before the call's transaction
	// (PrereadWaitPRs), by prReadKey.
	PRReads map[string]PRRead
}

// WaitOpened is what a wait_for call did: opened (or found, for a retried
// call) WaitID, or found it holds already (Holds, with its Digest) and
// opened nothing. DecisionPoint is the decision the delivery waits on from
// the conductor at the call, "" for none.
type WaitOpened struct {
	WaitID        string
	DeadlineAt    time.Time
	Holds         bool
	Digest        string
	DecisionPoint string
}

// waitCond is a condition as stored (conductor_waits.conditions).
type waitCond struct {
	Kind string   `json:"kind"`
	Runs []string `json:"runs,omitempty"`
	// runs_ended of a wait_for with escalation: the escalation this wait
	// re-checks, by its identity (reason and when it was raised).
	Escalation *recheckOf `json:"escalation,omitempty"`
	// pr_checks_final: the pull_requests row, how the conductor reads it
	// (repo#number), and the head pinned at the call.
	PR     string `json:"pr,omitempty"`
	PRName string `json:"prName,omitempty"`
	Head   string `json:"head,omitempty"`
	// workflow_ended: the workflow_dispatches row.
	Dispatch string `json:"dispatch,omitempty"`
	// after: the duration as asked, when the wait opened (Postgres's
	// clock) and when it holds, both UTC.
	After string     `json:"after,omitempty"`
	Since *time.Time `json:"since,omitempty"`
	At    *time.Time `json:"at,omitempty"`
	// sibling_task: the task, its key, what it is waited on to become
	// (none for any change) and its status pinned at the call; events on
	// it count after the wait's since_cursor.
	Task    string   `json:"task,omitempty"`
	TaskKey string   `json:"taskKey,omitempty"`
	Becomes []string `json:"becomes,omitempty"`
	Pinned  string   `json:"pinned,omitempty"`
	// pr_ended: how it is waited on to end, and its name (owner/repo#N).
	// One dude tracks is its pull_requests row (PR); any other is its
	// repository (Slug) and Number, its Title as read at the call, and
	// what the last read of it saw (Obs).
	How    string `json:"how,omitempty"`
	Slug   string `json:"slug,omitempty"`
	Number int    `json:"number,omitempty"`
	Title  string `json:"title,omitempty"`
	// url: the URL as asked (needed to fetch it), its host and path (what
	// is shown), the status waited on and whether not; what the last read
	// of it saw (Obs).
	URL   string `json:"url,omitempty"`
	Where string `json:"where,omitempty"`
	Want  string `json:"status,omitempty"`
	Not   bool   `json:"not,omitempty"`
	// An observation (pr_ended untracked, url): the last read, which the
	// sweep's ObserveWaits makes outside any evaluation and the evaluation
	// reads from here.
	Obs *waitObs `json:"obs,omitempty"`
}

// waitObs is one read of a condition outside dude (ObserveWaits), at At by
// Postgres's clock. A pull request: its state, who merged it and when it
// ended. A URL: its final response's status; nothing of the URL itself
// (its query may hold a token). Error is why there is no reading: "budget"
// (the task's GitHub reads are spent), "refused address", "timeout", ...
type waitObs struct {
	At       time.Time  `json:"at"`
	State    string     `json:"state,omitempty"`
	MergedBy string     `json:"merged_by,omitempty"`
	EndedAt  *time.Time `json:"ended_at,omitempty"`
	Status   int        `json:"status,omitempty"`
	Error    string     `json:"error,omitempty"`
}

const (
	condRunsEnded     = "runs_ended"
	condPRChecksFinal = "pr_checks_final"
	condWorkflowEnded = "workflow_ended"
	condAfter         = "after"
	condSiblingTask   = "sibling_task"
	condPREnded       = "pr_ended"
	condURL           = "url"
)

// parseWaitDeadline reads a deadline: a Go duration, or an RFC 3339 time,
// from WaitMinDeadline to WaitMaxDeadline ahead of now.
func parseWaitDeadline(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, refuseText(rWaitDeadlineRequired)
	}
	var at time.Time
	if d, err := time.ParseDuration(s); err == nil {
		at = now.Add(d)
	} else if t, err := time.Parse(time.RFC3339, s); err == nil {
		at = t
	} else {
		return time.Time{}, refusef(rWaitDeadlineUnreadable, s)
	}
	if ahead := at.Sub(now); ahead < WaitMinDeadline || ahead > WaitMaxDeadline {
		return time.Time{}, refusef(rWaitDeadlineOutOfRange, s)
	}
	return at, nil
}

// OpenConductorWaitTx is wait_for: the task's live conductor declares what
// it waits on. A retried call (the same call key) is the wait it opened.
// A wait that holds already opens nothing and says so. Otherwise the open
// wait, if any, is ended as replaced and the new one opened, in tx.
func OpenConductorWaitTx(ctx context.Context, tx pgx.Tx, ref RunRef, ask WaitAsk) (WaitOpened, error) {
	var out WaitOpened
	if err := liveConductor(ctx, tx, ref); err != nil {
		return out, err
	}
	var status string
	var attempt int
	if err := tx.QueryRow(ctx, `SELECT t.status::text, r.attempt FROM tasks t JOIN runs r ON r.id = $2 WHERE t.id = $1`,
		ref.TaskID, ref.RunID).Scan(&status, &attempt); err != nil {
		return out, err
	}
	if Ended(status) {
		return out, refusef(rThisTaskYouAreReadOnly, status)
	}
	err := tx.QueryRow(ctx, `SELECT id, deadline_at FROM conductor_waits WHERE conductor_run_id = $1 AND call_key = $2`,
		ref.RunID, ask.CallKey).Scan(&out.WaitID, &out.DeadlineAt)
	if err == nil {
		out.DecisionPoint, err = decisionWaitingTx(ctx, tx, ref.TaskID)
		return out, err
	}
	if !db.IsNotFound(err) {
		return out, err
	}
	all := true
	switch strings.TrimSpace(ask.Wake) {
	case "", "all":
	case "any":
		all = false
	default:
		return out, refusef(rWaitWakeAllOrAny, ask.Wake)
	}
	// A re-check holds while every Run it names runs (recheckHoldTx): a
	// wake any wait would end as held with one still running.
	if ask.Escalation && !all {
		return out, refuseText(rWaitEscalationWakeAny)
	}
	now := time.Now()
	deadline, err := parseWaitDeadline(ask.Deadline, now)
	if err != nil {
		return out, err
	}
	if utf8.RuneCountInString(ask.Note) > WaitNoteMax {
		return out, refusef(rWaitNoteTooLong, WaitNoteMax)
	}
	conds, err := normalizeWaitTx(ctx, tx, ref.TaskID, deadline.Sub(now), ask.Conditions, ask.PRReads)
	if err != nil {
		return out, err
	}
	if ask.Escalation {
		if err := linkRecheckTx(ctx, tx, ref, conds); err != nil {
			return out, err
		}
	}
	// The reads made for it (PrereadWaitPRs) spend the task's GitHub
	// reads, counted under the budget's lock.
	locked := false
	for _, c := range conds {
		if c.Kind != condPREnded || c.Slug == "" {
			continue
		}
		if !locked {
			if err := LockGitHubReadsTx(ctx, tx, "task:"+ref.TaskID); err != nil {
				return out, err
			}
			locked = true
		}
		if err := spendGitHubRead(ctx, tx, ref.Event, c); err != nil {
			return out, err
		}
	}
	// The org's ledger cursor at the call (since_cursor): a sibling task's
	// events count after it, and only those.
	var since int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(cursor), 0) FROM events WHERE organization_id = $1`, ref.Org).Scan(&since); err != nil {
		return out, err
	}
	if len(conds) > 0 {
		ev, err := evaluateConditionsTx(ctx, tx, conds, all, since)
		if err != nil {
			return out, err
		}
		if ev.holds {
			out.Holds = true
			out.Digest = renderWaitDigest(ev, "", false, true, nil, ask.Note)
			// Told in this call's result: the outcomes it names reached
			// the conductor.
			return out, deliveredByWaitTx(ctx, tx, "", out.Digest, ev)
		}
	}
	// The wait this one replaces: a re-check it was ends here (recheckHoldTx).
	var replaced []string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(id), '{}') FROM conductor_waits WHERE task_id = $1 AND ended_at IS NULL`,
		ref.TaskID).Scan(&replaced); err != nil {
		return out, err
	}
	if err := endOpenWaitsTx(ctx, tx, ref.TaskID, WaitReplaced); err != nil {
		return out, err
	}
	raw, err := json.Marshal(conds)
	if err != nil {
		return out, err
	}
	out.WaitID = ids.New("cwt")
	if err := tx.QueryRow(ctx, `INSERT INTO conductor_waits (id, organization_id, task_id, conductor_run_id, attempt, conditions,
			wake_all, note, deadline_at, since_cursor, call_key)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, NULLIF($8, ''), $9, $11, $10)
		RETURNING deadline_at`,
		out.WaitID, ref.Org, ref.TaskID, ref.RunID, attempt, raw, all, ask.Note, deadline, ask.CallKey, since).Scan(&out.DeadlineAt); err != nil {
		return out, err
	}
	wake := "all"
	if !all {
		wake = "any"
	}
	if _, err := ledger.Append(ctx, tx, ref.Event(EvConductorWaiting, ledger.ActorAgent, map[string]any{
		"waitId": out.WaitID, "conditions": condsForLedger(conds), "wake": wake, "deadlineAt": out.DeadlineAt})); err != nil {
		return out, err
	}
	if out.DecisionPoint, err = decisionWaitingTx(ctx, tx, ref.TaskID); err != nil {
		return out, err
	}
	// Last, taking nothing after it: decide looks again at once.
	return out, nudgeRecheckedTx(ctx, tx, ref.TaskID, replaced)
}

// decisionWaitingTx is the decision the task's delivery waits on from its
// conductor now, "" for none: waiting decides nothing.
func decisionWaitingTx(ctx context.Context, tx pgx.Tx, taskID string) (string, error) {
	d, err := ReadDelivery(ctx, tx, taskID)
	if err != nil || d == nil {
		return "", err
	}
	if d.Status == "waiting" && d.Step == "conductorDecision" && d.State.Decision != nil && d.State.Decision.Taken == nil {
		return d.State.Decision.Point, nil
	}
	return "", nil
}

// normalizeWaitTx checks the conditions and stores them as the evaluator
// reads them: Runs of this task, a pull request of this task by its row,
// its head pinned, a time as when it comes (before the deadline, ahead of
// the call).
func normalizeWaitTx(ctx context.Context, tx pgx.Tx, taskID string, ahead time.Duration, in []WaitCondition, reads map[string]PRRead) ([]waitCond, error) {
	if len(in) > WaitMaxConditions {
		return nil, refusef(rWaitTooManyConditions, WaitMaxConditions)
	}
	out := make([]waitCond, 0, len(in))
	for _, c := range in {
		kinds := 0
		for _, set := range []bool{c.RunsEnded != nil, c.PRChecksFinal != nil, c.WorkflowEnded != "", c.After != "", c.SiblingTask != nil, c.PREnded != nil, c.URL != nil} {
			if set {
				kinds++
			}
		}
		switch {
		case kinds != 1:
			return nil, refuseText(rWaitOneKindPerCondition)
		case c.PREnded != nil:
			pc, err := prEndedCondTx(ctx, tx, taskID, *c.PREnded, reads)
			if err != nil {
				return nil, err
			}
			out = append(out, pc)
		case c.URL != nil:
			uc, err := urlCond(ctx, *c.URL)
			if err != nil {
				return nil, err
			}
			out = append(out, uc)
		case c.SiblingTask != nil:
			sc, err := siblingCondTx(ctx, tx, taskID, *c.SiblingTask)
			if err != nil {
				return nil, err
			}
			out = append(out, sc)
		case c.After != "":
			s := strings.TrimSpace(c.After)
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, refusef(rWaitAfterUnreadable, s)
			}
			if d < WaitMinAfter {
				return nil, refusef(rWaitAfterTooShort, s)
			}
			// Before the deadline, as both were asked: one that comes
			// first makes this a deadline.
			if d >= ahead {
				return nil, refusef(rWaitAfterPastDeadline, s)
			}
			// Postgres's clock, as the evaluator reads it.
			var since time.Time
			if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&since); err != nil {
				return nil, err
			}
			since = since.UTC()
			at := since.Add(d)
			out = append(out, waitCond{Kind: condAfter, After: s, Since: &since, At: &at})
		case c.WorkflowEnded != "":
			id := strings.TrimSpace(c.WorkflowEnded)
			// A dispatch GitHub refused (failed) never ran: nothing will
			// end, and waiting on it would report a known answer as pending.
			var state, lastError string
			err := tx.QueryRow(ctx, `SELECT state, COALESCE(last_error, '') FROM workflow_dispatches WHERE id = $1 AND task_id = $2`, id, taskID).
				Scan(&state, &lastError)
			if db.IsNotFound(err) {
				return nil, refusef(rWaitNotDispatchOfThisTask, id)
			}
			if err != nil {
				return nil, err
			}
			if state == DispatchFailed {
				return nil, refusef(rWaitDispatchFailed, id, clip(oneLine(lastError), 300))
			}
			out = append(out, waitCond{Kind: condWorkflowEnded, Dispatch: id})
		case c.RunsEnded != nil:
			var runs []string
			for _, id := range c.RunsEnded {
				if id = strings.TrimSpace(id); id != "" && !slices.Contains(runs, id) {
					runs = append(runs, id)
				}
			}
			if len(runs) == 0 || len(runs) > WaitMaxRuns {
				return nil, refusef(rWaitRunsCount, WaitMaxRuns)
			}
			for _, id := range runs {
				var ours bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1 AND task_id = $2)`, id, taskID).Scan(&ours); err != nil {
					return nil, err
				}
				if !ours {
					return nil, refusef(rWaitNotRunOfThisTask, id)
				}
			}
			out = append(out, waitCond{Kind: condRunsEnded, Runs: runs})
		default:
			owner, repo, number, err := parsePR(c.PRChecksFinal.PR)
			if err != nil {
				return nil, err
			}
			head := strings.TrimSpace(c.PRChecksFinal.Head)
			if head != "" && !fullSHA.MatchString(head) {
				return nil, refusef(rWaitHeadNotFullSHA, head)
			}
			var name, now string
			prID, err := taskPullRequest(ctx, tx, taskID, number, owner, repo)
			if err == nil {
				err = tx.QueryRow(ctx, `SELECT r.name, pr.head_sha FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id
					WHERE pr.id = $1`, prID).Scan(&name, &now)
			}
			if db.IsNotFound(err) {
				return nil, refusef(rWaitNotPullRequestOfThisTask, c.PRChecksFinal.PR)
			}
			if err != nil {
				return nil, err
			}
			if head == "" {
				head = now
			}
			out = append(out, waitCond{Kind: condPRChecksFinal, PR: prID, PRName: name + "#" + strconv.Itoa(number), Head: head})
		}
	}
	return out, nil
}

// siblingCondTx checks a siblingTask condition: a task of the org, by its
// key or id, other than this one and on this task's epic; becomes values
// SiblingBecomes lists. Its status now is pinned.
func siblingCondTx(ctx context.Context, tx pgx.Tx, taskID string, ask SiblingTaskAsk) (waitCond, error) {
	var becomes []string
	for _, b := range ask.Becomes {
		b = strings.TrimSpace(b)
		if !slices.Contains(SiblingBecomes, b) {
			return waitCond{}, refusef(rWaitSiblingBecomesUnknown, b, strings.Join(SiblingBecomes, ", "))
		}
		if !slices.Contains(becomes, b) {
			becomes = append(becomes, b)
		}
	}
	ref := strings.TrimSpace(ask.Task)
	q := `SELECT t.id, p.key_prefix || '-' || t.number, t.status::text, t.epic_id
		FROM tasks t JOIN projects p ON p.id = t.project_id
		WHERE t.organization_id = (SELECT organization_id FROM tasks WHERE id = $1) AND `
	args := []any{taskID}
	if key, ok := TaskKey(ref); ok {
		prefix, number, _ := strings.Cut(key, "-")
		q += `upper(p.key_prefix) = $2 AND t.number = $3::int`
		args = append(args, prefix, number)
	} else {
		q += `t.id = $2`
		args = append(args, ref)
	}
	c := waitCond{Kind: condSiblingTask, Becomes: becomes}
	var epic *string
	err := tx.QueryRow(ctx, q, args...).Scan(&c.Task, &c.TaskKey, &c.Pinned, &epic)
	if db.IsNotFound(err) {
		return c, refusef(rWaitSiblingNotFound, ref)
	}
	if err != nil {
		return c, err
	}
	if c.Task == taskID {
		return c, refuseText(rWaitSiblingIsThisTask)
	}
	var ours *string
	if err := tx.QueryRow(ctx, `SELECT epic_id FROM tasks WHERE id = $1`, taskID).Scan(&ours); err != nil {
		return c, err
	}
	if ours == nil || epic == nil || *ours != *epic {
		return c, refusef(rWaitSiblingNotOnThisEpic, c.TaskKey)
	}
	return c, nil
}

// waitItem is one fact a wait's digest tells: a Run (Kind "run"), a pull
// request (Kind "pr"), a dispatched workflow, a time or a sibling task.
// rank orders them worst first.
type waitItem struct {
	Kind string
	// A Run: whose it is (its phase or profile), its id and, once
	// restarted, the id the wait named; its status and error.
	Who, RunID, Was, Status, Error string
	Ended                          bool
	// A pull request: repo#number, the head waited on, its state, its
	// checks there and the failing ones' names; MovedTo, its head now
	// when it moved; Polled, when dude last read it.
	PR, Head, State, Checks, MovedTo, Polled string
	Failing                                  []string
	// A dispatched workflow (Kind "workflow"): as the supervisor last
	// stored it.
	Workflow *workflowFacts
	// A time (Kind "after"): the duration asked, when it began and when
	// it comes (HH:MM UTC), and whether it came.
	After, Since, Until string
	// A sibling task (Kind "task"): its key, its title quoted as external
	// text (a person wrote it), its status now, what it became ("" while
	// waiting: a status, or stopped or closed) and when (HH:MM UTC), and
	// what it is waited on to become.
	TaskKey, Title, Became, At string
	Becomes                    []string
	// A pull request ending (Kind "prEnded"): PR, Title and State, as
	// above; who merged it (By) and when it ended (At); how it is waited on
	// (How); when it was last read (Read, HH:MM UTC, "" for one dude
	// tracks) and why it was not (Error).
	How, By, Read string
	// A URL (Kind "url"): its host and path, the status waited on and
	// whether not; its last status (Code) or Error, at Read.
	Where, Want string
	Not         bool
	Code        int
	rank        int
}

// waitEval is a wait's conditions as they read now.
type waitEval struct {
	holds     bool
	held, of  int
	items     []waitItem
	waitedAll bool
}

const (
	rankBad = iota
	rankWaiting
	rankGood
)

// evaluateConditionsTx reads each condition from what dude keeps, with no
// locks: a Run's latest replacement (replaced_by) ended; a pull request's
// checks final on the head, its head moved, or it ended; a time come by
// Postgres's clock; a sibling task's status and its events after since
// (the wait's since_cursor). Checks unknown are not final: the deadline
// covers a repository with no CI.
func evaluateConditionsTx(ctx context.Context, tx pgx.Tx, conds []waitCond, all bool, since int64) (waitEval, error) {
	ev := waitEval{of: len(conds), waitedAll: all}
	for _, c := range conds {
		held := true
		switch c.Kind {
		case condRunsEnded:
			for _, id := range c.Runs {
				it, err := runItemTx(ctx, tx, id)
				if err != nil {
					return ev, err
				}
				held = held && it.Ended
				ev.items = append(ev.items, it)
			}
		case condPRChecksFinal:
			it, err := prItemTx(ctx, tx, c)
			if err != nil {
				return ev, err
			}
			held = it.rank != rankWaiting
			ev.items = append(ev.items, it)
		case condWorkflowEnded:
			it, err := workflowItemTx(ctx, tx, c.Dispatch)
			if err != nil {
				return ev, err
			}
			held = it.rank != rankWaiting
			ev.items = append(ev.items, it)
		case condAfter:
			it, err := afterItemTx(ctx, tx, c)
			if err != nil {
				return ev, err
			}
			held = it.Ended
			ev.items = append(ev.items, it)
		case condSiblingTask:
			it, err := siblingItemTx(ctx, tx, c, since)
			if err != nil {
				return ev, err
			}
			held = it.Ended
			ev.items = append(ev.items, it)
		case condPREnded:
			it, err := prEndedItemTx(ctx, tx, c)
			if err != nil {
				return ev, err
			}
			held = it.Ended
			ev.items = append(ev.items, it)
		case condURL:
			it := urlItem(c)
			held = it.Ended
			ev.items = append(ev.items, it)
		}
		if held {
			ev.held++
		}
	}
	if all {
		ev.holds = ev.held == ev.of
	} else {
		ev.holds = ev.held > 0
	}
	slices.SortStableFunc(ev.items, func(a, b waitItem) int { return cmp.Compare(a.rank, b.rank) })
	return ev, nil
}

// siblingItemTx reads a siblingTask condition with no locks: the task's
// row and its status changes, stops and closes after since, in ledger
// order, from the status pinned at the call. The first that is one it is
// waited on to become (any, for none named) holds it; a status the row has
// moved to with no event read is the last move. A task that was already
// there at the call waits for a change.
func siblingItemTx(ctx context.Context, tx pgx.Tx, c waitCond, since int64) (waitItem, error) {
	it := waitItem{Kind: "task", TaskKey: c.TaskKey, Becomes: c.Becomes, rank: rankWaiting}
	var title string
	var updated time.Time
	if err := tx.QueryRow(ctx, `SELECT title, status::text, updated_at FROM tasks WHERE id = $1`, c.Task).
		Scan(&title, &it.Status, &updated); err != nil {
		return it, err
	}
	it.Title = ExternalText(c.TaskKey, clip(oneLine(title), 120))
	rows, err := tx.Query(ctx, `SELECT event_type, COALESCE(payload->>'status', ''), occurred_at FROM events
		WHERE task_id = $1 AND cursor > $2 AND event_type IN ($3, $4, $5) ORDER BY cursor`,
		c.Task, since, EvTaskStatusChanged, EvTaskStopped, EvTaskClosed)
	if err != nil {
		return it, err
	}
	type move struct {
		Type, Status string
		At           time.Time
	}
	moves, err := pgx.CollectRows(rows, pgx.RowToStructByPos[move])
	if err != nil {
		return it, err
	}
	was := c.Pinned
	for _, m := range moves {
		var became string
		switch m.Type {
		case EvTaskStopped:
			became = BecomesStopped
		case EvTaskClosed:
			became = BecomesClosed
		default:
			if m.Status == "" || m.Status == was {
				continue
			}
			became, was = m.Status, m.Status
		}
		if siblingWants(c.Becomes, became) {
			return siblingBecame(it, became, m.At), nil
		}
	}
	if it.Status != was && siblingWants(c.Becomes, it.Status) {
		return siblingBecame(it, it.Status, updated), nil
	}
	return it, nil
}

// siblingWants says whether a sibling becoming became (a status it moved
// to, or stopped or closed) is one of becomes: any, for none. started is a
// move to running; every other value names itself.
func siblingWants(becomes []string, became string) bool {
	if len(becomes) == 0 {
		return true
	}
	for _, b := range becomes {
		if b == BecomesStarted {
			b = "running"
		}
		if b == became {
			return true
		}
	}
	return false
}

func siblingBecame(it waitItem, became string, at time.Time) waitItem {
	it.Ended, it.Became, it.At = true, became, at.UTC().Format("15:04")
	switch became {
	case BecomesFailed, BecomesAborted, BecomesStopped, BecomesClosed, BecomesAwaitHuman:
		it.rank = rankBad
	default:
		it.rank = rankGood
	}
	return it
}

// maxReplacements bounds following a Run's replacements.
const maxReplacements = 50

// afterItemTx reads an after condition by Postgres's clock: it holds once
// now() reaches its time.
func afterItemTx(ctx context.Context, tx pgx.Tx, c waitCond) (waitItem, error) {
	it := waitItem{Kind: "after", After: c.After, rank: rankWaiting}
	if c.At == nil || c.Since == nil {
		return it, nil
	}
	it.Since, it.Until = c.Since.UTC().Format("15:04"), c.At.UTC().Format("15:04")
	if err := tx.QueryRow(ctx, `SELECT now() >= $1`, *c.At).Scan(&it.Ended); err != nil {
		return it, err
	}
	if it.Ended {
		it.rank = rankGood
	}
	return it, nil
}

func runItemTx(ctx context.Context, tx pgx.Tx, id string) (waitItem, error) {
	it := waitItem{Kind: "run", RunID: id}
	for range maxReplacements {
		var replacedBy *string
		if err := tx.QueryRow(ctx, `SELECT status::text, replaced_by, COALESCE(error, ''),
				COALESCE(phase::text, child_profile, role::text, 'agent') FROM runs WHERE id = $1`, it.RunID).
			Scan(&it.Status, &replacedBy, &it.Error, &it.Who); err != nil {
			return it, err
		}
		if replacedBy == nil {
			break
		}
		it.Was, it.RunID = id, *replacedBy
	}
	switch it.Status {
	case "completed":
		it.Ended, it.rank = true, rankGood
	case "failed", "aborted":
		it.Ended, it.rank = true, rankBad
	default:
		it.rank, it.Error = rankWaiting, ""
	}
	return it, nil
}

func prItemTx(ctx context.Context, tx pgx.Tx, c waitCond) (waitItem, error) {
	it := waitItem{Kind: "pr", PR: c.PRName, Head: c.Head}
	var head string
	var checksJSON []byte
	var polled *time.Time
	var undecided bool
	if err := tx.QueryRow(ctx, `SELECT state::text, head_sha, checks::text, checks_json, last_polled_at, `+closeUndecidedOn+`
		FROM pull_requests pr WHERE id = $1`, c.PR).Scan(&it.State, &head, &it.Checks, &checksJSON, &polled, &undecided); err != nil {
		return it, err
	}
	if polled != nil {
		it.Polled = polled.UTC().Format(time.RFC3339)
	}
	switch {
	case it.State == forge.StateMerged:
		it.rank = rankGood
	case undecided:
		// It may be reopened in a moment: not an end to tell yet.
		it.rank = rankWaiting
	case it.State == forge.StateClosed:
		it.rank = rankBad
	case head != c.Head:
		it.MovedTo, it.rank = head, rankBad
	case it.Checks == "failing":
		var checks []forge.Check
		_ = json.Unmarshal(checksJSON, &checks)
		for _, ch := range checks {
			if ch.Failed() {
				it.Failing = append(it.Failing, ch.Name)
			}
		}
		it.rank = rankBad
	case it.Checks == "passing":
		it.rank = rankGood
	default:
		it.rank = rankWaiting
	}
	return it, nil
}

// waitCount is one kind of thing that happened meanwhile, counted.
type waitCount struct {
	What string
	N    int
}

// meanwhileTx counts what happened on the task since the wait was opened
// that its conditions do not cover: people's comments and reviews on its
// pull requests, feedback submitted, and people's messages in Chat. Counts
// only, no text.
func meanwhileTx(ctx context.Context, tx pgx.Tx, taskID string, since int64) ([]waitCount, error) {
	var commented, reviewed, feedback, messages int
	// A person in Chat: signed in ('person') or by API key ('human').
	if err := tx.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE event_type = $3),
			count(*) FILTER (WHERE event_type = $4),
			count(*) FILTER (WHERE event_type = $5),
			count(*) FILTER (WHERE event_type = $6 AND actor_type IN ('person', 'human'))
		FROM events WHERE task_id = $1 AND cursor > $2 AND event_type IN ($3, $4, $5, $6)`,
		taskID, since, EvPullRequestCommented, EvPullRequestReviewed, EvFeedbackSubmitted, EvChatMessage).
		Scan(&commented, &reviewed, &feedback, &messages); err != nil {
		return nil, err
	}
	var out []waitCount
	for _, c := range []waitCount{{"commented", commented}, {"reviewed", reviewed}, {"feedback", feedback}, {"messages", messages}} {
		if c.N > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

// renderWaitDigest is a wait's one wake line (wakes/wait): how it ended,
// its facts worst first, what happened meanwhile and the conductor's note.
func renderWaitDigest(ev waitEval, id string, deadline, now bool, meanwhile []waitCount, note string) string {
	return render(waitTmpl, struct {
		ID                 string
		Deadline, Now, Any bool
		Held, Of           int
		Items              []waitItem
		Meanwhile          []waitCount
		Note               string
	}{id, deadline, now, !ev.waitedAll, ev.held, ev.of, ev.items, meanwhile, strings.TrimSpace(note)})
}

// EvaluateWaitTx evaluates one open wait: once it holds or its deadline
// passed, its wake reason is recorded and it ends, in tx, so a crash
// before the commit evaluates it again and one after leaves the reason
// pending. A wait on a task that ended (closed, not stopped for a pick-up)
// ends with no wake. It is first read with no locks, and only one that
// would end is read again under the task's Chat lock, its row locked, and
// ended from that reading. Returns whether it ended.
func EvaluateWaitTx(ctx context.Context, tx pgx.Tx, org, taskID, waitID string) (bool, error) {
	if v, err := readWaitTx(ctx, tx, taskID, waitID, false); err != nil || v.by == "" {
		return false, err
	}
	if err := LockChat(ctx, tx, taskID); err != nil {
		return false, err
	}
	v, err := readWaitTx(ctx, tx, taskID, waitID, true)
	if err != nil || v.by == "" {
		return false, err
	}
	if v.by == WaitTaskEnded {
		return true, endWaitTx(ctx, tx, org, taskID, waitID, v.conductor, WaitTaskEnded, waitEval{}, "")
	}
	meanwhile, err := meanwhileTx(ctx, tx, taskID, v.since)
	if err != nil {
		return false, err
	}
	digest := renderWaitDigest(v.ev, waitID, v.by == WaitDeadline, false, meanwhile, v.note)
	if _, err := RecordWakeTx(ctx, tx, org, taskID, WakeWait, "wait:"+waitID, digest); err != nil {
		return false, err
	}
	// The workflow outcomes this digest tells, as stored (clipped), are
	// delivered by it (should its conductor end before it is told,
	// EndWaitsTx owes them again); one cut from it is still owed.
	var told string
	if err := tx.QueryRow(ctx, `SELECT line FROM conductor_wakes WHERE task_id = $1 AND key = $2`, taskID, "wait:"+waitID).
		Scan(&told); err != nil {
		return false, err
	}
	if err := deliveredByWaitTx(ctx, tx, waitID, told, v.ev); err != nil {
		return false, err
	}
	if err := endWaitTx(ctx, tx, org, taskID, waitID, v.conductor, v.by, v.ev, digest); err != nil {
		return false, err
	}
	return true, nudgeRecheckedTx(ctx, tx, taskID, []string{waitID})
}

// waitReading is an open wait as read now: how it would end (by, "" for
// not now) and what ending it needs.
type waitReading struct {
	conductor, note, by string
	since               int64
	ev                  waitEval
}

// readWaitTx reads one open wait and how it would end now, its row locked
// (FOR UPDATE) when lock is set. A wait that is not open reads as not now.
func readWaitTx(ctx context.Context, tx pgx.Tx, taskID, waitID string, lock bool) (waitReading, error) {
	var v waitReading
	var raw []byte
	var all, due bool
	q := `SELECT conductor_run_id, COALESCE(note, ''), conditions, wake_all, deadline_at <= now(), since_cursor
		FROM conductor_waits WHERE id = $1 AND ended_at IS NULL`
	if lock {
		q += ` FOR UPDATE`
	}
	err := tx.QueryRow(ctx, q, waitID).Scan(&v.conductor, &v.note, &raw, &all, &due, &v.since)
	if db.IsNotFound(err) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status::text FROM tasks WHERE id = $1`, taskID).Scan(&status); err != nil {
		return v, err
	}
	// A task a person stopped (Halt) ends its wait at the deadline alone:
	// the Runs its Stop kept read aborted until a Resume brings them back.
	// Its conditions are still read then, for the digest.
	halted := false
	if Ended(status) {
		if halted, err = HaltedTx(ctx, tx, taskID); err != nil {
			return v, err
		}
		if !halted {
			v.by = WaitTaskEnded
			return v, nil
		}
		if !due {
			return v, nil
		}
	}
	var conds []waitCond
	if err := json.Unmarshal(raw, &conds); err != nil {
		return v, err
	}
	v.ev = waitEval{waitedAll: all}
	if len(conds) > 0 {
		if v.ev, err = evaluateConditionsTx(ctx, tx, conds, all, v.since); err != nil {
			return v, err
		}
	}
	switch {
	case v.ev.holds && !halted:
		v.by = WaitHeld
	case due:
		v.by = WaitDeadline
	}
	return v, nil
}

// endWaitTx ends one open wait, recording how.
func endWaitTx(ctx context.Context, tx pgx.Tx, org, taskID, waitID, conductor, by string, ev waitEval, digest string) error {
	if _, err := tx.Exec(ctx, `UPDATE conductor_waits SET ended_at = now(), ended_by = $2, digest = NULLIF($3, '')
		WHERE id = $1 AND ended_at IS NULL`, waitID, by, digest); err != nil {
		return err
	}
	return waitEndedEvent(ctx, tx, org, taskID, waitID, conductor, by, ev.held, ev.of)
}

func waitEndedEvent(ctx context.Context, tx pgx.Tx, org, taskID, waitID, conductor, by string, held, of int) error {
	var projectID string
	if err := tx.QueryRow(ctx, `SELECT project_id FROM tasks WHERE id = $1`, taskID).Scan(&projectID); err != nil {
		return err
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{Type: EvConductorWaitEnded, OrganizationID: org,
		ProjectID: projectID, TaskID: taskID, RunID: conductor, ActorType: ledger.ActorSystem, ActorID: "dude",
		Source: ledger.SourceOrchestrator, CorrelationID: taskID,
		Payload: map[string]any{"waitId": waitID, "by": by, "held": held, "of": of}})
	return err
}

// EndWaitsTx ends the task's open wait with no wake: by WaitTaskEnded as
// the task closes or starts over (EndWakesTx), WaitConductorEnded as a
// person ends its conductor (its abort, a pick-up's Try again). The
// conductor's end also settles the wait reasons recorded and not yet told
// (held mid-turn or for a pick-up), as EndWakesTx settles its reasons:
// nothing tells the next conductor of a wait it did not open.
func EndWaitsTx(ctx context.Context, tx pgx.Tx, taskID, by string) error {
	if by == WaitConductorEnded {
		// The workflow outcomes those digests carried reached no one.
		if err := undeliverWaitsTx(ctx, tx, taskID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM conductor_wake_attempts o USING conductor_wakes c
			WHERE o.wake_id = c.id AND c.task_id = $1 AND c.kind = $2 AND c.delivered_at IS NULL`, taskID, WakeWait); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE conductor_wakes SET delivered_at = now()
			WHERE task_id = $1 AND kind = $2 AND delivered_at IS NULL`, taskID, WakeWait); err != nil {
			return err
		}
	}
	return endOpenWaitsTx(ctx, tx, taskID, by)
}

func endOpenWaitsTx(ctx context.Context, tx pgx.Tx, taskID, by string) error {
	rows, err := tx.Query(ctx, `UPDATE conductor_waits SET ended_at = now(), ended_by = $2
		WHERE task_id = $1 AND ended_at IS NULL RETURNING id, organization_id, conductor_run_id`, taskID, by)
	if err != nil {
		return err
	}
	type ended struct{ ID, Org, Conductor string }
	waits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ended])
	if err != nil {
		return err
	}
	for _, w := range waits {
		if err := waitEndedEvent(ctx, tx, w.Org, taskID, w.ID, w.Conductor, by, 0, 0); err != nil {
			return err
		}
	}
	return nil
}
