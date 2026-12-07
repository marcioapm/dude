package delivery

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/ids"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// A person's message in a task's Chat (on the conductor's Run), and dude's
// briefing of a new conductor (the text of its first prompt).
const (
	EvChatMessage      = "chat.message"
	EvConductorBriefed = "conductor.briefed"
)

// LockChat takes the task's Chat lock for the rest of tx. Everything that
// decides which conductor hears a message holds it: Chat taking a message,
// and the syncer ending a conductor. So a message is either queued before
// the conductor ends, and handed on by its end (HandOver), or written after
// it, and finds it ended. Its own lock, not the task's row: a conductor's
// own transactions (a question it asks) hold its Run and then update the
// task, and Chat takes the Run after this lock.
func LockChat(ctx context.Context, tx pgx.Tx, taskID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('chat:' || $1))`, taskID)
	return err
}

// Writer is who wrote in a task's Chat: the ledger's actor, and the person
// behind it ("" for none). A message from elsewhere (a pull request
// comment) names its author (Name), is shown in Chat as its author wrote
// it (Shown, where the conductor is told more), and carries where it came
// from (Via, added to its chat.message).
type Writer struct {
	ActorType, ActorID, Person string
	Name, Shown                string
	Via                        map[string]any
}

// StartConductor creates the task's conductor: a Run with no phase, role
// conductor, from the task's head in each repository (the default branch
// where nothing was published), briefed by dude with the message.
func StartConductor(ctx context.Context, tx pgx.Tx, org, projectID, taskID string, w Writer, message string) (string, error) {
	return startConductor(ctx, tx, org, projectID, taskID, w, message, false, "", "")
}

// With woken, the message is dude's wake note, not a person's. With
// retries, the new Run is Try again on that failed one: its run.created
// names it. With supersedes, the message is that directive of an ended
// conductor handed on: its chat.message names it, so Chat shows it as that
// directive's turn.
func startConductor(ctx context.Context, tx pgx.Tx, org, projectID, taskID string, w Writer, message string, woken bool, retries, supersedes string) (string, error) {
	id := ids.New(ids.Run)
	var person string
	if w.Person != "" {
		_ = tx.QueryRow(ctx, `SELECT name FROM people WHERE id = $1`, w.Person).Scan(&person)
	}
	if person == "" {
		person = w.Name
	}
	why := byPerson
	if woken {
		why = byWake
	}
	briefing, err := briefing(ctx, tx, taskID, id, person, message, why)
	if err != nil {
		return "", err
	}
	baseRefs, err := conductorBases(ctx, tx, taskID)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, kind, role,
			base_refs, prompt, started_by)
		VALUES ($1, $2, $3, $4, COALESCE((SELECT max(attempt) FROM runs WHERE task_id = $4), 1), 'pending', 'agent',
			'conductor', $5, $6, NULLIF($7, ''))`,
		id, org, projectID, taskID, baseRefs, briefing, w.Person); err != nil {
		return "", err
	}
	created := map[string]any{"role": RoleConductor, "publishes": false, "baseRefs": baseRefs}
	if retries != "" {
		created["retries"] = retries
	}
	_, err = ledger.Append(ctx, tx, ledger.Event{Type: EvRunCreated, OrganizationID: org, ProjectID: projectID,
		TaskID: taskID, RunID: id, ActorType: w.ActorType, ActorID: w.ActorID, Source: ledger.SourceOrchestrator,
		CorrelationID: taskID, Payload: created})
	if err != nil {
		return "", err
	}
	// The message, then dude's briefing of the conductor about it: what the
	// Chat shows, whatever the agent's harness echoes back of its prompt. A
	// wake's note is recorded by the wake (WakeConductorTx).
	ref := RunRef{Org: org, ProjectID: projectID, TaskID: taskID, RunID: id}
	if !woken {
		msg := map[string]any{"text": message}
		if supersedes != "" {
			msg["supersedes"] = supersedes
		}
		if err := ChatEvent(ctx, tx, ref, w, msg); err != nil {
			return "", err
		}
	}
	_, err = ledger.Append(ctx, tx, ledger.Event{Type: EvConductorBriefed, OrganizationID: org, ProjectID: projectID,
		TaskID: taskID, RunID: id, ActorType: ledger.ActorSystem, ActorID: "dude", Source: ledger.SourceOrchestrator,
		CorrelationID: taskID, Payload: map[string]any{"text": briefing}})
	return id, err
}

