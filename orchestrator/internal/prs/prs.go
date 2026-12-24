// Package prs keeps dude's record of each pull request in step with GitHub,
// and tells the delivery workflow when something happened that it must act
// on.
//
// Driven by webhooks, never by polling: asking GitHub about every open PR on
// a timer spends its rate limit faster than a busy organization can afford.
// A delivery says *which* PR changed; dude then reads that one PR. A
// reconciler sweeps open PRs every ~15 minutes as a backstop, because GitHub
// does not guarantee delivery and dude may have been down when one was sent.
//
// Every change is recorded in the ledger; the workflow is signalled only for
// what the classifier says is worth waking an agent for.
package prs

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

type Signaller func(ctx context.Context, org, workflowRunID, name string, payload any, key string) error

type Syncer struct {
	DB     *db.DB
	Forges interface {
		For(ctx context.Context, org string) (*forge.GitHub, error)
	}
	Signal Signaller
	Log    *slog.Logger
	// Logins whose comments are the factory's own. A PAT comments as its
	// owner, so their comments cannot be filtered without also filtering their
	// reviews; only explicitly configured bot accounts are skipped.
	FactoryLogins []string
	// How long a new head of a pull request that has had CI may read as
	// having none before that is believed: CI registering on a push takes
	// a moment, and some CI reports late. Zero means DefaultCIGrace.
	CIGrace time.Duration
	// Test hook: called in a sync's compare-and-set transaction between
	// writing the base sync requests it found integrated and those it found
	// not, holding the first's row locks.
	BaseSyncLocked func(ctx context.Context, tx pgx.Tx)
	// What a push to (or the deletion of) a branch of a repository does
	// outside pull requests: branch previews follow it
	// (servers.Service.BranchEvent). Nil: nothing.
	BranchMoved func(ctx context.Context, org, slug, branch string, deleted bool, receivedAt time.Time) error
	// Answers settles the in-flight answers of ended deliveries in each
	// Reconcile pass (delivery.Store.ReconcileEndedAnswers). Nil: none.
	Answers func(ctx context.Context) (int, error)
	// AutoPreview is servers.Service.AutoPreview: called after a sync
	// commits a pull request going from closed to open; its
	// error is dropped. Nil: nothing.
	AutoPreview func(ctx context.Context, org, taskID string) error
}

// DefaultCIGrace: how long CI may take to show up on a new head.
const DefaultCIGrace = forge.DefaultCIGrace

type tracked struct {
	ID, ProjectID, TaskID, RunID, State, Checks, Review, HeadSHA, RepoURL, RepoName, Mergeable string
	Number, BehindBy, UnresolvedThreads                                                        int
	HadCI                                                                                      bool
	HeadSeenAt                                                                                 *time.Time
	ChecksPendingSince                                                                         *time.Time
	FeedbackCursor                                                                             *time.Time
	UpdatedAt                                                                                  time.Time
	ReviewsJSON                                                                                []byte
	ChecksJSON                                                                                 []byte
}

// ErrRaced: another sync of the same pull request recorded first. Sync
// returns it when it lost every retry: the pull request was synced, by
// another.
var ErrRaced = errors.New("pull request synced concurrently")

// Sync reads one PR from GitHub, records what changed, and signals the
// workflow if a change is actionable.
//
// Webhook deliveries, the reconciler and a person's action can each sync
// the same pull request at once. Each compares GitHub with what it read
// before asking; two at once would both record the same change. So the
// write is conditional on nothing having been recorded since the read,
// and the one that lost reads again.
func (s *Syncer) Sync(ctx context.Context, org, prID string) error {
	for range 3 {
		if err := s.sync(ctx, org, prID); !errors.Is(err, ErrRaced) {
			return err
		}
	}
	return s.sync(ctx, org, prID)
}

