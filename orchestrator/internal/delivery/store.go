package delivery

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ids"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// Event types this package writes. The string values are the contract with
// the backend and the browser (packages/domain/src/events/types.ts).
const (
	EvRunCreated          = "run.created"
	EvTaskStatusChanged   = "task.status_changed"
	EvQuestionAsked       = "question.asked"
	EvRepositoryRequested = "repository.requested"
	// Every pull request approved with its checks passing: a person's merge.
	EvReadyToMerge         = "task.ready_to_merge"
	EvReviewCompleted      = "review.completed"
	EvPullRequestOpened    = "pull_request.opened"
	EvPullRequestUpdated   = "pull_request.updated"
	EvPullRequestChecks    = "pull_request.checks_changed"
	EvPullRequestReviewed  = "pull_request.reviewed"
	EvPullRequestCommented = "pull_request.commented"
	// Feedback recorded before whose words changed on GitHub: its current
	// body, for a reply quoting it. Neither fixer feedback nor a mention.
	EvPullRequestCommentEdited = "pull_request.comment_edited"
	EvPullRequestMerged        = "pull_request.merged"
	EvPullRequestClosed        = "pull_request.closed"
	// Someone other than dude pushed to the pull request's branch: the
	// next fix starts from their commit.
	EvPullRequestPushed = "pull_request.pushed"
	// A person acted on a pull request through dude: merge, update the
	// branch, re-run failed checks, request a review.
	EvPullRequestAction = "pull_request.action"
	// Mergeability or distance from the base changed.
	EvPullRequestMergeable = "pull_request.mergeable_changed"
	// Verdict comment post/edit, or its failure, on an adopted pull request.
	EvPullRequestVerdictCommented = "pull_request.verdict_commented"
	// dude pushed a fix to an open pull request and asked again for a
	// review from whoever had reviewed an older head (rerequestReviews).
	EvPullRequestReviewRerequested = "pull_request.review_rerequested"
	EvGitCommitCreated             = "git.commit_created"
	// A phase Run is about to ask GitHub to merge its commit into the task
	// branch (POST /merges): what lets a retry adopt that merge as its own.
	// On the Run; payload { repo, commit }.
	EvGitMergeAttempted = "git.merge_attempted"
	// An implementer on work to continue committed nothing: the goal was
	// met already, and the work is reviewed on its unchanged head. On the Run.
	EvNothingToAdd = "run.nothing_to_add"
)

// Store is the delivery workflow's side effects. Each is one durable action;
// the runtime persists every transition before the next step, so a crash
// between two of these replays rather than skips — which is why each one is
// safe to repeat.
type Store struct {
	DB *db.DB
	// Test hook: called in a step once it has read the gate's answer, before
	// any authorization from it is recorded.
	GateRead func()
	// SyncPullRequest is prs.Syncer.Sync: an adopted pull request's feedback
	// is recorded before its first reviewer starts. nil skips it.
	SyncPullRequest func(ctx context.Context, org, prID string) error
	// AutoPreview is servers.Service.AutoPreview: called once a pull
	// request dude opened, or an open or draft one it took over, is first
	// recorded, after that commits; its error is dropped. nil skips it.
	AutoPreview func(ctx context.Context, org, taskID string) error
	// Bound on the GitHub calls of one verdict comment; zero means
	// verdictCommentTimeout.
	CommentTimeout time.Duration
	// The dude CLI is served in agents' containers (phases.AgentConfig's
	// ToolsService): a resumed fixer's round message names it only then.
	ToolsService bool
	// The running time lux gives a phase Run (phases.AgentConfig's
	// TimeLimit), for timeSpentTx; zero checks nothing.
	RunTimeLimit time.Duration
	// How long a quiet conductor has to take a decision; zero means
	// QuietDecisionWait. Tests shorten it.
	DecisionWait time.Duration
	// How long a review-only verdict defers at one head; zero means the
	// organization's CI patience (verdictDeferCap). Tests shorten it.
	VerdictDeferCap time.Duration
	// The base of the waits after GitHub's answer to a review is lost
	// (reviewRetryDelay); zero means reviewRecoverDelay. Tests shorten it.
	ReviewRecoverDelay time.Duration
	// How long a review-only task waits after the author's last push
	// before its next round (reviewDebounce); zero means 3 minutes.
	// Tests and the e2e suite (DUDE_TEST_REVIEW_DEBOUNCE) shorten it.
	ReviewDebounce time.Duration
	// How long a review-only task's question to its pull request's author
	// waits before it is withdrawn; zero means the project's
	// authorQuestionTimeoutMinutes, else 3 days. Tests shorten it.
	AuthorQuestionTimeout time.Duration
	// Test hooks of a fixer's held answers (answers_post.go), each given
	// the answer's id. BeforeAnswerClaim runs in the claim's transaction
	// under the Chat lock, before the claim is written: an error fails that
	// transaction, as a database error would. BeforeAnswerWrite runs once
	// the claim is committed, before the GitHub write; AfterAnswerPost once
	// GitHub took it, before it is recorded: an error from either stands
	// for the poster crashing there.
	BeforeAnswerClaim func(answerID string) error
	BeforeAnswerWrite func(answerID string) error
	AfterAnswerPost   func(answerID string) error
	// Now is the clock of a fixer's held answers: their claims, the verify
	// bound and the end's reconciliation; nil is time.Now. Tests move it.
	Now func() time.Time

	// Admission for re-requests, each of which holds a pool connection
	// across GitHub calls; sized from the pool on first use (rerequestSlots).
	rerequestOnce  sync.Once
	rerequestSlots chan struct{}
}

// runByKey finds the Run a workflow step already created, or "".
func (s *Store) runByKey(ctx context.Context, org, taskID, key string) (string, error) {
	var id string
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
		id, err = runByKey(ctx, tx, taskID, key)
		return err
	})
	return id, err
}