// conductorBases is where a new conductor's checkout starts, by
// repository: the current attempt's task branch head, from its delivery's
// heads; none where this attempt has no head yet (its default branch,
// where a later sync tells it to switch). With no delivery, the task's
// heads (TaskHeads).
func conductorBases(ctx context.Context, tx pgx.Tx, taskID string) (map[string]string, error) {
	bases := map[string]string{}
	d, err := ReadDelivery(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	if d != nil {
		for repo, sha := range d.State.Heads {
			if sha != "" {
				bases[repo] = sha
			}
		}
		return bases, nil
	}
	heads, err := TaskHeads(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	for _, h := range heads {
		if h.SHA != "" {
			bases[h.Repo] = h.SHA
		}
	}
	return bases, nil
}

// ChatEvent records a message in the task's Chat, on the conductor's Run,
// with where it came from (w.Via) when it came from elsewhere.
func ChatEvent(ctx context.Context, tx pgx.Tx, ref RunRef, w Writer, payload map[string]any) error {
	for k, v := range w.Via {
		payload[k] = v
	}
	if w.Shown != "" {
		payload["text"] = w.Shown
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{
		Type: EvChatMessage, OrganizationID: ref.Org, ProjectID: ref.ProjectID, TaskID: ref.TaskID, RunID: ref.RunID,
		SessionID: ref.SessionID, ActorType: w.ActorType, ActorID: w.ActorID, Source: ledger.SourceOrchestrator,
		CorrelationID: ref.correlation(), Payload: payload,
	})
	return err
}

// Unasked (SQL, over runs r): a live Run dude has asked neither to stop nor
// to take a control.
const Unasked = `r.status IN ('scheduled', 'starting', 'running') AND r.lux_stop_reason IS NULL AND r.control = 'none'`

// luxResumable (SQL, over runs r): lux states a resume starts again from.
const luxResumable = `r.lux_state IN ('stopped', 'succeeded', 'failed', 'lost')`

// Ending (SQL, over runs r): a live conductor (or session agent) whose
// container stopped without dude asking and that nothing can resume: lux
// ended it for good, or it stopped before its agent ever had a session, so
// a resume would start one without its briefing. It is ended
// (EndConductor), by the syncer or by the next message in Chat, and nothing
// more is queued for it. One lux can still resume is parked instead
// (Parkable).
//
// Or lux could resume it, and did, StoppedResumes times in a row, and each
// time it stopped again before its agent took a turn (dude#537: a Run lux
// lost whose every resume is lost too, some after lux reported them
// running): resumed again it would only stop again.
const Ending = `(` + Unasked + ` AND (r.lux_state IN ('cancelled', 'terminated')
	OR (` + luxResumable + ` AND (r.agent_session_epoch = 0 OR ` + resumesSpent + `))))`

// Parkable (SQL, over runs r): a live conductor or session agent whose
// container stopped without dude asking, which lux keeps to resume and
// whose agent has a session to reload: parked by the syncer, so the next
// message resumes the same lux Run.
const Parkable = `(` + Unasked + ` AND ` + luxResumable + ` AND r.agent_session_epoch > 0 AND NOT ` + resumesSpent + `)`

// StoppedResumes is how many times in a row a talker whose container
// stopped on its own is parked to be resumed before it is ended
// (EndConductor, EndBrainstorm) instead: each such park counts one
// (StoppedInARow, the syncer's parkStopped, which also backs the resume
// off as retryLater does), and its agent going busy after a resume — a
// turn it took, not merely lux reporting the Run running — ends the
// streak. Three, as a preview's Run may fail to start three times in a
// row before dude stops starting it (servers' previewStartAttempts):
// three resumes that stopped again before the agent took a turn (5, 10
// and 20 s after each stop), and the next stop ends it.
const StoppedResumes = 3

// StoppedInARow (SQL, over runs r): the talker's parks after its container
// stopped on its own, in a row with no turn of its agent's between
// (harness_state's stoppedInARow: the syncer's parkStopped adds one, its
// translator's busy clears it). Kept apart from runs.retry_failures, which
// counts retryLater's failed calls.
const StoppedInARow = `COALESCE((r.harness_state->>'stoppedInARow')::int, 0)`

// resumesSpent (SQL, over runs r): r was parked after its container
// stopped StoppedResumes times in a row with no turn between. A constant,
// as Ending and Parkable are (strconv.Itoa is not): StoppedResumes as its
// one digit, which the guard below holds it to.
const resumesSpent = `(` + StoppedInARow + ` >= ` + string(rune('0'+StoppedResumes)) + `)`

// StoppedResumes is one digit (resumesSpent): 1 to 9, or this overflows.
const _ uint = (9 - StoppedResumes) * (StoppedResumes - 1)

// EndConductor completes a conductor that can no longer be resumed, and
// hands what it was sent and never read to the next (HandOver); its
// publishes that moved nothing are refused. ErrPublishMoving while one of
// them moves the task branch. The caller holds the task's Chat lock.
func EndConductor(ctx context.Context, tx pgx.Tx, ref RunRef, why string) error {
	var ending bool
	if err := tx.QueryRow(ctx, `SELECT `+Ending+` FROM runs r WHERE r.id = $1 FOR NO KEY UPDATE`, ref.RunID).Scan(&ending); err != nil || !ending {
		if db.IsNotFound(err) {
			return nil
		}
		return err
	}
	if err := RefuseUnmovedTx(ctx, tx, ref, "your conductor ended before it was published"); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE runs r SET status = 'completed', ended_at = now(), lux_stop_reason = 'complete'
		WHERE r.id = $1 AND `+Ending, ref.RunID)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET child_stop_reason='parent-ended',control='abort',control_requested_at=now(),keep=false
		WHERE parent_run_id=$1 AND source_kind='task_conductor' AND status IN ('pending','scheduled','starting','running','paused')`, ref.RunID); err != nil {
		return err
	}
	if _, err := ledger.Append(ctx, tx, ref.Event("run.completed", ledger.ActorSystem,
		map[string]any{"status": "completed", "reason": why})); err != nil {
		return err
	}
	_, err = HandOver(ctx, tx, ref, true)
	return err
}

// RetryConductor is Try again on a task whose latest conductor failed. One
// that never ran gets a fresh conductor with the briefing it was given (a
// person's message is read by the new one, once; a wake note's reasons are
// carried by it), its run.created naming the Run it retries; one that ran
// hands what it never read on, to a fresh conductor that names it too. Either way messages queued for the failed
// one go to the new one (HandOver), each settled on the failed Run as it
// is passed on. ErrRetryTaken when a newer conductor already has them. The
// caller holds the task's Chat lock; returns the new Run.
func RetryConductor(ctx context.Context, tx pgx.Tx, org, projectID, taskID string, w Writer) (string, error) {
	var latest, status, briefing string
	var ran bool
	var baseRefs map[string]string
	err := tx.QueryRow(ctx, `SELECT r.id, r.status::text, COALESCE(r.prompt, ''), r.started_at IS NOT NULL, r.base_refs FROM runs r
		WHERE r.task_id = $1 AND r.role = 'conductor' AND r.kind = 'agent' ORDER BY r.created_at DESC LIMIT 1`,
		taskID).Scan(&latest, &status, &briefing, &ran, &baseRefs)
	if db.IsNotFound(err) {
		return "", ErrNothingToRetry
	}
	if err != nil {
		return "", err
	}
	if status != "failed" {
		return "", retryRefused(ctx, tx, `SELECT EXISTS (SELECT 1 FROM runs WHERE task_id = $1 AND role = 'conductor' AND status = 'failed')`, taskID)
	}
	failed := RunRef{Org: org, ProjectID: projectID, TaskID: taskID, RunID: latest}
	if ran {
		next, err := handOver(ctx, tx, failed, true, latest)
		if err != nil || next != "" {
			return next, err
		}
		// Nothing unread: a fresh conductor with the conversation so far,
		// asked again what was lost with it (ReaskLostConductorTx).
		return ReaskLostConductorTx(ctx, tx, failed)
	}
	// A conductor dude woke whose wake note the syncer already put back
	// (BriefingUnheardTx): its reasons wake the next conductor, which a
	// copy of the note here would tell them twice.
	var requeued bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conductor_wake_attempts
		WHERE conductor_run_id = $1 AND directive_id IS NULL AND failed_at IS NOT NULL)`, latest).Scan(&requeued); err != nil {
		return "", err
	}
	if requeued {
		return "", ErrRetryTaken
	}
	// No other live conductor can exist: runs_live_conductor_idx refuses a
	// second, which the API answers 409.
	id := ids.New(ids.Run)
	if _, err := tx.Exec(ctx, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, kind, role,
			base_refs, prompt, started_by)
		VALUES ($1, $2, $3, $4, COALESCE((SELECT max(attempt) FROM runs WHERE task_id = $4), 1), 'pending', 'agent',
			'conductor', $5, $6, NULLIF($7, ''))`,
		id, org, projectID, taskID, baseRefs, briefing, w.Person); err != nil {
		return "", err
	}
	// A wake note the failed one never heard is in the briefing it passes
	// on: its reasons are the new one's to hear, not handed over again.
	if _, err := tx.Exec(ctx, `UPDATE conductor_wake_attempts SET conductor_run_id = $2
		WHERE conductor_run_id = $1 AND directive_id IS NULL AND heard_at IS NULL AND failed_at IS NULL`, latest, id); err != nil {
		return "", err
	}
	_, err = ledger.Append(ctx, tx, ledger.Event{Type: EvRunCreated, OrganizationID: org, ProjectID: projectID,
		TaskID: taskID, RunID: id, ActorType: w.ActorType, ActorID: w.ActorID, Source: ledger.SourceOrchestrator,
		CorrelationID: taskID, Payload: map[string]any{"role": RoleConductor, "publishes": false, "baseRefs": baseRefs, "retries": latest}})
	if err != nil {
		return "", err
	}
	_, err = ledger.Append(ctx, tx, ledger.Event{Type: EvConductorBriefed, OrganizationID: org, ProjectID: projectID,
		TaskID: taskID, RunID: id, ActorType: ledger.ActorSystem, ActorID: "dude", Source: ledger.SourceOrchestrator,
		CorrelationID: taskID, Payload: map[string]any{"text": briefing}})
	if err != nil {
		return "", err
	}
	if _, err := HandOver(ctx, tx, failed, true); err != nil {
		return "", err
	}
	return id, nil
}