func (s *Syncer) sync(ctx context.Context, org, prID string) error {
	var pr tracked
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT pr.id, pr.project_id, pr.task_id, COALESCE(pr.run_id, ''), pr.state::text,
			pr.checks::text, pr.review::text, COALESCE(pr.head_sha, ''), r.url, r.name, pr.mergeable_state,
			pr.number, pr.behind_by, pr.unresolved_threads, pr.had_ci, pr.head_seen_at, pr.checks_pending_since, pr.feedback_cursor,
			pr.reviews_json, pr.checks_json, pr.updated_at
			FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id WHERE pr.id = $1`, prID).
			Scan(&pr.ID, &pr.ProjectID, &pr.TaskID, &pr.RunID, &pr.State, &pr.Checks, &pr.Review, &pr.HeadSHA,
				&pr.RepoURL, &pr.RepoName, &pr.Mergeable, &pr.Number, &pr.BehindBy, &pr.UnresolvedThreads,
				&pr.HadCI, &pr.HeadSeenAt, &pr.ChecksPendingSince, &pr.FeedbackCursor, &pr.ReviewsJSON, &pr.ChecksJSON, &pr.UpdatedAt)
	}); err != nil {
		return err
	}
	slug := forge.SlugFromURL(pr.RepoURL)
	gh, err := s.Forges.For(ctx, org)
	if err != nil || gh == nil || slug == "" {
		return err
	}

	// A pull request already recorded as ended is read again for what was
	// said on it (a mention), not for its checks: its branch may have moved
	// on with later work, whose head and checks are not what it ended with.
	// Read in full only if it is open again (reopened).
	var status forge.Status
	ended := !isOpen(pr.State)
	if ended {
		if status, err = gh.Discussion(ctx, slug, pr.Number); err == nil && isOpen(status.State) {
			ended = false
		}
	}
	if !ended {
		// The checks stored last: a cancelled Actions run's verdict (timed
		// out or not) is reused, not read again.
		var known []forge.Check
		_ = json.Unmarshal(pr.ChecksJSON, &known)
		status, err = gh.PullRequest(forge.WithKnownChecks(ctx, known), slug, pr.Number)
	}
	if err != nil {
		return err
	}
	if ended {
		frozen(&status, pr)
	}
	// No CI reports unknown, and so does a new head before CI has
	// registered on it. On a pull request that has had CI, a head within
	// its grace is CI yet to start, not a green light; past it, unknown is
	// what it says — a commit CI skips (path filters, [skip ci]) — or the
	// pull request would wait on it forever.
	// Stored on the database's clock (now() in the update), as the other
	// writers of head_seen_at and workflow_dispatches.dispatched_at do: a
	// pending check compares the two (delivery's checkPendingTx).
	headSeenAt := time.Now()
	newHead := status.HeadSHA != pr.HeadSHA
	if !newHead && pr.HeadSeenAt != nil {
		headSeenAt = *pr.HeadSeenAt
	}
	grace := s.CIGrace
	if grace == 0 {
		grace = DefaultCIGrace
	}
	hadCI := pr.HadCI || status.Checks != forge.ChecksUnknown
	if status.Checks == forge.ChecksUnknown && pr.HadCI && !ended && time.Since(headSeenAt) < grace {
		status.Checks = forge.ChecksPending
	}
	// What ci_stuck's patience counts from: when the checks on this head
	// went pending, not when the head was first seen.
	var pendingSince *time.Time
	if status.Checks == forge.ChecksPending {
		now := time.Now()
		pendingSince = &now
		if !newHead && pr.ChecksPendingSince != nil {
			pendingSince = pr.ChecksPendingSince
		}
	}
	// A head dude did not push: a person pushed, or GitHub's Update
	// branch did. The next fix starts from it (delivery prFix).
	var pusher string
	if newHead && pr.HeadSHA != "" && isOpen(status.State) {
		ours, err := s.pushedByDude(ctx, org, pr.TaskID, status.HeadSHA)
		if err != nil {
			return err
		}
		if !ours {
			if pusher, err = gh.CommitAuthor(ctx, slug, status.HeadSHA); err != nil {
				return err
			}
		}
	}
	since := ""
	if pr.FeedbackCursor != nil {
		since = pr.FeedbackCursor.UTC().Format(time.RFC3339)
	}
	listed, err := gh.Feedback(ctx, slug, status, since)
	if err != nil {
		return err
	}
	ownVerdict, err := ownVerdicts(ctx, gh, listed)
	if err != nil {
		return err
	}

	// fresh is feedback not recorded yet; edited is feedback recorded
	// before, whose words now address dude and have reached no conductor
	// yet: a comment edited into a mention. A mention is delivered once
	// per comment, by Chat's own record of it (delivery.MentionTx), not by
	// whether the comment was recorded. rewritten is feedback recorded
	// before whose body differs from the last one recorded.
	var fresh, edited, rewritten []forge.Feedback
	var workflowRunID, workflowStep, escalationReason string
	// Who decides that delivery, and whether it is running or waiting:
	// a delivery not running acts on no signal (PRFeedbackUnheardTx).
	var decider, voice string
	var live bool
	// Closed with every other one of its delivery's, which has yet to say
	// whether that ends it (delivery.CloseUndecidedTx).
	var undecided bool
	var recorded []string // the events this sync appended: what changed
	// dude's own review threads, with the finding each is for: on a
	// review-only task, a reply in one of them is addressed to dude as a
	// mention is (forge.RepliesToDude), and dude's own replies there are
	// not. nil for a writing task. Read before the comments are, so that
	// asking GitHub who dude posts as (OwnThreadReplies) holds no
	// transaction open.
	var threads *forge.Threads
	// The conductor's open questions to the author (ask_author): the
	// author's conversation comment while one waits there is an answer,
	// addressed to the conductor. nil for a writing task.
	var asks *delivery.AuthorAsks
	toDude := func(f forge.Feedback) bool {
		return forge.AddressedToDude(f, s.FactoryLogins) || forge.RepliesToDude(f, s.FactoryLogins, threads) || asks.Answers(f)
	}
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
		if threads, err = delivery.DudesThreadsTx(ctx, tx, pr.TaskID); err != nil {
			return err
		}
		asks, err = delivery.AuthorAsksTx(ctx, tx, pr.TaskID)
		return err
	}); err != nil {
		return err
	}
	if err := delivery.OwnThreadReplies(ctx, gh, threads, listed); err != nil {
		return err
	}
	err = s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		// The cursor narrows the query; the ledger decides what is new.
		// Feedback at the cursor's own second comes back every time, because
		// the listing is inclusive, so anything already recorded is dropped
		// by id.
		ids := make([]string, len(listed))
		for i, f := range listed {
			ids[i] = f.ID
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT ON (payload->>'feedbackId') payload->>'feedbackId',
			COALESCE(payload->>'body', '') FROM events WHERE task_id = $1
			AND event_type IN ($2, $3) AND payload->>'feedbackId' = ANY($4)
			ORDER BY payload->>'feedbackId', cursor DESC`,
			pr.TaskID, delivery.EvPullRequestCommented, delivery.EvPullRequestCommentEdited, ids)
		if err != nil {
			return err
		}
		bodies := map[string]string{} // the last body recorded, by feedback id
		var id, body string
		if _, err := pgx.ForEachRow(rows, []any{&id, &body}, func() error { bodies[id] = body; return nil }); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT payload->'github'->>'feedbackId' FROM events WHERE task_id = $1
			AND event_type = $2 AND payload->'github'->>'feedbackId' = ANY($3)`, pr.TaskID, delivery.EvChatMessage, ids)
		if err != nil {
			return err
		}
		mentioned, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, f := range listed {
			body, seen := bodies[f.ID]
			switch {
			case !seen:
				fresh = append(fresh, f)
				continue
			case body != f.Body:
				rewritten = append(rewritten, f)
			}
			if !slices.Contains(mentioned, f.ID) && !ownVerdict[f.ID] && toDude(f) {
				edited = append(edited, f)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// What may be a mention: new feedback, and feedback edited into one.
	heard := append(slices.Clip(fresh), edited...)
	// Who may wake a fixer: asked of GitHub (cached), before anything is
	// recorded, so each comment says whether it could.
	waking, err := s.wakers(ctx, org, gh, slug, heard)
	if err != nil {
		return err
	}
	// The pull request's author may always answer dude's question to them:
	// that comment alone (Answers), not every comment of theirs.
	wakes := func(f forge.Feedback) bool { return waking[f.Author] || asks.Answers(f) }
	if status.ThreadsUnknown {
		status.UnresolvedThreads = pr.UnresolvedThreads
	}
	// GitHub works mergeability out lazily: unknown for a moment after a
	// push or main moving. That is not a reading; the last one stands, or a
	// conflicting pull request would read as ready in between.
	if status.Mergeable == forge.MergeUnknown {
		status.Mergeable, status.BehindBy = pr.Mergeable, pr.BehindBy
	}
	// A directive receipt or agent report is not completion. Only the forge's
	// ancestry reading of the public PR head can retire a person's request.
	// Read outside any transaction; applied below only with the head this
	// sync records (its compare-and-set), so a sync that loses to a newer
	// head completes nothing. A base already read against this head as not
	// in it is not asked again; a failed read is not remembered.
	var requestedBases, integrated, notIntegrated []string
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT base_sha FROM base_sync_requests WHERE pull_request_id=$1 AND completed_at IS NULL
			AND compared_head IS DISTINCT FROM $2 ORDER BY created_at, base_sha`, pr.ID, status.HeadSHA)
		if err != nil {
			return err
		}
		requestedBases, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	}); err != nil {
		return err
	}
	for _, base := range requestedBases {
		cmp, err := gh.Compare(ctx, slug, base, status.HeadSHA)
		switch {
		case err != nil:
			// The forge could not answer: left pending, asked next sync.
		case cmp.BehindBy == 0 && cmp.MergeBase.SHA == base:
			integrated = append(integrated, base)
		default:
			notIntegrated = append(notIntegrated, base)
		}
	}
	checksJSON, _ := json.Marshal(db.NonNil(status.CheckList))
	reviewsJSON, _ := json.Marshal(db.NonNil(status.Reviews))
	if ended {
		checksJSON, reviewsJSON = pr.ChecksJSON, pr.ReviewsJSON
	}
	// Approvals this sync is the first to read, never dude's own: asked of
	// GitHub (cached) only when there is one.
	var approvals []forge.Review
	if !ended {
		if approvals, err = s.newApprovals(ctx, gh, pr.ReviewsJSON, status.Reviews); err != nil {
			return err
		}
	}
	if !isOpen(status.State) {
		// What it was when it closed is what it stays.
		status.Mergeable, status.BehindBy, status.UnresolvedThreads = pr.Mergeable, pr.BehindBy, pr.UnresolvedThreads
	}

	err = s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		cursor := pr.FeedbackCursor
		if n := len(listed); n > 0 {
			// An edited comment lists by its edit but sorts by its creation:
			// the cursor never moves back to it.
			if t, err := time.Parse(time.RFC3339, listed[n-1].CreatedAt); err == nil && (cursor == nil || t.After(*cursor)) {
				cursor = &t
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE pull_requests SET state = $2::pull_request_state, checks = $3::check_state,
			review = $4::review_state, head_sha = $5, last_polled_at = now(), feedback_cursor = $6, updated_at = now(),
			had_ci = $8, head_seen_at = CASE WHEN $7::boolean OR head_seen_at IS NULL THEN now() ELSE head_seen_at END, mergeable_state = $9, behind_by = $10, checks_json = $11::jsonb,
			reviews_json = $12::jsonb, unresolved_threads = $13, checks_pending_since = $15,
			merged_at = CASE WHEN $2 = 'merged' THEN COALESCE(merged_at, now()) ELSE merged_at END,
			closed_at = CASE WHEN $2 = 'closed' AND (state <> 'closed' OR closed_at IS NULL) THEN now() ELSE closed_at END,
			merge_commit_sha = CASE WHEN $2 = 'merged' THEN COALESCE(merge_commit_sha, CASE WHEN $16 ~ '^[0-9a-f]{40,64}$' THEN $16 END) ELSE merge_commit_sha END
			WHERE id = $1 AND updated_at = $14`, pr.ID, status.State, status.Checks, status.Review, status.HeadSHA, cursor, newHead, hadCI,
			status.Mergeable, status.BehindBy, checksJSON, reviewsJSON, status.UnresolvedThreads, pr.UpdatedAt, pendingSince, status.MergeSHA)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrRaced
		}
		// The ancestry readings, against the head just recorded. Their rows
		// are locked first, in the order every writer of the queue locks
		// them (created_at, base_sha): locked as the updates below reach
		// them, a writer's prompt claim holding one and waiting on another
		// would deadlock with this sync.
		if len(integrated)+len(notIntegrated) > 0 {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM base_sync_requests WHERE pull_request_id=$1 AND base_sha=ANY($2)
				ORDER BY created_at, base_sha FOR UPDATE`, pr.ID, append(slices.Clone(integrated), notIntegrated...)); err != nil {
				return err
			}
			if len(integrated) > 0 {
				if _, err := tx.Exec(ctx, `UPDATE base_sync_requests SET completed_at=now(), compared_head=$3
					WHERE pull_request_id=$1 AND base_sha=ANY($2) AND completed_at IS NULL`, pr.ID, integrated, status.HeadSHA); err != nil {
					return err
				}
			}
			if s.BaseSyncLocked != nil {
				s.BaseSyncLocked(ctx, tx)
			}
			if len(notIntegrated) > 0 {
				if _, err := tx.Exec(ctx, `UPDATE base_sync_requests SET compared_head=$3
					WHERE pull_request_id=$1 AND base_sha=ANY($2) AND completed_at IS NULL`, pr.ID, notIntegrated, status.HeadSHA); err != nil {
					return err
				}
			}
		}

		// One event per thing that changed. "Nothing happened" is not an
		// occurrence, so an unchanged PR records nothing.
		type change struct {
			typ     string
			payload map[string]any
		}
		var changes []change
		// Whether the checks could be read at all changes what a person is
		// told even while the rollup stays pending; job details do not.
		fromDiagnostic, diagnostic := storedDiagnostic(pr.ChecksJSON), forge.CheckDiagnostic(status.CheckList)
		if status.Checks != pr.Checks || diagnostic != fromDiagnostic {
			p := map[string]any{"from": pr.Checks, "to": status.Checks}
			if failing := failingNames(status.CheckList); len(failing) > 0 {
				p["failing"] = failing
			}
			if fromDiagnostic != "" {
				p["fromDiagnostic"] = fromDiagnostic
			}
			if diagnostic != "" {
				p["diagnostic"] = diagnostic
			}
			changes = append(changes, change{delivery.EvPullRequestChecks, p})
		}
		if byWhom := newReviews(pr.ReviewsJSON, status.Reviews); status.Review != pr.Review || len(byWhom) > 0 {
			changes = append(changes, change{delivery.EvPullRequestReviewed, map[string]any{"from": pr.Review, "to": status.Review,
				"reviews": byWhom}})
		}
		if status.Mergeable != pr.Mergeable && status.Mergeable != forge.MergeUnknown || status.BehindBy != pr.BehindBy {
			changes = append(changes, change{delivery.EvPullRequestMergeable, map[string]any{"from": pr.Mergeable,
				"to": status.Mergeable, "behindBy": status.BehindBy}})
		}
		if pusher != "" {
			changes = append(changes, change{delivery.EvPullRequestPushed, map[string]any{"author": pusher,
				"from": pr.HeadSHA, "to": status.HeadSHA}})
		}
		if status.State != pr.State {
			typ := delivery.EvPullRequestUpdated
			switch status.State {
			case forge.StateMerged:
				typ = delivery.EvPullRequestMerged
			case forge.StateClosed:
				typ = delivery.EvPullRequestClosed
			}
			changes = append(changes, change{typ, map[string]any{"from": pr.State, "to": status.State, "url": status.URL}})
		}
		for _, f := range fresh {
			var path any
			if f.Path != "" {
				path = f.Path
			}
			p := map[string]any{"feedbackId": f.ID, "author": f.Author, "body": f.Body, "path": path, "kind": f.Kind}
			if f.URL != "" {
				p["url"] = f.URL
			}
			addressed := toDude(f)
			switch {
			case forge.Own(f) || ownVerdict[f.ID]:
				p["own"] = true
			case !wakes(f) && (addressed || forge.IsActionableComment(f, s.FactoryLogins)):
				// Shown on the task, not acted on: say why.
				p["ignored"] = "not_permitted"
			case addressed:
				// A message to the task's conductor, not a fixer's.
				p["addressed"] = "conductor"
			}
			changes = append(changes, change{delivery.EvPullRequestCommented, p})
		}
		for _, f := range rewritten {
			changes = append(changes, change{delivery.EvPullRequestCommentEdited, map[string]any{"feedbackId": f.ID,
				"author": f.Author, "body": f.Body, "kind": f.Kind}})
		}
		for _, c := range changes {
			c.payload["number"], c.payload["repo"] = pr.Number, pr.RepoName
			id, err := ledger.Append(ctx, tx, ledger.Event{
				Type: c.typ, OrganizationID: org, ProjectID: pr.ProjectID, TaskID: pr.TaskID, RunID: pr.RunID,
				ActorType: ledger.ActorSystem, ActorID: "forge", Source: ledger.SourceGitHub,
				CorrelationID: pr.TaskID, Payload: c.payload,
			})
			if err != nil {
				return err
			}
			recorded = append(recorded, id)
		}
		// Comments addressed to dude, by people who may address it: each a
		// message to the task's conductor, with the record of it, so a
		// comment recorded is never one whose message was lost.
		for _, f := range heard {
			if !wakes(f) || ownVerdict[f.ID] || !toDude(f) {
				continue
			}
			if _, err := delivery.MentionTx(ctx, tx, delivery.Mention{Org: org, ProjectID: pr.ProjectID, TaskID: pr.TaskID,
				Repo: pr.RepoName, Number: pr.Number, Feedback: f, Finding: threads.Finding(f.InReplyTo), Asks: asks.Lines()}); err != nil {
				return err
			}
		}
		// An author question whose post's answer was lost: its comment,
		// dude's own, found by its marker (review only; only when one is
		// lost).
		if asks.Lost() {
			if err := delivery.RecoverAsksTx(ctx, tx, pr.TaskID); err != nil {
				return err
			}
		}
		if status.State == forge.StateMerged && pr.State != forge.StateMerged {
			if err := delivery.NotifyBaseMovedTx(ctx, tx, org, pr.ID); err != nil {
				return err
			}
		}
		// The delivery the pull request is from: a task started over has a
		// delivery per attempt, each on its own branch, and an earlier
		// attempt's pull request must not wake the next one. Keep the signal
		// on the matching delivery even when it is not listening (a
		// dead-lettered or completed row): workflow_signals is the durable
		// inbox, and the conductor is woken for actionable feedback below.
		// Only while the task is started and not ended, though: a task
		// closed and reopened (Backlog again) keeps its old delivery
		// completed on awaitPullRequest, and nothing about its pull request
		// may start a conductor or move its branch then.
		err = tx.QueryRow(ctx, `SELECT w.id, w.step, w.status IN ('running', 'waiting'),
			COALESCE(w.state->>'decider', ''), COALESCE(w.state->>'voice', ''),
			COALESCE(CASE WHEN w.state->'escalation'->'decided' IS NULL
				THEN w.state->'escalation'->>'reason' END, '') FROM workflow_runs w
			JOIN pull_requests p ON p.id = $2
			JOIN tasks t ON t.id = w.task_id
			WHERE w.id = (SELECT latest.id FROM workflow_runs latest
				WHERE latest.task_id = $1 AND latest.workflow_type = $4
				ORDER BY latest.created_at DESC, latest.id DESC LIMIT 1)
			  AND (w.status IN ('running', 'waiting') OR t.status::text <> ALL($3::text[]))
			  AND COALESCE(w.state->>'branch', p.head_branch) = p.head_branch
			LIMIT 1`, pr.TaskID, pr.ID, delivery.NotStartedOrEnded(), delivery.WorkflowType).
			Scan(&workflowRunID, &workflowStep, &live, &decider, &voice, &escalationReason)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if status.State == forge.StateClosed {
			if undecided, err = delivery.CloseUndecidedTx(ctx, tx, workflowRunID); err != nil {
				return err
			}
		}
		if undecided && len(approvals) > 0 {
			// Told to nobody while it may yet be reopened, and recorded
			// above: stored as untold, they are new to the reopen's sync.
			untold, _ := json.Marshal(untoldApprovals(status.Reviews, approvals))
			if _, err := tx.Exec(ctx, `UPDATE pull_requests SET reviews_json = $2::jsonb WHERE id = $1`, pr.ID, untold); err != nil {
				return err
			}
		}
		// Its end is the conductor's to close out, recorded here with the
		// end itself: the workflow may be waiting on something else (a
		// person's decision on a sibling closed), and hear of it never. A
		// quiet conductor has nothing to close out: it is not resumed for it.
		// A move between open states (draft to open, a reopen) ends
		// nothing: it goes on to the approvals below, which this sync
		// alone reads (reviews_json is recorded with it). A close that may
		// yet be reopened is the workflow's to tell, once it ends on it.
		if status.State != pr.State && !isOpen(status.State) && !undecided && decider == delivery.DeciderConductor && voice != delivery.VoiceQuiet {
			return delivery.CloseOutTx(ctx, tx, org, pr.TaskID, pr.RepoName, pr.Number, status.State)
		}
		// A reviewer's approval is the conductor's to act on, gated as a
		// close-out is: nothing else wakes it, and readiness may not move.
		if isOpen(status.State) && decider == delivery.DeciderConductor && voice != delivery.VoiceQuiet {
			for _, r := range approvals {
				if _, err := delivery.ApprovalTx(ctx, tx, org, pr.TaskID, delivery.Approval{Repo: pr.RepoName, Number: pr.Number,
					Login: r.Login, Head: cmp.Or(r.Head, status.HeadSHA), Checks: status.Checks, Mergeable: status.Mergeable,
					Lacks: forge.Blockers(status)}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Reopened, as this sync committed it past the compare-and-set.
	if s.AutoPreview != nil && pr.State == forge.StateClosed && isOpen(status.State) {
		_ = s.AutoPreview(ctx, org, pr.TaskID)
	}

	var permitted []forge.Feedback
	for _, f := range fresh {
		if wakes(f) && !ownVerdict[f.ID] {
			permitted = append(permitted, f)
		}
	}
	prior := forge.Status{PullRequestRef: forge.PullRequestRef{State: pr.State, HeadSHA: pr.HeadSHA}, Checks: pr.Checks,
		Review: pr.Review, Mergeable: pr.Mergeable, UnresolvedThreads: pr.UnresolvedThreads}
	_ = json.Unmarshal(pr.ChecksJSON, &prior.CheckList)
	signal := forge.Classify(prior, status, permitted, s.FactoryLogins)
	if signal == nil && isOpen(status.State) && forge.GateMoved(prior, status) {
		// Nothing for a fixer, but the ready gate reads it.
		signal = &forge.Signal{Kind: "readiness"}
	}
	if signal != nil && signal.Kind == "actionable" {
		if signal.Feedback, err = s.withBots(ctx, org, gh, pr, signal.Feedback); err != nil {
			return err
		}
	}
	stuckFor := 0 // how many of the organization's patiences checks have been pending on this head
	if signal == nil && status.Checks == forge.ChecksPending && isOpen(status.State) {
		stuckFor = int(time.Since(*pendingSince) / gh.Settings.CIStuck())
	}
	if stuckFor > 0 {
		// Pending past the organization's patience on this head: CI that
		// never reports (a runner gone, a required check nobody runs).
		signal = &forge.Signal{Kind: "ci_stuck"}
	}
	if signal != nil && workflowRunID != "" {
		key := signalKey(pr, status, signal, permitted, recorded, stuckFor, pendingSince)
		// Actionable feedback on a delivery not running: kept in its inbox
		// below, but no step will take it into a fix. Its conductor is told
		// instead, gated as a close-out is (a conductor, not a quiet one),
		// once per signal key. A person's Stop holds it until the pick-up,
		// as it holds every reason (WakeConductorTx).
		if signal.Kind == "actionable" && !live && decider == delivery.DeciderConductor && voice != delivery.VoiceQuiet {
			if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
				_, err := delivery.PRFeedbackUnheardTx(ctx, tx, org, pr.TaskID, key, pr.RepoName, pr.Number, signal.Feedback)
				return err
			}); err != nil {
				return err
			}
		}
		if err := s.signal(ctx, org, signal, key, workflowRunID); err != nil {
			return err
		}
	}
	// Feedback read while closed is recorded, so the reopen's sync will not
	// find it new: kept in the delivery's inbox now, behind the close.
	if undecided {
		was, asOpen := prior, status
		was.State, asOpen.State = forge.StateOpen, forge.StateOpen
		if kept := forge.Classify(was, asOpen, permitted, s.FactoryLogins); kept != nil && kept.Kind == "actionable" {
			if kept.Feedback, err = s.withBots(ctx, org, gh, pr, kept.Feedback); err != nil {
				return err
			}
			if err := s.signal(ctx, org, kept, signalKey(pr, status, kept, permitted, recorded, stuckFor, pendingSince), workflowRunID); err != nil {
				return err
			}
		}
	}
	// Checks no longer pending while a person is asked about them being
	// stuck: the delivery waits on the pull request again, as their wait
	// would have it. Read without a lock first: a sync takes the
	// delivery's lock only for a ci_stuck escalation, which
	// ChecksFinishedTx checks again under it.
	if workflowStep == "decide" && escalationReason == "ci_stuck" && (status.Checks == forge.ChecksPassing || status.Checks == forge.ChecksFailing) && isOpen(status.State) {
		if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
			return delivery.ChecksFinishedTx(ctx, tx, org, pr.TaskID, pr.RepoName, pr.Number)
		}); err != nil {
			return err
		}
	}
	// Behind and clean: brought up to date on GitHub, if the organization
	// wants that — after the workflow has heard what this sync found, so a
	// failure here loses nothing. Not while it works on the pull request,
	// as far as this sync can tell: workflowStep was read before the
	// signal, and a sync that signalled may have started a fix from the
	// old head. That only makes a merge under a writer rarer (another
	// sync, a person's Update branch, GitHub's own still land one); what
	// makes one harmless is the writer's publish merging itself in
	// (advance.Branch).
	if isOpen(status.State) && status.Mergeable == forge.MergeBehind && gh.Settings.WhenBehind == "update" && workflowStep == "awaitPullRequest" && signal == nil {
		s.updateBranch(ctx, org, gh, slug, pr, status.HeadSHA)
	}
	return nil
}