func runByKey(ctx context.Context, tx pgx.Tx, taskID, key string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE task_id = $1 AND creation_key = $2`, taskID, key).Scan(&id)
	if db.IsNotFound(err) {
		return "", nil
	}
	return id, err
}

// PhaseRun describes a phase Run to create.
type PhaseRun struct {
	TaskID string
	Phase  string
	// The delivery (workflow run) the Run is made for; an implementer is
	// refused once it has ended.
	WorkflowID string
	// The commit each repository starts from, by name; a repository not
	// named starts from its default branch.
	BaseRefs    map[string]string
	ParentRunID string
	Category    string
	FindingIDs  []string
	PRFeedback  []forge.ActionableFeedback
	// A person's feedback items it is given (implement, fix): in its
	// prompt in their words, and delivered to it as it is created.
	FeedbackItemIDs []string
	// Review: the severities the delivery's policy blocks on, which the
	// reviewer is told.
	BlockingSeverities []string
	// Makes creation idempotent: a step that runs twice after a crash finds
	// the Run the first attempt made instead of creating a second.
	Key string
	// The attempt at the task it is part of; zero for the task's highest.
	Attempt int
	// The task's conductor, when it started the Run (start_phase or
	// decide), and what it asked of it.
	ConductorRunID, ConductorNote string
	// A review fix: one attempt is counted against each of FindingIDs in
	// the Run's creation — before the attempt, so a fixer that crashes still
	// spends one, and once however often the step runs again.
	CountAttempts bool
	// A restart (RestartRunTx): what its agent is told of why, and the
	// model tier it runs on in place of its role's, "" for the role's.
	RestartNote, Tier string
	// A person's words on the decision the Run is started for, marked as
	// theirs (State.PersonSaid): its prompt, or a resumed round's message,
	// leads with them.
	PersonNote string
	// A review limited to a range of commits; nil reviews the whole branch.
	ReviewRange *ReviewRange
	// A fresh Run keeps ReviewRange: the range names the loop the review's
	// findings belong to (a pull request's fix,
	// rangeFindings).
	KeepRange bool
	// Review: the loop's round it is part of (State.Round), stored as
	// runs.review_round; 0 for none (a Run that is no loop's review).
	Round int
	// A publishing Run: the branch dude fast-forwards to what it pushed
	// (runs.branch), "" for the task branch. Runs made before pull
	// request fixes went to the task branch directly may carry a
	// "-candidate" branch: history, never set.
	Branch string
	Child  bool
	// Go on from the previous round of this phase and category
	// (continueOrCreateTx); nil starts fresh, as a restart always does.
	Continue *Continue
	// A test round: the previous round a resumed tester may carry
	// criteria from (State.CarryFrom), "" for none.
	CarryFrom string
	// Set by continueOrCreateTx: the predecessor whose conversation a
	// fresh Run is given (runs.continues_run_id, how 'replay'), and why a
	// Run asked to go on starts fresh, for its run.created.
	Replays     string
	freshReason string
	// Store.ToolsService, for a resumed fixer's round message.
	toolsService bool
	// Store.RunTimeLimit, for continueOrCreateTx.
	timeLimit time.Duration
}

// nullableRound is a review round as runs.review_round has it: NULL for none.
func nullableRound(round int) *int {
	if round <= 0 {
		return nil
	}
	return &round
}

// ReviewRange is the range a review covers: from Base, per repository,
// to the head it checks out; Of says why (RangeSimplify,
// RangePullRequestFix), which the reviewer is told.
type ReviewRange struct {
	Of   string            `json:"of"`
	Base map[string]string `json:"base"`
}

// CreatePhaseRun creates a Run for one phase, pending, for the lux
// dispatcher to pick up.
//
// Phase Runs of one attempt share its number: a review beside an implement
// is the same attempt, not a new one.
func (s *Store) CreatePhaseRun(ctx context.Context, org string, in PhaseRun) (string, error) {
	var runID string
	in.toolsService = s.ToolsService
	in.timeLimit = s.RunTimeLimit
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
		runID, err = createPhaseRunTx(ctx, tx, org, in)
		return err
	})
	return runID, err
}

// ErrDeliveryEnded refuses an implementer whose delivery a Close or
// Archive ended, or whose task is closed or archived.
var ErrDeliveryEnded = errors.New("the delivery has ended: its task was closed or archived")

// refuseEndedDeliveryTx is ErrDeliveryEnded when the delivery the Run is
// made for (workflowID) is no longer live or RefuseLifecycleTx refuses the
// task. locked is the task's latest delivery, which the caller holds; the
// Run's own is loaded and locked only when it is another.
func refuseEndedDeliveryTx(ctx context.Context, tx pgx.Tx, locked *Delivery, taskID, workflowID string) error {
	if workflowID == "" {
		return fmt.Errorf("an implementer of task %s names no delivery", taskID)
	}
	d := locked
	if d == nil || d.WorkflowID != workflowID {
		var err error
		if d, err = loadDeliveryByID(ctx, tx, taskID, workflowID); err != nil {
			return err
		}
	}
	if d == nil || !d.Live() {
		return ErrDeliveryEnded
	}
	if err := RefuseLifecycleTx(ctx, tx, taskID); err != nil {
		if IsLifecycleRefusal(err) {
			return ErrDeliveryEnded
		}
		return err
	}
	return nil
}

func createPhaseRunTx(ctx context.Context, tx pgx.Tx, org string, in PhaseRun) (string, error) {
	// Every writer Run is made here: none for a task that only reviews.
	if Publishes[in.Phase] {
		if err := refuseReviewOnlyWriterTx(ctx, tx, in.TaskID); err != nil {
			return "", err
		}
	}
	var runID string
	if in.Key != "" {
		var err error
		if runID, err = runByKey(ctx, tx, in.TaskID, in.Key); err != nil || runID != "" {
			return runID, err
		}
	}
	if in.Continue != nil {
		return continueOrCreateTx(ctx, tx, org, in)
	}
	replays := false
	if in.Replays != "" {
		var err error
		if replays, err = replayingTx(ctx, tx, &in, in.Replays); err != nil {
			return "", err
		}
	}
	var locked *Delivery
	if Publishes[in.Phase] {
		// A writer waits for the conductor's publish moving the task
		// branch.
		var err error
		if locked, err = lockAndRefuseWhileMovingTx(ctx, tx, in.TaskID); err != nil {
			return "", err
		}
	}
	if in.Phase == PhaseImplement {
		// Path 5: with the step's delivery locked, a Close or Archive
		// committed since the step's own check makes no implementer, nor
		// does a delivery a later start replaced.
		if err := refuseEndedDeliveryTx(ctx, tx, locked, in.TaskID, in.WorkflowID); err != nil {
			return "", err
		}
		if !in.Child {
			var childWriter bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs w
				WHERE w.task_id = $1 AND w.source_kind = 'task_conductor'
				AND w.phase IN `+writerPhases+`
				AND w.status IN ('pending', 'scheduled', 'starting', 'running', 'paused'))`, in.TaskID).Scan(&childWriter); err != nil {
				return "", err
			}
			if childWriter {
				return "", writerWait{workflow.Wait{After: time.Second, Why: "the child writer is working on this task"}}
			}
		}
	}
	var projectID string
	var attempt int
	if err := tx.QueryRow(ctx, `
		SELECT w.project_id, COALESCE(NULLIF($2, 0), (SELECT max(attempt) FROM runs WHERE task_id = w.id), 1)
		FROM tasks w WHERE w.id = $1`, in.TaskID, in.Attempt).Scan(&projectID, &attempt); err != nil {
		return "", fmt.Errorf("task %s: %w", in.TaskID, err)
	}
	feedback, _ := json.Marshal(db.NonNil(in.PRFeedback))
	checkLogs, _ := json.Marshal(CheckLogsOf(in.PRFeedback))
	bases, _ := json.Marshal(nonNilMap(in.BaseRefs))
	var reviewRange []byte
	if in.ReviewRange != nil && len(in.ReviewRange.Base) > 0 {
		reviewRange, _ = json.Marshal(in.ReviewRange)
	}
	runID = ids.New(ids.Run)
	var continues, how *string
	if replays {
		continues, how = &in.Replays, new(string)
		*how = ContinuesReplay
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role,
		                  parent_run_id, base_refs, category, pr_feedback, creation_key,
		                  finding_ids, blocking_severities, conductor_run_id, conductor_note, restart_note, tier_override,
		                  review_range, branch, feedback_item_ids, continues_run_id, continues_how, check_logs, person_note, review_round)
		VALUES ($1, $2, $3, $4, $5, 'pending', $6::run_phase, $7::agent_role, $8, $9::jsonb, $10, $11::jsonb, $12, $13, $14,
		        $15, $16, $17, $18, $19::jsonb, $20, $21, $22, $23, $24::jsonb, $25, $26)`,
		runID, org, projectID, in.TaskID, attempt, in.Phase, RoleForPhase[in.Phase],
		db.Nullable(in.ParentRunID), bases, db.Nullable(in.Category), feedback,
		db.Nullable(in.Key), db.NonNil(in.FindingIDs), db.NonNil(in.BlockingSeverities),
		db.Nullable(in.ConductorRunID), db.Nullable(in.ConductorNote), db.Nullable(in.RestartNote), db.Nullable(in.Tier),
		reviewRange, db.Nullable(in.Branch), db.NonNil(in.FeedbackItemIDs), continues, how, checkLogs,
		db.Nullable(strings.TrimSpace(in.PersonNote)), nullableRound(in.Round)); err != nil {
		return "", err
	}
	if in.CountAttempts && len(in.FindingIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE review_findings SET fix_attempts = fix_attempts + 1, updated_at = now()
			WHERE id = ANY($1)`, in.FindingIDs); err != nil {
			return "", err
		}
	}
	if len(in.FeedbackItemIDs) > 0 {
		if err := giveFeedbackTx(ctx, tx, RunRef{Org: org, ProjectID: projectID, TaskID: in.TaskID, RunID: runID},
			attempt, in.FeedbackItemIDs, in.CountAttempts); err != nil {
			return "", err
		}
	}
	payload := map[string]any{
		"attempt": attempt, "phase": in.Phase, "role": RoleForPhase[in.Phase],
		"publishes": Publishes[in.Phase], "baseRefs": nonNilMap(in.BaseRefs),
	}
	if in.ConductorRunID != "" {
		payload["conductorRunId"] = in.ConductorRunID
	}
	if in.Category != "" {
		payload["category"] = in.Category
	}
	if len(in.FindingIDs) > 0 {
		payload["findingIds"] = in.FindingIDs
	}
	if len(in.FeedbackItemIDs) > 0 {
		payload["feedbackItemIds"] = in.FeedbackItemIDs
	}
	if len(in.PRFeedback) > 0 {
		payload["prFeedbackCount"] = len(in.PRFeedback)
	}
	if in.freshReason != "" {
		payload["fresh"] = in.freshReason
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{
		Type: EvRunCreated, OrganizationID: org, ProjectID: projectID, TaskID: in.TaskID, RunID: runID,
		ActorType: ledger.ActorSystem, ActorID: "workflow", Source: ledger.SourceOrchestrator,
		CorrelationID: in.TaskID, Payload: payload,
	})
	if err == nil && replays {
		err = continuesEventTx(ctx, tx, RunRef{Org: org, ProjectID: projectID, TaskID: in.TaskID, RunID: runID}, in.Replays, ContinuesReplay)
	}
	return runID, err
}

