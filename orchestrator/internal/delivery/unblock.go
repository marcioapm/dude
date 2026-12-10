package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// Unblocking, and start when unblocked (docs/design/task-relations.md):
// a merge releases what waits on it, and a task whose owner asked starts
// then — never in the merge's transaction, by a worker, after every
// blocker is read again.

type actingPersonKey struct{}

// ActingPerson carries who moves a task's status, for what the move
// records about them (Mark done's "marked done by Tom").
func ActingPerson(ctx context.Context, personID string) context.Context {
	return context.WithValue(ctx, actingPersonKey{}, personID)
}

func actingPerson(ctx context.Context) string {
	p, _ := ctx.Value(actingPersonKey{}).(string)
	return p
}

// notStartedStatuses are the statuses a task has before any start: where
// Deliver and Talk it through are offered.
var notStartedStatuses = []string{"received", "intake", "awaiting_confirmation", "queued"}

var notStartedSet = func() map[string]bool {
	m := make(map[string]bool, len(notStartedStatuses))
	for _, s := range notStartedStatuses {
		m[s] = true
	}
	return m
}()

// NotStarted says a task status is from before any start.
func NotStarted(status string) bool { return notStartedSet[status] }

// NotStartedOrEnded is every task status a delivery has not started under
// yet (NotStarted) or has ended with (Ended): the complement is a task
// started and not ended (running, awaiting_input, review, ready_to_merge).
// For SQL: t.status::text <> ALL($n).
func NotStartedOrEnded() []string {
	return append(slices.Clone(notStartedStatuses), endedStatuses...)
}