// withBots adds to a batch a requested reviewer's review woke the bots'
// comments on the pull request since the task's last pull request fix
// (forge.RideAlong). Who was requested is read from the pull request as
// recorded before this sync, and the organization's own reviewers.
func (s *Syncer) withBots(ctx context.Context, org string, gh *forge.GitHub, pr tracked,
	batch []forge.ActionableFeedback) ([]forge.ActionableFeedback, error) {
	var before []forge.Review
	_ = json.Unmarshal(pr.ReviewsJSON, &before)
	requested := forge.Requested(before)
	var bots []forge.Feedback
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		// Logins GitHub accepted a request for: the snapshot loses one once they submit.
		rows, err := tx.Query(ctx, `SELECT DISTINCT l FROM events e,
				jsonb_array_elements_text(COALESCE(e.payload->'reviewersRequested', e.payload->'logins', '[]'::jsonb)) l
			WHERE e.task_id = $1 AND (e.payload->>'number')::int = $2 AND e.payload->>'repo' = $3
			  AND (e.event_type IN ($4, $5) OR e.event_type = $6 AND e.payload->>'action' = $7)`,
			pr.TaskID, pr.Number, pr.RepoName, delivery.EvPullRequestOpened, delivery.EvPullRequestReviewRerequested,
			delivery.EvPullRequestAction, delivery.ActionRequestReview)
		if err != nil {
			return err
		}
		asked, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		requested = append(requested, asked...)
		if !forge.WokenByRequestedReview(batch, requested) {
			return nil
		}
		// Each as last recorded: a later comment_edited carries its new body.
		rows, err = tx.Query(ctx, `SELECT COALESCE(e.payload->>'feedbackId', ''), COALESCE(e.payload->>'author', ''),
				COALESCE((SELECT l.payload->>'body' FROM events l WHERE l.task_id = e.task_id AND l.event_type IN ($2, $5)
				  AND l.payload->>'feedbackId' = e.payload->>'feedbackId' ORDER BY l.cursor DESC LIMIT 1), ''),
				COALESCE(e.payload->>'path', ''), COALESCE(e.payload->>'kind', '')
			FROM events e WHERE e.task_id = $1 AND e.event_type = $2 AND (e.payload->>'number')::int = $3 AND e.payload->>'repo' = $4
			  AND e.occurred_at > COALESCE((SELECT max(r.created_at) FROM runs r WHERE r.task_id = $1 AND r.phase = 'fix'
			      AND r.pr_feedback <> '[]'::jsonb), '-infinity')
			ORDER BY e.cursor`, pr.TaskID, delivery.EvPullRequestCommented, pr.Number, pr.RepoName, delivery.EvPullRequestCommentEdited)
		if err != nil {
			return err
		}
		bots, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (forge.Feedback, error) {
			var f forge.Feedback
			err := r.Scan(&f.ID, &f.Author, &f.Body, &f.Path, &f.Kind)
			return f, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(bots) == 0 {
		return batch, nil
	}
	// dude's verdict comment, posted as an App, is a bot's too: never context.
	ownVerdict, err := ownVerdicts(ctx, gh, bots)
	if err != nil {
		return nil, err
	}
	bots = slices.DeleteFunc(bots, func(b forge.Feedback) bool { return ownVerdict[b.ID] })
	// A bot's line comment in a thread resolved or outdated is no longer open; a
	// top-level comment has no resolution and stays. Unread, the batch goes
	// without bots: its feedback is already recorded, and no later sync
	// would deliver it again.
	closed, err := gh.ClosedThreadComments(ctx, forge.SlugFromURL(pr.RepoURL), pr.Number)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("bot thread states unread: the batch goes without bots", "pr", pr.Number, "repo", pr.RepoName, "error", err)
		}
		return batch, nil
	}
	open := bots[:0]
	for _, b := range bots {
		if id := forge.LineCommentID(b.ID); id == 0 || !closed[id] {
			open = append(open, b)
		}
	}
	return forge.RideAlong(batch, requested, open), nil
}