// KeptRun (SQL, over a runs row named runs) is a Run a person can take
// back up where it stopped: migration 070's run_kept, the one definition.
const KeptRun = `run_kept(runs)`

// Kept says whether a failed Run is kept for a person to resume
// (phases.Syncer.end): its agent died, rather than dude failing it for a
// reason a resume would meet again.
func (s *Store) Kept(ctx context.Context, org, runID string) (bool, error) {
	var kept bool
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		// Its keep, not KeptRun: the syncer stops and keeps it a moment
		// after the workflow hears it failed.
		return tx.QueryRow(ctx, `SELECT keep FROM runs WHERE id = $1`, runID).Scan(&kept)
	})
	if db.IsNotFound(err) {
		return false, nil
	}
	return kept, err
}

// Outcome is what a finished phase Run produced.
type Outcome struct {
	Succeeded bool
	Error     string
	// Where the phase left each repository it changed, by name.
	Heads map[string]string
	// What it changed, as <repo>/<path> across repositories: selects the
	// conditional reviewers.
	ChangedPaths []string
	// It published something for people (an artifact), which is work even
	// when no repository changed.
	Published bool
	// The commit each repository's checkout started from, as lux reported
	// it (runs.base_shas).
	Bases map[string]string
	// A writer's own account of its work (WriterOutcome) and its line;
	// "" for a Run that is no writer, or ended before it was kept.
	WriterOutcome, WriterOutcomeNote string
}

// advance is where the work stands after this phase: the heads it moved,
// and the rest where they were.
func (o Outcome) advance(heads map[string]string) map[string]string {
	out := maps.Clone(heads)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, o.Heads)
	return out
}

// fixBases is where a review of this phase's push starts, by repository it
// changed: where it started from (from), else where lux says its checkout
// did. A repository with neither has none.
func (o Outcome) fixBases(from map[string]string) map[string]string {
	bases := map[string]string{}
	for repo := range o.Heads {
		if base := cmp.Or(from[repo], o.Bases[repo]); base != "" {
			bases[repo] = base
		}
	}
	return bases
}

// line is the phase's outcome in a conductor's note: the Run, how it
// ended, its commit per repository and how many files it changed. Never
// the files themselves.
func (o Outcome) line(runID, phase string) string {
	var commits []string
	for _, repo := range slices.Sorted(maps.Keys(o.Heads)) {
		commits = append(commits, repo+"@"+short(o.Heads[repo]))
	}
	return render(outcomeTmpl, struct {
		Phase, RunID string
		Succeeded    bool
		Commits      []string
		Files        int
	}{phase, runID, o.Succeeded, commits, len(o.ChangedPaths)})
}

// Unfinished is a phase Run that ended failed or aborted.
type Unfinished struct{ ID, Category, Error string }

// EndedUnfinished is those of runIDs that ended failed or aborted, oldest
// first: work that was asked for and not done.
func (s *Store) EndedUnfinished(ctx context.Context, org string, runIDs []string) ([]Unfinished, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	var out []Unfinished
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, COALESCE(category, ''), COALESCE(error, status::text) FROM runs
			WHERE id = ANY($1) AND status IN ('failed', 'aborted') ORDER BY created_at, id`, runIDs)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Unfinished])
		return err
	})
	return out, err
}

// ReviewRound is the review round's Runs for a delivery whose state does
// not list them (a round started before State.ReviewRunIDs was kept): its
// reviewers share one creation key but for the category, so the key of a
// Run it waited on (st.PendingRunIDs, or the Run a restart replaced) names
// the rest, settled or not; each is then followed to the Run that replaced
// it. With no such key, the Runs it waited on.
func (s *Store) ReviewRound(ctx context.Context, org string, st *State) ([]string, error) {
	round := slices.Clone(st.PendingRunIDs)
	if len(round) == 0 {
		return nil, nil
	}
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		var key, category string
		err := tx.QueryRow(ctx, `WITH RECURSIVE back AS (
				SELECT id, creation_key, category FROM runs WHERE id = ANY($1) AND task_id = $2 AND phase = 'review'
				UNION ALL SELECT r.id, r.creation_key, r.category FROM runs r JOIN back b ON r.replaced_by = b.id)
			SELECT creation_key, category FROM back WHERE creation_key IS NOT NULL AND category IS NOT NULL LIMIT 1`,
			round, st.TaskID).Scan(&key, &category)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		prefix, suffix, ok := splitReviewKey(key, category)
		if !ok {
			return nil
		}
		rows, err := tx.Query(ctx, `WITH RECURSIVE fwd AS (
				SELECT id, replaced_by FROM runs WHERE task_id = $1 AND phase = 'review' AND creation_key = $2 || category || $3
				UNION ALL SELECT r.id, r.replaced_by FROM runs r JOIN fwd f ON r.id = f.replaced_by)
			SELECT id FROM fwd WHERE replaced_by IS NULL`, st.TaskID, prefix, suffix)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		for _, id := range ids {
			if !slices.Contains(round, id) {
				round = append(round, id)
			}
		}
		return err
	})
	return round, err
}

// splitReviewKey splits a reviewer's creation key (key: "<…>:review:<n>:"
// then its category, then any retry suffix) around its category.
func splitReviewKey(key, category string) (prefix, suffix string, ok bool) {
	i := strings.LastIndex(key, ":review:")
	if i < 0 {
		return "", "", false
	}
	rest := key[i+len(":review:"):]
	j := strings.Index(rest, ":")
	if j < 0 || !strings.HasPrefix(rest[j+1:], category) {
		return "", "", false
	}
	prefix = key[:i+len(":review:")+j+1]
	return prefix, key[len(prefix)+len(category):], true
}

func failedIDs(u []Unfinished) []string {
	out := make([]string, len(u))
	for i, f := range u {
		out[i] = f.ID
	}
	return out
}

func failedCategories(u []Unfinished) []string {
	var out []string
	for _, f := range u {
		if f.Category != "" && !slices.Contains(out, f.Category) {
			out = append(out, f.Category)
		}
	}
	return out
}

func (s *Store) PhaseOutcome(ctx context.Context, org, runID string) (Outcome, error) {
	var o Outcome
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
		o, err = phaseOutcomeTx(ctx, tx, runID)
		return err
	})
	return o, err
}

// phaseOutcomeTx is PhaseOutcome in tx.
func phaseOutcomeTx(ctx context.Context, tx pgx.Tx, runID string) (Outcome, error) {
	var o Outcome
	var status string
	var errText *string
	var heads []byte
	err := tx.QueryRow(ctx, `SELECT status::text, error, heads,
			EXISTS (SELECT 1 FROM artifacts WHERE run_id = runs.id),
			COALESCE(writer_outcome, ''), COALESCE(writer_outcome_note, '')
		FROM runs WHERE id = $1`, runID).Scan(&status, &errText, &heads, &o.Published, &o.WriterOutcome, &o.WriterOutcomeNote)
	if db.IsNotFound(err) {
		o.Error = "run not found"
		return o, nil
	}
	if err != nil {
		return o, err
	}
	o.Bases = readBases(heads)
	o.Succeeded, o.Error = status == "completed", deref(errText)
	o.Heads, o.ChangedPaths, err = ReadHeads(heads)
	return o, err
}

// RunHead is what a phase Run left in one repository it changed, and the
// commit its checkout started from there ("" in a Run from before it was
// kept).
type RunHead struct {
	SHA          string   `json:"sha"`
	ChangedPaths []string `json:"changedPaths"`
	Base         string   `json:"base,omitempty"`
}

// readBases is runs.heads' starting commit per repository that has one.
func readBases(raw []byte) map[string]string {
	var heads map[string]RunHead
	_ = json.Unmarshal(raw, &heads)
	out := map[string]string{}
	for name, h := range heads {
		if h.Base != "" {
			out[name] = h.Base
		}
	}
	return out
}

// ReadHeads reads runs.heads: the commit per repository, and every changed
// path prefixed with its repository's name, in a stable order.
func ReadHeads(raw []byte) (map[string]string, []string, error) {
	var heads map[string]RunHead
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &heads); err != nil {
			return nil, nil, fmt.Errorf("run heads: %w", err)
		}
	}
	shas := map[string]string{}
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(heads)) {
		shas[name] = heads[name].SHA
		for _, p := range heads[name].ChangedPaths {
			paths = append(paths, name+"/"+p)
		}
	}
	return shas, paths, nil
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// thisAttempt (SQL, with $1 the task and $2 its attempt, 0 for any): a
// finding of the attempt delivering now. Each start over is reviewed
// afresh; what an earlier attempt's reviewers found stays with it.
const thisAttempt = `($2 = 0 OR EXISTS (SELECT 1 FROM runs fr WHERE fr.id = review_findings.run_id AND fr.attempt = $2))`

// fromReview (SQL, over review_findings): a finding a reviewer raised, not
// the tester. The review loop and its reviewers weigh only these; the
// tester's are its own to judge, at the next test (testerFindings).
const fromReview = `NOT EXISTS (SELECT 1 FROM runs tr WHERE tr.id = review_findings.run_id AND tr.phase = 'test')`

// Findings is the review loop's findings: a reviewer's, of this attempt.
func (s *Store) Findings(ctx context.Context, org string, st *State) ([]FindingState, error) {
	return s.findings(ctx, org, st, fromReview, nil)
}

// ConvergingFindings is Findings with the loop's convergence, read in one
// snapshot, each finding carrying its still streak: what Exit weighs.
func (s *Store) ConvergingFindings(ctx context.Context, org string, st *State) ([]FindingState, Convergence, error) {
	var conv Convergence
	out, err := s.findings(ctx, org, st, fromReview, &conv)
	return out, conv, err
}

// FixFindings is every finding of this attempt a fix may be sent: a
// reviewer's and the tester's.
func (s *Store) FixFindings(ctx context.Context, org string, st *State) ([]FindingState, error) {
	return s.findings(ctx, org, st, "true", nil)
}

func (s *Store) findings(ctx context.Context, org string, st *State, which string, convergence *Convergence) ([]FindingState, error) {
	var out []FindingState
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, severity::text, status::text, fix_attempts,
			COALESCE(btrim(acceptance), '') <> '', COALESCE(trivial, false) FROM review_findings
			WHERE task_id = $1 AND `+thisAttempt+` AND `+which+` ORDER BY created_at`, st.TaskID, st.Attempt)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (f FindingState, err error) {
			err = row.Scan(&f.ID, &f.Severity, &f.Status, &f.FixAttempts, &f.HasCriterion, &f.Trivial)
			return
		})
		if err != nil || convergence == nil {
			return err
		}
		conv, err := ConvergenceTx(ctx, tx, st)
		if err == nil {
			*convergence = conv
			for i := range out {
				out[i].StillRounds = conv.StillRounds[out[i].ID]
			}
		}
		return err
	})
	return out, err
}