// Unheard (SQL, a FROM source yielding r with id, organization_id,
// project_id, task_id, status and ended_at): an ended conductor holding
// input it never read, or a wake note it was started with and never heard,
// for the syncer to hand over (HandOver). The candidates come from
// unsettled directives (directives_unsettled_idx) and unheard briefings
// (conductor_wake_attempts_briefing_idx). Each reaches runs through a
// LATERAL primary-key lookup; OFFSET 0 keeps the planner from flattening it
// into a join, which with retained attempt history it hashes over all runs.
// A task its owner stopped is left out until it is picked up (HandOver
// holds its input), so its held input cannot fill the sweep's batch.
const Unheard = `(SELECT d.run_id FROM directives d WHERE d.delivered_at IS NULL AND d.failed_at IS NULL
	  UNION SELECT a.conductor_run_id FROM conductor_wake_attempts a
	    WHERE a.directive_id IS NULL AND a.heard_at IS NULL AND a.failed_at IS NULL) c
	CROSS JOIN LATERAL (SELECT u.id, u.organization_id, u.project_id, u.task_id, u.status, u.ended_at FROM runs u
	  WHERE u.id = c.run_id AND u.role = 'conductor' AND u.status IN ('completed', 'failed', 'aborted')
	    AND NOT COALESCE((SELECT ` + haltedDelivery + ` FROM workflow_runs w WHERE w.task_id = u.task_id` + latestDelivery + `), false)
	  OFFSET 0) r`