// ownVerdicts are the ids of dude's verdict comments and GitHub reviews
// among fs (VerdictMarker, ReviewMarker): marked, and
// by the account dude posts as, which is asked of GitHub only when a
// comment carries the marker. A person's copy of the marker is theirs.
func ownVerdicts(ctx context.Context, gh *forge.GitHub, fs []forge.Feedback) (map[string]bool, error) {
	out := map[string]bool{}
	self := ""
	for _, f := range fs {
		review := forge.ReviewMarked(f)
		if !forge.VerdictMarked(f) && !review {
			continue
		}
		if self == "" {
			var err error
			if self, err = gh.Login(ctx); err != nil {
				return nil, err
			}
		}
		if forge.OwnVerdict(f, self) || review && strings.EqualFold(f.Author, self) {
			out[f.ID] = true
		}
	}
	return out, nil
}

// signal tells the workflow what a sync found, under its key (signalKey):
// one signal per distinct change, however many deliveries report it.
func (s *Syncer) signal(ctx context.Context, org string, signal *forge.Signal, key, workflowRunID string) error {
	if signal.Kind == "terminal" {
		// A step held by reviewer questions waits on this one, not on
		// pr.feedback, whose other kinds it must leave to awaitPullRequest.
		// Keys are unique per workflow across names: its own.
		if err := s.Signal(ctx, org, workflowRunID, delivery.SignalPullRequestEnded, signal, "ended:"+key); err != nil {
			return err
		}
	}
	return s.Signal(ctx, org, workflowRunID, delivery.SignalPRFeedback, signal, key)
}