// AcceptFindings is a person deciding the task ships with the findings
// still open: accepted, they block nothing.
func (s *Store) AcceptFindings(ctx context.Context, org string, st *State) error {
	return s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE review_findings SET status = 'accepted',
			resolution_note = 'accepted by a person', updated_at = now()
			WHERE task_id = $1 AND status = 'open' AND `+thisAttempt+` AND `+fromReview, st.TaskID, st.Attempt)
		return err
	})
}

func (s *Store) AcceptFindingIDs(ctx context.Context, org string, st *State, ids []string, note string) error {
	return s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE review_findings SET status = 'accepted',
			resolution_note = $4, updated_at = now()
			WHERE task_id = $1 AND status = 'open' AND `+thisAttempt+` AND `+fromReview+` AND id = ANY($3)`,
			st.TaskID, st.Attempt, ids, "accepted by a person: "+note)
		return err
	})
}

func (s *Store) AmendFindingIDs(ctx context.Context, org string, st *State, ids []string, acceptance string) error {
	return s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE review_findings SET acceptance = $4, updated_at = now()
			WHERE task_id = $1 AND status = 'open' AND `+thisAttempt+` AND `+fromReview+` AND id = ANY($3)`,
			st.TaskID, st.Attempt, ids, acceptance)
		return err
	})
}

// AttemptedFindings is, per category, the open findings a fix has been
// sent — what the next reviewer of that category is asked to judge. Never
// the tester's: the next test judges those. A review-only task's are its
// open findings and kept suggestions, below.
func (s *Store) AttemptedFindings(ctx context.Context, org string, st *State) (map[string][]string, error) {
	out := map[string][]string{}
	// A review-only task fixes nothing: a re-review judges every finding
	// of the attempt still open (design §6.2), and every one the conductor
	// kept as a suggestion (keptSuggestion), so the verdict can show it
	// fixed once the author fixes it. Judged fixed or still, a kept one
	// stays accepted: only an open finding is resolved by a judgement
	// (phases' recordFindingsTx), so none becomes blocking again. One the
	// conductor withdrew as wrong or a duplicate is not shown.
	which, args := `status = 'open' AND fix_attempts > 0`, []any{st.TaskID, st.Attempt}
	if st.Source.ReviewOnly() {
		which = `(status = 'open' OR (status = 'accepted' AND starts_with(COALESCE(resolution_note, ''), $3)))`
		args = append(args, DismissedByConductor)
	}
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT category, id, status::text, COALESCE(resolution_note, '') FROM review_findings
			WHERE task_id = $1 AND `+which+` AND `+thisAttempt+` AND `+fromReview+` ORDER BY created_at`, args...)
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Category, ID, Status, Note string }])
		for _, f := range found {
			if _, _, kept := keptSuggestion(f.Note); f.Status != "open" && !kept {
				continue
			}
			out[f.Category] = append(out[f.Category], f.ID)
		}
		return err
	})
	return out, err
}

// SetTaskStatus moves a task to a new status and says why. A no-op
// when unchanged, so a step that re-runs does not add a duplicate event.
func (s *Store) SetTaskStatus(ctx context.Context, org string, st *State, status, reason string) error {
	return s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := SetTaskStatusTx(ctx, tx, org, st.ProjectID, st.TaskID, "", status, reason)
		return err
	})
}