// HandOver settles what a person sent an ended conductor and it never
// read. With replace, each message goes to the task's live conductor, or
// to a new one: the first becomes its briefing's message, as a first
// message is, and the rest are queued for it. Each keeps its writer and
// its images (DirectiveAttachments). A briefing carries no images, so a first
// message with images for a new conductor is failed, saying to send it
// again. The ended one's copies fail saying which conductor has them, so
// its Chat shows where they went. Without replace (a person aborted it)
// they fail, saying it was stopped. An interrupt (an idle nudge, an
// Interrupt now) is no one's words and only fails. Returns the conductor
// that has them, "" for none. The caller holds the task's Chat lock, and
// the Run has ended.
func HandOver(ctx context.Context, tx pgx.Tx, ref RunRef, replace bool) (string, error) {
	return handOver(ctx, tx, ref, replace, "")
}

// handOver is HandOver; a new conductor it starts names retries in its
// run.created (startConductor).
func handOver(ctx context.Context, tx pgx.Tx, ref RunRef, replace bool, retries string) (string, error) {
	if err := MarkChildParentEndedTx(ctx, tx, ref.TaskID, ref.RunID); err != nil {
		return "", err
	}
	// The wake note it was started with and never heard is told again.
	if err := BriefingUnheardTx(ctx, tx, ref.RunID); err != nil {
		return "", err
	}
	// A task its owner stopped starts no conductor and queues nothing until
	// it is picked up: what was sent stays unsettled, and the sweep (Unheard)
	// hands it on after the pick-up — to the resumed conductor, or the new one.
	if replace {
		if halted, err := HaltedTx(ctx, tx, ref.TaskID); err != nil || halted {
			return "", err
		}
	}
	rows, err := tx.Query(ctx, `SELECT d.id, d.text, d.interrupt OR EXISTS (SELECT 1 FROM conductor_wake_attempts a WHERE a.directive_id = d.id)
		OR EXISTS (SELECT 1 FROM child_result_outbox o WHERE o.directive_id=d.id),
			COALESCE(e.actor_type, ''), COALESCE(e.actor_id, '')
		FROM directives d
		LEFT JOIN LATERAL (SELECT e.actor_type, e.actor_id FROM events e WHERE e.run_id = d.run_id
			AND e.event_type IN ('chat.message', 'question.answered', 'run.steered') AND e.payload->>'directiveId' = d.id
			ORDER BY e.cursor LIMIT 1) e ON true
		WHERE d.run_id = $1 AND d.delivered_at IS NULL AND d.failed_at IS NULL
		ORDER BY d.created_at, d.id FOR UPDATE OF d`, ref.RunID)
	if err != nil {
		return "", err
	}
	type unread struct {
		ID, Text string
		// An interrupt, or dude's wake note (whose reasons go back to
		// pending, RequeueWakesTx): no one's words to hand on.
		Interrupt          bool
		ActorType, ActorID string
	}
	left, err := pgx.CollectRows(rows, pgx.RowToStructByPos[unread])
	if err != nil || len(left) == 0 {
		return "", err
	}
	stopped := "the conductor stopped before reading it"
	why := map[string]string{}
	next := ""
	if replace {
		for _, d := range left {
			if d.Interrupt {
				continue
			}
			to, err := handTo(ctx, tx, ref, next, d.ID, Writer{ActorType: d.ActorType, ActorID: d.ActorID}, d.Text, retries)
			if err != nil {
				return "", err
			}
			if to == "" {
				why[d.ID] = stopped + "; its images were not passed on; send it again"
				continue
			}
			next = to
		}
	}
	for _, d := range left {
		reason, to := why[d.ID], next
		switch {
		case reason != "":
			to = ""
		case !replace:
			reason = "the conductor was stopped before reading it"
		case next != "":
			reason = fmt.Sprintf("%s; the next conductor, %s, has it", stopped, next)
		default:
			reason = stopped
		}
		if _, err := tx.Exec(ctx, `UPDATE directives SET failed_at = now(), error = $2 WHERE id = $1`, d.ID, reason); err != nil {
			return "", err
		}
		// A wake note not inherited goes back to its reasons, for the next
		// conductor.
		if err := RequeueWakesTx(ctx, tx, d.ID); err != nil {
			return "", err
		}
		if _, err := ledger.Append(ctx, tx, ref.Event(evDirectiveFailed, ledger.ActorSystem,
			map[string]any{"directiveId": d.ID, "error": reason, "nextRunId": db.Nullable(to)})); err != nil {
			return "", err
		}
	}
	return next, nil
}