// signalKey is what makes two syncs' signals the same change, and fills in
// the signal's pull request.
func signalKey(pr tracked, status forge.Status, signal *forge.Signal, permitted []forge.Feedback, recorded []string,
	stuckFor int, pendingSince *time.Time) string {
	signal.Repo, signal.Number, signal.Head = pr.RepoName, pr.Number, status.HeadSHA
	for i := range signal.Feedback {
		signal.Feedback[i].Repo = pr.RepoName
	}
	// A bot's comment in the batch is part of what it is.
	ids := make([]string, 0, len(permitted))
	for _, f := range permitted {
		ids = append(ids, f.ID)
	}
	for _, f := range signal.Feedback {
		if f.Source == forge.SourceBot {
			ids = append(ids, f.ID)
		}
	}
	// One signal per distinct change, however many deliveries report it.
	// The head is part of it: checks failing again after a fix is a new
	// failure, and must not be taken for the one already handled. The
	// failing checks are part of it too: a fix that pushed nothing (the
	// runner died, not the code) leaves the head where it was, and a
	// re-run failing on it is a new check run or commit status, with a new
	// id, so a new failure; the same ones failing again are not.
	key := fmt.Sprintf("pr:%s:%s:%s:%s:%s:%s", pr.ID, signal.Kind, strings.Join(ids, ","), status.Checks, status.State,
		status.HeadSHA)
	if checks := failingChecksKey(signal.Feedback); checks != "" {
		key += ":checks:" + checks
	}
	// Readiness can come and go on the same head (approved, dismissed,
	// approved again), and so can a conflict (resolved, then main moves
	// into it again), and a close (reopened, then closed again): each time
	// is its own change, recorded as its own event. A second delivery of the same change records none, and is
	// not classified as a change at all.
	if signal.Kind == "readiness" || signal.Kind == "conflict" || signal.Kind == "terminal" {
		key += ":" + strings.Join(recorded, ",")
	}
	// Still stuck after a person chose to wait: asked again once as long
	// has passed again, not at every sync, and not never.
	if signal.Kind == "ci_stuck" {
		key += fmt.Sprintf(":stuck:%d:%d", pendingSince.Unix(), stuckFor)
	}
	return key
}