// SetTaskStatusTx is SetTaskStatus in the caller's transaction, for
// a change that must commit with something else: an agent's question and
// the task waiting on it. With from set, only a task in that
// status moves — a person answering must not revive an aborted one.
func SetTaskStatusTx(ctx context.Context, tx pgx.Tx, org, projectID, taskID, from, status, reason string) (bool, error) {
	if Ended(status) {
		// Not while the conductor's publish moves the task branch.
		if _, err := lockAndRefuseWhileMovingTx(ctx, tx, taskID); err != nil {
			return false, err
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE tasks SET status = $2::task_status, updated_at = now()
		WHERE id = $1 AND status <> $2::task_status
		  AND ($3 = '' OR status = $3::task_status)
		  AND status NOT IN ('done', 'failed', 'aborted')`, taskID, status, from)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if Ended(status) {
		// Its peers waiting on a reply from it would wait for ever.
		if _, err := tx.Exec(ctx, `UPDATE runs SET child_stop_reason='parent-ended',control='abort',control_requested_at=now(),keep=false
			WHERE task_id=$1 AND source_kind='task_conductor' AND status IN ('pending','scheduled','starting','running','paused')`, taskID); err != nil {
			return false, err
		}
		if _, err := PeerEndedTx(ctx, tx, org, taskID, status); err != nil {
			return false, err
		}
		// No next round will go on from its reviewers and testers.
		if _, err := tx.Exec(ctx, `UPDATE runs SET keep = false, kept_until = now()
			WHERE task_id = $1 AND status = 'completed' AND keep`, taskID); err != nil {
			return false, err
		}
	}
	return true, RecordStatusTx(ctx, tx, org, projectID, taskID, status, reason)
}

// RecordStatusTx records that a task's status changed, and why: what time
// and cost count from. A move to done releases what the task blocked, if
// it merged (releaseDependantsTx). A move a chat thread hears of (started,
// done, failed or stopped) records its notice and its epic's
// (chat_notices.go); the epic's comes last, so its advisory lock and its
// foreign key's KEY SHARE on the epic row are the last locks this move takes.
func RecordStatusTx(ctx context.Context, tx pgx.Tx, org, projectID, taskID, status, reason string) error {
	_, err := ledger.Append(ctx, tx, ledger.Event{
		Type: EvTaskStatusChanged, OrganizationID: org, ProjectID: projectID, TaskID: taskID,
		ActorType: ledger.ActorSystem, ActorID: "workflow", Source: ledger.SourceOrchestrator,
		CorrelationID: taskID, Payload: map[string]any{"status": status, "reason": reason},
	})
	if err == nil {
		err = statusNoticeTx(ctx, tx, taskID, status, reason)
	}
	if err == nil && status == "done" {
		err = releaseDependantsTx(ctx, tx, org, taskID)
	}
	if err != nil {
		return err
	}
	return epicStatusNoticeTx(ctx, tx, taskID, status)
}

// Emit records a workflow event about the task.
func (s *Store) Emit(ctx context.Context, org string, st *State, typ string, payload map[string]any) error {
	return s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		return emitTx(ctx, tx, org, st, typ, payload)
	})
}

// emitTx is Emit in the caller's transaction.
func emitTx(ctx context.Context, tx pgx.Tx, org string, st *State, typ string, payload map[string]any) error {
	_, err := ledger.Append(ctx, tx, ledger.Event{
		Type: typ, OrganizationID: org, ProjectID: st.ProjectID, TaskID: st.TaskID,
		ActorType: ledger.ActorSystem, ActorID: "workflow", Source: ledger.SourceOrchestrator,
		CorrelationID: st.TaskID, Payload: payload,
	})
	return err
}

// Forges resolves an organization's forge client.
type Forges interface {
	For(ctx context.Context, org string) (*forge.GitHub, error)
}

// Repository is one the task names, as delivery uses it.
type Repository struct {
	ID, Name, URL, DefaultBranch string
	// "write": may change, and gets a pull request when it does. "read":
	// cloned for context, never pushed.
	Access string
	// Run once in each fresh checkout before the agent starts; "" for none.
	SetupScript string
}

// TaskRepositories are the repositories a task works on; none is
// work that changes no code.
func TaskRepositories(ctx context.Context, tx pgx.Tx, taskID string) ([]Repository, error) {
	rows, err := tx.Query(ctx, `
		SELECT r.id, r.name, r.url, r.default_branch, wr.access::text, COALESCE(r.setup_script, '')
		FROM task_repositories wr JOIN repositories r ON r.id = wr.repository_id
		WHERE wr.task_id = $1 ORDER BY r.name`, taskID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Repository])
}

// RunRef names a Run and what it belongs to: a task (and its project), or
// a session.
type RunRef struct{ Org, ProjectID, TaskID, RunID, SessionID string }

// Event is a ledger event on the Run, by the given actor, in the task's
// correlation (the session's, for a session's Run).
func (r RunRef) Event(typ, actorType string, payload map[string]any) ledger.Event {
	return ledger.Event{Type: typ, OrganizationID: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.RunID,
		SessionID: r.SessionID, ActorType: actorType, ActorID: r.RunID, Source: ledger.SourceOrchestrator,
		CorrelationID: r.correlation(), Payload: payload}
}

func (r RunRef) correlation() string {
	if r.TaskID == "" {
		return r.SessionID
	}
	return r.TaskID
}

// openQuestion (SQL, over a Run aliased r): it has a question waiting for
// a person's answer.
const openQuestion = `EXISTS (SELECT 1 FROM ` + openQuestions + `)`

// The rows each of OpenAsk's asks is read from (SQL, over a Run aliased
// r): its open questions, its blocking repository requests, the delivery
// holding it on a checks escalation, its open peer wait.
const (
	openQuestions = `questions q WHERE q.run_id = r.id AND q.status = 'open'`
	blockingRepos = `repository_requests q WHERE q.run_id = r.id AND q.status = 'pending' AND q.blocking`
	checksHeldOn  = `workflow_runs w WHERE w.task_id = r.task_id AND w.workflow_type = '` + WorkflowType + `'
	AND w.status = 'waiting' AND w.state->'escalation'->>'reason' = '` + ReasonChecksUnverified + `'
	AND w.state->'escalation'->'detail'->>'runId' = r.id AND NOT (w.state->'escalation' ? 'decided')`
	openPeerWaits = `peer_waits pw WHERE pw.run_id = r.id AND pw.closed_at IS NULL`
)

// PersonAsk is true (SQL, over a Run aliased r) while the Run is blocked on
// a person: a question, or a repository it said it cannot go on without.
const PersonAsk = `(` + openQuestion + `
	OR EXISTS (SELECT 1 FROM ` + blockingRepos + `)
	OR ` + checksHeld + `)`

// checksHeld is true (SQL, over a Run aliased r) while the task's delivery
// waits on a person's undecided checks escalation (ReasonChecksUnverified)
// of this Run. The decision sets escalation.decided in its own
// transaction, which ends it.
const checksHeld = `EXISTS (SELECT 1 FROM ` + checksHeldOn + `)`

// OpenAskSince (SQL, over a Run aliased r) is when the oldest ask OpenAsk
// counts was made: a question asked, a repository requested, a checks
// escalation raised, a peer wait opened, the gate's checks asked. NULL when
// none is open, or none says when (an escalation from before raisedAt).
const OpenAskSince = `LEAST((SELECT min(q.asked_at) FROM ` + openQuestions + `),
	(SELECT min(q.created_at) FROM ` + blockingRepos + `),
	(SELECT min((w.state->'escalation'->>'raisedAt')::timestamptz) FROM ` + checksHeldOn + `),
	(SELECT min(pw.since) FROM ` + openPeerWaits + `),
	(SELECT min(a.occurred_at) FROM ` + checksAsked + `))`

// OpenAsk is true (SQL, over a Run aliased r) while the Run is blocked on a
// person (PersonAsk) or on a peer's reply (peer_waits). An agent that ends
// its turn with one open is waiting, not done: parked past the grace,
// resumed once it closes.
const OpenAsk = `(` + PersonAsk + ` OR ` + openPeerWait + ` OR ` + ChecksWaiting + `)`

// HoldsTurn is true (SQL, over a Run aliased r) while a turn that ends
// is not done: something is open for a person or a peer (OpenAsk), a
// repository the agent waits on was approved and has not reached it yet, or
// a machine move of the Run is under way — it is resumed with it, or on it.
const HoldsTurn = `(` + openQuestion + `
	OR EXISTS (SELECT 1 FROM repository_requests q WHERE q.run_id = r.id AND q.blocking AND q.status IN ('pending', 'approved'))
	OR ` + MoveUnsettled + `
	OR ` + openPeerWait + `)`

// MoveUnsettled is true (SQL, over a Run aliased r) while a machine move of
// the Run is not settled.
const MoveUnsettled = `EXISTS (SELECT 1 FROM machine_moves m WHERE m.run_id = r.id AND m.settled_at IS NULL)`

// Directive is a message queued for a Run's agent: delivered by the phase
// syncer, acknowledged by lux when the agent takes it. Scope "run" holds for
// the rest of the Run, "turn" for the current turn only; Supersedes names
// the one it replaces; Interrupt stops the turn so it is heard now.
type Directive struct {
	Text, Scope, Supersedes string
	Interrupt               bool
}

// runAsksLine tells the conductor a Run it started asked the person
// question id.
func runAsksLine(phase, runID, id string) string {
	return render(runAsksTmpl, struct{ Phase, RunID, ID string }{phase, runID, id})
}

// QueueDirective records a directive for the Run, and returns its id and
// when it was queued.
//
// An interrupt superseding a directive of this Run with the same words is
// "Interrupt now": it resends that directive's root (the directive itself,
// or the one it resends in turn), so a chain of clicks is one instruction.
// Whether it carries the words is decided at its first send attempt
// (phases deliverDirectives), so interrupt_only is left unset.
func QueueDirective(ctx context.Context, tx pgx.Tx, r RunRef, d Directive) (string, time.Time, error) {
	id := ids.New(ids.Directive)
	var createdAt time.Time
	err := tx.QueryRow(ctx, `WITH root AS (
			SELECT COALESCE(s.resends, s.id) AS id FROM directives s
			WHERE $8 AND s.id = $7 AND s.run_id = $4 AND s.text = $5)
		INSERT INTO directives (id, organization_id, task_id, run_id, text, scope, supersedes, interrupt, resends, interrupt_only)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, root.id, CASE WHEN root.id IS NULL THEN false END
		FROM (SELECT 1) one LEFT JOIN root ON true
		RETURNING created_at`,
		id, r.Org, db.Nullable(r.TaskID), r.RunID, d.Text, d.Scope, db.Nullable(d.Supersedes), d.Interrupt).Scan(&createdAt)
	return id, createdAt, err
}

// HasOpenQuestion says whether the Run has a question waiting on a person.
func HasOpenQuestion(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	var open bool
	err := tx.QueryRow(ctx, `SELECT `+openQuestion+` FROM runs r WHERE r.id = $1`, runID).Scan(&open)
	return open, err
}

// EndConductorWait puts the task back to the status it had before a
// conductor's question made it wait on a person, once nothing waits on a
// person any more. Called wherever something a person settles may be the
// last of what the task waits on: an answer, a repository decision, a
// resume. The candidate is a conductor's question.asked whose waitCursor is
// still the task's latest status change: a newer wait, or delivery moving
// the task on, is never undone. Blockers (waitBlocked) keep it waiting; the
// candidate stays in the ledger for the next settlement to reconsider.
func EndConductorWait(ctx context.Context, tx pgx.Tx, org, projectID, taskID string) error {
	// NO KEY UPDATE, as LockTaskTx: a stronger lock taken after it would
	// wait on a child row's insert whose transaction then updates the task.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks WHERE id = $1 FOR NO KEY UPDATE`, taskID); err != nil {
		return err
	}
	var before string
	err := tx.QueryRow(ctx, conductorWait+` AND NOT `+waitBlocked+` ORDER BY e.cursor LIMIT 1`,
		taskID, EvTaskStatusChanged, EvQuestionAsked).Scan(&before)
	if err == nil {
		_, err = SetTaskStatusTx(ctx, tx, org, projectID, taskID, "awaiting_input", before, "nothing waits on a person any more")
	}
	if err != nil && !db.IsNotFound(err) {
		return err
	}
	return wakeQuestionHoldTx(ctx, tx, org, taskID)
}

// EndCancelledWaitTx puts the task back to the status it had before an
// agent's question made it wait on a person, once that question was
// cancelled — its Run replaced or ended (cancel_open_questions) — and
// nothing else waits on a person. The candidate is the question.asked
// whose waitCursor is still the task's latest status change, as for
// EndConductorWait: a newer wait, or delivery moving the task on, is
// never undone, and an escalation's own wait (waitBlocked) stands.
func EndCancelledWaitTx(ctx context.Context, tx pgx.Tx, org, projectID, taskID string) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks WHERE id = $1 FOR NO KEY UPDATE`, taskID); err != nil {
		return err
	}
	var before string
	err := tx.QueryRow(ctx, questionWaitFrom+`
		JOIN questions q ON q.id = e.payload->>'questionId' AND q.status = 'cancelled'
		`+questionWaitWhere+` AND NOT `+waitBlocked+`
		ORDER BY e.cursor LIMIT 1`, taskID, EvTaskStatusChanged, EvQuestionAsked).Scan(&before)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = SetTaskStatusTx(ctx, tx, org, projectID, taskID, "awaiting_input", before,
		"nothing waits on a person any more: the question's Run was replaced")
	return err
}

// wakeQuestionHoldTx signals a delivery held by reviewer questions
// (holdForQuestions) once nothing else on the task waits on a person: the
// held step reads its questions again and goes on when none is open.
func wakeQuestionHoldTx(ctx context.Context, tx pgx.Tx, org, taskID string) error {
	var wf string
	err := tx.QueryRow(ctx, `SELECT w.id FROM tasks t JOIN workflow_runs w ON w.task_id = t.id AND w.workflow_type = $2
		WHERE t.id = $1 AND w.status IN ('running', 'waiting') AND COALESCE((w.state->>'questionsHeld')::boolean, false)
		  AND NOT `+waitBlockedElse, taskID, WorkflowType).Scan(&wf)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return workflow.SignalTx(ctx, tx, org, wf, SignalReviewQuestion, map[string]any{}, "")
}

// ConductorOwnsWait says whether the task's current wait was raised by a
// conductor's question (EndConductorWait's candidate), blocked or not: such
// a wait is ended only by EndConductorWait, which restores its saved status.
func ConductorOwnsWait(ctx context.Context, tx pgx.Tx, taskID string) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks WHERE id = $1 FOR NO KEY UPDATE`, taskID); err != nil {
		return false, err
	}
	var owned bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (`+conductorWait+`)`,
		taskID, EvTaskStatusChanged, EvQuestionAsked).Scan(&owned)
	return owned, err
}

// conductorWait (SQL; $1 task, $2 status-change and $3 question-asked event
// types) selects the saved status of each conductor question.asked whose
// waitCursor is still the task's latest status change.
const conductorWait = questionWaitFrom + `
	JOIN runs r ON r.id = e.run_id AND r.role = 'conductor'
	` + questionWaitWhere

// questionWaitFrom and questionWaitWhere (SQL; the parameters as
// conductorWait's) frame a query over the question.asked events e whose
// waitCursor is still the task t's latest status change, t waiting on a
// person; a caller joins what narrows them in between. The question's
// event follows its status change in the same transaction, so only the
// task's events after that change are read.
const (
	questionWaitFrom = `SELECT e.payload->>'taskStatus' FROM tasks t
	CROSS JOIN LATERAL (SELECT max(s.cursor) AS c FROM events s WHERE s.task_id = t.id AND s.event_type = $2) m
	JOIN events e ON e.task_id = t.id AND e.cursor > m.c AND e.event_type = $3
		AND (e.payload->>'waitCursor')::bigint = m.c AND e.payload->>'taskStatus' IS NOT NULL`
	questionWaitWhere = `WHERE t.id = $1 AND t.status = 'awaiting_input'`
)

// waitBlocked (SQL, over tasks t): something on the task still waits on a
// person: waitBlockedElse, or its live delivery held by reviewers' open
// questions (holdForQuestions), which ends that wait itself.
const waitBlocked = `(` + waitBlockedElse + ` OR EXISTS (SELECT 1 FROM workflow_runs wf WHERE wf.task_id = t.id
	AND wf.status IN ('running', 'waiting') AND COALESCE((wf.state->>'questionsHeld')::boolean, false)))`

// waitBlockedElse (SQL, over tasks t): an open question, a pending blocking
// repository request (each a person's: one its conductor holds waits on
// the conductor, not on a person; its Run still waits, PersonAsk), an
// undecided escalation in its live workflow, or a
// phase Run parked as idle or paused by a person, or with a person's pause
// or resume still pending (dude's own control requests set dude_pause).
const waitBlockedElse = `(EXISTS (SELECT 1 FROM questions q WHERE q.task_id = t.id AND q.status = 'open' AND q.addressee = 'person')
	OR EXISTS (SELECT 1 FROM repository_requests q WHERE q.task_id = t.id AND q.status = 'pending' AND q.blocking AND q.addressee = 'person')
	OR EXISTS (SELECT 1 FROM workflow_runs wf WHERE wf.task_id = t.id AND wf.status IN ('running', 'waiting')
		AND wf.state ? 'escalation' AND NOT wf.state->'escalation' ? 'decided'
		AND COALESCE(NULLIF(wf.state->'escalation'->>'holder', ''), 'person') = 'person')
	OR EXISTS (SELECT 1 FROM runs p WHERE p.task_id = t.id AND p.phase IS NOT NULL
		AND p.status IN ('pending', 'scheduled', 'starting', 'running', 'paused')
		AND (p.dude_pause = 'idle' OR p.dude_pause IS NULL AND (p.status = 'paused' OR p.control <> 'none'))))`

// RecordDecisionTx records something a person decided about the task, as
// an answered question: every phase from then on is told it (Decisions).
func RecordDecisionTx(ctx context.Context, tx pgx.Tx, org, taskID, question, answer string) error {
	items, _ := json.Marshal([]QuestionItem{SingleItem(question, nil)})
	_, err := tx.Exec(ctx, `INSERT INTO questions (id, organization_id, task_id, prompt, items, status, answer, answered_at)
		VALUES ($1, $2, $3, $4, $5::jsonb, 'answered', $6, now())`, ids.New(ids.Question), org, taskID, question, items, answer)
	return err
}

// HasWritableRepository says whether the task may change code.
func (s *Store) HasWritableRepository(ctx context.Context, org, taskID string) (bool, error) {
	var ok bool
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_repositories
			WHERE task_id = $1 AND access = 'write')`, taskID).Scan(&ok)
	})
	return ok, err
}