// releaseDependantsTx runs as a task moves to done (RecordStatusTx). With a
// merged pull request, each not-started task it blocked that has nothing
// open in front of it any more is released: task.unblocked on it, dude's
// notice in its Chat, its live conductor woken, a delivery parked on it
// signalled, and its start when unblocked marked due. Done with nothing
// merged releases nobody, and says so on each task it still blocks.
func releaseDependantsTx(ctx context.Context, tx pgx.Tx, org, taskID string) error {
	var key, projectID string
	var prNumber *int
	if err := tx.QueryRow(ctx, `SELECT p.key_prefix || '-' || t.number, t.project_id,
			(SELECT pr.number FROM pull_requests pr WHERE pr.task_id = t.id AND pr.state = 'merged' ORDER BY pr.updated_at DESC LIMIT 1)
		FROM tasks t JOIN projects p ON p.id = t.project_id WHERE t.id = $1`, taskID).Scan(&key, &projectID, &prNumber); err != nil {
		return err
	}
	if err := lockReleasesTx(ctx, tx, taskID); err != nil {
		return err
	}
	// What it blocks, and what the tasks closed as its duplicates block:
	// their blocking was handed to it (task_blocked_by, migration 158).
	// ANY(ARRAY(...)) keeps the primary-key probe; an OR seq-scans.
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (t.project_id, t.number) t.id, t.project_id, p.key_prefix || '-' || t.number,
			NOT EXISTS (SELECT 1 FROM task_blocked_by(t.id)),
			EXISTS (SELECT 1 FROM task_auto_starts a WHERE a.task_id = t.id)
		FROM task_relations r JOIN tasks t ON t.id = r.to_task_id JOIN projects p ON p.id = t.project_id
		WHERE r.kind = 'blocks' AND t.status = ANY($2::task_status[])
		  AND r.from_task_id = ANY (ARRAY(SELECT $1::text UNION ALL
		      SELECT d.from_task_id FROM task_relations d WHERE d.to_task_id = $1 AND d.kind = 'duplicates'))
		ORDER BY t.project_id, t.number`, taskID, notStartedStatuses)
	if err != nil {
		return err
	}
	type dependant struct {
		ID, ProjectID, Key string
		Free, Auto         bool
	}
	deps, err := pgx.CollectRows(rows, pgx.RowToStructByPos[dependant])
	if err != nil {
		return err
	}
	for _, d := range deps {
		event := func(typ string, payload map[string]any) error {
			return dudeEventTx(ctx, tx, org, d.ProjectID, d.ID, typ, payload)
		}
		if prNumber == nil {
			payload := map[string]any{"by": key}
			if p := actingPerson(ctx); p != "" {
				payload["person"] = p
			}
			if err := event(EvBlockerUnmerged, payload); err != nil {
				return err
			}
			continue
		}
		if !d.Free {
			continue
		}
		// The dependant's conductor sees the merged task only as the
		// dependant's fence allows; "shown" is that name, kept for the Talk
		// it through opening its start when unblocked gives later. Chat
		// notices are read by people only and name the task.
		shown, err := shownTask(ctx, tx, d.ID, projectID, key)
		if err != nil {
			return err
		}
		if err := event(EvTaskUnblocked, map[string]any{"by": key, "shown": shown, "pr": *prNumber, "blockers": []any{}}); err != nil {
			return err
		}
		if d.Auto {
			// The worker starts it, after this commits: a start that fails
			// must never roll a merge back.
			if _, err := tx.Exec(ctx, `UPDATE task_auto_starts SET due_at = now() WHERE task_id = $1`, d.ID); err != nil {
				return err
			}
		} else if err := event(EvChatNotice, map[string]any{"about": "unblocked", "by": key,
			"text": fmt.Sprintf("%s merged — %s can start. Nothing started it: Deliver or Talk it through when you're ready.", key, d.Key)}); err != nil {
			return err
		}
		if err := wakeUnblockedTx(ctx, tx, org, d.ID, d.Key, key, shown, d.Auto); err != nil {
			return err
		}
		// A delivery a person started, parked at its implement step on this
		// blocker (path 5), goes on: its step reads every blocker again.
		var wf string
		err = tx.QueryRow(ctx, `SELECT id FROM workflow_runs WHERE task_id = $1 AND workflow_type = $2 AND status = 'waiting'
			AND awaiting_signals ? $3 ORDER BY created_at DESC LIMIT 1`, d.ID, WorkflowType, SignalRelationsUnblock).Scan(&wf)
		if err == nil {
			err = workflow.SignalTx(ctx, tx, org, wf, SignalRelationsUnblock, map[string]any{"by": key}, "unblocked:"+taskID)
		}
		if err != nil && !db.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// lockReleasesTx serialises the releases of each task taskID blocks, so
// two blockers of one task moving to done in overlapping transactions do
// not each see the other still open and release nobody: the second waits
// here, and the statement after it reads with a snapshot that sees the
// first's commit. An advisory lock per dependant, taken one statement each
// in id order, and taken by nothing else: a dependant's task row would put
// the merge (task, then delivery or task_auto_starts) against every start
// path (delivery or task_auto_starts, then task) and deadlock.
func lockReleasesTx(ctx context.Context, tx pgx.Tx, taskID string) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT to_task_id FROM task_relations WHERE kind = 'blocks'
		AND from_task_id = ANY (ARRAY(SELECT $1::text UNION ALL
		    SELECT d.from_task_id FROM task_relations d WHERE d.to_task_id = $1 AND d.kind = 'duplicates'))
		ORDER BY to_task_id`, taskID)
	if err != nil {
		return err
	}
	deps, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, d := range deps {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('task_release:' || $1))`, d); err != nil {
			return err
		}
	}
	return nil
}

// wakeUnblockedTx tells a released task's live conductor it can start,
// naming the merged task by as shown. A task with none gets none: a wake
// would start one, and that is a start.
func wakeUnblockedTx(ctx context.Context, tx pgx.Tx, org, taskID, taskKey, by, shown string, auto bool) error {
	var live bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r WHERE r.task_id = $1 AND `+LiveConductor+`)`, taskID).Scan(&live); err != nil || !live {
		return err
	}
	_, err := RecordWakeTx(ctx, tx, org, taskID, WakeUnblocked, "unblocked:"+by, unblockedLine(capitalised(shown), taskKey, auto))
	return err
}

// shownTask is how the task key, in project, is named to what works on
// taskID: key, or hiddenTask when taskID's fence hides project.
func shownTask(ctx context.Context, tx pgx.Tx, taskID, project, key string) (string, error) {
	f, err := taskFence(ctx, tx, taskID)
	if err != nil || !f.Hides(project) {
		return key, err
	}
	return hiddenTask(f.Provider), nil
}