// pushedByDude says whether one of the task's Runs pushed a commit: lux
// reports each push before dude fast-forwards the branch to it, so a sync
// in between sees dude's own commit as the new head.
func (s *Syncer) pushedByDude(ctx context.Context, org, taskID, sha string) (bool, error) {
	var ours bool
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r,
			jsonb_array_elements(COALESCE(r.push_result->'results', '[]'::jsonb)) x
			WHERE r.task_id = $1 AND x->>'commit' = $2)`, taskID, sha).Scan(&ours)
	})
	return ours, err
}

func isOpen(state string) bool { return state == forge.StateOpen || state == forge.StateDraft }

// frozen sets a read of a pull request that stays ended to what was
// recorded when it ended: its head, checks and reviews. The branch moves
// on with work outside it (delivery.OpenPullRequests opens that work a
// pull request of its own by comparing heads), and neither that work's
// checks nor a later review are this pull request's.
func frozen(status *forge.Status, pr tracked) {
	status.HeadSHA, status.Checks, status.Review = pr.HeadSHA, pr.Checks, pr.Review
	status.CheckList, status.Reviews = nil, nil
	_ = json.Unmarshal(pr.ChecksJSON, &status.CheckList)
	_ = json.Unmarshal(pr.ReviewsJSON, &status.Reviews)
}

// failingChecksKey names the checks a signal's CI feedback says failed,
// whatever order GitHub listed them in: "" for none. Each is named by its
// id (a check run's, or a commit status's), or by its name when it has
// neither. A digest of fixed length, however many failed: the key is in
// a unique index, which has a size limit. The list is hashed as JSON, so
// a name with a separator in it cannot pass for two checks. The ids
// themselves are in the signal's feedback, to read.
func failingChecksKey(feedback []forge.ActionableFeedback) string {
	var checks []string
	for _, f := range feedback {
		for _, c := range f.Checks {
			checks = append(checks, forge.CheckIdentity(c.RunID, c.StatusID, c.Name))
		}
	}
	if len(checks) == 0 {
		return ""
	}
	slices.Sort(checks)
	listed, _ := json.Marshal(checks)
	sum := sha256.Sum256(listed)
	return hex.EncodeToString(sum[:16])
}

func failingNames(checks []forge.Check) []string {
	var out []string
	for _, c := range checks {
		if c.Failed() {
			out = append(out, c.Name)
		}
	}
	return out
}

// storedDiagnostic is the diagnostic recorded in checks_json by the last
// sync; an unreadable column is none, as rows from before diagnostics are.
func storedDiagnostic(checksJSON []byte) string {
	var checks []forge.Check
	_ = json.Unmarshal(checksJSON, &checks)
	return forge.CheckDiagnostic(checks)
}

// newApprovals are the reviewers whose latest word is an approval they had
// not given at that head when last read: a first approval, changes
// requested turned approved, or an approval of a newer head. A verdict
// recorded before heads were kept counts as the same head. dude's own
// login and the factory's are no reviewer.
func (s *Syncer) newApprovals(ctx context.Context, gh *forge.GitHub, before []byte, after []forge.Review) ([]forge.Review, error) {
	var prior []forge.Review
	_ = json.Unmarshal(before, &prior)
	was := map[string]forge.Review{}
	for _, r := range prior {
		was[r.Login] = r
	}
	var out []forge.Review
	for _, r := range after {
		p, seen := was[r.Login]
		if r.State != "APPROVED" || r.Team || seen && p.State == "APPROVED" && (p.Head == "" || p.Head == r.Head) {
			continue
		}
		if slices.ContainsFunc(s.FactoryLogins, func(l string) bool { return strings.EqualFold(l, r.Login) }) {
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, nil
	}
	// A refused /user falls back to FactoryLogins alone; transient errors fail the sync.
	self, err := gh.Login(ctx)
	if err != nil && !forge.Refused(err) {
		return nil, err
	}
	return slices.DeleteFunc(out, func(r forge.Review) bool { return strings.EqualFold(r.Login, self) }), nil
}

// untoldHead stands for the head of a stored approval nobody was told of: no
// commit, so newApprovals finds the approval new when it is read again, and
// newReviews, which the activity is written from, does not.
const untoldHead = "untold"

// untoldApprovals is reviews with each of approvals at untoldHead.
func untoldApprovals(reviews, approvals []forge.Review) []forge.Review {
	out := slices.Clone(reviews)
	for i := range out {
		if slices.ContainsFunc(approvals, func(a forge.Review) bool { return a.Login == out[i].Login }) {
			out[i].Head = untoldHead
		}
	}
	return out
}

// newReviews: the reviewers whose word changed since the last sync, for
// the activity ("Cy requested changes").
func newReviews(before []byte, after []forge.Review) []forge.Review {
	var prior []forge.Review
	_ = json.Unmarshal(before, &prior)
	was := map[string]string{}
	for _, r := range prior {
		was[r.Login] = r.State
	}
	out := []forge.Review{}
	for _, r := range after {
		if was[r.Login] != r.State && r.State != "REQUESTED" {
			out = append(out, r)
		}
	}
	return out
}

// permissionTTL: how long what GitHub said of a login is believed. Long
// enough that a busy pull request asks once; short enough that access
// granted or taken away counts the same day.
const permissionTTL = time.Hour

// wakers says, for each author of fresh feedback, whether their comments
// may wake a fixer under the organization's rule.
//
// GitHub refusing to say (a token without the scope to read members or
// collaborators) is "may not": the comment is recorded and shown, not
// acted on, and the pull request goes on syncing. Only a failure GitHub
// may not repeat fails the sync, to be tried again.
func (s *Syncer) wakers(ctx context.Context, org string, gh *forge.GitHub, slug string, fresh []forge.Feedback) (map[string]bool, error) {
	out := map[string]bool{}
	who := gh.Settings.WhoCanWake
	for _, f := range fresh {
		if _, done := out[f.Author]; done {
			continue
		}
		if who == forge.WakeAnyone {
			out[f.Author] = true
			continue
		}
		permission, err := s.cached(ctx, org, "collaborator", slug, f.Author, func() (string, error) {
			return gh.Permission(ctx, slug, f.Author)
		})
		if forge.Refused(err) {
			s.Log.Warn("GitHub would not say whether a commenter may wake a fixer", "login", f.Author, "error", err)
			permission = "none"
		} else if err != nil {
			return nil, err
		}
		member := false
		if who == forge.WakeMembers && !forge.CanWrite(permission) {
			owner, _, _ := strings.Cut(slug, "/")
			v, err := s.cached(ctx, org, "member", owner, f.Author, func() (string, error) {
				ok, err := gh.Member(ctx, owner, f.Author)
				if ok {
					return "member", err
				}
				return "none", err
			})
			if forge.Refused(err) {
				s.Log.Warn("GitHub would not say whether a commenter is a member", "login", f.Author, "error", err)
			} else if err != nil {
				return nil, err
			}
			member = v == "member"
		}
		out[f.Author] = forge.MayWake(who, permission, member)
	}
	return out, nil
}

// cached answers a question about a login from forge_permissions, asking
// GitHub when the answer is missing or stale.
func (s *Syncer) cached(ctx context.Context, org, kind, scope, login string, ask func() (string, error)) (string, error) {
	var value string
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT value FROM forge_permissions WHERE kind = $1 AND scope = $2 AND login = $3
			AND checked_at > now() - $4::interval`, kind, scope, login, permissionTTL.String()).Scan(&value)
	})
	if err == nil {
		return value, nil
	}
	if !db.IsNotFound(err) {
		return "", err
	}
	if value, err = ask(); err != nil {
		return "", err
	}
	return value, s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO forge_permissions (organization_id, kind, scope, login, value)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (organization_id, kind, scope, login)
			DO UPDATE SET value = EXCLUDED.value, checked_at = now()`, org, kind, scope, login, value)
		return err
	})
}

// ProcessDeliveries acts on webhook deliveries the backend stored. Each is
// matched to the PR it concerns and that PR is synced; a delivery about
// something dude does not track is marked done without work.
func (s *Syncer) ProcessDeliveries(ctx context.Context) (int, error) {
	type delivery struct {
		ID, Org, Event string
		Payload        json.RawMessage
		Attempts       int
		ReceivedAt     time.Time
	}
	var batch []delivery
	// push and delete only when something follows branches (BranchMoved).
	acted := forge.WebhookEvents
	if s.BranchMoved == nil {
		acted = slices.DeleteFunc(slices.Clone(acted), func(e string) bool { return e == "push" || e == "delete" })
	}
	if err := s.DB.InSystem(ctx, "webhooks", func(tx pgx.Tx) error {
		// Every event is stored (automations trigger on any); only these can
		// change a pull request or a branch preview. The rest are marked
		// done in one statement.
		if _, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET processed_at = now()
			WHERE processed_at IS NULL AND NOT (event = ANY($1))`, acted); err != nil {
			return err
		}
		// A failed delivery waits before its next try, longer each time, so
		// a forge that is briefly down is not asked ten times in a second.
		rows, err := tx.Query(ctx, `SELECT id, organization_id, event, payload, attempts, received_at FROM webhook_deliveries
			WHERE processed_at IS NULL AND attempts < 10
			  AND (next_attempt_at IS NULL OR next_attempt_at <= now())
			ORDER BY received_at LIMIT 20`)
		if err != nil {
			return err
		}
		batch, err = pgx.CollectRows(rows, pgx.RowToStructByPos[delivery])
		return err
	}); err != nil {
		return 0, err
	}
	for _, d := range batch {
		err := s.process(ctx, d.Org, d.Event, d.Payload, d.ReceivedAt)
		if err := s.DB.InOrg(ctx, d.Org, func(tx pgx.Tx) error {
			if err == nil {
				_, e := tx.Exec(ctx, `UPDATE webhook_deliveries SET processed_at = now(), last_error = NULL WHERE id = $1`, d.ID)
				return e
			}
			_, e := tx.Exec(ctx, `UPDATE webhook_deliveries SET attempts = attempts + 1, last_error = $2,
				next_attempt_at = now() + make_interval(secs => 5 * power(2, attempts)) WHERE id = $1`, d.ID, err.Error())
			return e
		}); err != nil {
			return 0, err
		}
		if err != nil {
			s.Log.Warn("webhook delivery failed", "delivery", d.ID, "event", d.Event, "error", err)
		}
	}
	return len(batch), nil
}