// NameOnlyRepository records a project's only repository on a task that
// names none, when it is delivered: a task in a one-repository project
// works on that repository unless it says otherwise. Recorded rather than
// worked out each time, so adding a second repository later changes nothing
// for work already under way.
func NameOnlyRepository(ctx context.Context, tx pgx.Tx, taskID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO task_repositories (organization_id, task_id, repository_id, access)
		SELECT w.organization_id, w.id, (SELECT r.id FROM repositories r WHERE r.project_id = w.project_id), 'write'
		FROM tasks w
		WHERE w.id = $1
		  AND NOT EXISTS (SELECT 1 FROM task_repositories WHERE task_id = w.id)
		  AND (SELECT count(*) FROM repositories r WHERE r.project_id = w.project_id) = 1`, taskID)
	return err
}

func FreezePublicationTx(ctx context.Context, tx pgx.Tx, taskID, branch string) error {
	_, err := tx.Exec(ctx, `INSERT INTO pr_publications (organization_id, task_id, branch, owner_person_id)
		SELECT t.organization_id, t.id, $2, (SELECT p.id FROM task_people tp JOIN people p ON p.id = tp.person_id
			WHERE tp.task_id = t.id AND p.removed_at IS NULL ORDER BY tp.position, tp.person_id LIMIT 1)
		FROM tasks t WHERE t.id = $1 AND EXISTS (SELECT 1 FROM forge_credentials WHERE auth = 'github_app')
		ON CONFLICT DO NOTHING`, taskID, branch)
	return err
}

// OpenPullRequests opens a pull request in each repository the work changed
// that has none yet, and returns every one the task has, oldest first.
// Idempotent: one already recorded is kept, and one GitHub already has for
// the branch is recorded rather than treated as a failure.
//
// Bodies are rendered from what the ledger recorded — the goal, the
// acceptance criteria, what review found — rather than asking a model to
// describe work it already finished (plan §13.2); each names its siblings.
func (s *Store) OpenPullRequests(ctx context.Context, org string, st *State, forges Forges) ([]string, error) {
	var todo, changed []Repository
	var ids []string
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		var err error
		if todo, changed, ids, err = reposToOpen(ctx, tx, st); err != nil {
			return err
		}
		var skipped map[string]int
		if todo, skipped, err = waitedPastRepos(ctx, tx, st, todo); err != nil {
			return err
		}
		for _, repo := range slices.Sorted(maps.Keys(skipped)) {
			if err := notOpenedTx(ctx, tx, org, st, repo, skipped[repo]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || len(todo) == 0 {
		return ids, err
	}

	gh, err := forges.For(ctx, org)
	if err != nil {
		return nil, err
	}
	if gh == nil {
		return nil, fmt.Errorf("no forge credential to open pull requests with")
	}
	title, body, err := s.pullRequestText(ctx, org, st)
	if err != nil {
		return nil, err
	}
	var owner string
	if gh.UsesApp() {
		err = s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
			err := FreezePublicationTx(ctx, tx, st.TaskID, st.Branch)
			if err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT COALESCE(owner_person_id, '') FROM pr_publications
				WHERE task_id = $1 AND branch = $2`, st.TaskID, st.Branch).Scan(&owner)
		})
		if err != nil {
			return nil, err
		}
	}
	for _, r := range todo {
		id, err := s.openPullRequest(ctx, org, st, gh, r, changed, title, body, owner)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// reposToOpen names the writable repositories the work moved (changed) and,
// of those, the ones that would get a new pull request (todo), with the ids
// of every pull request the task has on its branch, oldest first.
func reposToOpen(ctx context.Context, tx pgx.Tx, st *State) (todo, changed []Repository, ids []string, err error) {
	repos, err := TaskRepositories(ctx, tx, st.TaskID)
	if err != nil {
		return nil, nil, nil, err
	}
	// An open one carries whatever the branch gets next. A merged or
	// closed one covers only what it held: a later change in its
	// repository needs a pull request of its own.
	rows, err := tx.Query(ctx, `SELECT id, repository_id, state IN ('open', 'draft'), COALESCE(head_sha, '')
		FROM pull_requests WHERE task_id = $1 AND head_branch = $2 ORDER BY created_at, id`, st.TaskID, st.Branch)
	if err != nil {
		return nil, nil, nil, err
	}
	prs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID, RepositoryID string
		Open             bool
		HeadSHA          string
	}])
	if err != nil {
		return nil, nil, nil, err
	}
	covered := map[string]string{} // repository → the head its pull requests carry; "*" while one is open
	for _, pr := range prs {
		ids = append(ids, pr.ID)
		if pr.Open {
			covered[pr.RepositoryID] = "*"
		} else if covered[pr.RepositoryID] != "*" {
			covered[pr.RepositoryID] = pr.HeadSHA
		}
	}
	for _, r := range repos {
		if _, moved := st.Heads[r.Name]; moved && r.Access == "write" {
			changed = append(changed, r)
			if c, ok := covered[r.ID]; !ok || c != "*" && c != st.Heads[r.Name] {
				todo = append(todo, r)
			}
		}
	}
	return todo, changed, ids, nil
}