// evDirectiveFailed is the phase syncer's run.directive.failed.
const evDirectiveFailed = "run.directive.failed"

// handTo gives one message an ended conductor never read — directive
// from, written by w — to the conductor that now hears the task's Chat:
// to, once an earlier message reached it; else the task's live conductor;
// else a new one it starts, briefed with the message. Queued, the message
// takes its images with it. Returns the conductor, or "" when the message
// has images and would have to be a new conductor's briefing. A new one
// names retries in its run.created, when given.
func handTo(ctx context.Context, tx pgx.Tx, ended RunRef, to, from string, w Writer, text, retries string) (string, error) {
	if w.ActorType == "" {
		w.ActorType = ledger.ActorSystem
	}
	if to == "" {
		err := tx.QueryRow(ctx, `SELECT r.id FROM runs r WHERE r.task_id = $1 AND `+LiveConductor+` FOR NO KEY UPDATE`,
			ended.TaskID).Scan(&to)
		if err != nil && !db.IsNotFound(err) {
			return "", err
		}
	}
	if to == "" {
		images, err := DirectiveAttachments(ctx, tx, from)
		if err != nil || len(images) > 0 {
			return "", err
		}
		// The person behind an API key, or the person themself.
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT id FROM people WHERE id = $1),
			(SELECT person_id FROM api_keys WHERE id = $1), '')`, w.ActorID).Scan(&w.Person); err != nil {
			return "", err
		}
		return startConductor(ctx, tx, ended.Org, ended.ProjectID, ended.TaskID, w, text, false, retries, from)
	}
	ref := RunRef{Org: ended.Org, ProjectID: ended.ProjectID, TaskID: ended.TaskID, RunID: to}
	// Superseding from with the same words, the copy resolves from's images
	// through it (DirectiveAttachments): retries sharing them all keep them.
	id, _, err := QueueDirective(ctx, tx, ref, Directive{Text: text, Scope: "run", Supersedes: from})
	if err != nil {
		return "", err
	}
	images, err := directiveAttachmentInfo(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if err := RequestResumeForMessage(ctx, tx, to, "a message handed on from the conductor before"); err != nil {
		return "", err
	}
	payload := map[string]any{"text": text, "directiveId": id, "supersedes": from}
	if len(images) > 0 {
		payload["attachments"] = images
	}
	return to, ChatEvent(ctx, tx, ref, w, payload)
}

// RequestResumeForMessage asks for a paused conductor back for a message
// queued for it, when a person paused it or it was parked as idle. Parked
// by dude otherwise, it resumes for the message on its own (resumable).
func RequestResumeForMessage(ctx context.Context, tx pgx.Tx, runID, reason string) error {
	_, err := tx.Exec(ctx, `UPDATE runs SET control = 'resume', control_requested_at = now(), control_reason = $2
		WHERE id = $1 AND status = 'paused' AND (dude_pause IS NULL OR dude_pause = 'idle')`, runID, reason)
	return err
}

// LiveConductor (SQL, over runs r): the task's conductor that can still
// hear a message — at most one (runs_live_conductor_idx).
const LiveConductor = `r.role = 'conductor' AND r.kind = 'agent' AND r.status IN ('pending', 'scheduled', 'starting', 'running', 'paused')`