// capitalised is s with its first letter upper-case, for a name that
// starts a sentence.
func capitalised(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// unblockedLine tells a conductor its task taskKey can start, by merged;
// auto, when it starts on its own.
func unblockedLine(by, taskKey string, auto bool) string {
	return render(unblockedTmpl, struct {
		By, Task string
		Auto     bool
	}{by, taskKey, auto})
}

// EndAutoStartTx ends the task's start when unblocked without firing it,
// saying why (task.auto_start_cancelled): "owner", "started",
// "owner_changed", "unblocked_by_removal", "failed", "closed", "archived".
// Nothing when none is set.
func EndAutoStartTx(ctx context.Context, tx pgx.Tx, org, taskID, why, actorType, actorID string) error {
	_, err := endAutoStartTx(ctx, tx, org, taskID, "", why, actorType, actorID, nil)
	return err
}

// endAutoStartTx is EndAutoStartTx with more for the event's payload, and
// limited to one request generation when generation is not ""; it says
// whether there was a request to end.
func endAutoStartTx(ctx context.Context, tx pgx.Tx, org, taskID, generation, why, actorType, actorID string, extra map[string]any) (bool, error) {
	q := `DELETE FROM task_auto_starts a USING tasks t WHERE a.task_id = $1 AND t.id = a.task_id`
	args := []any{taskID}
	if generation != "" {
		q += ` AND a.generation = $2::uuid`
		args = append(args, generation)
	}
	var how, projectID string
	err := tx.QueryRow(ctx, q+` RETURNING a.how, t.project_id`, args...).Scan(&how, &projectID)
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if actorType == "" {
		actorType, actorID = ledger.ActorSystem, "dude"
	}
	payload := map[string]any{"how": how, "why": why}
	for k, v := range extra {
		payload[k] = v
	}
	_, err = ledger.Append(ctx, tx, ledger.Event{Type: EvAutoStartCancelled, OrganizationID: org, ProjectID: projectID, TaskID: taskID,
		ActorType: actorType, ActorID: actorID, Source: ledger.SourceOrchestrator, CorrelationID: taskID, Payload: payload})
	return true, err
}

// autoStartBatch bounds the requests one pass fires.
const autoStartBatch = 20

// AutoStarts is the worker that fires due start-when-unblocked requests.
type AutoStarts struct {
	DB      *db.DB
	Starter Starter
}

// Sweep fires the due requests, one transaction per task, each taken FOR
// UPDATE SKIP LOCKED so two workers never fire one twice. Returns how many
// it took.
func (a *AutoStarts) Sweep(ctx context.Context) (int, error) {
	type due struct{ Org, TaskID string }
	var todo []due
	if err := a.DB.InSystem(ctx, "auto-starts", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT organization_id, task_id FROM task_auto_starts WHERE due_at <= now()
			ORDER BY due_at LIMIT $1`, autoStartBatch)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[due])
		return err
	}); err != nil {
		return 0, err
	}
	for _, d := range todo {
		var generation string
		err := a.DB.InOrg(ctx, d.Org, func(tx pgx.Tx) error { return a.fire(ctx, tx, d.Org, d.TaskID, &generation) })
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if ferr := a.DB.InOrg(ctx, d.Org, func(tx pgx.Tx) error { return a.notFired(ctx, tx, d.Org, d.TaskID, generation, err) }); ferr != nil {
			return 0, ferr
		}
	}
	return len(todo), nil
}

// maxFireAttempts bounds the fires of one request that fail for a reason
// not known to be transient nor the start's own refusal.
const maxFireAttempts = 5

// fireRetryAfter is how long a request that did not fire waits before the
// next sweep takes it again, per counted attempt for an unknown error.
const fireRetryAfter = 5 * time.Second

// notFired settles a fire that failed with cause. The start's own refusal
// ends the request (failed); a transient failure leaves it due for a later
// sweep; anything else does too, counted, and ends it at maxFireAttempts.
// Only the claimed generation is settled: an owner reset is a different
// request, and every write below is scoped to generation as well as locked.
func (a *AutoStarts) notFired(ctx context.Context, tx pgx.Tx, org, taskID, generation string, cause error) error {
	if generation == "" {
		return nil
	}
	err := tx.QueryRow(ctx, `SELECT 1 FROM task_auto_starts
		WHERE task_id = $1 AND generation = $2::uuid FOR UPDATE`, taskID, generation).Scan(new(int))
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if startRefused(cause) {
		return a.failed(ctx, tx, org, taskID, generation, cause)
	}
	if transient(cause) {
		_, err := tx.Exec(ctx, `UPDATE task_auto_starts SET due_at = now() + make_interval(secs => $2)
			WHERE task_id = $1 AND generation = $3::uuid AND due_at IS NOT NULL`, taskID, fireRetryAfter.Seconds(), generation)
		return err
	}
	var attempts int
	err = tx.QueryRow(ctx, `UPDATE task_auto_starts SET fire_attempts = fire_attempts + 1,
			due_at = now() + make_interval(secs => $2 * (fire_attempts + 1))
		WHERE task_id = $1 AND generation = $3::uuid AND due_at IS NOT NULL RETURNING fire_attempts`,
		taskID, fireRetryAfter.Seconds(), generation).Scan(&attempts)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil || attempts < maxFireAttempts {
		return err
	}
	return a.failed(ctx, tx, org, taskID, generation, cause)
}

// startRefused says err is the start's own deterministic refusal, which
// firing again would meet again: the task gone (TaskNotFound, no row), a
// a policy or delivery state that does not decode (PolicyError, a JSON
// error, as PolicyFor and LoadDelivery wrap it), or a write the data
// refuses (SQLSTATE class 22 data exception, 23 integrity violation:
// NameOnlyRepository's insert, the delivery's start).
func startRefused(err error) bool {
	var notFound TaskNotFound
	var policy PolicyError
	var syntax *json.SyntaxError
	var typ *json.UnmarshalTypeError
	if errors.As(err, &notFound) || errors.As(err, &policy) ||
		errors.As(err, &syntax) || errors.As(err, &typ) || db.IsNotFound(err) {
		return true
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (strings.HasPrefix(pg.Code, "22") || strings.HasPrefix(pg.Code, "23"))
}

// transient says err is the database's or the connection's, not the
// start's: SQLSTATE class 40 (deadlock, serialisation), 57 (statement
// timeout, admin shutdown), 08 (connection), 53 (resources), or a
// connection that failed, timed out or was closed.
func transient(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code[:min(2, len(pg.Code))] {
		case "40", "57", "08", "53":
			return true
		}
		return false
	}
	var connect *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connect) || errors.As(err, &netErr) || pgconn.Timeout(err) || pgconn.SafeToRetry(err) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded)
}

// fire is one due request: re-read every blocker, then the same start a
// person makes (StartTx), as dude for the person who set it.
func (a *AutoStarts) fire(ctx context.Context, tx pgx.Tx, org, taskID string, claimed *string) error {
	*claimed = ""
	var how, setBy, setByName, projectID, taskKey, status, generation string
	var setAt time.Time
	err := tx.QueryRow(ctx, `SELECT a.how, a.set_by_person, COALESCE(p.name, ''), a.set_at, a.generation::text FROM task_auto_starts a
		LEFT JOIN people p ON p.id = a.set_by_person
		WHERE a.task_id = $1 AND a.due_at <= now() FOR UPDATE OF a SKIP LOCKED`, taskID).Scan(&how, &setBy, &setByName, &setAt, &generation)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	*claimed = generation
	var put bool
	if err := tx.QueryRow(ctx, `SELECT t.project_id, p.key_prefix || '-' || t.number, t.status::text,
			COALESCE(task_start_refusal(t.id) IN ('archived', 'closed'), false)
		FROM tasks t JOIN projects p ON p.id = t.project_id WHERE t.id = $1`, taskID).Scan(&projectID, &taskKey, &status, &put); err != nil {
		return err
	}
	event := func(typ string, payload map[string]any) error {
		return dudeEventTx(ctx, tx, org, projectID, taskID, typ, payload)
	}
	if !NotStarted(status) && !put {
		// Started some other way since: the request was consumed. A closed
		// or archived one is the guard's below, which says so.
		return EndAutoStartTx(ctx, tx, org, taskID, "started", "", "")
	}
	by, shown, pr, err := lastUnblock(ctx, tx, taskID)
	if err != nil {
		return err
	}
	first := firstName(setByName)
	// The locks a start takes, in its order (Chat's, the delivery's, the
	// task's), before the blockers are read under the task's. StartTx's own
	// guard reads them again, but skips that when it joins a live delivery
	// (one parked on its blockers at path 5 is live, its task queued), so
	// fire checks here too: a fired request never joins past an open one.
	if how == HowTalk {
		if err := LockChat(ctx, tx, taskID); err != nil {
			return err
		}
	}
	if _, err := LoadDelivery(ctx, tx, taskID); err != nil {
		return err
	}
	err = RefuseStartTx(ctx, tx, taskID)
	if refused := lifecycleRefusal(err); refused != nil {
		// A person closed or archived it: no request outlives that.
		reason := StartRefusalReason(refused)
		if err := RecordLifecycleRefusedTx(ctx, tx, org, taskID, "auto_start", reason, ledger.ActorSystem, "dude"); err != nil {
			return err
		}
		return EndAutoStartTx(ctx, tx, org, taskID, reason, "", "")
	}
	if blocked, ok := AsBlocked(err); ok {
		if _, err := tx.Exec(ctx, `UPDATE task_auto_starts SET due_at = NULL WHERE task_id = $1`, taskID); err != nil {
			return err
		}
		if err := RecordStartRefusedTx(ctx, tx, org, taskID, "auto_start", ledger.ActorSystem, "dude", blocked.Blockers); err != nil {
			return err
		}
		if err := event(EvAutoStartRefused, map[string]any{"by": by, "blockers": BlockersPayload(blocked.Blockers)}); err != nil {
			return err
		}
		words := blockerWords(blocked.Blockers)
		that := "that merges"
		if len(words) > 1 {
			that = "they merge"
		}
		return event(EvChatNotice, map[string]any{"about": "auto_start_refused", "text": fmt.Sprintf(
			"%s merged, but %s is still blocked by %s: it starts when %s, as %s asked.", capitalised(by), taskKey, KeyList(words), that, first)})
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM task_auto_starts WHERE task_id = $1`, taskID); err != nil {
		return err
	}
	payload := map[string]any{"how": how, "by": by, "setBy": setBy, "setByName": setByName, "setAt": setAt.UTC()}
	if pr != nil {
		payload["pr"] = *pr
	}
	if err := event(EvAutoStarted, payload); err != nil {
		return err
	}
	in := StartInput{Org: org, TaskID: taskID, How: how, Writer: Writer{ActorType: ledger.ActorSystem, ActorID: "dude", Person: setBy}}
	if how == HowTalk {
		in.Message = talkWhenUnblocked(first, shown)
	}
	if _, err := StartTx(ctx, tx, a.Starter, in); err != nil {
		return err
	}
	return event(EvChatNotice, map[string]any{"about": "auto_started", "text": fmt.Sprintf(
		"%s merged — %s started (%s), as %s asked. Nothing else was waiting in front of it.", capitalised(by), taskKey, howLabel[how], first)})
}

// howLabel names each way to start (HowDeliver, HowTalk) as its button does.
var howLabel = agentTexts("notices/start-how/", HowDeliver, HowTalk)

// lastUnblock is the blocker whose merge released the task last, its name
// as the task's fence lets it be shown, and its pull request's number: ""
// and nil when none is recorded.
func lastUnblock(ctx context.Context, tx pgx.Tx, taskID string) (by, shown string, pr *int, err error) {
	var b, s *string
	err = tx.QueryRow(ctx, `SELECT payload->>'by', COALESCE(payload->>'shown', payload->>'by'), (payload->>'pr')::int FROM events
		WHERE task_id = $1 AND event_type = $2 ORDER BY cursor DESC LIMIT 1`, taskID, EvTaskUnblocked).Scan(&b, &s, &pr)
	if db.IsNotFound(err) {
		return "", "", nil, nil
	}
	if err != nil {
		return "", "", nil, err
	}
	if b != nil {
		by = *b
	}
	if s != nil {
		shown = *s
	}
	return by, shown, pr, nil
}

// failed ends a request that will not fire (task.auto_start_cancelled, why
// "failed", with the error), and says so in the task's Chat, so none is
// left standing to fire unexpectedly on some later merge.
func (a *AutoStarts) failed(ctx context.Context, tx pgx.Tx, org, taskID, generation string, cause error) error {
	msg := clip(cause.Error(), 500)
	ended, err := endAutoStartTx(ctx, tx, org, taskID, generation, AutoStartEndFailed, "", "", map[string]any{"error": msg})
	if err != nil || !ended {
		return err
	}
	t, err := relatedTask(ctx, tx, taskID)
	if err != nil {
		return err
	}
	by, _, _, err := lastUnblock(ctx, tx, taskID)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("%s could not start: %s. Start it from its page.", t.Key, msg)
	if by != "" {
		text = capitalised(by) + " merged, but " + text
	}
	return dudeEventTx(ctx, tx, org, t.ProjectID, taskID, EvChatNotice, map[string]any{"about": "auto_start_failed", "text": text})
}

// dudeEventTx records an event dude itself makes about a task.
func dudeEventTx(ctx context.Context, tx pgx.Tx, org, projectID, taskID, typ string, payload map[string]any) error {
	_, err := ledger.Append(ctx, tx, ledger.Event{Type: typ, OrganizationID: org, ProjectID: projectID, TaskID: taskID,
		ActorType: ledger.ActorSystem, ActorID: "dude", Source: ledger.SourceOrchestrator, CorrelationID: taskID, Payload: payload})
	return err
}

// firstName is a person's first name, or "its owner" for none.
func firstName(name string) string {
	if f := strings.Fields(name); len(f) > 0 {
		return f[0]
	}
	return "its owner"
}

// talkWhenUnblocked is what the conductor started by an unblocked task's
// Talk it through is told first: first set it, by merged.
func talkWhenUnblocked(first, by string) string {
	return render(talkWhenUnblockedTmpl, struct{ First, By string }{first, by})
}