// ActionNotOpened (pull_request.action) is a change in a repository whose
// pull request the person waited past closed, which dude opened none for.
const ActionNotOpened = "not-opened"

// waitedPastRepos takes out of todo the repositories with a pull request
// the person chose to wait past closed (State.WaitedPastClosed) and still
// closed: they accepted that part as not taken, so a later change there
// opens none. One reopened or merged since no longer counts, as in closedBeyondWait.
// Returns the rest, and, by repository name, the closed pull request's number.
func waitedPastRepos(ctx context.Context, tx pgx.Tx, st *State, todo []Repository) ([]Repository, map[string]int, error) {
	if len(st.WaitedPastClosed) == 0 || len(todo) == 0 {
		return todo, nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT repository_id, number FROM pull_requests WHERE id = ANY($1) AND state = $2`,
		st.WaitedPastClosed, forge.StateClosed)
	if err != nil {
		return nil, nil, err
	}
	closed := map[string]int{}
	var repoID string
	var number int
	if _, err := pgx.ForEachRow(rows, []any{&repoID, &number}, func() error { closed[repoID] = number; return nil }); err != nil {
		return nil, nil, err
	}
	var open []Repository
	skipped := map[string]int{}
	for _, r := range todo {
		if n, ok := closed[r.ID]; ok {
			skipped[r.Name] = n
		} else {
			open = append(open, r)
		}
	}
	return open, skipped, nil
}

// notOpenedTx says on the task's activity that the change in repo, at
// head, got no pull request since the one there (number) was closed and
// waited past; once per repository and head however often the step replays.
func notOpenedTx(ctx context.Context, tx pgx.Tx, org string, st *State, repo string, number int) error {
	head := st.Heads[repo]
	var seen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE task_id = $1
			AND event_type = $2 AND payload->>'action' = $3 AND payload->>'repo' = $4 AND payload->>'head' = $5)`,
		st.TaskID, EvPullRequestAction, ActionNotOpened, repo, head).Scan(&seen); err != nil || seen {
		return err
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{Type: EvPullRequestAction, OrganizationID: org,
		ProjectID: st.ProjectID, TaskID: st.TaskID, ActorType: ledger.ActorSystem, ActorID: "workflow",
		Source: ledger.SourceOrchestrator, CorrelationID: st.TaskID,
		Payload: map[string]any{"action": ActionNotOpened, "repo": repo, "number": number, "head": head}})
	return err
}

// pullRequestText is a task's pull request title and body, rendered
// from what the ledger recorded.
func (s *Store) pullRequestText(ctx context.Context, org string, st *State) (string, string, error) {
	var title, goal, review string
	var verification verificationParts
	var criteria []string
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		var raw []byte
		if err := tx.QueryRow(ctx, `SELECT title, goal, acceptance_criteria FROM tasks WHERE id = $1`, st.TaskID).
			Scan(&title, &goal, &raw); err != nil {
			return err
		}
		_ = json.Unmarshal(raw, &criteria)
		var err error
		if review, err = reviewText(ctx, tx, st); err != nil {
			return err
		}
		verification, _, err = readVerification(ctx, tx, st)
		return err
	})
	return title, verification.fit(func(section string) string { return prBody(goal, criteria, review, section) }), err
}

// reviewText is the pull request's Review section for the attempt's
// findings, "" when there are none.
func reviewText(ctx context.Context, tx pgx.Tx, st *State) (string, error) {
	rows, err := tx.Query(ctx, `SELECT category || COALESCE(' · ' || topic, ''), severity::text, `+shownStatus+`, title FROM review_findings
		WHERE task_id = $1 AND `+thisAttempt+` ORDER BY created_at`, st.TaskID, st.Attempt)
	if err != nil {
		return "", err
	}
	findings, err := pgx.CollectRows(rows, pgx.RowToStructByPos[prFinding])
	if err != nil || len(findings) == 0 {
		return "", err
	}
	var reviewers int
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT category) FROM runs
		WHERE task_id = $1 AND phase = 'review' AND status = 'completed' AND ($2 = 0 OR attempt = $2)`,
		st.TaskID, st.Attempt).Scan(&reviewers); err != nil {
		return "", err
	}
	return reviewSection(findings, reviewers), nil
}

// taskLink is the task's page in dude, where its evidence is: on the
// public address the organization's webhooks were registered at, "" when
// dude does not know it.
func taskLink(ctx context.Context, tx pgx.Tx, taskID string) (string, error) {
	var base, slug string
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT public_url FROM forge_credentials
			WHERE public_url IS NOT NULL ORDER BY public_url LIMIT 1), ''), o.slug
		FROM tasks t JOIN organizations o ON o.id = t.organization_id WHERE t.id = $1`, taskID).Scan(&base, &slug)
	if err != nil || base == "" {
		return "", err
	}
	return strings.TrimRight(base, "/") + "/#/o/" + url.PathEscape(slug) + "/task/" + url.PathEscape(taskID), nil
}