// process syncs every tracked PR a delivery is about; a push or a delete
// of a branch goes to BranchMoved.
func (s *Syncer) process(ctx context.Context, org, event string, payload json.RawMessage, receivedAt time.Time) error {
	if event == "push" || event == "delete" {
		return s.branchEvent(ctx, org, event, payload, receivedAt)
	}
	var p struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		// pull_request, pull_request_review, pull_request_review_comment
		PullRequest *struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		// issue_comment: a PR's conversation is its issue's.
		Issue *struct {
			Number      int             `json:"number"`
			PullRequest json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		// status, check_suite, check_run: about a commit, not a PR number.
		SHA        string `json:"sha"`
		CheckSuite *struct {
			HeadSHA string `json:"head_sha"`
		} `json:"check_suite"`
		CheckRun *struct {
			HeadSHA string `json:"head_sha"`
		} `json:"check_run"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("decode %s delivery: %w", event, err)
	}
	var number int
	var sha string
	switch {
	case p.PullRequest != nil:
		number = p.PullRequest.Number
	case p.Issue != nil && len(p.Issue.PullRequest) > 0:
		number = p.Issue.Number
	case p.CheckSuite != nil:
		sha = p.CheckSuite.HeadSHA
	case p.CheckRun != nil:
		sha = p.CheckRun.HeadSHA
	case p.SHA != "":
		sha = p.SHA
	default:
		return nil // not about a pull request
	}

	// A comment or review on any tracked pull request, merged or closed
	// too: a mention there still reaches the task's conductor, and a
	// terminal state reads no fixer feedback (forge.Classify).
	discussed := event == "issue_comment" || event == "pull_request_review" || event == "pull_request_review_comment"
	var prIDs []string
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		// A closed pull request too, when GitHub says something happened to
		// it (reopened): otherwise its reopening would never be read.
		rows, err := tx.Query(ctx, `SELECT pr.id, r.url FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id
			WHERE (pr.state IN ('draft', 'open') OR $3 AND pr.state = 'closed' OR $4) AND (pr.number = $1 OR pr.head_sha = $2)`,
			number, sha, event == "pull_request", discussed && number > 0)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, url string
			if err := rows.Scan(&id, &url); err != nil {
				return err
			}
			// The number alone is ambiguous across repositories.
			if strings.EqualFold(forge.SlugFromURL(url), p.Repository.FullName) {
				prIDs = append(prIDs, id)
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	for _, id := range prIDs {
		if err := s.Sync(ctx, org, id); err != nil {
			return err
		}
	}
	return nil
}

// endedPollWindow: how long after a pull request is merged or closed the
// reconciler still reads it, for a mention whose webhook was lost. Past
// it, only a webhook reads it: polling every ended pull request forever
// would spend the rate limit on conversations that have gone quiet.
const endedPollWindow = 7 * 24 * time.Hour

// Reconcile syncs open PRs, and recently ended ones, not looked at within
// `every`: the backstop for deliveries GitHub never sent or dude never
// received. Each pass also settles the in-flight answers of ended
// deliveries due (Answers), counting nothing for the loop.
func (s *Syncer) Reconcile(ctx context.Context, every time.Duration) (int, error) {
	if s.Answers != nil {
		if _, err := s.Answers(ctx); err != nil {
			s.Log.Warn("reconciling ended deliveries' in-flight answers failed", "error", err)
		}
	}
	type due struct{ ID, Org string }
	var batch []due
	if err := s.DB.InSystem(ctx, "pr-reconciler", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, organization_id FROM pull_requests
			WHERE (state IN ('draft', 'open') OR COALESCE(merged_at, closed_at) > now() - $2::interval)
			  AND (last_polled_at IS NULL OR last_polled_at < now() - $1::interval)
			ORDER BY last_polled_at NULLS FIRST LIMIT 20`, every.String(), endedPollWindow.String())
		if err != nil {
			return err
		}
		batch, err = pgx.CollectRows(rows, pgx.RowToStructByPos[due])
		return err
	}); err != nil {
		return 0, err
	}
	for _, pr := range batch {
		if err := s.Sync(ctx, pr.Org, pr.ID); err != nil {
			s.Log.Warn("reconciling pull request failed", "pr", pr.ID, "error", err)
			// Recorded, so the next pass moves on instead of hammering a
			// forge that is refusing.
			_ = s.DB.InOrg(ctx, pr.Org, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE pull_requests SET last_polled_at = now() WHERE id = $1`, pr.ID)
				return err
			})
		}
	}
	return len(batch), nil
}

// updateBranch brings a pull request that fell behind up to date on
// GitHub, once per head: recorded as dude's action, so the next sync of
// the same head does not ask again. A failure GitHub may not repeat (a
// rate limit, an outage) is not recorded, and the next sync tries again;
// a refusal is, with GitHub's reason. Best effort either way: what the
// sync read is recorded already.
func (s *Syncer) updateBranch(ctx context.Context, org string, gh *forge.GitHub, slug string, pr tracked, head string) {
	var tried, reviewOnly bool
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		// A review-only task never writes to the author's branch.
		var err error
		if reviewOnly, err = delivery.ReviewOnlyTx(ctx, tx, pr.TaskID); err != nil || reviewOnly {
			return err
		}
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE task_id = $1 AND event_type = $2
			AND payload->>'action' = 'update-branch' AND payload->>'head' = $3)`, pr.TaskID, delivery.EvPullRequestAction, head).Scan(&tried)
	}); err != nil || tried || reviewOnly {
		return
	}
	err := gh.UpdateBranch(ctx, slug, pr.Number, head)
	if err != nil && forge.Transient(err) {
		s.Log.Info("updating a pull request's branch failed; the next sync tries again", "pr", pr.ID, "error", err)
		return
	}
	payload := map[string]any{"action": "update-branch", "head": head, "number": pr.Number, "repo": pr.RepoName}
	if err != nil {
		payload["refused"] = err.Error()
	}
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := ledger.Append(ctx, tx, ledger.Event{Type: delivery.EvPullRequestAction, OrganizationID: org,
			ProjectID: pr.ProjectID, TaskID: pr.TaskID, ActorType: ledger.ActorSystem, ActorID: "workflow",
			Source: ledger.SourceOrchestrator, CorrelationID: pr.TaskID, Payload: payload})
		return err
	}); err != nil {
		s.Log.Warn("recording a branch update failed", "pr", pr.ID, "error", err)
	}
}