func (s *Store) openPullRequest(ctx context.Context, org string, st *State, gh *forge.GitHub, repo Repository,
	all []Repository, title, body, owner string) (string, error) {
	slug := forge.SlugFromURL(repo.URL)
	if slug == "" {
		return "", fmt.Errorf("cannot derive owner/repo from %s", repo.URL)
	}
	if len(all) > 1 {
		var others []string
		for _, r := range all {
			if r.ID != repo.ID {
				others = append(others, "`"+forge.SlugFromURL(r.URL)+"`")
			}
		}
		body += fmt.Sprintf("\n\nOne of %d pull requests for this work, all from `%s`; the others are in %s.",
			len(all), st.Branch, strings.Join(others, ", "))
	}
	draft := gh.Settings.OpenAs == "draft" || st.Draft || st.draftChoice
	base := st.BaseFor(repo)
	in := forge.OpenPullRequest{Slug: slug, Title: title, Body: body, Head: st.Branch, Base: base, Draft: draft}
	var ref forge.PullRequestRef
	var err error
	fresh := false
	if gh.UsesApp() {
		existing, lookupErr := gh.FindPullRequest(ctx, slug, st.Branch, base)
		if lookupErr != nil {
			return "", lookupErr
		}
		if existing != nil {
			ref = *existing
		} else {
			token, tokenErr := forge.OwnerToken(ctx, s.DB, org, owner)
			if tokenErr != nil {
				return "", tokenErr
			}
			ref, err = gh.OpenPullRequestAs(ctx, in, token)
			if refusal, ok := err.(*forge.Error); ok && refusal.Status == 401 {
				if invalidateErr := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
					_, updateErr := tx.Exec(ctx, `UPDATE github_user_authorizations SET reconnect_required = true
						WHERE person_id = $1 AND access_token = $2`, owner, token)
					return updateErr
				}); invalidateErr != nil {
					return "", invalidateErr
				}
				return "", forge.OwnerAuthorizationError{Reconnect: true}
			}
			fresh = err == nil
		}
	} else {
		ref, err = gh.OpenPullRequest(ctx, in)
		fresh = err == nil
	}
	if e, ok := err.(*forge.Error); ok && e.AlreadyExists() {
		// A replay after a crash between opening the PR and recording it:
		// adopt the one GitHub already has.
		existing, ferr := gh.FindPullRequest(ctx, slug, st.Branch, base)
		if ferr != nil {
			return "", ferr
		}
		if existing == nil {
			return "", fmt.Errorf("GitHub says a pull request exists for %s but lists none: %w", st.Branch, err)
		}
		ref, err = *existing, nil
	}
	if err != nil {
		return "", err
	}
	// Whom the organization asks for a review. CODEOWNERS GitHub asks by
	// itself. Best effort, and asked once: a login GitHub will not ask (not
	// a collaborator, the author), or GitHub failing now, must not keep the
	// pull request from being recorded — a person can ask from the task.
	var asked []string
	if fresh && gh.Settings.RequestReviewFrom == "logins" && len(gh.Settings.ReviewLogins) > 0 &&
		gh.RequestReviewers(ctx, slug, ref.Number, gh.Settings.ReviewLogins) == nil {
		asked = gh.Settings.ReviewLogins
	}
	id := ids.New(ids.PullRequest)
	recorded := false
	err = s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		recorded = false
		// One already recorded (a replay that got this far) is the one: its
		// id is returned, and it is not announced twice.
		tag, err := tx.Exec(ctx, `
			INSERT INTO pull_requests (id, organization_id, project_id, task_id, run_id, repository_id, number,
			                           node_id, url, head_branch, base_branch, head_sha, title, body, state, checks)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::pull_request_state, 'unknown')
			ON CONFLICT (repository_id, number) DO NOTHING`,
			id, org, st.ProjectID, st.TaskID, db.Nullable(st.HeadRunID), repo.ID, ref.Number,
			db.Nullable(ref.NodeID), ref.URL, st.Branch, base, ref.HeadSHA, title, body, ref.State)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return tx.QueryRow(ctx, `SELECT id FROM pull_requests WHERE repository_id = $1 AND number = $2`,
				repo.ID, ref.Number).Scan(&id)
		}
		_, err = ledger.Append(ctx, tx, ledger.Event{
			Type: EvPullRequestOpened, OrganizationID: org, ProjectID: st.ProjectID, TaskID: st.TaskID,
			RunID: st.HeadRunID, ActorType: ledger.ActorSystem, ActorID: "workflow", Source: ledger.SourceOrchestrator,
			CorrelationID: st.TaskID,
			Payload: map[string]any{"number": ref.Number, "url": ref.URL, "repo": repo.Name,
				"headBranch": st.Branch, "baseBranch": base, "draft": ref.State == forge.StateDraft,
				"reviewersRequested": db.NonNil(asked)},
		})
		if err != nil {
			return err
		}
		recorded = true
		return RecordPROpenedNoticeTx(ctx, tx, st.TaskID)
	})
	// After the commit, and only by the attempt that inserted the row: one
	// recorded closed and reopened on GitHub before a sync conflicts here,
	// and its reopen's sync prepares the preview instead.
	if err == nil && recorded && s.AutoPreview != nil {
		_ = s.AutoPreview(ctx, org, st.TaskID)
	}
	return id, err
}

type prFinding struct{ Category, Severity, Status, Title string }

// prBody is a pull request's description: the goal and criteria, then
// dude's Review and Verification sections, each between its markers so a
// refresh replaces only it (refreshBodies), then the sign-off.
func prBody(goal string, criteria []string, review, verification string) string {
	// An attachment: URL means nothing on the forge; the image is named instead.
	sections := []string{strings.TrimSpace(ImagesAsText(goal))}
	if len(criteria) > 0 {
		sections = append(sections, "## Acceptance criteria\n"+bullets(CriteriaImagesAsText(criteria)))
	}
	if review != "" {
		sections = append(sections, markedReview(review))
	}
	if verification != "" {
		sections = append(sections, markedVerification(verification))
	}
	sections = append(sections, signOff)
	return joinNonEmpty(sections, "\n\n")
}

func reviewSection(findings []prFinding, reviewers int) string {
	addressed := 0
	var lines []string
	for _, f := range findings {
		if f.Status != "open" {
			addressed++
		}
		lines = append(lines, fmt.Sprintf("- `%s` **%s** — %s _(%s)_", f.Severity, f.Category, f.Title, f.Status))
	}
	return fmt.Sprintf("## Review\n%d finding(s) across %d reviewer(s); %d addressed.\n\n%s",
		len(findings), reviewers, addressed, strings.Join(lines, "\n"))
}

// signOff is the line every pull request dude opens ends with, before any
// note naming its siblings.
const signOff = "---\n\nOpened by the dude factory."

// PullRequestState is a task's pull request as last synced from the forge,
// with what finds it on GitHub.
type PullRequestState struct {
	forge.Status
	ID, Repo, Slug string
	// When dude recorded its last close; nil if it never was.
	ClosedAt *time.Time
}

// PullRequestStates reads the pull requests as last synced.
func (s *Store) PullRequestStates(ctx context.Context, org string, prIDs []string) ([]PullRequestState, error) {
	var out []PullRequestState
	err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT pr.state::text, pr.checks::text, pr.review::text, pr.mergeable_state,
				pr.unresolved_threads, pr.number, COALESCE(pr.head_sha, ''), r.name, r.url, pr.id, pr.closed_at
			FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id
			WHERE pr.id = ANY($1) ORDER BY pr.created_at, pr.id`, prIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p PullRequestState
			var url string
			if err := rows.Scan(&p.State, &p.Checks, &p.Review, &p.Mergeable, &p.UnresolvedThreads, &p.Number,
				&p.HeadSHA, &p.Repo, &url, &p.ID, &p.ClosedAt); err != nil {
				return err
			}
			p.Slug = forge.SlugFromURL(url)
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

func bullets(items []string) string {
	var b strings.Builder
	for _, i := range items {
		b.WriteString("- " + i + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func joinNonEmpty(parts []string, sep string) string {
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
