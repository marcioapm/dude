// Package phases runs phase Runs on lux: submit them, follow their output
// into the ledger, and when the agent's turn is done, collect what it
// produced and tell the workflow.
//
// A phase Run's life, from dude's side:
//
//	pending ─submit─▶ scheduled ─lux running─▶ running ─agent busy→idle─▶ finishing
//	   finishing: push (publishing phases) → fast-forward the task branch
//	              → compare for changed paths → findings (review phases)
//	              → stop the lux Run → completed
//
// Pause stops the lux Run (its state is kept); resume resumes it, and the
// agent continues its conversation from the transcript lux kept. An abort,
// or an agent that died, stops it and keeps it a while (end) so a person
// can resume it the same way; then it is cancelled.
//
// Every step is idempotent and keyed on durable columns, so the loop can be
// killed at any point and a new orchestrator picks up exactly where the old
// one left off.
package phases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/advance"
	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/capabilities"
	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ids"
	"github.com/marciomartins/dude/orchestrator/internal/images"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
	"github.com/marciomartins/dude/orchestrator/internal/objects"
	"github.com/marciomartins/dude/orchestrator/internal/registry"
)

type Syncer struct {
	DB     *db.DB
	Lux    lux.Client
	Forges delivery.Forges
	Agent  AgentConfig
	// The login for the registry agent images come from; nil for none.
	Registry registry.Provider
	// Where the images people attach are read from; nil when no bucket is
	// configured (and so none was ever uploaded).
	Objects objects.Store
	Log     *slog.Logger
	// The factory's grace before a Run waiting on a person is parked, and
	// its idle limit, for projects whose policy sets none (DUDE_PARK_AFTER,
	// DUDE_IDLE_AFTER; finer than the policy's minutes, for tests). Zero
	// takes delivery.DefaultPolicy's.
	ParkAfter, IdleAfter time.Duration
	// How long a task's conductor stays running after its turn ends, for
	// projects whose policy sets none (DUDE_CONDUCTOR_WARM; finer than the
	// policy's minutes, for tests). Zero takes delivery.DefaultPolicy's.
	ConductorWarm time.Duration
	// How long reasons to wake a conductor are gathered after the last
	// arrived before one note delivers them (DUDE_WAKE_WINDOW; 0: WakeWindow).
	WakeWindow time.Duration
	// How long a writer's question may wait on its conductor before it is
	// handed to the person (0: delivery.ConductorAnswerWait; tests shorten it).
	ConductorAnswerWait time.Duration
	// How long a conductor holds a reviewer's question or a repository
	// request before dude hands it to the person (0: delivery.ConductorAnswerWait).
	HeldAskWait time.Duration
	// How soon after an edit a Run's live diff is read, how often while its
	// agent works (DUDE_DIFF_EVERY), and how often once several reads found
	// nothing new; zero takes the defaults.
	DiffDelay, DiffEvery, DiffSlow time.Duration
	// The hourly rate of the machine a Run runs on, recorded with each Run
	// when it is submitted (DUDE_MACHINE_USD_PER_HOUR); zero records none.
	MachineUSDPerHour float64
	// For tests: the sweep takes a back-off (next_attempt_at, and a turn
	// retry's deliver_after) as due this much earlier, so a retry a minute
	// out is exercised without the wait. Zero outside tests.
	RetryAhead time.Duration
	// For tests: how long a conductor's input waits for its checkout's
	// sync to be reported; zero is checkoutSyncWait.
	CheckoutSyncWait time.Duration
	// For tests: how long a finished turn waits for lux's git.checkout;
	// zero is baseWait.
	BaseWait time.Duration
	// For tests: the budget of a sweep's stall reports for asking lux;
	// zero is stallLuxBudget.
	StallLuxBudget time.Duration
	// For tests: a conductor's turn that ends idle records no idle-turn
	// wake (delivery.IdleTurnTx). False outside tests.
	NoIdleTurnWake bool
	// How long an aborted or failed Run's lux Run is kept for a resume
	// (DUDE_KEEP_STOPPED).
	KeepFor time.Duration
	// For tests: the orchestrator's clock, as its events' occurred_at
	// (ledger.Event.OccurredAt); nil is the ledger's time.Now.
	Now func() time.Time
	// For tests: called as each resume follow-up finishes, its placements
	// recorded and its timing published.
	followedUp func()
	// For tests: the budget of a resume follow-up's placement reads; zero
	// is 30 s. Its timing has a budget of its own (followUpTimingTimeout).
	followUpTimeout time.Duration
	// For tests: resumeAsked's and the late stamps' budgets; a zero field
	// is its constant (resumeBudgets, resumes.go). A field, not package
	// variables: followers of earlier tests may still be reading them.
	resumeBudget resumeBudget
	// For tests: called as a publish looks up its Run's git.merge_attempted
	// (mergeAttempted).
	MergeAttemptLookup func()
	// For tests: called in a fresh writer's queued base-sync claim
	// transaction once it has read what its prompt carries.
	BaseSyncClaim func(ctx context.Context, tx pgx.Tx, runID string)
	// How long a turn lux's stop broke waits for lux's reason, and a
	// move for lux to run the Run again (luxstop.go); zero takes heldWait
	// and moveWait.
	HeldWait, MoveWait time.Duration
	// How long a pass of Sweep or SettlePublishes waits for the work it
	// started before returning; what is still running then keeps its slot
	// and finishes in the background. Zero waits for all of it.
	SweepWait time.Duration

	// The slots of Sweep and of SettlePublishes, shared by their passes
	// (pool.go).
	poolsOnce              sync.Once
	sweepPool, publishPool *pool

	// One follower per live lux Run. The follower is the only writer of a
	// Run's cursor, so two must never run for the same Run.
	mu        sync.Mutex
	following map[string]*follower
	// What each Run's live diff last was (livediff.go).
	diffs map[string]*diffState
	// Resumes a live follow-up has yet to read the placements of, by Run
	// and epoch, counted: recovery leaves them to it (owe, resumes.go).
	owingMu sync.Mutex
	owing   map[owedResume]int
	// Stamps a committed batch could not write in its budget, by Run, for
	// the next timing of its resumes to write first (lateStamp, resumes.go):
	// at most one per column and resume (deferStamp). In memory only, best
	// effort like owing: a restart loses them, and those resumes are timed
	// without them. Once the Run's follower is over, only those whose
	// resume is still owed are kept (forgetLate): any timing of that resume,
	// another batch's follow-up's included, still writes them, and the
	// follow-up that carries them, owed the resume so recovery leaves it
	// alone, forgets them once tried.
	lateMu sync.Mutex
	late   map[string][]lateStamp
}

// follower is one goroutine reading a Run's output. A pointer, so a
// finishing follower can tell whether the entry is still its own.
// poke asks its live diff to be read soon; done is closed once it has
// exited, its last batch committed or abandoned.
type follower struct {
	cancel context.CancelFunc
	poke   chan struct{}
	done   chan struct{}
}

// Run statuses (run_status) the syncer decides on.
const (
	statusPending   = "pending"
	statusScheduled = "scheduled"
	statusRunning   = "running"
	statusPaused    = "paused"
	statusAborted   = "aborted"
)

// Why dude stopped a lux Run: "complete", "pause" or "cancel". Recorded so
// a stop dude asked for is not mistaken for the agent dying.
const stopPause = "pause"

// phaseRun is a phase Run's row, as the syncer reads it — or a task's
// conductor's (Phase "", Role conductor), which the syncer drives the same
// way except where conductor() says otherwise.
type phaseRun struct {
	// An automation run translated by AutomationFeed: no runs row; its
	// events are keyed by automation_run_id alone.
	AutomationRunID                                    string
	SourceKind                                         string
	ID, Org, ProjectID, TaskID, Phase, Status, Control string
	// A session's agent: no task, no project.
	SessionID                         string
	Role                              string
	Category                          string
	LuxRunID, LuxState, LuxStopReason string
	PushRequestID                     string
	// Where this Run's work is pushed; "" for one that pushes nothing.
	PushBranch string
	// The lux Run holds a repository it may push (runs.lux_pushes).
	HoldsPushable bool
	// Per repository name: the commit this phase was asked to start from,
	// and the one each checkout really started from (lux's git.checkout).
	BaseRefs, BaseSHAs      map[string]string
	TurnDone, HasDirectives bool
	// A directive lux has, sent within delivery.UnreadGraceSecs, that the agent has
	// not read, or read after its last turn ended (by ledger order: in one
	// transaction the two carry the same now()): a new turn is starting.
	// An interrupt alone starts no turn: the directive carrying its words
	// is the one waited on.
	// Evaluated only where advance reads it (a finished turn of a running
	// Run not yet pushed); false otherwise. Its lookups use the partial
	// indexes of migration 062.
	Unread bool
	// A person approved a repository the lux Run does not have yet.
	RepoApproved bool
	// Why dude paused it itself, and so when it resumes it: "repository",
	// "person" or "idle" (migration 021); "" for a person's own pause.
	DudePause string
	// Something is open for a person: a question, a repository request.
	Waiting bool
	// Its agent has waited on a person past the project's grace period, and
	// has heard everything dude has for it (unheardNews): news first, so a
	// Run with some falls through to its delivery. Never mid-turn
	// (waiting_since NULL). Once its park was held for news in this wait
	// (newsHeld), as soon as it waits again with that news heard, grace or
	// not (parkState).
	ParkNow bool
	// Due its park as main would park it (past the grace, an open ask), and
	// held for news it has not heard (unheardNews), for the first time in
	// this wait: advance records the hold (holdForNews), which bounds it.
	HoldNews bool
	// Paused, and due to be resumed: a person asked, or dude's own reason
	// for pausing it is over (resumable).
	Resumable bool
	// Its agent has been quiet mid-turn for the project's idle limit (since
	// the nudge, if it was nudged).
	Quiet, Nudged bool
	// When its quiet began, as the sweep read it: a pause or nudge acts only
	// if the agent has done nothing since.
	QuietSince                     *time.Time
	PushResult                     json.RawMessage
	PRFeedback                     json.RawMessage
	FindingIDs, BlockingSeverities []string
	Attempt                        int
	// A conductor whose turn ended longer ago than its warm period.
	WarmOver bool
	// Aborted or failed and worth resuming (runs.keep), and whether the
	// time it is kept for has passed.
	Keep, KeepExpired bool
	// Times it was taken back up after it ended (runs.finishes).
	Finishes int
	// The image job a pending Run waits on (runs.image_build_id), "" for none.
	ImageBuildID string
	// A machine move of the Run is not settled yet.
	Moving bool
	// A turn lux's stop broke, held for lux's reason or a move's end
	// (luxstop.go), and how long it has been held; nil for none.
	Broken    *brokenTurn
	BrokenFor time.Duration
	// retryLater's streak (0 for none) and when the retry it scheduled was
	// due (nil for none), as the sweep read them (migration 139).
	RetryFailures int
	RetryDueAt    *time.Time
	// Held by holdTimedOut, to be replayed in its slot.
	TimedOut bool
	// Held by holdOOM, to be resized in its slot.
	OOMHeld bool
}

// conductor says whether r is its task's conductor: no phase, never
// finished at a turn's end, never published.
func (r phaseRun) conductor() bool { return r.Phase == "" && r.Role == delivery.RoleConductor }

// brainstorm says whether r is a session's agent: driven as a conductor is
// between turns, but with no task, nothing to publish and nothing written.
func (r phaseRun) brainstorm() bool { return r.Phase == "" && r.Role == delivery.RoleBrainstorm }

// talker is an agent people talk to: never finished at a turn's end.
func (r phaseRun) talker() bool { return r.conductor() || r.brainstorm() }

// parkKind is the dude_pause a talker is parked with.
func (r phaseRun) parkKind() string {
	if r.brainstorm() {
		return "session"
	}
	return "conductor"
}

// sweptRuns (SQL, over runs r): the Runs the syncer drives — every phase
// Run, each task's conductor and each session's agent. Not a branch
// preview, nor a Run made by hand through the API.
const sweptRuns = `(r.phase IS NOT NULL OR (r.role IN ('conductor', 'brainstorm') AND r.kind = 'agent'))`

// repoApproved (SQL, over runs r): phaseRun.RepoApproved.
const repoApproved = `(EXISTS (SELECT 1 FROM repository_requests q JOIN repositories repo ON repo.id = q.repository_id
	        WHERE q.run_id = r.id AND q.status = 'approved' AND NOT (lux_name(repo.name) = ANY (r.lux_repositories)))
	OR (r.session_id IS NOT NULL AND r.lux_run_id IS NOT NULL AND ` + sessionRepoMissing + `))`

const runColumns = `r.id, r.organization_id, COALESCE(r.project_id, ''), COALESCE(r.task_id, ''), COALESCE(r.session_id, ''),
	COALESCE(r.phase::text, ''), r.status::text, r.control::text,
	COALESCE(r.role::text, ''),
	COALESCE(r.category, ''),
	COALESCE(r.lux_run_id, ''), COALESCE(r.lux_state, ''), COALESCE(r.lux_stop_reason, ''),
	COALESCE(r.push_request_id, ''), COALESCE(r.push_branch, ''), cardinality(r.lux_pushes) > 0, r.base_refs, r.base_shas, r.turn_done_at IS NOT NULL,
	(` + newsCutoff + ` IS NULL AND EXISTS (` + toSend + `)
		OR ` + newsCutoff + ` IS NOT NULL AND EXISTS (` + toSend + ` AND NOT ` + heldForNews + `)),
	CASE WHEN r.turn_done_at IS NOT NULL AND r.status = 'running' AND r.lux_state = 'running' AND r.push_request_id IS NULL
	THEN EXISTS (SELECT 1 FROM directives d WHERE d.run_id = r.id AND d.sent_at IS NOT NULL AND d.failed_at IS NULL
	        AND d.interrupt_only IS NOT TRUE
	        AND d.sent_at > now() - make_interval(secs => ` + delivery.UnreadGraceSecs + `)
	        AND (d.delivered_at IS NULL OR (SELECT max(e.cursor) FROM events e WHERE e.run_id = r.id
	              AND e.event_type = 'run.directive.delivered' AND e.payload->>'directiveId' = d.id)
	            > (SELECT max(e.cursor) FROM events e WHERE e.run_id = r.id AND e.event_type = 'agent.session.stopped')))
	ELSE false END,
	` + repoApproved + `,
	COALESCE(r.dude_pause, ''), ask.open,
	` + parkState + `,
	COALESCE(` + resumable + `, false),
	COALESCE(lim.idle_secs > 0 AND ` + quiet + `, false), r.idle_nudged_at IS NOT NULL, ` + quietSince + `,
	r.push_result, r.pr_feedback, r.finding_ids, r.blocking_severities, r.attempt,
	COALESCE(r.turn_done_at < now() - make_interval(secs => lim.warm_secs), false),
	r.keep, COALESCE(r.kept_until <= now(), false), r.finishes, COALESCE(r.image_build_id, ''), ` + delivery.MoveUnsettled + `,
	r.harness_state->'brokenTurn', COALESCE(extract(epoch FROM now() - (r.harness_state->'brokenTurn'->>'at')::timestamptz)::float8, 0),
	r.retry_failures, r.retry_due_at, COALESCE(r.source_kind, ''), (r.harness_state ? 'timedOut'), (r.harness_state ? 'oomHeld')`

// runFrom is what runColumns reads from: the Run and its limits
// (limitsFrom), whether it has anything open for a person (ask.open,
// delivery.OpenAsk: asked once per row, read in several places), and
// whether its park was held for news in this wait (holdFrom).
const runFrom = limitsFrom + `
	CROSS JOIN LATERAL (SELECT ` + delivery.OpenAsk + ` AS open) ask
	CROSS JOIN LATERAL ` + holdFrom

// limitsFrom is the Run with how long its project lets an agent wait on a
// person (lim.park_secs) or stay quiet (idle_secs, 0 for never), and a
// conductor stay warm after its turn (warm_secs) — the project's delivery
// policy, over its organization's, over the factory's defaults.
// Its parameters are Syncer.limits. A session's agent has no project: its
// organization's policy, over the factory's.
const limitsFrom = `runs r LEFT JOIN projects p ON p.id = r.project_id JOIN organizations o ON o.id = r.organization_id
	CROSS JOIN LATERAL (SELECT
		COALESCE((p.delivery_policy->>'parkAfterMinutes')::float8 * 60, (o.delivery_policy->>'parkAfterMinutes')::float8 * 60,
			$1::float8) AS park_secs,
		COALESCE((p.delivery_policy->>'idleNudgeMinutes')::float8 * 60, (o.delivery_policy->>'idleNudgeMinutes')::float8 * 60,
			$2::float8) AS idle_secs,
		COALESCE((p.delivery_policy->>'conductorWarmMinutes')::float8 * 60, (o.delivery_policy->>'conductorWarmMinutes')::float8 * 60,
			$3::float8) AS warm_secs) lim`

// quiet (SQL, over runFrom): the agent is mid-turn, running no tool, waiting
// on nobody, and has done nothing for the idle limit — counted from the
// nudge once it has had one.
const quiet = `(r.status = 'running' AND r.lux_state = 'running' AND r.agent_busy_at IS NOT NULL
	AND r.turn_done_at IS NULL AND r.waiting_since IS NULL AND cardinality(r.open_tool_calls) = 0
	AND ` + quietSince + ` < now() - make_interval(secs => lim.idle_secs)
	-- Waiting out a temporary model error is not going quiet.
	AND NOT ` + modelWaiting + `)`

// quietSince (SQL): when the agent last did anything, or was nudged.
const quietSince = `GREATEST(COALESCE(r.agent_active_at, r.agent_busy_at), r.idle_nudged_at)`

// stallFrom (SQL) is what the no-progress rules read: the Run, its project
// and organization (the role's time limit), and whether its task has a live
// conductor. Its parameters: $1 a conducted task's window and $2 how long a
// report of unchanged facts waits, in seconds (delivery.StallWindow,
// StallSameFacts).
var stallFrom = `runs r JOIN projects p ON p.id = r.project_id JOIN organizations o ON o.id = r.organization_id
	CROSS JOIN LATERAL (SELECT EXISTS (SELECT 1 FROM runs c WHERE c.task_id = r.task_id AND ` +
	strings.ReplaceAll(delivery.LiveConductor, "r.", "c.") + ` AND NOT COALESCE(` + strings.ReplaceAll(delivery.Ending, "r.", "c.") +
	`, false)) AS conducted) lc`

// stallWindow (SQL, over stallFrom): how long a Run may make no progress
// before it is reported: a conducted task's window, else its role's time
// limit — the project's, the organization's, for a fixer then the
// implementer's, else delivery.DefaultTimeLimitMinutes — never under
// delivery.MinTimeLimitMinutes.
var stallWindow = `(CASE WHEN lc.conducted THEN $1::float8 ELSE ` + roleTimeLimit + ` END)`

// roleTimeLimit (SQL, over runs r, projects p and organizations o, either
// NULL for none): the Run's role's no-progress limit in seconds, as
// stallWindow reads it for a Run no conductor watches. It is also how long
// a Run may wait out a temporary model error before it is parked
// (retryTurn): waiting is making no progress.
var roleTimeLimit = fmt.Sprintf(`(60 * GREATEST(%d, COALESCE(
	(p.agent_models->(%[3]s)->>'timeLimitMinutes')::float8, (o.default_agent_models->(%[3]s)->>'timeLimitMinutes')::float8,
	CASE WHEN r.phase = 'fix' THEN COALESCE((p.agent_models->'implementer'->>'timeLimitMinutes')::float8,
		(o.default_agent_models->'implementer'->>'timeLimitMinutes')::float8) END,
	%[2]d)))`, delivery.MinTimeLimitMinutes, delivery.DefaultTimeLimitMinutes,
	`CASE r.phase WHEN 'implement' THEN 'implementer' WHEN 'review' THEN 'reviewer' WHEN 'fix' THEN 'fixer'
		WHEN 'simplify' THEN 'simplifier' WHEN 'test' THEN 'qa_browser' ELSE 'investigator' END`)

// stalledCall, stalledFiles and stalledSilent (SQL, over stallFrom) are the
// three ways a Run makes no progress: a tool call open for the whole
// window; for a Run that changes code, no change to its files (no new diff,
// no commit) in it; or, with no tool call open, its agent silent for the
// whole window (silentSince). An open call is stalledCall's, measured from
// the call or its child's last event (callSince), however long the agent
// has been silent.
var (
	stalledCall = `EXISTS (SELECT 1 FROM jsonb_each_text(r.open_tool_calls_at) oc
		WHERE ` + callSince + ` <= now() - make_interval(secs => ` + stallWindow + `))`
	stalledFiles  = `(` + changesCode + ` AND r.files_changed_at <= now() - make_interval(secs => ` + stallWindow + `))`
	stalledSilent = `(r.open_tool_calls_at = '{}' AND ` + silentSince + ` <= now() - make_interval(secs => ` + stallWindow + `))`
)

// silentSince (SQL, over runs r): where the agent's silence starts on the
// Run's running clock: its last activity (agent_active_at), else, before
// any, files_changed_at. Both are moved on by any time the Run spent not
// running (luxEvent), so now() minus this is running time alone. A
// person's resume clears agent_active_at and dates the files then.
// run_stalled (migration 090) repeats it.
const silentSince = `COALESCE(r.agent_active_at, r.files_changed_at, r.started_at)`

// callSince (SQL, over runs r and an open call oc of jsonb_each_text(
// r.open_tool_calls_at)): when the call last made progress — when it
// opened, or its child's last event (runs.children), whichever is later.
// run_stalled (migration 111) repeats it.
const callSince = `GREATEST(oc.value::timestamptz, (r.children->oc.key->>'lastEventAt')::timestamptz)`

// noProgress (SQL, over stallFrom): a live phase Run that made no progress
// for its window. One waiting on a person, or whose turn is over, is not
// held up by itself; nor is one waiting out a temporary model error
// (modelWaiting): retryTurn bounds that wait itself.
var noProgress = `(r.status = 'running' AND r.phase IS NOT NULL AND r.lux_state = 'running' AND r.control = 'none'
	AND r.turn_done_at IS NULL AND r.waiting_since IS NULL AND NOT ` + modelWaiting + `
	AND (` + stalledCall + ` OR ` + stalledFiles + ` OR ` + stalledSilent + `))`

// modelWaiting (SQL, over runs r): the Run is waiting out a temporary
// model error: a retry is held for its back-off, or one was sent lately
// and its turn has not ended without failing (turnRetries, the streak,
// not reset yet). A retried turn that then hangs is no longer waiting
// once its retry is older than the longest back-off (turnRetryAfterMax,
// 15 minutes).
const modelWaiting = `(` + delivery.RetryPending + ` OR (COALESCE((r.harness_state->>'turnRetries')::int, 0) > 0
	AND EXISTS (SELECT 1 FROM directives rs WHERE rs.run_id = r.id AND rs.deliver_after IS NOT NULL AND rs.failed_at IS NULL
		AND rs.sent_at > now() - interval '15 minutes')))`

const brainstormCallLimit = 10 * time.Minute

const brainstormCalls = `(SELECT string_agg(k, ',' ORDER BY k) FROM jsonb_object_keys(r.open_tool_calls_at) k)`

const stuckBrainstorm = `(r.role = 'brainstorm' AND r.phase IS NULL AND r.session_id IS NOT NULL
	AND r.status = 'running' AND r.lux_state = 'running' AND r.control = 'none' AND r.turn_done_at IS NULL
	AND EXISTS (SELECT 1 FROM jsonb_each_text(r.open_tool_calls_at) oc
		WHERE oc.value::timestamptz <= now() - make_interval(secs => $1::float8)
		  -- An OpenCode 2 background child, kept open under its own id
		  -- (translate_opencode2.go oc2KeepOpen): no turn of the agent's to
		  -- stop. Nothing watches it here: the stall detector (noProgress)
		  -- takes only phase Runs.
		  AND r.children->oc.key->>'childId' IS DISTINCT FROM oc.key)
	AND (r.stuck_interrupted_at IS NULL OR r.stuck_fingerprint IS DISTINCT FROM ` + brainstormCalls + `))`

// silentTalker (SQL, over runs r; $1 the limit in seconds): a conductor or
// session agent mid-turn with no tool call open (those are stuckBrainstorm's
// and its own tools') that has shown no activity for the limit — a harness
// retrying its model request, say for days after a 429, reports busy and
// writes nothing. Consecutive silent interrupts back off up to two hours;
// substantive activity ends the streak, and a person's directive bypasses it.
const silentTalker = `(r.role IN ('conductor', 'brainstorm') AND r.phase IS NULL AND r.kind = 'agent'
	AND r.status = 'running' AND r.lux_state = 'running' AND r.control = 'none'
	AND r.agent_busy_at IS NOT NULL AND r.turn_done_at IS NULL AND r.waiting_since IS NULL
	AND r.open_tool_calls_at = '{}'
	AND NOT ` + delivery.RetryPending + `
	AND ` + talkerSilentSince + ` <= now() - make_interval(secs => $1::float8)
	AND (` + silentStreak + ` = 0
		OR ` + personRearmedSilence + `
		OR r.stuck_interrupted_at <= now() - make_interval(secs => LEAST($1::float8 * power(2, LEAST(` + silentStreak + `, 4)), 7200))))`

const silentStreak = `(CASE WHEN r.stuck_interrupted_at IS NOT NULL
	AND r.stuck_fingerprint ~ '^silent:[0-9]{1,9}$'
	THEN split_part(r.stuck_fingerprint, ':', 2)::bigint ELSE 0 END)`

// Only person-authored directives bypass backoff; dude's own nudge does not.
const personRearmedSilence = `EXISTS (SELECT 1 FROM events e JOIN directives d ON d.id = e.payload->>'directiveId'
	WHERE e.run_id = r.id AND d.run_id = r.id AND e.actor_type = 'human'
	AND d.created_at > r.stuck_interrupted_at)`

// talkerSilentSince (SQL, over runs r): the agent's last activity, else its
// turn's start. Both are on the running clock: a resume clears them and the
// next turn dates them, and a host move moves agent_active_at on by its wait
// (backFromAway).
const talkerSilentSince = `COALESCE(r.agent_active_at, r.agent_busy_at)`

// changesCode (SQL, over runs r): a phase whose commits are published
// (delivery.Publishes): implement, fix, simplify.
const changesCode = `r.phase IN ('implement', 'fix', 'simplify')`

// stallFacts (SQL, over stallFrom) identifies what a report said: the calls
// open and what each one's child did last, the diff's checksum and, while
// it is silent, when its silence began. A Run reported only for its files
// is busy, and its activity is not a change of facts; a child that moves
// on to something else is.
var stallFacts = `(COALESCE((SELECT string_agg(k || COALESCE('=' || (r.children->k->>'lastEvent'), ''), ',' ORDER BY k)
		FROM jsonb_object_keys(r.open_tool_calls_at) k), '')
	|| '|' || COALESCE((SELECT d.checksum FROM run_diffs d WHERE d.run_id = r.id), '')
	|| '|' || CASE WHEN ` + stalledSilent + ` THEN COALESCE(extract(epoch FROM ` + silentSince + `)::text, '') ELSE '' END)`

// stallDue (SQL, over stallFrom): a Run with no progress is reported now if
// it never was; under a conductor, again once its facts changed and the
// window passed, or $2 passed; to an owner who left it, never.
var stallDue = `(r.stall_left_at IS NULL AND (r.stall_reported_at IS NULL OR lc.conducted AND (
	r.stall_reported_at <= now() - make_interval(secs => $2::float8)
	OR r.stall_reported_at <= now() - make_interval(secs => $1::float8) AND r.stall_fingerprint IS DISTINCT FROM ` + stallFacts + `)))`

// resumable (SQL): a paused Run that is due to be resumed. A person asked;
// or dude paused it itself and its reason is over — a repository to bring
// (at once), a person it waited on (once nothing is open for them), a
// conductor parked after its warm period (once someone wrote to it), or a
// Run parked only on a peer's reply, not waiting on a person (a question,
// or a repository it cannot go on without), that has peer mail to read or
// a machine move to make (its wait stays open, so its next idle waits
// again). An idle park, like a person's own pause, waits for a person's
// Resume. A Run parked for a person it asked is not resumed for a note
// queued after the park: the note waits for the answer. One queued before
// is heard before the park (unheardNews).
// Known limit: a Run resumed only for its move whose orchestrator dies
// between settleMachine's commit and whilePaused's UPDATE stays
// paused/person in dude until the peer replies or a person resumes it.
const resumable = `(r.status = 'paused' AND (r.control = 'resume' OR r.dude_pause IN ('repository', 'machine')
	OR (r.dude_pause = 'person' AND (NOT ask.open OR (NOT ` + delivery.PersonAsk + ` AND ` + delivery.UnsentDirective + `)))
	OR (r.dude_pause = 'person' AND NOT ` + delivery.PersonAsk + ` AND ` + delivery.MoveUnsettled + `)
	OR ` + talkerQueued + `))`

// talkerQueued (SQL, over runs r): a talker parked between turns (its warm
// period's end, a failed turn) has something queued for it, so is due to be
// resumed. talkerParked is its reading of the sweep's snapshot.
const talkerQueued = `(r.dude_pause IN ('conductor', 'session') AND ` + delivery.UnsentDirective + `)`

// unheardNews (SQL, over runs r and lim.park_secs, the Run's grace before
// a person park, in seconds): dude has something for an agent waiting on a
// person that it has not taken a turn for yet. It only holds off a park
// that is due without it (ParkNow, requestPause), never adds one: inside
// the grace nothing parks and a note is delivered, as it always was; past
// the grace the agent hears the news first, its turn runs, and it is
// parked once it waits again past the grace.
//
// What counts, each for delivery.UnreadGraceSecs at most, so a send, a
// receipt or a turn that never comes cannot keep the container running:
//   - queued, not held for an answer (HeldBack), and not tried yet, or
//     first tried (claimed_at, set before the first send and kept through
//     failed ones) within the bound. A turn retry is HeldBack until its
//     deliver_after, and claimed only once due, so its bound runs from
//     then; a note a park or a stop un-sends is unclaimed again.
//   - sent within the bound and either not read yet or read after the
//     wait began: its turn is not over (the agent's "busy" clears
//     waiting_since and the turn's end sets it again, at or after the
//     read; the strict > lets a turn that read it and ended in the same
//     batch park).
//
// Past that bound the park goes ahead as it did before: a note lux has and
// the agent has not read is un-sent at the stop (unsendUnread,
// unreadAtStop) and waits for the answer — the guarantee holds only inside
// the bound.
//
// And only while the wait is younger than newsCeiling park graces
// (waitBegan), past which news no longer holds the park: the Run parks
// once it waits past its grace, as it always did, its news left for the
// answer.
//
// And once per wait (newsHeld): the sweep that holds a park for news
// records it (runs.news_hold_at, holdForNews). From then on, for the rest
// of that wait, what is queued after the hold waits for the answer
// (heldForNews), as it would have had the park not been held, and only
// what was there at the hold counts here (newsCutoff): the Run parks as
// soon as it waits again with that heard, without a fresh grace
// (parkState). The worst case, for a wait whose park main makes at P: the
// park is held at P, what was pending then is delivered, its turn takes D,
// and the Run parks at the next sweep once it waits again: P+D and a
// sweep. Or, for a note whose send or turn does not come, by
// delivery.UnreadGraceSecs; and never past the ceiling. Notes that keep
// arriving after the hold do not extend it: they wait for the answer. A
// note sent after the hold (the answer itself, or one to a Run waiting
// only on a peer or the checks gate) ends it (holdSpent): what main would
// have resumed the Run for begins a wait with a full grace.
//
// What is held for the answer (HeldBack) does not hold the park off, and
// what is queued after the park waits for the answer (resumable), as it
// always did. Delivered to a phase Run held on ChecksWaiting, a note's turn
// ends in a new report, which may cost another gate round: the same path a
// steer inside the grace already takes.
const unheardNews = `(` + newsPending + ` AND COALESCE(` + waitBegan + ` > now() - make_interval(secs => ` + newsCeiling + ` * lim.park_secs), false))`

// newsPending (SQL, over runs r) is unheardNews before its ceiling: what
// was queued up to newsCutoff, every note before the wait's park was held.
// A Run with no cutoff reads main's subqueries as they were, so the
// planner keeps their hashed form; only a held one compares created_at.
const newsPending = `(` + newsCutoff + ` IS NULL AND (EXISTS (` + unsentNews + `) OR EXISTS (` + sentNews + `))
	OR ` + newsCutoff + ` IS NOT NULL AND (EXISTS (` + unsentNews + ` AND ` + byCutoff + `) OR EXISTS (` + sentNews + ` AND ` + byCutoff + `)))`

// unsentNews and sentNews (SQL, over runs r) are newsPending's notes,
// queued and sent; byCutoff, one queued by the hold (newsCutoff).
const (
	unsentNews = `SELECT 1 FROM directives d WHERE d.run_id = r.id AND d.delivered_at IS NULL AND d.sent_at IS NULL AND d.failed_at IS NULL
		AND NOT ` + delivery.HeldBack + `
		AND (d.claimed_at IS NULL OR d.claimed_at > now() - make_interval(secs => ` + delivery.UnreadGraceSecs + `))`
	sentNews = `SELECT 1 FROM directives d WHERE d.run_id = r.id AND d.failed_at IS NULL AND d.interrupt_only IS NOT TRUE
		AND (d.delivered_at IS NULL OR d.delivered_at > r.waiting_since)
		AND d.sent_at > now() - make_interval(secs => ` + delivery.UnreadGraceSecs + `)`
	byCutoff = `d.created_at <= ` + newsCutoff
)

// toSend (SQL, over runs r) is HasDirectives's: queued, unsent, not held
// for an answer (HeldBack); heldForNews is added for a held Run only.
const toSend = `SELECT 1 FROM directives d WHERE d.run_id = r.id AND d.sent_at IS NULL AND d.failed_at IS NULL AND NOT ` + delivery.HeldBack

// newsHeldSince (SQL, over runs r) is true once the Run's park was held for
// news in the wait it waits in now: news_hold_at, set by holdForNews, no
// older than the wait's start (waitBegan: an answer and a new ask, or a
// resume, begin a new wait, so each wait's park is held once; an answer
// with an ask older than the hold still open does not move it, and
// holdSpent ends that hold). A park clears news_hold_at as well (pause,
// parkStopped), and so does a resume (resume, takeUpLive): a take-up
// writes no resume of its own. waitBegan is read only for a Run that has
// one; a wait that does not say when it began is never held (unheardNews
// never holds its park either).
const newsHeldSince = `CASE WHEN r.news_hold_at IS NULL THEN false
		ELSE COALESCE(r.news_hold_at >= ` + waitBegan + `, false) END`

// newsHeld (SQL, over a Run aliased r and its ask.open) is newsHeldSince
// while the wait is open and the hold is not spent: an answer that closes
// it is delivered, not held, and once a note queued after the hold has
// been sent (holdSpent) the hold is over. Read once per Run (hold.held).
const newsHeld = `CASE WHEN r.news_hold_at IS NULL OR NOT ask.open THEN false
		ELSE ` + newsHeldSince + ` AND NOT ` + holdSpent + ` END`

// holdSpent (SQL, over runs r with news_hold_at set): a note queued after
// the hold has been sent, so its turn ends a wait main would have resumed
// the Run for — an answer, a decision, what was held for them, or a note
// to a Run waiting only on a peer or the checks gate (resumable) — and
// the Run waits a full grace again, as on main, not parked as soon as it
// waits (parkState). The asks still open may be older than the hold (a
// peer wait, a blocking repository), so waitBegan does not move: without
// this, the spent hold would park the Run as soon as the answer's turn
// ended. What caused the hold was queued before it and does not spend it;
// what is queued after it while a person's ask is open waits for the
// answer (heldForNews), unsent, and does not either. Nor what serves the
// held note's turn, sent during a hold (servesTurn, a turn's retry): it
// begins no new wait, and spending on it would give that turn a fresh
// grace. A new steer sent as an interrupt (a person's, a conductor's)
// does spend it: main would have resumed the Run for it, with a full
// grace. Read from the directives, not cleared where each answer is
// written, so every path that queues a note spends it alike.
const holdSpent = `EXISTS (SELECT 1 FROM directives d WHERE d.run_id = r.id AND d.created_at > r.news_hold_at
		AND d.sent_at IS NOT NULL AND NOT ` + servesTurn + ` AND d.deliver_after IS NULL)`

// servesTurn (SQL, over directives d) is an interrupt of the turn under
// way: dude's nudge of a stuck, silent or quiet turn (scope turn) or a
// person's "Interrupt now" (resends: the same words again). Not a new
// steer sent as an interrupt, a person's or a conductor's (scope run, no
// resends): new words, which a park would have waited on the answer for.
const servesTurn = `(d.interrupt AND (d.scope = 'turn' OR d.resends IS NOT NULL))`

// newsCutoff (SQL, over runFrom's hold) is when the park was held for news
// in this wait, while a person's ask is open (as heldForNews); NULL
// otherwise: only what was queued by then holds the park off
// (newsPending). A Run waiting only on a peer or the checks gate is
// resumed for a note queued after its park (resumable), so a note after
// its hold is heard first, not parked over and resumed for, and ends the
// hold once sent (holdSpent).
const newsCutoff = `hold.cutoff`

// heldForNews (SQL, over directives d and runFrom's hold): queued after
// the Run's park was held for news in this wait, while a person's ask is
// open (hold.cutoff), so it waits for the answer, as it would have had the
// park not been held (resumable resumes a parked Run for one only once no
// person's ask is open), a new steer sent as an interrupt too. Not what
// serves the turn under way (servesTurn: dude's nudge of it, a person's
// "Interrupt now") nor a turn's retry (deliver_after): no park stops that
// turn, and they do not hold the park off (newsCutoff).
const heldForNews = `COALESCE(d.created_at > hold.cutoff AND NOT ` + servesTurn + ` AND d.deliver_after IS NULL, false)`

// queuedAfterHold (SQL, over directives d) is heldForNews for a query
// without runFrom: deliverDirectives's.
var queuedAfterHold = `EXISTS (SELECT 1 FROM runs r WHERE r.id = d.run_id AND d.created_at > r.news_hold_at
	AND NOT ` + servesTurn + ` AND d.deliver_after IS NULL
	AND ` + heldInWait + ` AND ` + delivery.PersonAsk + `)`

// heldInWait is newsHeld for a query without runFrom's ask.
var heldInWait = `(` + strings.ReplaceAll(newsHeld, "ask.open", "("+delivery.OpenAsk+")") + `)`

// holdFrom (SQL, over runs r and ask.open) is runFrom's hold, read once
// per Run: held, the Run's park was held for news in this wait (newsHeld);
// cutoff, when, if a person's ask is open too, so what comes after it
// waits for the answer (heldForNews) and does not hold the park off
// (newsCutoff). A Run never held reads news_hold_at alone. The OFFSET 0s
// fence each level, so the planner does not inline newsHeld (and its
// waitBegan) into every place hold.held and hold.cutoff are read.
const holdFrom = `(SELECT h.held, CASE WHEN h.held AND ` + delivery.PersonAsk + ` THEN r.news_hold_at END AS cutoff
		FROM (SELECT ` + newsHeld + ` AS held OFFSET 0) h OFFSET 0) hold`

// parkState (SQL, over runFrom) is what the sweep does about a Run's wait
// on a person: 'park' (ParkNow), 'hold' (HoldNews: due its park, held for
// news, the first time this wait) or 'none'. Never mid-turn (waiting_since
// NULL) nor with nothing open. Once held (hold.held), it parks as soon as
// it waits with the news from before the hold heard, grace or not: the
// hold costs that news's turn and no fresh grace. Otherwise past its grace
// it parks, unless news holds it (unheardNews).
const parkState = `CASE WHEN r.waiting_since IS NULL OR NOT ask.open THEN 'none'
		WHEN hold.held THEN CASE WHEN ` + unheardNews + ` THEN 'none' ELSE 'park' END
		WHEN r.waiting_since < now() - make_interval(secs => lim.park_secs) THEN CASE WHEN ` + unheardNews + ` THEN 'hold' ELSE 'park' END
		ELSE 'none' END`

// newsCeiling (SQL) is how many of its park graces from waitBegan a Run's
// wait on a person may have its park held off by dude's news
// (unheardNews): one grace, as without news, and one more for what came
// during it to be heard.
const newsCeiling = `2`

// waitBegan (SQL, over runs r) is when the Run began waiting on what holds
// it now: its oldest open ask (delivery.OpenAskSince), or its last resume,
// if later — a Run resumed with an older ask still open begins a new wait.
// A resume is its run_resumes row (requested_at, written best effort) or
// its run.unparked (events_run_parking_idx), whichever is later. A take-up
// of a Run lux placed again itself (takeUpLive) writes neither: its wait
// counts from the ask, so past the ceiling news does not hold its park, as
// on main. Not waiting_since: a note's turn resets it. NULL for an ask that
// does not say when (an escalation raised before raisedAt was recorded),
// never resumed: news does not hold its park, as on main.
const waitBegan = `GREATEST(` + delivery.OpenAskSince + `,
	(SELECT max(rr.requested_at) FROM run_resumes rr WHERE rr.run_id = r.id),
	(SELECT max(u.occurred_at) FROM events u WHERE u.run_id = r.id AND u.event_type = '` + evUnparked + `'))`

// limits are runFrom's parameters: the factory's grace before parking, idle
// limit and conductor's warm period, in seconds, for projects that set none
// — the syncer's own if it has them, else delivery.DefaultPolicy's.
func (s *Syncer) limits() []any {
	d := delivery.DefaultPolicy()
	park, idle, warm := s.ParkAfter, s.IdleAfter, s.ConductorWarm
	if park == 0 {
		park = time.Duration(d.ParkAfterMinutes) * time.Minute
	}
	if idle == 0 {
		idle = time.Duration(d.IdleNudgeMinutes) * time.Minute
	}
	if warm == 0 {
		warm = time.Duration(d.ConductorWarmMinutes) * time.Minute
	}
	return []any{park.Seconds(), idle.Seconds(), warm.Seconds()}
}

func scan(row pgx.Row) (phaseRun, error) {
	var r phaseRun
	// park: parkState.
	var park string
	var broken []byte
	var brokenSecs float64
	err := row.Scan(&r.ID, &r.Org, &r.ProjectID, &r.TaskID, &r.SessionID, &r.Phase, &r.Status, &r.Control, &r.Role,
		&r.Category, &r.LuxRunID, &r.LuxState, &r.LuxStopReason,
		&r.PushRequestID, &r.PushBranch, &r.HoldsPushable, &r.BaseRefs, &r.BaseSHAs, &r.TurnDone, &r.HasDirectives, &r.Unread, &r.RepoApproved,
		&r.DudePause, &r.Waiting, &park, &r.Resumable, &r.Quiet, &r.Nudged, &r.QuietSince,
		&r.PushResult, &r.PRFeedback, &r.FindingIDs, &r.BlockingSeverities, &r.Attempt, &r.WarmOver,
		&r.Keep, &r.KeepExpired, &r.Finishes, &r.ImageBuildID, &r.Moving, &broken, &brokenSecs,
		&r.RetryFailures, &r.RetryDueAt, &r.SourceKind, &r.TimedOut, &r.OOMHeld)
	if err != nil {
		return r, err
	}
	r.ParkNow, r.HoldNews = park == "park", park == "hold"
	return r, r.scanBroken(broken, brokenSecs)
}

// sweepBatch is how many Runs one sweep takes up.
const sweepBatch = 1000

// actionable (SQL, over runFrom): a Run the sweep has something to do for
// now, sorted ahead of those it only follows. A finished phase is
// collected, unless it is waiting for its checkout's base (baseWaiting).
// A conductor's finished turn is work only when something is queued for
// it, its warm period is over, or its container stopped: a warm, quiet
// conductor waits for a person, and a thousand of them, or of phase Runs
// waiting for a base, must not keep a newer pending Run out of the batch.
const actionable = `(r.status = 'pending' OR r.control <> 'none' OR ` + resumable + `
	OR (r.turn_done_at IS NOT NULL AND ((r.phase IS NOT NULL AND NOT ` + baseWaiting + `) OR ` + delivery.UnsentDirective + `
		OR (r.phase IS NULL AND r.turn_done_at < now() - make_interval(secs => lim.warm_secs))
		OR r.lux_state IN ('stopped', 'succeeded', 'failed', 'cancelled', 'terminated', 'lost'))))`

// baseMissing (SQL, over runs r): a repository the Run pushes has no
// recorded base (git.checkout) yet.
const baseMissing = `EXISTS (SELECT 1 FROM unnest(r.lux_pushes) p WHERE NOT r.base_shas ? p)`

// baseWaiting (SQL, over runs r; $6 the base wait in seconds): finish
// would wait for the Run's checkout bases — live, pushing, not yet asked
// to push, a base missing and its turn ended within the wait. lux
// reporting the Run over ends the wait as well; actionable checks that.
const baseWaiting = `(r.status IN ('scheduled', 'starting', 'running') AND COALESCE(r.push_branch, '') <> ''
	AND r.push_result IS NULL AND COALESCE(r.push_request_id, '') = '' AND ` + baseMissing + `
	AND r.turn_done_at > now() - make_interval(secs => $6::float8))`

// due is what one sweep takes up: every live Run, not the oldest N — a Run
// with nothing to do still needs its stream followed, and a paused, idle
// or quiet Run must not crowd out a newer one that is waiting to be
// submitted. Runs with something to do sort first (actionable).
func (s *Syncer) due(ctx context.Context) ([]phaseRun, error) {
	var runs []phaseRun
	err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) (err error) {
		runs, err = s.dueIn(ctx, tx, sweepBatch)
		return err
	})
	return runs, err
}

// dueIn runs dueQuery in tx for up to limit Runs, without JIT for the rest
// of tx. From a few thousand Runs on, the correlated subplans' estimated
// cost passes jit_above_cost: compilation took 0.25 s (5 k Runs) to 4 s
// (50 k) for a query that executes in 25–80 ms without JIT. The local setting
// rides in the query's batch and takes effect before dueQuery is bound.
func (s *Syncer) dueIn(ctx context.Context, tx pgx.Tx, limit int) ([]phaseRun, error) {
	var runs []phaseRun
	b := &pgx.Batch{}
	b.Queue(`SELECT set_config('jit', 'off', true)`)
	b.Queue(dueQuery, append(s.limits(), s.RetryAhead.Seconds(), limit, s.baseWait().Seconds())...).Query(func(rows pgx.Rows) (err error) {
		runs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (phaseRun, error) { return scan(row) })
		return err
	})
	err := tx.SendBatch(ctx, b).Close()
	return runs, err
}

// dueQuery is due's selection. Its parameters: runFrom's $1–$3, $4 how far
// ahead a back-off counts as over (RetryAhead, seconds), $5 the batch, $6
// the base wait (seconds).
const dueQuery = `SELECT ` + runColumns + ` FROM ` + runFrom + `
			WHERE ` + sweptRuns + `
			  AND (r.status IN ('pending', 'scheduled', 'starting', 'running')
			       OR ` + resumable + `
			       OR (r.control = 'abort' AND r.status IN ('paused', 'aborted'))
			       -- Aborted or failed in dude, and not yet kept or cancelled in
			       -- lux; or kept, and its time is up.
			       OR (r.status IN ('aborted', 'failed') AND r.lux_run_id IS NOT NULL
			           AND r.lux_stop_reason IS DISTINCT FROM 'cancel'
			           AND (r.lux_stop_reason IS DISTINCT FROM 'kept' OR r.kept_until <= now())))
			  -- An abort is due through any back-off. Consuming it clears a live
			  -- Run's back-off and keeps a terminal Run's for its cleanup retries.
			  AND (r.control = 'abort' OR r.next_attempt_at IS NULL
			       OR r.next_attempt_at <= now() + make_interval(secs => $4::float8))
			ORDER BY ` + actionable + ` DESC, r.created_at
			LIMIT $5`

// pending lets idle sweeps probe all pre-due selections in one round trip
// instead of opening a transaction per step. A step whose probe found
// nothing would have selected no rows. Probe failure runs every step.
type pending struct {
	brainstorms, silent, unheard, unheardBrainstorms, stalls, waits, handovers, heldAsks, failed, wakes bool
}

// What each of those steps selects from (SQL), shared by its query and its
// probe so the two cannot disagree.
var (
	stuckBrainstorms = `runs r WHERE ` + stuckBrainstorm
	silentTalkers    = `runs r WHERE ` + silentTalker
	stalledRuns      = stallFrom + ` WHERE ` + noProgress + ` AND ` + stallDue
	failedForWake    = `runs r WHERE r.source_kind IS NULL AND ` + delivery.FailedForConductor
	wakeableWakes    = `conductor_wakes c WHERE ` + delivery.Wakeable
	// Every open wait is evaluated each sweep: its conditions read Runs
	// and pull requests, which change under it.
	openWaits = `conductor_waits w WHERE w.ended_at IS NULL`
)

func (s *Syncer) pending(ctx context.Context) pending {
	window := s.WakeWindow
	if window == 0 {
		window = WakeWindow
	}
	var p pending
	err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		for _, probe := range []struct {
			selection string
			found     *bool
			args      []any
		}{
			{stuckBrainstorms, &p.brainstorms, []any{brainstormCallLimit.Seconds()}},
			{silentTalkers, &p.silent, []any{brainstormCallLimit.Seconds()}},
			{delivery.Unheard, &p.unheard, nil},
			{delivery.UnheardBrainstorm, &p.unheardBrainstorms, nil},
			{stalledRuns, &p.stalls, []any{delivery.StallWindow.Seconds(), delivery.StallSameFacts.Seconds()}},
			{openWaits, &p.waits, nil},
			{delivery.ConductorQuestionsDue, &p.handovers, []any{s.answerWait().Seconds()}},
			{`((` + delivery.ReviewQuestionsDueSQL + `) UNION ALL (` + delivery.RepositoryRequestsDueSQL + `) UNION ALL (` + delivery.IdleParksDueSQL + `)) held`, &p.heldAsks, []any{s.heldAskWait().Seconds()}},
			{failedForWake, &p.failed, nil},
			{wakeableWakes, &p.wakes, []any{window.Seconds()}},
		} {
			b.Queue(`SELECT EXISTS (SELECT 1 FROM `+probe.selection+`)`, probe.args...).
				QueryRow(func(row pgx.Row) error { return row.Scan(probe.found) })
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		s.Log.Warn("probing the sweep's steps failed; running them all", "error", err)
		return pending{true, true, true, true, true, true, true, true, true, true}
	}
	return p
}

// beforeDue is Sweep's work on what is not a Run's own state: stuck or
// silent talkers, messages ended agents never heard, stall reports and
// conductors' wakes. Each step runs if the probe found it work, or once an
// earlier step ran: that one may have made work for it (a stall report is
// a conductor's reason to wake).
func (s *Syncer) beforeDue(ctx context.Context) error {
	if _, err := (&delivery.Store{DB: s.DB}).EnqueueChildResults(ctx); err != nil {
		return err
	}
	p, ran := s.pending(ctx), false
	if p.brainstorms {
		ran = true
		if err := s.interruptBrainstorms(ctx); err != nil {
			return err
		}
	}
	if p.silent || ran {
		ran = true
		if err := s.interruptSilentTalkers(ctx); err != nil {
			return err
		}
	}
	if p.unheard || ran {
		ran = true
		if err := s.handOverUnheardConductors(ctx); err != nil {
			s.Log.Warn("finding stopped conductors' messages failed", "error", err)
		}
	}
	if p.unheardBrainstorms || ran {
		ran = true
		if err := s.handOverUnheardBrainstorms(ctx); err != nil {
			s.Log.Warn("finding stopped session agents' messages failed", "error", err)
		}
	}
	// Before the wakes: a stalled report joins the note it is due with.
	if p.stalls || ran {
		ran = true
		if err := s.reportStalls(ctx); err != nil {
			s.Log.Warn("reporting stalled runs failed", "error", err)
		}
	}
	// Before the wakes too: a wait that holds joins the note due with it.
	if p.waits || ran {
		ran = true
		// What its conditions on things outside dude read is stored by its
		// own loop (ObserveWaits), never here: a slow URL or GitHub must not
		// hold the sweep. The evaluation reads it from the database alone.
		if err := s.evaluateWaits(ctx); err != nil {
			s.Log.Warn("evaluating conductors' waits failed", "error", err)
		}
	}
	// Before the wakes too: a hand-over's news joins the note due with it.
	if p.handovers || ran {
		ran = true
		if err := s.handOverQuestions(ctx); err != nil {
			s.Log.Warn("handing conductors' questions to people failed", "error", err)
		}
	}
	// Reviewer questions and repository requests have their own due probe.
	if p.heldAsks || ran {
		ran = true
		if err := s.handOverHeldAsks(ctx); err != nil {
			s.Log.Warn("handing conductor-held asks to the person failed", "error", err)
		}
	}
	if p.failed || p.wakes || ran {
		if err := s.wakeConductors(ctx); err != nil {
			s.Log.Warn("waking conductors failed", "error", err)
		}
	}
	return nil
}

// sweepSlots is how many Runs the sweep advances at once.
const sweepSlots = 8

// Sweep takes one pass over every phase Run dude still has something to do
// for, advancing each as far as it can. Cross-tenant, because finding the
// Runs that need attention is the job; each is then handled in its own
// organization's scope. Returns how many of the Runs it started acted and
// finished within SweepWait.
func (s *Syncer) Sweep(ctx context.Context) (int, error) {
	if err := s.beforeDue(ctx); err != nil {
		return 0, err
	}
	slots, _ := s.pools()
	// Before due() reads the rows: a Run busy now may change under the read.
	busy := slots.busyIDs()
	runs, err := s.due(ctx)
	if err != nil {
		return 0, err
	}
	// Concurrently, a few at a time: one slow call to lux or GitHub must not
	// hold up submitting, following and steering every other Run. A Run an
	// earlier pass is still advancing is left to it: two advances of one Run
	// must never run at once.
	wait := s.passWait()
	defer wait.stop()
	// Buffered for every Run, so work finishing after the pass returned
	// never blocks.
	results := make(chan bool, len(runs))
	started := 0
	for _, r := range runs {
		// A Run busy before due() has a row read while an earlier advance
		// was still changing it; the next pass reads it fresh.
		if busy[r.ID] || !slots.claim(r.ID) {
			continue
		}
		if !slots.take(ctx, wait.expired) {
			slots.unclaim(r.ID)
			break
		}
		started++
		go func() {
			acted, err := s.advance(ctx, r)
			if err != nil {
				if !errors.Is(err, errRetry) {
					s.Log.Warn("phase run sync failed", "run", r.ID, "error", err)
				}
				acted = false
			}
			if err == nil && r.RetryFailures > 0 {
				s.resetRetries(ctx, r)
			}
			// Released before the result is sent: a pass that waited for
			// it may sweep again at once and must find the Run free.
			slots.unclaim(r.ID)
			slots.give()
			results <- acted
		}()
	}
	return wait.collect(results, started), nil
}

var stuckTurnNudge = delivery.MustText("notices/stuck-turn").Render(nil)

func (s *Syncer) interruptBrainstorms(ctx context.Context) error {
	type found struct{ ID, Org, SessionID string }
	var due []found
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.organization_id, r.session_id FROM `+stuckBrainstorms,
			brainstormCallLimit.Seconds())
		if err != nil {
			return err
		}
		due, err = pgx.CollectRows(rows, pgx.RowToStructByPos[found])
		return err
	}); err != nil {
		return err
	}
	for _, r := range due {
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, r.ID); err != nil {
				return err
			}
			var fingerprint, tool string
			var openSecs float64
			err := tx.QueryRow(ctx, `SELECT `+brainstormCalls+`, COALESCE((SELECT payload->>'tool' FROM events
					WHERE run_id = r.id AND event_type = 'agent.tool.called' AND payload->>'callId' = oc.key
					ORDER BY cursor LIMIT 1), 'tool'), extract(epoch FROM now() - oc.value::timestamptz)
				FROM runs r CROSS JOIN LATERAL (SELECT * FROM jsonb_each_text(r.open_tool_calls_at)
					ORDER BY value::timestamptz, key LIMIT 1) oc
				WHERE r.id = $2 AND `+stuckBrainstorm, brainstormCallLimit.Seconds(), r.ID).Scan(&fingerprint, &tool, &openSecs)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			ref := delivery.RunRef{Org: r.Org, SessionID: r.SessionID, RunID: r.ID}
			id, _, err := delivery.QueueDirective(ctx, tx, ref, delivery.Directive{Text: stuckTurnNudge, Interrupt: true, Scope: "turn"})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE runs SET stuck_interrupted_at = now(), stuck_fingerprint = $2 WHERE id = $1`,
				r.ID, fingerprint); err != nil {
				return err
			}
			return delivery.SessionEvent(ctx, tx, ref, delivery.EvSessionTurnStopped, ledger.ActorSystem, "dude",
				map[string]any{"runId": r.ID, "tool": tool, "openSecs": openSecs, "directiveId": id})
		}); err != nil {
			return err
		}
	}
	return nil
}

var silentTurnNudge = delivery.MustText("notices/silent-turn").Render(nil)

// interruptSilentTalkers stops the turn of each silentTalker with backoff:
// lux's interrupt is what makes the harness drop a model request
// it is retrying, so what was queued for the agent is read.
func (s *Syncer) interruptSilentTalkers(ctx context.Context) error {
	var due []phaseRun
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.organization_id, COALESCE(r.project_id, ''), COALESCE(r.task_id, ''),
			COALESCE(r.session_id, ''), r.role::text FROM `+silentTalkers, brainstormCallLimit.Seconds())
		if err != nil {
			return err
		}
		due, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (r phaseRun, err error) {
			return r, row.Scan(&r.ID, &r.Org, &r.ProjectID, &r.TaskID, &r.SessionID, &r.Role)
		})
		return err
	}); err != nil {
		return err
	}
	for _, r := range due {
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, r.ID); err != nil {
				return err
			}
			var streak int64
			var silentSecs float64
			err := tx.QueryRow(ctx, `SELECT `+silentStreak+` + 1, extract(epoch FROM now() - `+talkerSilentSince+`)
				FROM runs r WHERE r.id = $2 AND `+silentTalker, brainstormCallLimit.Seconds(), r.ID).Scan(&streak, &silentSecs)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			id, _, err := delivery.QueueDirective(ctx, tx, r.ref(), delivery.Directive{Text: silentTurnNudge, Interrupt: true, Scope: "turn"})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE runs SET stuck_interrupted_at = now(), stuck_fingerprint = $2 WHERE id = $1`,
				r.ID, fmt.Sprintf("silent:%d", streak)); err != nil {
				return err
			}
			payload := map[string]any{"runId": r.ID, "silentSecs": silentSecs, "directiveId": id, "streak": streak}
			if r.brainstorm() {
				return delivery.SessionEvent(ctx, tx, r.ref(), delivery.EvSessionTurnStopped, ledger.ActorSystem, "dude", payload)
			}
			return s.event(ctx, tx, r, evTurnStopped, ledger.ActorSystem, payload)
		}); err != nil {
			return err
		}
	}
	return nil
}

// consumeAbort consumes a Run's abort control once, under the control
// writer's row lock, and returns the Run as end should see it. It consumes
// nothing when the control is gone or the Run completed meanwhile.
func (s *Syncer) consumeAbort(ctx context.Context, r phaseRun) (phaseRun, bool, error) {
	consumed := false
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		var control, reason string
		if err := tx.QueryRow(ctx, `SELECT status::text, control::text, keep, COALESCE(control_reason, '')
			FROM runs WHERE id = $1 FOR NO KEY UPDATE`, r.ID).Scan(&r.Status, &control, &r.Keep, &reason); err != nil {
			return err
		}
		if control != "abort" || r.Status == "completed" {
			return nil
		}
		terminal := r.Status == statusAborted || r.Status == "failed"
		consumed = true
		// A failed cleanup then retries on its own deadline, not as a fresh
		// abort. A terminal Run keeps its cleanup back-off; a live one's
		// back-off was its last step's, which the abort ends.
		if _, err := tx.Exec(ctx, `UPDATE runs SET status = CASE WHEN status = 'failed' THEN status ELSE 'aborted' END,
			ended_at = COALESCE(ended_at, now()), keep = keep AND source_kind IS NULL,
			control = 'none', next_attempt_at = CASE WHEN $2 THEN next_attempt_at END,
			retry_due_at = NULL, retry_failures = 0
			WHERE id = $1`, r.ID, terminal); err != nil {
			return err
		}
		if terminal {
			return nil
		}
		if err := s.failUnread(ctx, tx, r, UnreadRunAborted); err != nil {
			return err
		}
		// A child's run.aborted, if any, is written by its stop request
		// (conductor stop_run or task Stop); the sweep writes none for
		// children, as before.
		if r.SourceKind != "" {
			return nil
		}
		return s.event(ctx, tx, r, "run.aborted", ledger.ActorSystem, map[string]any{"reason": db.Nullable(reason)})
	}); err != nil || !consumed {
		return r, false, err
	}
	// As the UPDATE above set them.
	if r.Status != "failed" {
		r.Status = statusAborted
	}
	r.Keep = r.Keep && r.SourceKind == ""
	return r, true, nil
}

// advance moves one Run on by whatever its state calls for. Returns whether
// it did anything, so the sweeper keeps going while there is work.
func (s *Syncer) advance(ctx context.Context, r phaseRun) (bool, error) {
	if r.SourceKind != "" && r.Control != "abort" && r.Status != "failed" && r.Status != "aborted" {
		if err := s.childExecutionAllowed(ctx, r); err != nil {
			return false, err
		}
	}
	if r.Control == "abort" {
		ended, consumed, err := s.consumeAbort(ctx, r)
		if err != nil || !consumed {
			return false, err
		}
		return true, s.end(ctx, ended)
	}
	switch {
	case r.Status == statusAborted || r.Status == "failed":
		return true, s.end(ctx, r)
	case r.Status == statusPending && r.LuxRunID == "":
		return true, s.submit(ctx, r)
	case r.placeholder() && r.Resumable:
		return true, s.startPlaceholder(ctx, r)
	case r.Status == statusPaused:
		return s.whilePaused(ctx, r)
	case r.TimedOut:
		// Whatever pause is pending: a paused spent lux Run would be
		// stopped again at its resume.
		return true, s.replayTimedOut(ctx, r)
	case r.OOMHeld:
		// As a time limit's: its lux Run is not resumed.
		return true, s.resizeForOOM(ctx, r)
	case r.Control == "pause_hard" || r.Control == "pause_graceful":
		return true, s.pause(ctx, r)
	case r.Status == statusRunning && r.Control == "none" && s.brokenOverdue(r):
		return s.overdueBroken(ctx, r)
	}
	// Following comes first: a finishing Run still needs its stream, because
	// that is where the push result arrives — including after a restart —
	// and a resumed one is where lux reports the repositories it added.
	s.follow(r)
	if r.Status == statusRunning && r.LuxState == "running" && r.RepoApproved && !r.TurnDone && r.PushRequestID == "" {
		// A person approved a repository for the agent while it works: pause,
		// so the resume can bring it (lux adds repositories only at a
		// resume). An agent that has finished its turn gets it in the next
		// phase instead — the task names it now.
		return true, s.requestPause(ctx, r, "repository", "a repository was approved")
	}
	if r.Status == statusRunning && r.LuxState == "running" && r.Control == "none" {
		switch {
		case r.ParkNow:
			// Waiting on a person who has not answered in the grace period:
			// stop the container, keeping the agent's conversation, and
			// resume it when they do — the next minute or the next week.
			// Not while dude has news it has not heard (unheardNews): that
			// is delivered below, and the park comes once its turn waits
			// again; past the hold's ceiling news no longer delays it.
			return true, s.requestPause(ctx, r, "person", "parked while it waits for a person")
		case r.HoldNews:
			// Due its park, held for news: recorded, so the park comes as
			// soon as that news's turn is over and what comes after it
			// waits for the answer (newsHeld). The news is delivered below.
			if err := s.holdForNews(ctx, r); err != nil {
				return true, err
			}
		case r.Quiet && r.Nudged:
			// Quiet again as long after its nudge: for a person to look at.
			return true, s.requestPause(ctx, r, "idle", "parked: the agent went quiet and did not answer a nudge")
		case r.Quiet:
			return true, s.nudge(ctx, r)
		}
	}
	if r.talker() && (r.TurnDone || lux.Terminal(r.LuxState)) {
		// A conductor's (or a session agent's) container that stopped on
		// its own ends it, whether or not its turn's end was seen.
		return s.betweenTurns(ctx, r)
	}
	if r.TurnDone {
		// A steer that reached dude as the turn ended holds the Run open:
		// sent, the agent takes it as its next turn, whose end is the one
		// collected. Until that turn's "busy" arrives the Run waits (Unread),
		// bounded by delivery.UnreadGraceSecs. Once the push is asked for, the work
		// is what it is: a steer later still is marked not delivered when
		// the Run completes, not heard after the work was taken.
		// lux's state event trails the agent's records, so a turn can end
		// before the Run is recorded running: what is queued then waits
		// for it (deliverDirectives sends only to a running Run), unless
		// lux has already reported the Run over; lux reports one or the
		// other, its time limit at worst.
		if r.PushRequestID == "" && r.HasDirectives && !lux.Terminal(r.LuxState) {
			return s.deliverDirectives(ctx, r)
		}
		if r.PushRequestID == "" && r.Status == statusRunning && r.LuxState == "running" && r.Unread {
			return false, nil
		}
		return s.finish(ctx, r)
	}
	if !r.HasDirectives {
		return false, nil
	}
	return s.deliverDirectives(ctx, r)
}

// betweenTurns is a conductor whose turn has ended. It is never finished:
// a person's next message is its next turn. It stays running for its warm
// period, then is parked (dude_pause 'conductor') until someone writes.
// One whose container stopped on its own is parked the same way while lux
// can resume it (delivery.Parkable), and ended otherwise, when a new
// message gets a new conductor.
func (s *Syncer) betweenTurns(ctx context.Context, r phaseRun) (bool, error) {
	if lux.Terminal(r.LuxState) && r.LuxStopReason == "" && r.Control == "none" {
		if gone, err := s.snapshotGone(ctx, r); gone || err != nil {
			return true, err
		}
		parked, err := s.parkStopped(ctx, r)
		if parked || err != nil {
			return true, err
		}
		return true, s.endConductor(ctx, r, "its container stopped")
	}
	if r.Status != statusRunning || r.LuxState != "running" {
		return false, nil
	}
	switch {
	case r.brainstorm() && r.RepoApproved && r.Control == "none" && !r.HasDirectives:
		// A repository linked to its session: paused, so the resume brings
		// it (lux adds repositories only at a resume).
		return true, s.requestPause(ctx, r, "repository", "a repository was linked")
	case r.HasDirectives:
		return s.deliverDirectives(ctx, r)
	case r.Unread:
		return false, nil
	case r.WarmOver && r.Control == "none":
		return true, s.requestPause(ctx, r, r.parkKind(), "parked after its warm period")
	}
	return false, nil
}

// parkStopped parks a talker whose container stopped without dude asking,
// when lux keeps it to resume (delivery.Parkable): paused as its warm
// period's end parks it, so the next message resumes the same lux Run,
// under the lock its Chat takes. Says whether it parked it.
//
// Each park in a row counts one (delivery.StoppedInARow, cleared when the
// resumed agent takes a turn: translate's activity) and backs the resume
// off (stoppedWait, through next_attempt_at, which a message's resume
// waits for too), so a Run whose every resume stops again (dude#537) is
// not resumed in a loop; after delivery.StoppedResumes parks it is Ending
// instead, and the next stop ends it. retry_failures stays retryLater's:
// a failed lux call is not a stop.
func (s *Syncer) parkStopped(ctx context.Context, r phaseRun) (bool, error) {
	parked := false
	err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if err := s.lockChatOf(ctx, tx, r); err != nil {
			return err
		}
		var attempt int
		var after float64
		err := tx.QueryRow(ctx, `UPDATE runs r SET status = 'paused', dude_pause = $2, lux_stop_reason = $3,
			control_requested_at = NULL, news_hold_at = NULL,
			harness_state = (r.harness_state - 'turnRetries') || jsonb_build_object('stoppedInARow', `+delivery.StoppedInARow+` + 1),
			next_attempt_at = now() + `+stoppedWait+`
			WHERE r.id = $1 AND `+delivery.Parkable+`
			RETURNING `+delivery.StoppedInARow+`, extract(epoch FROM r.next_attempt_at - now())::float8`,
			r.ID, r.parkKind(), stopPause, retryBase.Seconds(), retryMax.Seconds()).Scan(&attempt, &after)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		parked = true
		if err := unsendUnread(ctx, tx, r.ID); err != nil {
			return err
		}
		return s.event(ctx, tx, r, evParked, ledger.ActorSystem,
			map[string]any{"reason": r.parkKind(), "message": "its container stopped (lux: " + r.LuxState + ")", "stopped": r.LuxState,
				"stoppedInARow": attempt, "resumeAfter": math.Round(after)})
	})
	if parked {
		s.unfollow(r.ID)
	}
	return parked, err
}

// unsendUnread makes what lux took for a stopped Run and its agent never
// read unsent again, so the resume sends it under the same request id. lux
// dedupes input ids only in the container's shim memory
// (internal/shim/shim.go, Shim.delivered); luxd's postInput and the
// runner's MsgInput do not, and host_messages are per host and epoch, so a
// new placement replays nothing: the queue and the ids die together, and
// the re-send is new input. A harness that had already written the message
// to its own transcript before dying may show it to the resumed agent
// twice; a duplicate is preferred to a lost message. An interrupt alone
// (interrupt_only) is left: the turn it stopped is over, and it carries no
// words.
func unsendUnread(ctx context.Context, tx pgx.Tx, runID string) error {
	_, err := tx.Exec(ctx, `UPDATE directives SET sent_at = NULL, claimed_at = NULL
		WHERE run_id = $1 AND sent_at IS NOT NULL AND delivered_at IS NULL AND failed_at IS NULL
		  AND interrupt_only IS NOT TRUE`, runID)
	return err
}

// lockChatOf takes the lock a talker's Chat takes: its session's, or its
// task's.
func (s *Syncer) lockChatOf(ctx context.Context, tx pgx.Tx, r phaseRun) error {
	if r.brainstorm() {
		return delivery.LockSession(ctx, tx, r.SessionID)
	}
	return delivery.LockChat(ctx, tx, r.TaskID)
}

// snapshotGone ends at once, with no resume, a lost talker whose snapshot
// lux no longer has (lux.Run.SnapshotGone): resumed, lux would end it lost
// again within a second, as it did ABS-38's conductor ~221k times. Its
// resumes are spent (delivery.StoppedResumes) and it is ended and handed
// over in the same transaction, as one whose resumes all stopped. One lux
// could not be asked about is parked to resume as before. Says whether it
// ended it.
func (s *Syncer) snapshotGone(ctx context.Context, r phaseRun) (bool, error) {
	if r.LuxState != "lost" || r.LuxRunID == "" {
		return false, nil
	}
	lr, err := s.Lux.Get(ctx, r.LuxRunID)
	if err != nil {
		s.Log.Warn("lost talker: could not ask lux whether its snapshot is left; parked to resume", "run", r.ID, "err", err)
		return false, nil
	}
	if lr.State != "lost" || !lr.SnapshotGone() {
		return false, nil
	}
	ending := false
	s.unfollow(r.ID)
	err = s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		ending = false // a retried transaction starts over
		if err := s.lockChatOf(ctx, tx, r); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE runs r SET harness_state = r.harness_state || jsonb_build_object('stoppedInARow', $2::int)
			WHERE r.id = $1 AND `+delivery.Parkable, r.ID, delivery.StoppedResumes)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		const why = "its container was lost and its state could not be recovered: lux no longer has its snapshot"
		if r.brainstorm() {
			err = delivery.EndBrainstorm(ctx, tx, r.ref(), why)
		} else {
			err = delivery.EndConductor(ctx, tx, delivery.RunRef{Org: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID}, why)
		}
		ending = err == nil
		return err
	})
	return ending, err
}

// endConductor completes a conductor that can no longer be resumed, under
// its task's Chat lock, handing what it never read to the next conductor
// (delivery.EndConductor); a session's agent likewise, under its session's.
func (s *Syncer) endConductor(ctx context.Context, r phaseRun, why string) error {
	s.unfollow(r.ID)
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if r.brainstorm() {
			if err := delivery.LockSession(ctx, tx, r.SessionID); err != nil {
				return err
			}
			return delivery.EndBrainstorm(ctx, tx, r.ref(), why)
		}
		if err := delivery.LockChat(ctx, tx, r.TaskID); err != nil {
			return err
		}
		return delivery.EndConductor(ctx, tx, delivery.RunRef{Org: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID}, why)
	})
}

// ref names the Run for the delivery package.
func (r phaseRun) ref() delivery.RunRef {
	return delivery.RunRef{Org: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID, SessionID: r.SessionID}
}

// Waking conductors (delivery.WakeConductorTx): reasons are gathered for
// WakeWindow after the last arrived.
const WakeWindow = 15 * time.Second

// wakeBatch bounds each kind of work one sweep takes up for wakes.
const wakeBatch = 200

// wakeConductors records the reasons the syncer sees — a Run a conductor
// started failed — and delivers each task's pending reasons to its
// conductor as one note.
func (s *Syncer) wakeConductors(ctx context.Context) error {
	window := s.WakeWindow
	if window == 0 {
		window = WakeWindow
	}
	type found struct{ Kind, Org, TaskID, RunID string }
	var todo []found
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		// Reasons to record, then the tasks whose reasons can be delivered
		// now, oldest reason first: each its own bounded batch, so neither
		// crowds out the other, and tasks that must wait are not selected.
		rows, err := tx.Query(ctx, `SELECT 'failed', r.organization_id, r.task_id, r.id FROM `+failedForWake+` LIMIT $1`, wakeBatch)
		if err != nil {
			return err
		}
		if todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[found]); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT 'wake', c.organization_id, c.task_id, '' FROM `+wakeableWakes+`
			GROUP BY c.organization_id, c.task_id ORDER BY min(c.created_at) LIMIT $2`,
			window.Seconds(), wakeBatch)
		if err != nil {
			return err
		}
		wakes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[found])
		todo = append(todo, wakes...)
		return err
	}); err != nil {
		return err
	}
	woken := map[string]bool{}
	for _, f := range todo {
		err := s.DB.InOrg(ctx, f.Org, func(tx pgx.Tx) error {
			if f.Kind == "failed" {
				return delivery.RecordFailedTx(ctx, tx, f.Org, f.TaskID, f.RunID)
			}
			if woken[f.TaskID] {
				return nil
			}
			woken[f.TaskID] = true
			if err := delivery.LockChat(ctx, tx, f.TaskID); err != nil {
				return err
			}
			_, err := delivery.WakeConductorTx(ctx, tx, f.Org, f.TaskID, window.Seconds())
			return err
		})
		if err != nil {
			s.Log.Warn("waking a conductor failed", "task", f.TaskID, "error", err)
		}
	}
	return nil
}

func (s *Syncer) answerWait() time.Duration {
	if s.ConductorAnswerWait > 0 {
		return s.ConductorAnswerWait
	}
	return delivery.ConductorAnswerWait
}

// handOverQuestions hands writers' questions their conductors did not take
// in time, or cannot take, to the person (design §1.7): found without a
// lock (delivery.ConductorQuestionsDue, over the partial index
// questions_conductor_open_idx), each then handed over in its own
// organization's transaction, which reads it again under the task's locks
// (delivery.HandOverDueTx): two sweeps hand it over once.
func (s *Syncer) handOverQuestions(ctx context.Context) error {
	type due struct{ ID, Org string }
	var todo []due
	wait := s.answerWait()
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT q.id, q.organization_id FROM `+delivery.ConductorQuestionsDue+`
			ORDER BY q.asked_at, q.id`, wait.Seconds())
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[due])
		return err
	}); err != nil {
		return err
	}
	for _, q := range todo {
		if err := s.DB.InOrg(ctx, q.Org, func(tx pgx.Tx) error {
			_, err := delivery.HandOverDueTx(ctx, tx, q.Org, q.ID, wait)
			return err
		}); err != nil {
			s.Log.Warn("handing a conductor's question to the person failed", "question", q.ID, "error", err)
		}
	}
	return nil
}

// ObserveWaits reads what open waits' conditions on things outside dude
// are due to read — a pull request dude does not track, a URL — each with
// no transaction open, and stores each reading on its condition
// (delivery.ObserveWaits). Its own loop runs it, apart from Sweep: a slow
// read never holds the Runs; evaluateWaits reads what it stored.
func (s *Syncer) ObserveWaits(ctx context.Context) (int, error) {
	return delivery.ObserveWaits(ctx, s.DB, s.Forges)
}

// evaluateWaits evaluates conductors' open waits, nearest deadline first,
// each in its own organization's transaction (delivery.EvaluateWaitTx):
// one that holds, or whose deadline passed, records its reason to wake.
// One that does not is only read, so every open wait is taken up.
func (s *Syncer) evaluateWaits(ctx context.Context) error {
	type open struct{ ID, Org, TaskID string }
	var todo []open
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		// No limit: a task has at most one open wait.
		rows, err := tx.Query(ctx, `SELECT w.id, w.organization_id, w.task_id FROM `+openWaits+`
			ORDER BY w.deadline_at, w.id`)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[open])
		return err
	}); err != nil {
		return err
	}
	for _, o := range todo {
		if err := s.DB.InOrg(ctx, o.Org, func(tx pgx.Tx) error {
			_, err := delivery.EvaluateWaitTx(ctx, tx, o.Org, o.TaskID, o.ID)
			return err
		}); err != nil {
			s.Log.Warn("evaluating a conductor's wait failed", "wait", o.ID, "task", o.TaskID, "error", err)
		}
	}
	return nil
}

// handOverUnheard settles input left on conductors that ended some other
// way — failed mid-turn, or aborted — while a message was on its way to
// them: handed to the task's next conductor, or, for one a person
// aborted, failed saying so (delivery.HandOver).
func (s *Syncer) handOverUnheard(ctx context.Context) error {
	if err := s.handOverUnheardConductors(ctx); err != nil {
		return err
	}
	return s.handOverUnheardBrainstorms(ctx)
}

func (s *Syncer) handOverUnheardConductors(ctx context.Context) error {
	type ended struct{ ID, Org, ProjectID, TaskID, Status string }
	var todo []ended
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.organization_id, r.project_id, r.task_id, r.status::text
			FROM `+delivery.Unheard+` ORDER BY r.ended_at LIMIT 100`)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ended])
		return err
	}); err != nil {
		return err
	}
	for _, e := range todo {
		if err := s.DB.InOrg(ctx, e.Org, func(tx pgx.Tx) error {
			if err := delivery.LockChat(ctx, tx, e.TaskID); err != nil {
				return err
			}
			_, err := delivery.HandOver(ctx, tx, delivery.RunRef{Org: e.Org, ProjectID: e.ProjectID, TaskID: e.TaskID, RunID: e.ID},
				e.Status != statusAborted)
			return err
		}); err != nil {
			s.Log.Warn("handing a stopped conductor's messages on failed", "run", e.ID, "error", err)
		}
	}
	return nil
}

// handOverUnheardBrainstorms is handOverUnheard for sessions' agents that
// ended holding messages they never read: handed to the session's next.
func (s *Syncer) handOverUnheardBrainstorms(ctx context.Context) error {
	type ended struct{ ID, Org, SessionID, Status string }
	var todo []ended
	if err := s.DB.InSystem(ctx, "phase-sync", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.organization_id, r.session_id, r.status::text
			FROM `+delivery.UnheardBrainstorm+` ORDER BY r.ended_at LIMIT 100`)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ended])
		return err
	}); err != nil {
		return err
	}
	for _, e := range todo {
		if err := s.DB.InOrg(ctx, e.Org, func(tx pgx.Tx) error {
			if err := delivery.LockSession(ctx, tx, e.SessionID); err != nil {
				return err
			}
			_, err := delivery.SessionHandOver(ctx, tx, delivery.RunRef{Org: e.Org, SessionID: e.SessionID, RunID: e.ID})
			return err
		}); err != nil {
			s.Log.Warn("handing a stopped session agent's messages on failed", "run", e.ID, "error", err)
		}
	}
	return nil
}

// submit builds the Run's spec and hands it to lux. A Run whose image is
// a library image waits, still pending, until its image has the current
// dude layer, and fails before lux if it cannot have it.
func (s *Syncer) submit(ctx context.Context, r phaseRun) error {
	if err := s.childExecutionAllowed(ctx, r); err != nil {
		return err
	}
	if r.SourceKind == string(delivery.ChildParentTaskConductor) && delivery.Publishes[r.Phase] {
		// A writer child admitted before a pull request opened on the task
		// branch would publish to it unreviewed: it ends before it starts.
		var why string
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			var err error
			why, err = delivery.WriterChildRefusedTx(ctx, tx, r.TaskID)
			return err
		}); err != nil {
			return err
		}
		if why != "" {
			return s.fail(ctx, r, "cannot start: "+why)
		}
	}
	image, got, nested, err := s.image(ctx, r)
	var waiting images.Waiting
	var refused images.Refused
	switch {
	case errors.As(err, &waiting):
		return s.waitForImage(ctx, r, waiting)
	case errors.As(err, &refused):
		return s.fail(ctx, r, "cannot start: "+refused.Reason)
	case err != nil:
		return s.retryLater(ctx, r, err)
	}
	spec, sizes, sent, given, err := s.spec(ctx, r, nil, chosenImage{image, nested})
	machine := sizes.Now
	if passing(err) || forge.Transient(err) {
		return s.retryLater(ctx, r, err)
	}
	var noModel errNoModel
	if errors.As(err, &noModel) {
		return s.fail(ctx, r, string(noModel))
	}
	if err != nil {
		return s.fail(ctx, r, "cannot build the run: "+err.Error())
	}
	// The images the task's text shows, as spec numbered them: every
	// phase's prompt carries the task (delivery.PromptAttachments).
	images, reason, err := s.readAttachments(ctx, sent)
	if err != nil {
		return s.retryLater(ctx, r, err)
	}
	if reason != "" {
		return s.fail(ctx, r, "the task's "+strings.TrimPrefix(reason, "its "))
	}
	spec.Workload.Attachments = images
	if err := s.recordSending(ctx, r, given); err != nil {
		return s.retryLater(ctx, r, err)
	}
	// The dude Run id is the idempotency key: a submit that timed out and is
	// retried returns the lux Run the first one created.
	NamePool(ctx, s.Lux, machine)
	lr, err := s.Lux.Submit(ctx, spec, r.ID)
	// A refusal fails the Run, which was given nothing. A submit that may
	// yet be retried keeps the copy: lux may have started the Run anyway.
	failGiven := func(reason string) error {
		if ferr := s.forgetSubmitting(ctx, r); ferr != nil {
			s.Log.Warn("forgetting a refused submit's secret copy failed; the backstop deletes it", "run", r.ID, "error", ferr)
		}
		return s.fail(ctx, r, reason)
	}
	if reason := PoolGone(err, machine); reason != "" {
		return failGiven(reason)
	}
	if reason := attachmentsRefused(err); reason != "" {
		return failGiven("the task's prompt: " + reason)
	}
	if le, ok := lux.AsError(err); ok && !le.Retryable() {
		return failGiven(fmt.Sprintf("lux refused the run: %s", le.Message))
	}
	if err != nil {
		return s.retryLater(ctx, r, err)
	}
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// Guarded on still being pending: an abort that raced the submit wins,
		// and the sweep then cancels the lux Run it made.
		var pushBranch string
		var repos, pushes []string
		if spec.Git != nil {
			if spec.Git.Push != nil {
				pushBranch = spec.Git.Push.Branch
			}
			for _, repo := range spec.Git.Repositories {
				repos = append(repos, repo.Name)
				if repo.Push == nil || *repo.Push {
					pushes = append(pushes, repo.Name)
				}
			}
		}
		// machine, model_tier, effort, image and network: what it runs on,
		// the tier it requested and how hard it thinks, what it runs in and
		// what it may reach, recorded with the lux Run it runs as, so a later
		// edit or removal of the size or tier, a new version of the image or
		// a change of the egress lists leaves this Run's record — and its
		// resumes — alone.
		// can_run_containers: the sandbox of the lux Run lux returned (a
		// retried submit's is the first one's), which its resumes keep.
		tag, err := tx.Exec(ctx, `UPDATE runs SET lux_run_id = $2, lux_state = $3, next_attempt_at = NULL,
			harness = $4, model = $5, push_branch = NULLIF($6, ''), lux_repositories = $7, lux_pushes = $8,
			machine_usd_per_hour = COALESCE(machine_usd_per_hour, NULLIF($9::float8, 0)),
			machine = $10::jsonb, model_tier = NULLIF($11, ''), image = $12::jsonb, image_waiting_since = NULL, network = $13::jsonb,
			effort = NULLIF($14, ''), can_run_containers = $15,
			status = CASE WHEN status = 'pending' THEN 'scheduled'::run_status ELSE status END
			WHERE id = $1`, r.ID, lr.ID, lr.State, spec.Labels["dude.harness"], spec.Labels["dude.model"], pushBranch,
			db.NonNil(repos), db.NonNil(pushes), s.MachineUSDPerHour, machine, spec.Labels["dude.model_tier"], got, spec.Network,
			spec.Labels["dude.effort"], lr.NestedContainers(spec))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.recordGiven(ctx, tx, r, lr); err != nil {
			return err
		}
		return s.event(ctx, tx, r, "run.lease.acquired", ledger.ActorSystem, map[string]any{"luxRunId": lr.ID})
	})
}

// image is the image a Run starts in: the first library image its role,
// its project or its organization names, finished with the current dude
// layer (images.Choose: Waiting while it is not, Refused when it cannot
// be), else the project's typed image, else DUDE_AGENT_IMAGE; and whether
// a Run on it may start containers (images.Site.Containers).
func (s *Syncer) image(ctx context.Context, r phaseRun) (string, *images.RunImage, bool, error) {
	var ref string
	var got *images.RunImage
	var nested bool
	var outcome error
	err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		var site images.Site
		var projectModels, orgModels json.RawMessage
		// A session's agent has no project: its role's image, else its
		// organization's default base, else DUDE_AGENT_IMAGE.
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(p.runtime_image_id, ''), COALESCE(p.runtime_image, ''), COALESCE(o.default_image_id, ''),
				COALESCE(p.agent_models, '{}'::jsonb), o.default_agent_models
			FROM organizations o LEFT JOIN projects p ON p.id = $1 AND p.organization_id = o.id WHERE o.id = $2`, db.Nullable(r.ProjectID), r.Org).
			Scan(&site.RuntimeID, &site.RuntimeTyped, &site.DefaultID, &projectModels, &orgModels); err != nil {
			return fmt.Errorf("load the project's image: %w", err)
		}
		known, err := images.Known(ctx, tx)
		if err != nil {
			return err
		}
		site.Role = images.RoleImage(delivery.PromptRoleFor(r.Phase, r.Role), projectModels, orgModels, known)
		site.Fallback = s.Agent.DefaultImage
		ref, got, err = images.Choose(ctx, tx, site, s.Agent.Layer, r.ID, r.ImageBuildID)
		nested = site.Containers(got, s.Agent.NestedContainers)
		err, outcome = images.Settle(err)
		return err
	})
	if err == nil {
		err = outcome
	}
	return ref, got, nested, err
}

// chosenImage is the image a submit starts a Run on, and whether the Run
// may start containers in it.
type chosenImage struct {
	Ref    string
	Nested bool
}

// ImagePoll is how soon a Run (or a preview) waiting for its image looks
// again. The builder takes a Run's finish first; one takes about a minute.
const ImagePoll = 5 * time.Second

// waitForImage leaves a Run pending while the builder prepares its image,
// saying so in its chat the first time.
func (s *Syncer) waitForImage(ctx context.Context, r phaseRun, w images.Waiting) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE runs SET next_attempt_at = now() + make_interval(secs => $2) WHERE id = $1`,
			r.ID, ImagePoll.Seconds()); err != nil {
			return err
		}
		if !w.New {
			return nil
		}
		return s.event(ctx, tx, r, EvImagePreparing, ledger.ActorSystem, map[string]any{"buildId": w.Build})
	})
}

// EvImagePreparing: a Run waits for its image's dude layer (or its first
// version) before it goes to lux. Payload: {buildId}.
const EvImagePreparing = "run.image_preparing"

// spec gathers what the Run's lux spec is built from. It is the only
// source of what lux starts a Run with — its submit, and every resume's
// secrets — so each start carries fresh credentials: the forge token,
// the tools token, the registry login.
//
// stored is lux's copy of the Run's spec, for a resume (resumeInput): the
// image and its registry login are the ones it names, whatever the
// project names now. Nil for a submit, which passes the image it chose
// (Syncer.image).
//
// Also returns the size the Run's role resolves to now (nil: the
// organization has none), which submit records, and for a resume the size
// runs.machine records, read in the same transaction. And the
// task's images in the order the prompt numbers them, read in the same
// transaction as its text: submit sends exactly these. And the project
// secrets the spec declares (projectsecrets.go), with their values.
func (s *Syncer) spec(ctx context.Context, r phaseRun, stored *lux.StoredSpec, image chosenImage) (lux.Spec, runSizes, []delivery.SentAttachment, []lux.Secret, error) {
	if err := s.childExecutionAllowed(ctx, r); err != nil {
		return lux.Spec{}, runSizes{}, nil, nil, err
	}
	if r.brainstorm() {
		spec, sizes, err := s.brainstormSpec(ctx, r, stored, image)
		return spec, sizes, nil, nil, err
	}
	if r.SourceKind == string(delivery.ChildParentSession) {
		return s.sessionChildSpec(ctx, r, stored, image)
	}
	var in specInput
	var title, goal string
	var repos []delivery.Repository
	var taskBranch delivery.TaskBranch
	var adopted *delivery.AdoptedContext
	var decisions []delivery.Decision
	var criteria, projectModels, orgModels json.RawMessage
	var findings []delivery.Finding
	var lastFix []delivery.FixRange
	var writerChecks string
	var retestsAfresh bool
	var questions []delivery.EarlierQuestion
	var peopleFeedback []delivery.FeedbackItem
	var feedback []forge.ActionableFeedback
	var prompts delivery.Prompts
	var sizes delivery.Sizes
	var raised delivery.Raises
	var recorded *delivery.Machine
	var conductorIn delivery.PromptInput
	var briefing, conductorNote, restartNote, personNote, tierOverride, ranOn, conductorPrompt, orgName, coordination, projectFacts, replay string
	var projectSecrets []lux.Secret
	var tier delivery.Tier
	var noTier string
	var taskImages []delivery.SentAttachment
	settingsRole := delivery.PromptRoleFor(r.Phase, r.Role)
	var settings delivery.RoleSettings
	var orgEgress, projectEgress []string
	var egressMode string
	// A resumed Run's repositories as lux holds them, in submit's order
	// (forgeTokens).
	var firstRepo []string
	var reviewRange *delivery.ReviewRange
	var reviewRound int
	var decided []delivery.DecidedFinding
	var grants capabilities.Grants
	_ = json.Unmarshal(r.PRFeedback, &feedback)
	err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT w.title, w.goal, w.acceptance_criteria, p.agent_models, o.default_agent_models,
				COALESCE(r.prompt, ''), COALESCE(r.conductor_note, ''), COALESCE(r.restart_note, ''), COALESCE(r.person_note, ''), COALESCE(r.tier_override, ''),
				o.agent_egress, p.agent_egress, p.agent_egress_mode, o.name, r.review_range, COALESCE(r.review_round, 0)
			FROM tasks w JOIN projects p ON p.id = w.project_id JOIN organizations o ON o.id = p.organization_id
			JOIN runs r ON r.id = $2
			WHERE w.id = $1`, r.TaskID, r.ID).
			Scan(&title, &goal, &criteria, &projectModels, &orgModels, &briefing, &conductorNote, &restartNote, &personNote, &tierOverride,
				&orgEgress, &projectEgress, &egressMode, &orgName, &reviewRange, &reviewRound); err != nil {
			return fmt.Errorf("load task: %w", err)
		}
		var err error
		// The Run's capabilities, as the tool server resolves them from its
		// token: which tools its instructions name, and its harness's own.
		if grants, err = capabilities.Resolve(ctx, tx, capabilities.Agent{Role: r.Role, Org: r.Org, Project: r.ProjectID, Run: r.ID}); err != nil {
			return err
		}
		settings = delivery.ResolveRole(settingsRole, projectModels, orgModels)
		// A restart on another tier runs on it, whatever the role's says.
		if tierOverride != "" {
			settings.Tier = tierOverride
		}
		// The images the prompt numbers, as submit sends them.
		if taskImages, err = delivery.PromptAttachments(ctx, tx, r.ID); err != nil {
			return err
		}
		// A resume sends no prompt: lux keeps the submitted one.
		if r.conductor() && stored == nil {
			if conductorIn, err = s.talkerInput(ctx, tx, r, delivery.PromptImages(taskImages)); err != nil {
				return err
			}
			conductorPrompt = delivery.ConductorPrompt(briefing, conductorIn)
		}
		if stored != nil {
			// A resume goes on with what the Run was submitted with, whatever
			// its tier says now: lux keeps the spec's env, model and all.
			if err := tx.QueryRow(ctx, `SELECT COALESCE(model, ''), COALESCE(model_tier, ''), COALESCE(effort, ''), COALESCE(harness, ''), machine, lux_repositories FROM runs WHERE id = $1`, r.ID).
				Scan(&tier.Model, &tier.Name, &tier.Effort, &ranOn, &recorded, &firstRepo); err != nil {
				return fmt.Errorf("load run model: %w", err)
			}
			settings.Harness = submittedHarness(ranOn, settings.Harness)
		} else if tier, noTier, err = delivery.TierFor(ctx, tx, settingsRole, settings); err != nil || noTier != "" {
			return err
		}
		if sizes, err = delivery.LoadSizes(ctx, tx); err != nil {
			return err
		}
		if raised, err = delivery.LoadTaskRaises(ctx, tx, r.TaskID); err != nil {
			return fmt.Errorf("load the task's raised machines: %w", err)
		}
		if prompts, err = delivery.LoadPrompts(ctx, tx, r.ID, r.ProjectID, settingsRole); err != nil {
			return err
		}
		if repos, err = delivery.TaskRepositories(ctx, tx, r.TaskID); err != nil {
			return fmt.Errorf("load repositories: %w", err)
		}
		if taskBranch, err = delivery.TaskBranchTx(ctx, tx, r.TaskID, r.Attempt); err != nil {
			return err
		}
		if r.Phase == delivery.PhaseReview && taskBranch.Source != nil && stored == nil {
			if adopted, err = delivery.AdoptedContextTx(ctx, tx, r.TaskID, r.Attempt); err != nil {
				return err
			}
		}
		// The task's epic, on submit only: a resume sends no prompt.
		if stored == nil && !r.conductor() {
			// The project's pinned facts, beside the epic: every task's Run
			// has them. A session's agents are on no one project.
			if r.SessionID == "" {
				if projectFacts, err = delivery.ProjectFacts(ctx, tx, r.ProjectID); err != nil {
					return err
				}
			}
			if coordination, err = delivery.EpicBriefing(ctx, tx, r.Org, r.TaskID, r.ID, settingsRole); err != nil {
				return err
			}
			// A next round started fresh: its predecessor's conversation.
			var replays string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(continues_run_id, '') FROM runs WHERE id = $1 AND continues_how = 'replay'`, r.ID).
				Scan(&replays); err != nil && !db.IsNotFound(err) {
				return err
			}
			if replays != "" {
				if replay, err = delivery.Replay(ctx, tx, delivery.Talker{RunID: replays}); err != nil {
					return err
				}
			}
		}
		// The project's secrets this phase is given; a resume's, only the
		// names it was submitted with (lux ignores a name added since).
		if recipient := SecretRecipientFor(r.Phase, r.Role); recipient != "" && !r.talker() {
			var names []string
			if stored != nil {
				if err := tx.QueryRow(ctx, `SELECT project_secret_names FROM runs WHERE id = $1`, r.ID).Scan(&names); err != nil {
					return err
				}
			}
			if stored == nil || len(names) > 0 {
				if projectSecrets, err = loadProjectSecrets(ctx, tx, r.ProjectID, recipient, names); err != nil {
					return fmt.Errorf("load the project's secrets: %w", err)
				}
			}
			if gone := missingNames(names, projectSecrets); len(gone) > 0 {
				return errSecretsGone(gone)
			}
		}
		// What people decided on this task, across its Runs.
		decisions, err = delivery.PeopleDecisionsTx(ctx, tx, r.TaskID, "")
		if err != nil {
			return err
		}
		// The findings the workflow chose for this Run, exactly and in its
		// order: those a fix addresses (a fix for pull request feedback has
		// none, and must not take on findings a person chose to leave), or
		// those a re-review judges — which it answers by position.
		// A person's feedback it was given (runs.feedback_item_ids), in
		// their words as they read now: a restart has the same items.
		if peopleFeedback, err = delivery.RunFeedbackTx(ctx, tx, r.ID); err != nil {
			return err
		}
		// A preview item's picture is said attached only when it goes with
		// this prompt (PromptAttachments had room for it).
		delivery.MarkPictures(peopleFeedback, taskImages)
		// A tester is told what its attempt's writers checked, so it does
		// not rediscover failures already known or waived.
		if r.Phase == delivery.PhaseTest && stored == nil {
			if writerChecks, err = delivery.WriterChecksTx(ctx, tx, r.TaskID, r.Attempt); err != nil {
				return err
			}
			if retestsAfresh, err = delivery.RetestsAfreshTx(ctx, tx, r.ID); err != nil {
				return err
			}
		}
		// A review after a fix is told that fix's commits, to answer
		// caused_by_fix by.
		if r.Phase == delivery.PhaseReview && stored == nil {
			var parent string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_run_id, '') FROM runs WHERE id = $1`, r.ID).Scan(&parent); err != nil {
				return err
			}
			if lastFix, err = delivery.LastFixTx(ctx, tx, parent); err != nil {
				return err
			}
			// A later round's reviewer is told what earlier rounds
			// decided, so it does not raise those again.
			if reviewRound > 0 {
				if decided, err = delivery.DecidedFindingsTx(ctx, tx, r.TaskID, r.Attempt); err != nil {
					return err
				}
			}
		}
		// What earlier reviewers of its category asked: none for any Run
		// that is no review (EarlierQuestionsTx keys on the Run's phase).
		if stored == nil {
			if questions, err = delivery.EarlierQuestionsTx(ctx, tx, r.ID); err != nil {
				return err
			}
		}
		// A fix Run's checks' log tails, kept apart from pr_feedback
		// (runs.check_logs): read only on submit, for its init.
		if stored == nil && r.Phase == delivery.PhaseFix {
			var checkLogs map[string]string
			if err := tx.QueryRow(ctx, `SELECT check_logs FROM runs WHERE id = $1`, r.ID).Scan(&checkLogs); err != nil {
				return fmt.Errorf("load the check logs: %w", err)
			}
			feedback = delivery.WithCheckLogs(feedback, checkLogs)
		}
		findings, err = delivery.FindingsInOrderTx(ctx, tx, r.FindingIDs)
		return err
	})
	if err != nil {
		return lux.Spec{}, runSizes{}, nil, nil, err
	}
	if noTier != "" {
		return lux.Spec{}, runSizes{}, nil, nil, errNoModel(noTier)
	}
	role := delivery.RoleForPhase[r.Phase]
	if r.conductor() {
		role = delivery.RoleConductor
	}

	var ac []string
	_ = json.Unmarshal(criteria, &ac)

	var promptRepos []delivery.PromptRepo
	for _, repo := range repos {
		ref, readOnly := checkoutOf(r, repo, taskBranch)
		in.Repos = append(in.Repos, specRepo{Name: repo.Name, URL: repo.URL, Ref: ref, ReadOnly: readOnly,
			Setup: repo.SetupScript, Synced: syncedBranches(r, repo, taskBranch)})
		promptRepos = append(promptRepos, delivery.PromptRepo{Name: repo.Name, Path: RepoPath(repo.Name), ReadOnly: readOnly})
	}
	in.RunID, in.OrganizationID, in.TaskID, in.Phase, in.Role, in.Grants = r.ID, r.Org, r.TaskID, r.Phase, role, &grants
	if reviewRange != nil {
		in.ReviewOf = reviewRange.Of
	}
	in.Model, in.ModelTier, in.Effort, in.Options, in.Headers = tier.Model, tier.Name, tier.Effort, tier.Options, tier.Headers
	in.Harness = settings.HarnessName()
	s.logIgnoredOptions(r, in)
	in.Egress = RunEgress(orgEgress, projectEgress, egressMode)
	if m, ok := sizes.ForRole(settingsRole, raised, projectModels, orgModels); ok {
		in.Machine = &m
	}
	in.Image, in.NestedContainers = image.Ref, image.Nested
	if stored != nil {
		// lux keeps the rest of the stored spec, sandbox included: a
		// resume sends only its secrets, input and repositories.
		in.Image = stored.Image.Ref
	}
	if in.Registry, err = LoginFor(ctx, s.Registry, in.Image, stored); err != nil {
		return lux.Spec{}, runSizes{}, nil, nil, err
	}
	promptIn := delivery.PromptInput{
		Child: r.SourceKind != "",
		Title: title, Goal: goal, AcceptanceCriteria: ac, Category: r.Category,
		Findings: findings, PRFeedback: feedback, Feedback: peopleFeedback, BlockingSeverities: r.BlockingSeverities, Context: settings.Context,
		Repositories: promptRepos, Decisions: decisions, Tools: s.Agent.ToolsURL != "", CLI: s.Agent.ToolsURL != "" && s.Agent.ToolsService,
		OrgPrompt: prompts.Org, ProjectPrompt: prompts.Project, ProjectPromptMode: prompts.ProjectMode,
		Branch: runBranch(r), ConductorNote: conductorNote, RestartNote: restartNote, PersonNote: personNote, Images: delivery.PromptImages(taskImages),
		Coordination: coordination, ProjectFacts: projectFacts, Replay: replay, Bases: taskBranch.Bases, Adopted: adopted, LastFix: lastFix,
		WriterChecks: writerChecks, Questions: questions, RetestsAfresh: retestsAfresh, Round: reviewRound, Decided: decided,
		ReviewOnly: taskBranch.Source.ReviewOnly(),
	}
	if reviewRange != nil {
		promptIn.ReviewBase, promptIn.ReviewOf = reviewRange.Base, reviewRange.Of
	}
	if r.Phase == delivery.PhaseImplement && taskBranch.Source.Continues() {
		// An implementer on adopted work carries someone's work on.
		promptIn.Continues = taskBranch.Source
	}
	// What the branch started from: the first repository's, which is where
	// the task starts (a prompt names one base; several repositories each
	// have theirs, in the workspace note).
	if len(in.Repos) > 0 {
		promptIn.BaseRef = in.Repos[0].Ref
	}
	if stored == nil {
		// A resume sends no prompt: only a submit's says where it runs.
		promptIn.Machine = s.machineLine(ctx, in.Machine, sizes, orgName, promptIn.CLI && !promptIn.Child)
	}
	if stored == nil {
		// Pinned to the Run: lux keeps the submitted spec, and its init,
		// for every placement; a resume sends none.
		instructionsIn := promptIn
		if r.conductor() {
			instructionsIn = conductorIn
		}
		instructions := instructionsIn.InstructionsInput()
		instructions.Grants = &grants
		in.Instructions = delivery.Instructions(settingsRole, r.Category, instructions)
		in.NetworkContext = true
		// The failing checks' log files go in the init beside the
		// instruction file, in what room it leaves; the prompt names them.
		promptIn.PRFeedback, in.CheckLogs = checkLogsInit(workspaceDir, promptIn.PRFeedback, initRoom(s.Agent, in))
	}
	in.Prompt = delivery.Prompt(r.Phase, promptIn)
	if grants.Has(capabilities.BaseSync) && (r.Phase == delivery.PhaseImplement || r.Phase == delivery.PhaseFix || r.Phase == delivery.PhaseSimplify) {
		// A fresh writer's prompt carries what it claims, exactly; a
		// resume sends no prompt, so a request it has not heard goes as a
		// directive, delivered once it runs.
		var queued string
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			if stored != nil {
				return delivery.RouteBaseSyncTx(ctx, tx, r.ref())
			}
			var err error
			queued, err = delivery.ClaimBaseSyncPromptTx(ctx, tx, r.ref())
			if err == nil && s.BaseSyncClaim != nil {
				s.BaseSyncClaim(ctx, tx, r.ID)
			}
			return err
		}); err != nil {
			return lux.Spec{}, runSizes{}, nil, nil, err
		}
		if queued != "" {
			in.Prompt += "\n\n" + queued
		}
	}
	if r.conductor() {
		// The conductor's prompt, made in the transaction above, ends with
		// the machine's paragraph as a phase's does.
		in.Prompt = conductorPrompt
		if promptIn.Machine != "" {
			in.Prompt += "\n\n" + promptIn.Machine
		}
	}
	// Pushed only by a phase that publishes, or a conductor, which
	// publishes when it asks to. Even with nowhere to change
	// yet: a repository a person lets it change mid-Run arrives at a
	// resume, and lux pushes only to the branch the spec named at submit.
	if delivery.Publishes[r.Phase] || r.conductor() {
		in.PushBranch = runBranch(r)
	}
	// A forge that cannot be read now is asked again, not left out: a spec
	// without its token would clone nothing, and a resume without it is
	// refused by lux for good.
	gh, err := s.Forges.For(ctx, r.Org)
	if err != nil {
		return lux.Spec{}, runSizes{}, nil, nil, errForge{err}
	}
	if gh != nil {
		if in.ForgeToken, in.RepoTokens, err = forgeTokens(ctx, gh, in.Repos, firstRepo); err != nil {
			return lux.Spec{}, runSizes{}, nil, nil, forgeFailure(err)
		}
		if in.Bot, err = botOf(ctx, gh); err != nil {
			return lux.Spec{}, runSizes{}, nil, nil, forgeFailure(err)
		}
		if delivery.Publishes[r.Phase] {
			for _, repo := range repos {
				if repo.Access == "read" {
					continue
				}
				if err := gh.CheckPushAccess(ctx, repo.URL); err != nil {
					return lux.Spec{}, runSizes{}, nil, nil, fmt.Errorf("push preflight for %s: %w", repo.Name, err)
				}
			}
		}
	}
	if s.Agent.ToolsURL != "" {
		if in.ToolsToken, err = s.toolsToken(ctx, r); err != nil {
			return lux.Spec{}, runSizes{}, nil, nil, err
		}
	}
	spec, err := runSpec(s.Agent, in)
	if err != nil {
		return lux.Spec{}, runSizes{}, nil, nil, err
	}
	given := withProjectSecrets(&spec, projectSecrets)
	return spec, runSizes{Now: in.Machine, Recorded: recorded}, taskImages, given, nil
}

// checkoutOf is where a task's Run checks repo out, and whether read only:
// the commit the phase starts from; else, where the task took over a
// branch, that branch; else the default branch.
func checkoutOf(r phaseRun, repo delivery.Repository, tb delivery.TaskBranch) (ref string, readOnly bool) {
	ref = repo.DefaultBranch
	if tb.Bases[repo.Name] != "" {
		ref = tb.Branch
	}
	if base := r.BaseRefs[repo.Name]; base != "" {
		ref = base
	}
	// A conductor may change what the task may change: it commits in its
	// own checkout and publishes like a phase (edits.go).
	readOnly = repo.Access == "read"
	if r.conductor() && !readOnly && r.BaseRefs[repo.Name] != "" {
		// On the task branch by name, where lux's fast-forward sync can
		// move it: lux never switches a checkout's branch.
		ref = tb.Branch
	}
	return ref, readOnly
}

// talkerPrompt is a conductor's or session agent's prompt around a
// briefing: how it works (its role's prompts as recorded on the Run),
// its checkouts, its tools and notes. Its first prompt (spec), and the
// briefing again of one whose harness lost the conversation
// (sessionKept). images are those given with it, which the briefing's
// image references are numbered against; the rest read as unavailable.
func (s *Syncer) talkerPrompt(ctx context.Context, tx pgx.Tx, r phaseRun, briefing string, images []delivery.PromptImage) (string, error) {
	in, err := s.talkerInput(ctx, tx, r, images)
	if err != nil {
		return "", err
	}
	if r.brainstorm() {
		return delivery.BrainstormPrompt(briefing, in), nil
	}
	return delivery.ConductorPrompt(briefing, in), nil
}

// talkerInput is what a conductor's or session agent's prompt and
// instruction file are made from.
func (s *Syncer) talkerInput(ctx context.Context, tx pgx.Tx, r phaseRun, images []delivery.PromptImage) (delivery.PromptInput, error) {
	role := delivery.RoleConductor
	if r.brainstorm() {
		role = delivery.RoleBrainstorm
	}
	in := delivery.PromptInput{Tools: s.Agent.ToolsURL != "", Images: images}
	var models []json.RawMessage
	if r.brainstorm() {
		var orgModels json.RawMessage
		if err := tx.QueryRow(ctx, `SELECT o.default_agent_models FROM organizations o WHERE o.id = $1`, r.Org).Scan(&orgModels); err != nil {
			return in, fmt.Errorf("load the session's organization: %w", err)
		}
		var err error
		if in.Anywhere, err = s.brainstormAnywhere(ctx, tx, r.ID); err != nil {
			return in, err
		}
		models = []json.RawMessage{orgModels}
		repos, err := delivery.SessionRepositories(ctx, tx, r.SessionID)
		if err != nil {
			return in, err
		}
		for _, repo := range repos {
			in.Repositories = append(in.Repositories, delivery.PromptRepo{Name: repo.Key + "/" + repo.Name,
				Path: delivery.SessionRepoPath(repo.Key, repo.Name), ReadOnly: true})
		}
	} else {
		var criteria, projectModels, orgModels json.RawMessage
		if err := tx.QueryRow(ctx, `SELECT w.title, w.goal, w.acceptance_criteria, p.agent_models, o.default_agent_models
			FROM tasks w JOIN projects p ON p.id = w.project_id JOIN organizations o ON o.id = p.organization_id
			WHERE w.id = $1`, r.TaskID).Scan(&in.Title, &in.Goal, &criteria, &projectModels, &orgModels); err != nil {
			return in, fmt.Errorf("load task: %w", err)
		}
		_ = json.Unmarshal(criteria, &in.AcceptanceCriteria)
		models = []json.RawMessage{projectModels, orgModels}
		repos, err := delivery.TaskRepositories(ctx, tx, r.TaskID)
		if err != nil {
			return in, fmt.Errorf("load repositories: %w", err)
		}
		tb, err := delivery.TaskBranchTx(ctx, tx, r.TaskID, r.Attempt)
		if err != nil {
			return in, err
		}
		for i, repo := range repos {
			ref, readOnly := checkoutOf(r, repo, tb)
			if i == 0 {
				in.BaseRef = ref
			}
			in.Repositories = append(in.Repositories, delivery.PromptRepo{Name: repo.Name, Path: RepoPath(repo.Name), ReadOnly: readOnly})
		}
		in.CLI = in.Tools && s.Agent.ToolsService
		in.Branch, in.TaskBranch, in.Voice = runBranch(r), tb.Branch, tb.Voice
	}
	in.Context = delivery.ResolveRole(role, models...).Context
	// A session spans projects: its organisation's prompt alone.
	project := r.ProjectID
	if r.brainstorm() {
		project = ""
	}
	prompts, err := delivery.LoadPrompts(ctx, tx, r.ID, project, role)
	if err != nil {
		return in, err
	}
	in.OrgPrompt, in.ProjectPrompt, in.ProjectPromptMode = prompts.Org, prompts.Project, prompts.ProjectMode
	return in, nil
}

// toolsToken is the token for this start of the Run: the same however
// often the submit or resume is retried (lux keeps the first attempt's
// secrets), new for the next start. Storing its hash retires the last
// start's token.
func (s *Syncer) toolsToken(ctx context.Context, r phaseRun) (string, error) {
	var start int
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT tool_starts FROM runs WHERE id = $1`, r.ID).Scan(&start)
	}); err != nil {
		return "", err
	}
	token, hash := agenttools.RunToken(s.Agent.ToolsKey, r.ID, start)
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE runs SET mcp_token_hash = $2 WHERE id = $1`, r.ID, hash)
		return err
	}); err != nil {
		return "", err
	}
	return token, nil
}

// runBranch is where one phase Run's commits are pushed. Every Run has its
// own, because lux allows a Run's first push only to a branch that does not
// exist yet; dude then fast-forwards the task's branch to it.
func runBranch(r phaseRun) string {
	return fmt.Sprintf("dude/%s/run-%s", r.TaskID, r.ID)
}

// follow starts reading a Run's lux output, if nothing is reading it yet.
func (s *Syncer) follow(r phaseRun) {
	if r.LuxRunID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.following == nil {
		s.following = map[string]*follower{}
	}
	if _, ok := s.following[r.ID]; ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	mine := &follower{cancel: cancel, poke: make(chan struct{}, 1), done: make(chan struct{})}
	s.following[r.ID] = mine
	// The live diff is read for as long as the Run's output is followed; a
	// session's agent changes nothing, and has none.
	delay, every, slow := s.diffTimings()
	if !r.brainstorm() {
		go watchDiff(ctx, mine.poke, delay, every, slow, func(ctx context.Context, periodic bool) bool {
			changed, err := s.readDiff(ctx, r, periodic)
			if err != nil && ctx.Err() == nil {
				s.Log.Debug("reading the live diff failed", "run", r.ID, "error", err)
			}
			return changed
		})
	}
	go func() {
		defer func() {
			s.mu.Lock()
			// Only its own entry: a newer follower may have taken the slot
			// after this one was told to stop.
			if s.following[r.ID] == mine {
				delete(s.following, r.ID)
				delete(s.diffs, r.ID)
			}
			// Its late stamps too, once no newer follower may be keeping
			// some: every batch of this one's is committed or abandoned.
			// Those a follow-up is still owed for stay (forgetLate).
			if f, ok := s.following[r.ID]; !ok || f == mine {
				s.forgetLate(r.ID)
			}
			s.mu.Unlock()
			cancel()
			close(mine.done)
		}()
		err := s.followOutput(ctx, r)
		if err == nil || ctx.Err() != nil {
			return
		}
		// A Run lux lost fails here, or nothing would ever finish it: no
		// output will arrive, and following again would spin forever.
		if lux.IsNotFound(err) {
			if err := s.retryLater(context.Background(), r, err); err != nil {
				s.Log.Warn("failing a Run lux lost", "run", r.ID, "error", err)
			}
			return
		}
		s.Log.Warn("following lux output stopped", "run", r.ID, "error", err)
	}()
}

// Stop ends every follower; used on shutdown.
func (s *Syncer) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.following {
		f.cancel()
	}
}

// followOutput reads the lux Run's output from where it was last left and
// records it.
//
// Frames are applied in batches — whatever has arrived, up to a few hundred
// at a time — each batch in one transaction with the cursor that moves past
// it. An agent streams thousands of frames a turn, most of them fragments of
// words, and a transaction per frame would make the database the busiest
// thing in the system. Committing effects and cursor together is what lets a
// restart neither repeat nor skip anything.
func (s *Syncer) followOutput(ctx context.Context, r phaseRun) error {
	var cursor string
	var afterEvent int64
	t := &translator{run: r}
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `UPDATE runs SET child_output_generation=child_output_generation+1
			WHERE id=$1 AND source_kind IS NOT NULL AND NOT child_output_closed RETURNING child_output_generation`, r.ID).Scan(&t.childOutputGeneration); err != nil && !db.IsNotFound(err) {
			return err
		}
		var closed bool
		if err := tx.QueryRow(ctx, `SELECT child_output_closed FROM runs WHERE id=$1`, r.ID).Scan(&closed); err != nil {
			return err
		}
		if closed {
			return fmt.Errorf("child output is already collected")
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(lux_cursor, ''), lux_after_event FROM runs WHERE id = $1`, r.ID).
			Scan(&cursor, &afterEvent); err != nil {
			return err
		}
		return t.load(ctx, tx)
	}); err != nil {
		return err
	}
	s.timeResumesLater(r)

	frames := make(chan lux.Frame, 256)
	read := make(chan error, 1)
	go func() {
		read <- s.Lux.Output(ctx, r.LuxRunID, cursor, afterEvent, func(f lux.Frame) error {
			select {
			case frames <- f:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		close(frames)
	}()

	for {
		var f lux.Frame
		// An idle held for OpenCode 2's children ends the turn once the
		// agent has been quiet long enough, with nothing on the stream to
		// say so (oc2Settle): an empty batch then.
		var settle <-chan time.Time
		var timer *time.Timer
		if due, held := t.oc2SettleDue(s.clock()); held {
			timer = time.NewTimer(due + time.Second)
			settle = timer.C
		}
		stop := func() {
			if timer != nil {
				timer.Stop()
			}
		}
		select {
		case <-ctx.Done():
			stop()
			return ctx.Err()
		case <-settle:
			if err := s.applyBatch(ctx, t, nil); err != nil {
				t.rolledBack(s)
				return err
			}
			continue
		case next, ok := <-frames:
			stop()
			if !ok {
				return <-read
			}
			f = next
		}
		batch := []lux.Frame{f}
	more:
		for len(batch) < cap(frames) {
			select {
			case next, ok := <-frames:
				if !ok {
					break more
				}
				batch = append(batch, next)
			default:
				break more
			}
		}
		if err := s.applyBatch(ctx, t, batch); err != nil {
			t.rolledBack(s)
			return err
		}
		if resumes, late := t.committed(); resumes != nil {
			go s.resumeFollowUp(r, resumes, late...)
		}
	}
}

// applyBatch records a batch of the Run's frames in one transaction, with
// the cursor past them. Each Run's redactor is read once for the batch
// (ledger.Redactors), and never for a Run given no secret: nothing in a
// batch changes a Run's secret names or copy.
func (s *Syncer) applyBatch(ctx context.Context, t *translator, batch []lux.Frame) error {
	return s.DB.InOrg(ctx, t.run.Org, func(tx pgx.Tx) error {
		// Per transaction: an attempt run again reads afresh.
		redactors := ledger.Redactors{}
		if t.noSecrets {
			redactors.None(t.run.ID)
		}
		ctx := ledger.WithRedactors(ctx, redactors)
		// A later UPDATE of this Run rechecks its cross-Run foreign keys,
		// even when their values did not change. Take those KEY SHARE locks
		// before this Run: an owner's relay answer holds the conductor and
		// then inserts a directive referencing its writer. Taking the writer
		// first would deadlock with that answer. Order shared parents by id;
		// NO KEY UPDATE lifecycle writers remain compatible with these locks.
		if _, err := tx.Exec(ctx, `SELECT id FROM runs WHERE id IN (
			SELECT parent_run_id FROM runs WHERE id = $1
			UNION SELECT conductor_run_id FROM runs WHERE id = $1)
			AND id <> $1 ORDER BY id FOR KEY SHARE`, t.run.ID); err != nil {
			return err
		}
		// The Run's row before any directive: the order abort and the
		// Run's other ends take them in (FailUnreadTx), so a receipt in
		// this batch and an abort wait for each other, never deadlock.
		// save updates the row at the batch's end anyway.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, t.run.ID); err != nil {
			return err
		}
		if t.childOutputGeneration != 0 {
			var owns bool
			if err := tx.QueryRow(ctx, `SELECT child_output_generation=$2 AND NOT child_output_closed FROM runs WHERE id=$1`, t.run.ID, t.childOutputGeneration).Scan(&owns); err != nil {
				return err
			}
			if !owns {
				return fmt.Errorf("child output follower was superseded")
			}
		}
		var cursor string
		var afterEvent int64
		for _, f := range batch {
			if err := t.apply(ctx, tx, s, f); err != nil {
				return err
			}
			switch f.Kind {
			case "record":
				cursor = f.Cursor
			case "lux":
				afterEvent = max(afterEvent, f.EventID)
			}
		}
		if err := t.oc2Settle(ctx, tx, s); err != nil {
			return err
		}
		return t.save(ctx, tx, cursor, afterEvent)
	})
}

// finish collects what a phase produced once its agent finished its turn.
// Idempotent end to end: each piece is recorded before the next is asked
// for, so a restart resumes the sequence.
func (s *Syncer) finish(ctx context.Context, r phaseRun) (bool, error) {
	if r.SourceKind != "" {
		if err := s.childExecutionAllowed(ctx, r); err != nil {
			return false, err
		}
		if !delivery.Publishes[r.Phase] {
			if err := s.ask(ctx, r, s.Lux.Stop); err != nil {
				return true, err
			}
			s.unfollow(r.ID)
			return true, s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE runs SET status='completed', ended_at=now(), lux_stop_reason='complete', keep=false WHERE id=$1 AND status IN ('scheduled','starting','running') AND control <> 'abort'`, r.ID)
				return err
			})
		}
	}
	// Pushed when it names a branch and holds a repository it may push —
	// as lux was told, at submit or as a resume added one. Work on nothing
	// it may change publishes only what it wrote for people.
	pushes := r.PushBranch != "" && r.HoldsPushable
	if pushes {
		// Its pull request closed, maybe for a moment: pushed once it is
		// open again, never if the delivery ends (which aborts the Run).
		var held bool
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) (err error) {
			held, err = delivery.HoldsPushTx(ctx, tx, r.TaskID)
			return err
		}); err != nil || held {
			return err != nil, err
		}
	}
	// A gated phase's checks report is judged before its push is asked
	// for: nothing leaves the Run unverified. A Run lux reports over is
	// failed below, kept, as before; its report is judged when a person
	// resumes it and its turn ends again.
	if pushes && delivery.ChecksGated[r.Phase] && r.PushRequestID == "" && r.PushResult == nil && !lux.Terminal(r.LuxState) {
		// Judged against where each checkout started (taskBases): a turn
		// read before lux's git.checkout waits for it, as the push does,
		// rather than have a pre-existing failure refused for want of a
		// base. Past the base wait it is judged with what there is.
		if _, _, wait, err := s.awaitedBases(ctx, r); err != nil || wait {
			return err != nil, err
		}
		pass, acted, err := s.checksBeforePush(ctx, r)
		if err != nil || !pass {
			return acted, err
		}
	}
	if pushes && r.PushResult == nil {
		if r.PushRequestID == "" {
			// lux's git.checkout, which says where each checkout started,
			// trails the agent's records like any lifecycle event: a turn
			// read before it waits for it, and nothing is pushed without it.
			bases, missing, wait, err := s.awaitedBases(ctx, r)
			if err != nil {
				return true, err
			}
			if missing {
				if !wait {
					return true, s.failKept(ctx, r, errNoBase.Error())
				}
				return false, nil
			}
			r.BaseSHAs = bases
		}
		// Only a state lux has already reported as over rules the push out.
		// Anything else is asked of lux itself: its lifecycle events trail
		// the agent's own records by up to a second, so the state recorded
		// here can still say "scheduled" when the agent has already finished.
		if lux.Terminal(r.LuxState) {
			return true, s.failKept(ctx, r, "the agent's container stopped before its work was pushed")
		}
		if r.LuxState == "resuming" {
			// lux is moving it to another host (lux.Recorded): pushed once
			// it runs there, its checkout with it.
			return false, nil
		}
		if r.PushRequestID != "" {
			// Asked; the git.push event will arrive on the stream. Nothing to
			// do meanwhile, so the loop may rest.
			return false, nil
		}
		reqID := pushRequest(r)
		// Once GitHub has the per-Run branch it has every value in it.
		if ok, err := s.pushScanned(ctx, r); !ok {
			return true, err
		}
		creds, err := s.runCredentials(ctx, r.Org, r.ID)
		if forge.Refused(err) {
			return true, s.failKept(ctx, r, "GitHub would not give dude a token to push the agent's work: "+err.Error())
		}
		if err != nil {
			return true, s.retryLater(ctx, r, err)
		}
		if r.SourceKind != "" {
			if err := s.childExecutionAllowed(ctx, r); err != nil {
				return false, err
			}
		}
		if err := Push(ctx, s.Lux, s.Log, r.LuxRunID, reqID, creds); err != nil {
			if le, ok := lux.AsError(err); ok && le.Code == "not_running" {
				return true, s.failKept(ctx, r, "the agent's container stopped before its work was pushed: "+le.Message)
			}
			return true, s.retryLater(ctx, r, err)
		}
		return true, s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE runs SET push_request_id = $2 WHERE id = $1`, r.ID, reqID)
			return err
		})
	}

	heads := map[string]delivery.RunHead{}
	branch := ""
	if pushes {
		if delivery.ChecksGated[r.Phase] {
			if refused, err := s.unchangedPushRefused(ctx, r); refused || err != nil {
				return true, err
			}
		}
		var err error
		if heads, branch, err = s.publish(ctx, r); err != nil {
			// A forge that is down or rate-limiting will answer later; a
			// refusal (not a fast-forward, a bad push) will not.
			if forge.Transient(err) {
				return true, s.retryLater(ctx, r, err)
			}
			if errors.As(err, new(*keptOnRunBranch)) {
				return true, s.failKept(ctx, r, err.Error())
			}
			return true, s.fail(ctx, r, err.Error())
		}
	}
	if r.Phase == delivery.PhaseReview || r.Phase == delivery.PhaseTest {
		// A next round whose agent came back without its earlier rounds
		// judged with none of them: replaced, its report not taken.
		why, err := s.roundLost(ctx, r)
		if err != nil {
			return true, err
		}
		if why != "" {
			if replaced, err := s.replaceRound(ctx, r, why); replaced || err != nil {
				return true, err
			}
		}
		if err := s.reportFindings(ctx, r); err != nil {
			return true, err
		}
	}

	// Stopped rather than cancelled: its exit is collected as any stop's
	// is (artifacts, the final diff); RetireCompleted terminates it after.
	if err := s.ask(ctx, r, s.Lux.Stop); err != nil {
		return true, err
	}
	s.unfollow(r.ID)
	raw, _ := json.Marshal(heads)
	if len(heads) == 0 {
		branch = ""
	}
	held, err := s.resolutionsHeld(ctx, r, heads)
	if forge.Transient(err) {
		return true, s.retryLater(ctx, r, err)
	}
	// Any other refusal (a credential GitHub no longer takes) is publish's.
	if forge.Refused(err) {
		return true, s.fail(ctx, r, err.Error())
	}
	if err != nil {
		return true, err
	}
	completed := false
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if r.SourceKind != "" && len(heads) > 0 {
			held, err := s.recordChildHeads(ctx, tx, r, heads)
			if err != nil {
				return err
			}
			if held {
				return errRetry
			}
		}
		// A reviewer's or tester's lux Run is kept, stopped, for its next
		// round to take over (delivery.RoundContinues), until the keep
		// window ends or the task lets it go (ReleaseKeptTx).
		tag, err := tx.Exec(ctx, `UPDATE runs r SET status = 'completed', ended_at = now(), lux_stop_reason = $2,
			heads = $3::jsonb, branch = COALESCE(NULLIF($4, ''), branch),
			keep = `+keptForNextRound+`,
			kept_until = CASE WHEN `+keptForNextRound+` THEN now() + make_interval(secs => $5) END
			WHERE r.id = $1 AND r.status IN ('scheduled', 'starting', 'running')`,
			r.ID, "complete", raw, branch, s.KeepFor.Seconds())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		completed = true
		// A writer's own account of its work (delivery.WriterOutcome),
		// stored for whoever decides next.
		if delivery.Publishes[r.Phase] {
			reply, err := delivery.RunReplyTailTx(ctx, tx, r.ID, checksReplyMax)
			if err != nil {
				return err
			}
			outcome, note := delivery.WriterOutcome(reply)
			if _, err := tx.Exec(ctx, `UPDATE runs SET writer_outcome = $2, writer_outcome_note = $3 WHERE id = $1`,
				r.ID, outcome, db.Nullable(note)); err != nil {
				return err
			}
		}
		// Feedback it resolved holds only for a commit it published to the
		// pull request's branch.
		if err := delivery.SettleResolutionsTx(ctx, tx, r.Org, r.ID, held); err != nil {
			return err
		}
		if err := s.failUnread(ctx, tx, r, UnreadRunFinished); err != nil {
			return err
		}
		return s.event(ctx, tx, r, "run.completed", ledger.ActorSystem, map[string]any{"status": "completed"})
	}); err != nil {
		return true, err
	}
	if completed {
		// Ended: no follower will time a resume whose first output is in.
		s.timeResumesLater(r)
	}
	return true, nil
}

func (s *Syncer) recordChildHeads(ctx context.Context, tx pgx.Tx, r phaseRun, heads map[string]delivery.RunHead) (bool, error) {
	d, err := delivery.LoadDelivery(ctx, tx, r.TaskID)
	if err != nil {
		return false, err
	}
	if d == nil {
		return false, nil
	}
	attempt, err := delivery.EffectiveChildAttemptTx(ctx, tx, r.TaskID, d)
	if err != nil {
		return false, err
	}
	if !d.Live() || attempt != r.Attempt {
		return false, fmt.Errorf("child delivery attempt is no longer live")
	}
	held, err := delivery.StepHoldsForUpdate(ctx, tx, d.WorkflowID)
	if err != nil {
		return false, err
	}
	if held {
		return true, nil
	}
	next := map[string]string{}
	paths := []string{}
	for repo, head := range heads {
		next[repo] = head.SHA
		for _, path := range head.ChangedPaths {
			paths = append(paths, repo+"/"+path)
		}
	}
	slices.Sort(paths)
	rawHeads, _ := json.Marshal(next)
	rawPaths, _ := json.Marshal(paths)
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET state = jsonb_set(jsonb_set(state, '{heads}',
		COALESCE(state->'heads', '{}'::jsonb) || $2::jsonb), '{changedPaths}',
		(SELECT COALESCE(jsonb_agg(DISTINCT p ORDER BY p), '[]'::jsonb)
		 FROM jsonb_array_elements_text(COALESCE(state->'changedPaths', '[]'::jsonb) || $3::jsonb) p))
		WHERE id = $1`, d.WorkflowID, rawHeads, rawPaths)
	return false, err
}

// baseWait is how long after its turn ended a Run waits for lux to say
// where a checkout it pushes started. lux flushes lifecycle events on a
// timer and they trail the agent's records by about a second; two minutes
// covers a lux restart or a stalled event stream, and is short enough that
// a lux that lost the event fails the Run while its container is still
// worth resuming.
const baseWait = 2 * time.Minute

// checkoutBases reads r's recorded bases afresh: the follower may have
// recorded git.checkout since the sweep read the Run. missing: a
// repository the Run pushes has no base yet; over: its turn ended longer
// than the base wait ago.
func (s *Syncer) checkoutBases(ctx context.Context, r phaseRun) (bases map[string]string, missing, over bool, err error) {
	err = s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT r.base_shas, `+baseMissing+`,
				COALESCE(r.turn_done_at <= now() - make_interval(secs => $2), false)
			FROM runs r WHERE r.id = $1`, r.ID, s.baseWait().Seconds()).Scan(&bases, &missing, &over)
	})
	return bases, missing, over, err
}

// awaitedBases is checkoutBases with whether r waits for them: a base is
// missing, its base wait is not over, and lux has not reported r over.
func (s *Syncer) awaitedBases(ctx context.Context, r phaseRun) (bases map[string]string, missing, wait bool, err error) {
	bases, missing, over, err := s.checkoutBases(ctx, r)
	return bases, missing, missing && !over && !lux.Terminal(r.LuxState), err
}

func (s *Syncer) baseWait() time.Duration {
	if s.BaseWait == 0 {
		return baseWait
	}
	return s.BaseWait
}

// resolutionsHeld weighs the feedback r resolved with a commit against
// what it published (delivery.ResolutionHolds), through GitHub's compare,
// before the Run is recorded completed: item → whether its commit holds.
func (s *Syncer) resolutionsHeld(ctx context.Context, r phaseRun, heads map[string]delivery.RunHead) (map[string]bool, error) {
	var pending []delivery.PendingResolution
	var repos []delivery.Repository
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) (err error) {
		if pending, err = delivery.PendingResolutionsTx(ctx, tx, r.ID); err != nil || len(pending) == 0 {
			return err
		}
		repos, err = delivery.TaskRepositories(ctx, tx, r.TaskID)
		return err
	}); err != nil || len(pending) == 0 {
		return nil, err
	}
	slugs := map[string]string{}
	for _, repo := range repos {
		slugs[repo.Name] = forge.SlugFromURL(repo.URL)
	}
	var gh *forge.GitHub
	if s.Forges != nil {
		var err error
		if gh, err = s.Forges.For(ctx, r.Org); err != nil {
			return nil, err
		}
	}
	var cmp delivery.Comparer
	if gh != nil {
		type comparison struct{ repo, base, head string }
		type answer struct{ ahead, behind int }
		seen := map[comparison]answer{}
		cmp = func(ctx context.Context, repo, base, head string) (int, int, error) {
			key := comparison{repo, base, head}
			if a, ok := seen[key]; ok {
				return a.ahead, a.behind, nil
			}
			c, err := gh.Compare(ctx, slugs[repo], base, head)
			var fe *forge.Error
			if errors.As(err, &fe) && (fe.Status == 404 || fe.Status == 422) {
				// GitHub not having the commit (404), or refusing to
				// compare it (422), is a commit never published there.
				return 0, 1, nil
			}
			if err != nil {
				return 0, 0, err
			}
			seen[key] = answer{c.AheadBy, c.BehindBy}
			return c.AheadBy, c.BehindBy, nil
		}
	}
	held := map[string]bool{}
	for _, p := range pending {
		ok, err := delivery.ResolutionHolds(ctx, cmp, p.Repo, lookupBase(r.BaseSHAs, repos, p.Repo), heads[p.Repo].SHA, p.Commit)
		if err != nil {
			return nil, err
		}
		held[p.ID] = ok
	}
	return held, nil
}

// lookupBase is where repository name's checkout started, as lux reported
// it under the repository's spec name.
func lookupBase(bases map[string]string, repos []delivery.Repository, name string) string {
	if b := bases[name]; b != "" {
		return b
	}
	for spec, repo := range repositoriesBySpecName(repos) {
		if repo.Name == name {
			return bases[spec]
		}
	}
	return ""
}

// publish moves the Run's branch in each repository this Run changed to
// what it pushed, and works out what changed there. Returns runs.heads:
// per repository changed, its new commit and changed paths; and the
// branch moved: the task branch as its delivery keeps it (an adopted
// source's head branch, or BranchFor's). Fixes reach the delivery's open
// pull requests directly: a writer's admission is what holds a push to
// the review after it.
//
// A fast-forward, never a force: if someone else moved a branch the update
// is refused and the phase fails loudly rather than overwriting their work.
// Repositories that did not move are left alone — no branch, no PR — and a
// read-only one is never pushed at all (lux reports it "skipped").
func (s *Syncer) publish(ctx context.Context, r phaseRun) (map[string]delivery.RunHead, string, error) {
	if r.talker() {
		// Read-only: its spec names no push branch, and nothing it holds
		// may move the task's branch.
		return nil, "", fmt.Errorf("a %s does not publish", r.Role)
	}
	var push struct {
		Results []struct {
			Repo, Branch, Commit, Status, Error string
		} `json:"results"`
	}
	if err := json.Unmarshal(r.PushResult, &push); err != nil {
		return nil, "", fmt.Errorf("lux's push result is unreadable: %w", err)
	}
	var repos []delivery.Repository
	var branch string
	var bases map[string]string
	// The Run is kept for its next round once it completes (finish's keep):
	// its per-Run branch is kept with it.
	var keepBranch bool
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) (err error) {
		if repos, err = delivery.TaskRepositories(ctx, tx, r.TaskID); err != nil {
			return err
		}
		tb, err := delivery.TaskBranchTx(ctx, tx, r.TaskID, r.Attempt)
		if err != nil {
			return err
		}
		branch, bases = tb.Branch, tb.Bases
		return tx.QueryRow(ctx, `SELECT `+keptForNextRound+` FROM runs r WHERE r.id = $1`, r.ID).Scan(&keepBranch)
	}); err != nil {
		return nil, "", err
	}
	byName := repositoriesBySpecName(repos)

	heads := map[string]delivery.RunHead{}
	var gh *forge.GitHub
	for _, res := range push.Results {
		if r.SourceKind != "" {
			if err := s.childExecutionAllowed(ctx, r); err != nil {
				return nil, "", err
			}
		}
		repo, known := byName[res.Repo]
		switch {
		case res.Status == "skipped" || known && repo.Access == "read":
			continue // cloned for reading; nothing to publish
		case !known:
			return nil, "", fmt.Errorf("lux pushed %s, which this task does not name", res.Repo)
		case res.Status != "pushed" && res.Status != "up-to-date":
			guidance := ""
			message := strings.ToLower(res.Error)
			if strings.Contains(message, "refusing to allow a personal access token to create or update workflow") && strings.Contains(message, "scope") {
				guidance = "; workflow-file pushes require Workflows: Read and write on a fine-grained PAT, or the workflow scope on a classic PAT; ordinary push preflight does not establish this permission"
			}
			return nil, "", fmt.Errorf("push %s %s: %s%s", repo.Name, res.Status, res.Error, guidance)
		}
		if res.Commit == "" {
			continue // nothing committed there
		}
		// What the checkout started from, as lux reported it: what the
		// change is measured against.
		base := r.BaseSHAs[res.Repo]
		if base == "" {
			return nil, "", fmt.Errorf("lux never reported where %s's checkout started", repo.Name)
		}
		if res.Commit == base {
			continue // nothing committed there
		}
		if gh == nil {
			var err error
			if gh, err = s.Forges.For(ctx, r.Org); err != nil {
				return nil, "", err
			}
			if gh == nil {
				return nil, "", fmt.Errorf("no forge credential to publish with")
			}
		}
		slug := forge.SlugFromURL(repo.URL)
		if slug == "" {
			return nil, "", fmt.Errorf("no forge to publish %s to", repo.URL)
		}
		baseBranch := bases[repo.Name]
		if baseBranch == "" {
			baseBranch = repo.DefaultBranch
		}
		// Counted from GitHub's compares alone (accountPublish).
		cmp, err := gh.Compare(ctx, slug, base, res.Commit)
		if err != nil {
			return nil, "", fmt.Errorf("comparing %s's push with where it started: %w", repo.Name, err)
		}
		acc, err := accountPublish(ctx, gh, slug, baseBranch, base, res.Commit, cmp)
		if err != nil {
			return nil, "", fmt.Errorf("publication accounting unavailable for %s: %w", repo.Name, err)
		}
		if acc.Full != "" {
			s.Log.Info("a phase's publish is counted in full", "run", r.ID, "repo", repo.Name, "why", acc.Full)
		}
		attempted := func() (bool, error) { return s.mergeAttempted(ctx, r, repo.Name, res.Commit) }
		adv, err := advance.Branch(ctx, gh, slug, branch, baseBranch, base, res.Commit, attempted, func() error {
			if r.SourceKind != "" {
				if err := s.childExecutionAllowed(ctx, r); err != nil {
					return err
				}
			}
			return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
				return s.event(ctx, tx, r, delivery.EvGitMergeAttempted, ledger.ActorAgent,
					map[string]any{"repo": repo.Name, "commit": res.Commit})
			})
		})
		if err != nil {
			err = fmt.Errorf("move %s in %s to %s: %w", branch, repo.Name, short(res.Commit), err)
			if advance.NotFastForward(err) {
				// Someone else pushed to the pull request's branch: what the
				// Run made stays on its own branch, kept with the Run.
				err = &keptOnRunBranch{err: err, branch: res.Branch}
			}
			return nil, "", err
		}
		// Best effort: a leftover per-Run branch is clutter, not a fault. One
		// kept for the writer's next round stays: its next push's lease is
		// what it pushed there (releaseBranch deletes it later).
		if !keepBranch {
			_ = gh.DeleteBranch(ctx, slug, res.Branch)
		}
		// The head is the branch's (a merge, when the base was merged in
		// under the Run); the change is the Run's own, base...commit.
		heads[repo.Name] = delivery.RunHead{SHA: adv.Head, ChangedPaths: db.NonNil(acc.Paths), Base: base}
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			if r.Phase == delivery.PhaseFix {
				if err := keepFixHunks(ctx, tx, r.ID, repo.Name, cmp, acc); err != nil {
					return err
				}
			}
			// A pull request open on this branch now has this head. What is
			// on record about it — its checks, and when its head was first
			// seen — was about the one before: its CI is yet to run on this.
			if _, err := tx.Exec(ctx, `UPDATE pull_requests SET head_sha = $3, head_seen_at = now(), checks_pending_since = NULL,
				checks = CASE WHEN had_ci THEN 'pending' ELSE 'unknown' END::check_state, updated_at = now()
				WHERE task_id = $1 AND repository_id = $2 AND head_branch = $4 AND state IN ('open', 'draft')
				  AND head_sha IS DISTINCT FROM $3`, r.TaskID, repo.ID, adv.Head, branch); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE runs SET files_changed_at = now() WHERE id = $1`, r.ID); err != nil {
				return err
			}
			// Once per head: a finish retried after a back-off publishes again.
			var said bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE run_id = $1 AND event_type = $2
				AND payload->>'repo' = $3 AND payload->>'headSha' = $4)`,
				r.ID, delivery.EvGitCommitCreated, repo.Name, adv.Head).Scan(&said); err != nil || said {
				return err
			}
			return s.event(ctx, tx, r, delivery.EvGitCommitCreated, ledger.ActorAgent,
				adv.Payload(map[string]any{"repo": repo.Name, "baseSha": base, "branch": branch, "changedPaths": acc.Paths}))
		}); err != nil {
			return nil, "", err
		}
	}
	return heads, branch, nil
}

// keepFixHunks keeps what a fix Run changed in repo, as the compares its
// publish made showed it (runs.fix_hunks; delivery.SummarizeFix), with no
// compare of its own. Each publish of the Run compares from where its
// checkout started (runs.base_shas, which a resume of the same Run keeps),
// so the latest replaces the one before: it is the Run's whole change,
// base..its final head. A count made in full (accountPublish: a compare
// refused, or what the base brought in not known) is a change not known:
// the repository's entry goes, and the facts read from it are unknown. A
// file counted as T...head shows it (acc.OwnApprox) holds the task's whole
// change to it, not only the fix's: it is kept Unknown, with no ranges.
func keepFixHunks(ctx context.Context, tx pgx.Tx, runID, repo string, task forge.Comparison, acc accounting) error {
	var raw []byte
	switch {
	case task.Truncated():
		raw, _ = json.Marshal(delivery.RepoHunks{Truncated: true, Files: []delivery.HunkFile{}})
	case acc.Full == "":
		kept := delivery.SummarizeFix(acc.Own, false)
		for i, f := range kept.Files {
			if acc.OwnApprox[f.File] {
				kept.Files[i] = delivery.HunkFile{File: f.File, New: [][2]int{}, Add: f.Add, Del: f.Del, Test: f.Test, Unknown: true}
			}
		}
		raw, _ = json.Marshal(kept)
	}
	if raw == nil {
		_, err := tx.Exec(ctx, `UPDATE runs SET fix_hunks = NULLIF(fix_hunks - $2::text, '{}'::jsonb) WHERE id = $1`, runID, repo)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE runs SET fix_hunks = COALESCE(fix_hunks, '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb)
		WHERE id = $1`, runID, repo, raw)
	return err
}

// keptOnRunBranch is a direct delivery's publish refused as no
// fast-forward (a person pushed to the pull request meanwhile): the Run
// fails kept (failKept), its per-Run branch with it until kept_until.
type keptOnRunBranch struct {
	err    error
	branch string
}

func (e *keptOnRunBranch) Error() string {
	return e.err.Error() + "; its commits are kept on " + e.branch
}

func (e *keptOnRunBranch) Unwrap() error { return e.err }

// mergeAttempted says whether the Run recorded, before a POST /merges,
// asking GitHub to merge commit into repo's task branch: only then is a
// merge of commit found on the branch the Run's own.
func (s *Syncer) mergeAttempted(ctx context.Context, r phaseRun, repo, commit string) (bool, error) {
	if s.MergeAttemptLookup != nil {
		s.MergeAttemptLookup()
	}
	var attempted bool
	err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE run_id = $1 AND event_type = $2
			AND payload->>'repo' = $3 AND payload->>'commit' = $4)`, r.ID, delivery.EvGitMergeAttempted, repo, commit).Scan(&attempted)
	})
	return attempted, err
}

// reportFindings parses what a reviewer said and records it as findings.
// Replaces what an earlier report of the same Run recorded, so a retry does
// not double a review's findings.
func (s *Syncer) reportFindings(ctx context.Context, r phaseRun) error {
	var reply string
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) (err error) {
		reply, err = delivery.RunReplyTx(ctx, tx, r.ID)
		return err
	}); err != nil {
		return err
	}
	return RecordFindings(ctx, s.DB, r.Org, r.ID, delivery.ParseFindings(reply),
		judged(r.FindingIDs, delivery.ParseVerdicts(reply)), delivery.ParseQuestions(reply))
}

// judged maps a re-review's verdicts, given by position, to the findings it
// was shown.
func judged(shown []string, verdicts map[int]bool) map[string]bool {
	out := map[string]bool{}
	for i, fixed := range verdicts {
		if i < len(shown) {
			out[shown[i]] = fixed
		}
	}
	return out
}

// pushRequest names the push a Run's finish asks lux for: one per time it
// was taken up, so a push its last turn asked for, read late, is never
// taken for this one's.
func pushRequest(r phaseRun) string {
	if r.Finishes == 0 {
		return "push-" + r.ID
	}
	return fmt.Sprintf("push-%s-%d", r.ID, r.Finishes)
}

// end settles the lux Run of a failed or aborted Run. One worth resuming
// (runs.keep) is stopped and kept until kept_until, its workspace and the
// agent's conversation with it; then, or straight away for any other, it is
// cancelled. A succeeded lux Run is kept as a stopped one is: lux resumes
// it (a lux from before refuses, and the resume fails it). A conductor or
// session agent is not kept, the next message starts another — but for a
// conductor a person's Stop of its task aborted, which a resume of the
// task goes on with.
func (s *Syncer) end(ctx context.Context, r phaseRun) error {
	s.unfollow(r.ID)
	var err error
	worthKeeping := !r.talker() || r.conductor() && r.Status == statusAborted
	if r.Keep && !r.KeepExpired && worthKeeping && r.LuxRunID != "" && !lux.Terminated(r.LuxState) {
		err = s.keep(ctx, r)
	} else {
		// Not worth keeping, its time is up, or lux has nothing left to resume.
		err = s.cancel(ctx, r)
	}
	if err != nil {
		return err
	}
	// Ended: no follower will time a resume whose first output is in.
	s.timeResumesLater(r)
	return nil
}

// keep stops a failed or aborted Run's lux Run and keeps it.
func (s *Syncer) keep(ctx context.Context, r phaseRun) error {
	if err := s.ask(ctx, r, s.Lux.Stop); err != nil {
		return err
	}
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// Only one still stopped: a person may have taken it back up meanwhile.
		_, err := tx.Exec(ctx, `UPDATE runs SET lux_stop_reason = 'kept', control = 'none',
			kept_until = COALESCE(kept_until, now() + make_interval(secs => $2))
			WHERE id = $1 AND status IN ('aborted', 'failed') AND keep`, r.ID, s.KeepFor.Seconds())
		return err
	})
}

// cancel ends the lux Run of a failed or aborted Run: every one lux has not
// ended for good, since lux keeps a stopped, failed, lost or succeeded Run
// to resume, and its storage with it, until it is terminated.
func (s *Syncer) cancel(ctx context.Context, r phaseRun) error {
	if r.LuxRunID != "" && !lux.Terminated(r.LuxState) {
		if err := s.askControl(ctx, r, s.Lux.Cancel); err != nil {
			return err
		}
	}
	var branch string
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT CASE WHEN `+keptBranch+` THEN r.push_branch ELSE '' END FROM runs r WHERE r.id = $1`, r.ID).Scan(&branch)
	}); err != nil {
		return err
	}
	if branch != "" {
		s.releaseBranch(ctx, r.Org, r.TaskID, branch)
	}
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// No lux Run, nothing cancelled: a resumed Run starts without a stop reason.
		_, err := tx.Exec(ctx, `UPDATE runs SET lux_stop_reason = CASE WHEN lux_run_id IS NULL THEN lux_stop_reason ELSE 'cancel' END,
			control = 'none', kept_until = NULL
			WHERE id = $1 AND status IN ('aborted', 'failed')`, r.ID)
		return err
	})
}

// retireBatch bounds how many completed Runs one pass terminates in lux.
const retireBatch = 100

// RetireCompleted terminates the lux Run of every completed phase Run,
// conductor and session agent: nothing in dude resumes one (only a failed
// or aborted Run is kept, and a conductor's or session's next message
// starts another), and lux keeps a stopped or succeeded Run, and its
// storage, for 90 days. finish stops it so its exit is collected; it is
// terminated once the artifacts sweep has collected that exit
// (artifacts_due_at cleared). Its own loop, apart from Sweep: a slow lux
// holds this one, never the live Runs. Returns how many it retired.
func (s *Syncer) RetireCompleted(ctx context.Context) (int, error) {
	type done struct {
		ID, Org, LuxRunID string
		// A writer kept for a next round left its per-Run branch (publish).
		TaskID, KeptBranch string
	}
	var todo []done
	if err := s.DB.InSystem(ctx, "lux-retire", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.organization_id, r.lux_run_id, COALESCE(r.task_id, ''),
				CASE WHEN `+keptBranch+` THEN r.push_branch ELSE '' END FROM runs r
			WHERE `+retirable+` AND `+sweptRuns+` ORDER BY r.ended_at LIMIT $1`, retireBatch)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[done])
		return err
	}); err != nil {
		return 0, err
	}
	// 8 at a time; the first retryable error (lux unhealthy) dispatches no
	// more, so an outage costs a few calls per pass, not retireBatch.
	errs := make([]error, len(todo))
	var retired atomic.Int64
	var halted atomic.Bool
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, d := range todo {
		slots <- struct{}{}
		if halted.Load() {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			err := s.Lux.Cancel(ctx, d.LuxRunID)
			if le, ok := lux.AsError(err); err != nil && (!ok || le.Retryable()) {
				halted.Store(true)
				errs[i] = err
				return
			}
			// A refusal (unknown, already terminated) is as good as done.
			if d.KeptBranch != "" {
				s.releaseBranch(ctx, d.Org, d.TaskID, d.KeptBranch)
			}
			errs[i] = s.DB.InOrg(ctx, d.Org, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE runs r SET lux_stop_reason = 'cancel' WHERE r.id = $1 AND `+retirable, d.ID)
				return err
			})
			if errs[i] == nil {
				retired.Add(1)
			}
		})
	}
	wg.Wait()
	if !halted.Load() {
		errs = append(errs, s.releaseRecoveredBranches(ctx))
	}
	return int(retired.Load()), errors.Join(errs...)
}

// releaseRecoveredBranches deletes the branches recover_run pushed to
// (dude/<task>/recovered-…) once their task has ended for good, as the
// task's per-Run branches are: by releaseBranch, here with them. A task a
// person stopped for a pick-up keeps them. Marked released whatever GitHub
// answered, as releaseBranch is best effort.
func (s *Syncer) releaseRecoveredBranches(ctx context.Context) error {
	type recovered struct{ ID, Org, TaskID, Branch string }
	var todo []recovered
	if err := s.DB.InSystem(ctx, "recovered-branches", func(tx pgx.Tx) error {
		// A stopped task's are left out here, not skipped after: however
		// many it has, they never fill the batch.
		rows, err := tx.Query(ctx, `SELECT c.id, c.organization_id, c.task_id, c.branch FROM run_recoveries c JOIN tasks t ON t.id = c.task_id
			WHERE c.ended_at IS NOT NULL AND c.branch_released_at IS NULL AND t.status IN ('done', 'failed', 'aborted')
			  AND NOT `+delivery.HaltedSQL("c.task_id")+`
			ORDER BY c.ended_at LIMIT $1`, retireBatch)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, pgx.RowToStructByPos[recovered])
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, c := range todo {
		s.releaseBranch(ctx, c.Org, c.TaskID, c.Branch)
		errs = append(errs, s.DB.InOrg(ctx, c.Org, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE run_recoveries SET branch_released_at = now() WHERE id = $1`, c.ID)
			return err
		}))
	}
	return errors.Join(errs...)
}

// retirable (SQL, over runs r): a completed Run whose lux Run dude has not
// terminated, its last exit collected. Served by runs_retirable_idx (092).
// 'cancel' is the lux_stop_reason recorded once dude has terminated a Run.
const retirable = `(r.status = 'completed' AND r.lux_run_id IS NOT NULL AND r.lux_stop_reason IS DISTINCT FROM 'cancel'
	AND r.artifacts_due_at IS NULL AND NOT (r.keep AND COALESCE(r.kept_until > now(), false)))`

// keptBranch (SQL, over runs r): a writer whose per-Run branch publish
// left for its next round: one finish kept (kept_until set, released or
// not), or a continuation, which pushes to its predecessor's; and any
// writer that failed or was aborted, since publish may have skipped the
// delete for a finish that then failed (another repository's advance, a
// refused resolution).
const keptBranch = `(r.phase IN ('implement', 'fix') AND COALESCE(r.push_branch, '') <> ''
	AND (r.kept_until IS NOT NULL OR r.continues_how IS NOT DISTINCT FROM 'resume' OR r.status IN ('failed', 'aborted')))`

// releaseBranch deletes a released writer's per-Run branch from each
// repository the task may change. Best effort, as publish's delete: one
// GitHub refuses or no longer has is clutter at worst.
func (s *Syncer) releaseBranch(ctx context.Context, org, taskID, branch string) {
	if s.Forges == nil || taskID == "" {
		return
	}
	gh, err := s.Forges.For(ctx, org)
	if err != nil || gh == nil {
		return
	}
	var repos []delivery.Repository
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
		repos, err = delivery.TaskRepositories(ctx, tx, taskID)
		return err
	}); err != nil {
		return
	}
	for _, repo := range repos {
		if slug := forge.SlugFromURL(repo.URL); slug != "" && repo.Access != "read" {
			_ = gh.DeleteBranch(ctx, slug, branch)
		}
	}
}

// keptForNextRound (SQL, over runs r): a completed reviewer, tester,
// implementer or fixer, outside an integration, of a task whose delivery
// policy goes on from the previous round (delivery.RoundContinues;
// resumeRounds, the project's over its organization's over the factory's).
// A writer's per-Run branch is kept with it: lux's push lease is that
// branch's last push (publish, releaseBranch).
var keptForNextRound = `(r.phase IN ('review', 'test', 'implement', 'fix') AND r.source_kind IS NULL AND r.lux_run_id IS NOT NULL
	AND NOT (r.pr_feedback @> '[{"source":"integration"}]')
	AND COALESCE((SELECT (p.delivery_policy->>'resumeRounds')::boolean FROM projects p WHERE p.id = r.project_id),
		(SELECT (o.delivery_policy->>'resumeRounds')::boolean FROM organizations o WHERE o.id = r.organization_id), ` +
	fmt.Sprint(delivery.DefaultPolicy().ResumeRounds) + `))`

// pause stops the lux Run, keeping its state. Graceful and hard are the same
// here: lux asks the agent to end its turn cleanly before the container stops.
func (s *Syncer) pause(ctx context.Context, r phaseRun) error {
	// The reason is recorded before lux is asked, so the "stopped" it reports
	// is known to be dude's doing and not read as the agent dying.
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE runs SET lux_stop_reason = $2 WHERE id = $1`, r.ID, stopPause)
		return err
	}); err != nil {
		return err
	}
	if err := s.ask(ctx, r, s.Lux.Stop); err != nil {
		return err
	}
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// A turn retry pending is over with the turn: the count starts
		// again after the resume (ConductorRetrying reads it). A park
		// held for news is over with the wait (newsHeld).
		tag, err := tx.Exec(ctx, `UPDATE runs SET status = 'paused', control = 'none', control_requested_at = NULL,
			harness_state = harness_state - 'turnRetries', news_hold_at = NULL
			WHERE id = $1 AND status IN ('scheduled', 'starting', 'running')`, r.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return s.event(ctx, tx, r, "run.paused", ledger.ActorSystem, map[string]any{"confirmed": true})
	})
}

// whilePaused resumes the lux Run once a person asks. The agent continues
// its conversation from the transcript lux kept; directives given while it
// was paused are sent once it is running, each acknowledged on its own.
func (s *Syncer) whilePaused(ctx context.Context, r phaseRun) (bool, error) {
	// Paused by dude to bring an approved repository: resume, with it, as
	// soon as lux has stopped the Run — resuming earlier would clear the
	// stop reason before lux's "stopped" arrives, and that would read as the
	// agent dying. A person's pause is theirs to end.
	if !r.Resumable {
		return false, nil
	}
	if !lux.Terminal(r.LuxState) {
		// A Run lux resumed itself (a move) has no stop of dude's to wait
		// for: taken up as lux has it, or stopped again for a resume that
		// must change it.
		if acted, err := s.liveAfterMove(ctx, r); acted || err != nil {
			return acted, err
		}
		// Still stopping: follow the stream, where lux will say so.
		s.follow(r)
		return false, nil
	}
	// A resumed agent has its conversation back but waits for input, and a
	// paused one never finished its turn: told nothing, it would sit idle
	// for good. A person's directive, if one is waiting, is that input (sent
	// the usual way once running); otherwise it is told to carry on.
	// An agent waiting on a person's answer is told nothing: the answer,
	// when it comes, is its input.
	if r.Moving && r.HasDirectives {
		// The resume carries dude's machine move and tells the agent where
		// it runs: a carry-on lux's own move queued is said by it.
		var err error
		if r.HasDirectives, err = s.dropMovedNudge(ctx, r); err != nil {
			return true, err
		}
	}
	lr, foreseen, err := s.resume(ctx, r, r.resumeInput())
	// Refused for good: there is no such resume to time.
	refused := func() {
		if foreseen != 0 {
			s.resumeRefused(ctx, r, foreseen)
		}
	}
	var cannot errCannotResume
	var noLogin errLoginUnavailable
	var gone errSecretsGone
	// A next round that took over its predecessor's lux Run and cannot
	// resume it starts fresh in its slot, given its conversation.
	unresumable := func(why string) (bool, error) {
		refused()
		if replaced, err := s.replaceRound(ctx, r, why); replaced || err != nil {
			return true, err
		}
		return true, s.fail(ctx, r, "cannot resume: "+why)
	}
	if errors.As(err, &gone) && r.TaskID != "" {
		if replaced, rerr := s.replaceRound(ctx, r, gone.Error()); replaced || rerr != nil {
			return true, rerr
		}
		if retired, rerr := s.retireForSecrets(ctx, r, gone); retired || rerr != nil {
			return true, rerr
		}
		return true, s.fail(ctx, r, "cannot resume: "+gone.Error())
	}
	if errors.As(err, &noLogin) {
		return true, s.waitForLogin(ctx, r, noLogin)
	}
	if passing(err) {
		return true, s.retryLater(ctx, r, err)
	}
	if errors.As(err, &cannot) {
		return unresumable(cannot.Error())
	}
	var fencedOut errCheckoutFenced
	if errors.As(err, &fencedOut) {
		refused()
		return true, s.retireFenced(ctx, r, fencedOut)
	}
	if le, ok := lux.AsError(err); ok && le.Status == http.StatusConflict {
		// Already resuming (an earlier attempt got through and its answer
		// was lost: lux's stream reports how it went) — or not resumable at
		// all, ended in lux (or succeeded, on a lux from before succeeded
		// resumed), which fails it.
		if cur, gerr := s.Lux.Get(ctx, r.LuxRunID); gerr == nil && (lux.Terminated(cur.State) || cur.State == "succeeded") {
			return unresumable("lux says the run is " + cur.State)
		}
		err = nil
		lr.State = "resuming"
	}
	if le, ok := lux.AsError(err); ok && le.Status == http.StatusNotFound {
		if r.conductor() {
			return true, s.lostConductor(ctx, r, "lux no longer has the run")
		}
		if replaced, rerr := s.replaceRound(ctx, r, "lux no longer has the run"); replaced || rerr != nil {
			return true, rerr
		}
	}
	if err != nil {
		if le, ok := lux.AsError(err); ok && !le.Retryable() {
			refused()
		}
		return true, s.retryOrFail(ctx, r, err, "lux refused to resume the run")
	}
	missed := false
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// The Run's row first, held against the stream's batches until this
		// commits: the resume's timing reads what they committed of it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, r.ID); err != nil {
			return err
		}
		missed = s.resumeAccepted(ctx, tx, r, foreseen, lr)
		if missed {
			// Owed before this commits it timeable: recovery leaves it to
			// the follow-up below.
			s.owe(r.ID, resumedEpoch(foreseen, lr))
		}
		// The agent is starting a new turn; the old "done" no longer holds.
		// lux_state is what lux says now ("resuming"), so directives wait for
		// the stream to report it running. A resumed lux Run's cost is no
		// longer final, so it goes back on the cost work list; the stored
		// amounts stand until the next read replaces them.
		_, err := tx.Exec(ctx, `UPDATE runs SET status = 'running', lux_state = $2, lux_stop_reason = NULL,
			lux_cost_next_at = now(),
			control = 'none', control_requested_at = NULL, control_reason = NULL, dude_pause = NULL,
			tool_starts = tool_starts + 1, idle_nudged_at = NULL, agent_active_at = NULL,
			-- A person's resume is a fresh window. Its wait for a host is
			-- time away from running, which the stream's running then
			-- excludes (luxEvent).
			files_changed_at = now(),
			left_running_at = CASE WHEN $2 = 'running' THEN NULL ELSE now() END,
			-- Still waiting on a person (a person resumed it anyway): the
			-- grace period starts again, and a new wait's park may be
			-- held for news once (newsHeld).
			waiting_since = CASE WHEN $3 THEN now() END, news_hold_at = NULL,
			turn_done_at = CASE WHEN $4 THEN turn_done_at END, agent_busy_at = CASE WHEN $4 THEN agent_busy_at END,
			harness_state = harness_state - 'brokenTurn'
			WHERE id = $1 AND status = 'paused'`, r.ID, lr.State, r.Waiting, r.keepsTurn())
		if err != nil {
			return err
		}
		// Taken back up from a park — whoever resumes it: a person may have
		// made dude's park their own pause meanwhile.
		var last, reason, taskStatus string
		err = tx.QueryRow(ctx, `SELECT event_type, COALESCE(payload->>'reason', ''), COALESCE(payload->>'taskStatus', '')
			FROM events WHERE run_id = $1 AND event_type IN ($2, $3) ORDER BY cursor DESC LIMIT 1`,
			r.ID, evParked, evUnparked).Scan(&last, &reason, &taskStatus)
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		parked := err == nil && last == evParked
		if parked && taskStatus == "" {
			// A conducted idle park its conductor left was handed to the
			// person since (delivery.HandOverIdleParkTx): the status to put
			// back is the hand-over's.
			if err := tx.QueryRow(ctx, `SELECT COALESCE(h.payload->>'taskStatus', '') FROM events h
				WHERE h.run_id = $1 AND h.event_type = $2 AND h.cursor > (SELECT max(p.cursor) FROM events p WHERE p.run_id = $1 AND p.event_type = $3)
				ORDER BY h.cursor DESC LIMIT 1`, r.ID, delivery.EvIdleHandedOver, evParked).Scan(&taskStatus); err != nil && !db.IsNotFound(err) {
				return err
			}
		}
		if parked && taskStatus != "" && r.TaskID != "" && r.SourceKind == "" {
			// The flag its idle park raised, lowered.
			if _, err := delivery.SetTaskStatusTx(ctx, tx, r.Org, r.ProjectID, r.TaskID, "awaiting_input", taskStatus,
				"a person resumed the agent"); err != nil {
				return err
			}
		}
		// A phase agent taken back up, from a park or a person's pause, may
		// have been the last thing the task waited on a person for.
		if !r.talker() && r.SourceKind == "" {
			if err := delivery.EndConductorWait(ctx, tx, r.Org, r.ProjectID, r.TaskID); err != nil {
				return err
			}
		}
		if !parked {
			return nil
		}
		// The epoch it resumed into, its timing's (resumeAccepted).
		return s.event(ctx, tx, r, evUnparked, ledger.ActorSystem,
			map[string]any{"reason": reason, "epoch": resumedEpoch(foreseen, lr)})
	}); err != nil {
		if missed {
			s.paid(r.ID, resumedEpoch(foreseen, lr))
		}
		return true, err
	}
	if missed {
		// No frame of its epoch is left to stamp it: timed as it stands.
		go s.resumeFollowUp(r, map[int]bool{resumedEpoch(foreseen, lr): true})
	}
	// Directives given while it was paused are sent by the usual path once
	// lux reports the resumed Run running, each on its own so each is
	// acknowledged: lux refuses input to a Run still waiting for a host.
	return true, nil
}

// resume is the one call to lux's resume. lux keeps no secret (every resume
// supplies all of them again, lux internal/server/api.go resumeRun), so
// the secrets come from s.spec, fresh, plus any lux kept declared that the
// fresh spec lacks (resumeSecrets): a Run parked for a day needs a new
// registry login and forge token, not the ones it started with. Its
// timing's row is in before lux is asked (resumeAsked); foreseen is the
// epoch it is under, 0 when lux was not asked.
func (s *Syncer) resume(ctx context.Context, r phaseRun, input string) (resumed lux.Run, foreseen int, err error) {
	// lux's copy says whether the Run was started with a login, whatever
	// this orchestrator is configured with now (the runs row does not
	// record it), and the image lux stored at submit is the one it pulls.
	lr, err := s.Lux.Get(ctx, r.LuxRunID)
	if err != nil {
		return lux.Run{}, 0, err
	}
	RecordMemoryLimit(ctx, s.DB, s.Log, r.Org, r.ID, lr)
	if err := s.roundImage(ctx, r, lr.Spec); err != nil {
		return lux.Run{}, 0, err
	}
	if err := s.roundSecrets(ctx, r); err != nil {
		return lux.Run{}, 0, err
	}
	spec, sizes, _, given, err := s.spec(ctx, r, &lr.Spec, chosenImage{})
	if passing(err) || forge.Transient(err) || errors.As(err, new(errLoginUnavailable)) || errors.As(err, new(errSecretsGone)) {
		return lux.Run{}, 0, err
	}
	if err != nil {
		return lux.Run{}, 0, errCannotResume{err}
	}
	plan := PlanResize(ctx, s.Lux, sizes.Recorded, sizes.Now, lr)
	if err := s.movePlan(ctx, r, plan); err != nil {
		return lux.Run{}, 0, err
	}
	secrets, err := s.resumeSecrets(ctx, r, lr.Spec, spec.Secrets)
	if err != nil {
		return lux.Run{}, 0, err
	}
	in := lux.ResumeInput{Secrets: secrets, Input: input}
	if r.brainstorm() {
		if err := s.sessionResume(ctx, r, spec, &in); err != nil {
			return lux.Run{}, 0, err
		}
	} else if err := s.addedRepositories(ctx, r, spec, &in); err != nil {
		return lux.Run{}, 0, err
	}
	in.Secrets = declaredTokens(in.Secrets, lr.Spec, in.AddRepositories)
	if r.conductor() {
		if in.Sync, err = s.currentRefs(ctx, r); err != nil {
			return lux.Run{}, 0, err
		}
		// Recorded before lux is asked: its git.sync events may come first.
		if len(in.Sync) > 0 {
			if err := s.syncAsked(ctx, r, resumeSyncID(lr), in.Sync); err != nil {
				return lux.Run{}, 0, err
			}
		}
	} else if in.Sync, err = s.roundRefs(ctx, r); err != nil {
		return lux.Run{}, 0, err
	}
	foreseen = s.resumeAsked(ctx, r, lr)
	// Added to the copy before lux starts the new process, whose first
	// output is redacted with them; what it held before stays.
	if err := s.recordSending(ctx, r, given); err != nil {
		return lux.Run{}, foreseen, err
	}
	defer func() {
		answer := resumed
		if le, ok := lux.AsError(err); ok && le.Status == http.StatusConflict {
			// Resuming already, an earlier attempt's answer lost: what lux
			// says the Run has now is the observed result.
			cur, gerr := s.Lux.Get(ctx, r.LuxRunID)
			if gerr != nil || lux.Terminated(cur.State) || cur.State == "succeeded" {
				return
			}
			answer = cur
		} else if err != nil {
			return
		}
		RecordResize(ctx, s.DB, s.Lux, s.logger(), r.ref(), r.LuxRunID, plan, answer)
		// Only an input lux took, and only from the resume that took the Run
		// stopped: lux answers a retry of a Run already resuming 2xx (or 409)
		// and keeps the first attempt's input, which this one may not repeat.
		// A resume whose answer was lost so records no run.told.
		if err == nil && lux.Terminal(lr.State) {
			// Once per epoch without a lock assumes one orchestrator (docs/operations.md)
			// and one advance per Run per Sweep; a second orchestrator could write two.
			RecordTold(ctx, s.DB, s.logger(), r.ref(), plan, resumedEpoch(foreseen, resumed))
		}
		if serr := s.settleMachine(ctx, r, plan, answer); serr != nil && err == nil {
			err = serr
		}
	}()
	resumed, err = ResumeSized(ctx, s.Lux, r.LuxRunID, in, plan)
	if len(in.Sync) > 0 && lux.SyncModesRefused(err) {
		if r.brainstorm() {
			// A lux without sync modes: resumed as it is, not brought current.
			in.Sync = nil
			resumed, err = ResumeSized(ctx, s.Lux, r.LuxRunID, in, plan)
			return resumed, foreseen, err
		}
		// A lux that cannot keep the checkout current: read-only for the
		// rest of this conductor, and resumed as before.
		if err := s.checkoutReadOnly(ctx, r, err); err != nil {
			return lux.Run{}, foreseen, err
		}
		in.Sync = nil
		resumed, err = ResumeSized(ctx, s.Lux, r.LuxRunID, in, plan)
	}
	return resumed, foreseen, err
}

// resumeSecrets are fresh's secrets plus every other one lux's stored spec
// declares, as lux requires a value for each at every resume. lux keeps an
// added repository's credential declared even after its failed clone
// dropped the repository, so the fresh spec, naming no repository, lacks
// GIT_TOKEN (or an owner's GIT_TOKEN_<OWNER>): it is minted from the forge
// now, never reused; and the setup manifest a resume adding it declared,
// given with no script. Any other declared secret fails the resume, naming it.
func (s *Syncer) resumeSecrets(ctx context.Context, r phaseRun, stored lux.StoredSpec, fresh []lux.Secret) ([]lux.Secret, error) {
	out := fresh
	for _, sec := range stored.Secrets {
		if slices.ContainsFunc(out, func(f lux.Secret) bool { return f.Name == sec.Name }) {
			continue
		}
		owner := ownerOfSecret(sec.Name)
		if sec.Name == setupSecretName {
			// Declared by a resume that added a repository whose clone then
			// failed: the fresh spec names none to set up.
			out = append(slices.Clone(out), SetupSecret(nil))
			continue
		}
		if sec.Name != gitTokenSecret && owner == "" {
			return nil, errCannotResume{fmt.Errorf("lux's Run declares the secret %s, which dude cannot supply on a resume", sec.Name)}
		}
		gh, err := s.Forges.For(ctx, r.Org)
		if err != nil {
			return nil, errForge{err}
		}
		if gh == nil {
			return nil, errCannotResume{fmt.Errorf("lux's Run declares the secret %s and the organisation has no forge credentials to supply it", sec.Name)}
		}
		token, err := gh.Token(ctx, owner)
		if forge.Refused(err) {
			return nil, errCannotResume{err}
		}
		if err != nil {
			return nil, errForge{err}
		}
		out = append(slices.Clone(out), lux.Secret{Name: sec.Name, Value: token})
	}
	return out, nil
}

// parkedForPeer is a park's reason when what the Run waits on is a peer's
// reply, not a person.
const parkedForPeer = "parked while it waits on a peer's reply"

// holdForNews records that the person park due for Run r is held for news
// it has not heard (HoldNews): news_hold_at, on the database's clock, once
// per wait (newsHeld). From then on only what was queued by then holds the
// park off, and what comes after waits for the answer, so the hold costs
// that news's turn and no more: the Run parks as soon as it waits again
// (parkState), unless a note sent after the hold ended it (holdSpent).
func (s *Syncer) holdForNews(ctx context.Context, r phaseRun) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// As requestPause, it re-checks what the sweep read: still due the
		// park main would make (past the grace, an open ask), not held yet.
		// And not held in this idle already (news_hold_at before
		// waiting_since): a hold spent by a note sent in it (holdSpent)
		// reads as due again until that note's turn begins, and taken
		// again it would come after the note, which would no longer spend
		// it: the Run would park as soon as that turn ended.
		_, err := tx.Exec(ctx, `UPDATE runs r SET news_hold_at = now()
			FROM (SELECT lim.park_secs FROM `+limitsFrom+` WHERE r.id = $4) lim
			WHERE r.id = $4 AND r.status = 'running' AND r.control = 'none'
			  AND r.waiting_since < now() - make_interval(secs => lim.park_secs)
			  AND (r.news_hold_at IS NULL OR r.news_hold_at < r.waiting_since)
			  AND `+delivery.OpenAsk+` AND NOT `+heldInWait, append(s.limits(), r.ID)...)
		return err
	})
}

// pauseUnheardNews is unheardNews in requestPause, whose subquery lim
// carries holdFrom's cutoff.
var pauseUnheardNews = strings.ReplaceAll(unheardNews, newsCutoff, "lim.cutoff")

// requestPause asks for a graceful pause, saying why, marked as dude's own
// (kind is a dude_pause) so the syncer knows when to resume it; a person's
// later pause or resume wins. A pause other than for a repository is a
// park, and says so in the Run's chat; an idle one of a phase Run also
// raises the work item for a person to look at (lowered when they resume it).
//
// The sweep decided from what it read; the pause checks it still holds — a
// Run parked for a person still waits on one and has heard what dude had
// for it (unheardNews), an idle one has done nothing since — so an answer,
// a note queued meanwhile or a word from the agent in between wins.
func (s *Syncer) requestPause(ctx context.Context, r phaseRun, kind, why string) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// parkedAt: when the park began, on the database's clock, as the
		// answers and decisions that end it are stamped.
		var parkedAt time.Time
		// lim: the Run's park grace, as the sweep reads it (limitsFrom),
		// for unheardNews's ceiling, and its hold for news (holdFrom's
		// cutoff), for what holds the park off.
		err := tx.QueryRow(ctx, `UPDATE runs r SET control = 'pause_graceful', control_requested_at = now(),
			control_reason = CASE WHEN $6 = 'person' AND EXISTS (SELECT 1 FROM questions q WHERE q.run_id=r.id AND q.status='open' AND q.addressee='conductor') THEN 'parked while it waits for its conductor'
			 WHEN $6 = 'person' AND NOT `+delivery.PersonAsk+` THEN $8 ELSE $5 END,
			dude_pause = $6
			FROM (SELECT lim.park_secs, hold.cutoff FROM `+runFrom+` WHERE r.id = $4) lim
			WHERE r.id = $4 AND r.control = 'none' AND r.status = 'running'
			  AND ($6 <> 'person' OR (r.waiting_since IS NOT NULL AND `+delivery.OpenAsk+` AND NOT `+pauseUnheardNews+`))
			  AND ($6 <> 'idle' OR (r.turn_done_at IS NULL AND r.waiting_since IS NULL
			       AND cardinality(r.open_tool_calls) = 0 AND `+quietSince+` = $7))
			  AND ($6 NOT IN ('conductor', 'session') OR (r.turn_done_at IS NOT NULL AND NOT `+delivery.UnsentDirective+`))
			RETURNING r.control_requested_at, r.control_reason`, append(s.limits(), r.ID, why, kind, r.QuietSince, parkedForPeer)...).Scan(&parkedAt, &why)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil || kind == "repository" {
			return err
		}
		var taskStatus string
		if kind == "idle" && !r.talker() && r.SourceKind == "" {
			// Raised for a person to look at, from whatever it was (running,
			// in review); put back when the Run is taken up again. Not for a
			// conductor's: it changes nothing about the task, and its park
			// shows in Chat.
			//
			// Conducted, with a conductor to take it (as a writer's question:
			// delivery.ConductorTakesTx), its conductor decides instead —
			// restart, steer or leave it — and no person is asked (A12).
			takes, err := delivery.ConductorTakesTx(ctx, tx, r.TaskID)
			if err != nil {
				return err
			}
			ref := delivery.RunRef{Org: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID}
			if takes {
				if err := delivery.RecordIdleParkTx(ctx, tx, ref, r.Phase, parkedAt); err != nil {
					return err
				}
			} else {
				if err := tx.QueryRow(ctx, `SELECT status::text FROM tasks WHERE id = $1`, r.TaskID).Scan(&taskStatus); err != nil {
					return err
				}
				// No conductor decides it (WhyNoConductor), or the one that
				// does cannot take it now (WhyHandover).
				why := delivery.WhyNoConductor
				if d, err := delivery.ReadDelivery(ctx, tx, r.TaskID); err != nil {
					return err
				} else if d != nil && d.State.Decider == delivery.DeciderConductor {
					why = delivery.WhyHandover
				}
				if _, err := delivery.ToPersonTx(ctx, tx, delivery.ToPerson{Ref: ref, Why: why,
					Reason: "the agent went quiet"}); err != nil {
					return err
				}
			}
		}
		return s.event(ctx, tx, r, evParked, ledger.ActorSystem,
			map[string]any{"reason": kind, "message": why, "taskStatus": db.Nullable(taskStatus), "parkedAt": parkedAt})
	})
}

// nudge tells an agent that has been quiet mid-turn for the idle limit to
// carry on or ask for what it needs — interrupting the turn, which may be
// stuck. Once: if it stays quiet as long again, it is parked for a person.
func (s *Syncer) nudge(ctx context.Context, r phaseRun) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// Only if it has done nothing since the sweep saw it quiet.
		tag, err := tx.Exec(ctx, `UPDATE runs r SET idle_nudged_at = now() WHERE r.id = $1 AND r.idle_nudged_at IS NULL
			AND r.waiting_since IS NULL AND cardinality(r.open_tool_calls) = 0 AND `+quietSince+` = $2`, r.ID, r.QuietSince)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		id, _, err := delivery.QueueDirective(ctx, tx, delivery.RunRef{Org: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID},
			delivery.Directive{Text: idleNudge, Scope: "turn", Interrupt: true})
		if err != nil {
			return err
		}
		return s.event(ctx, tx, r, evIdleNudged, ledger.ActorSystem, map[string]any{"directiveId": id})
	})
}

// addedRepositories puts on the resume the approved repositories the lux
// Run does not have yet: each as the spec has it (the task names it
// now). The resume's request id is the first request's; lux's git.clone for
// each carries it, and settles the requests (translate.go). An approval the
// spec cannot carry — the task no longer names it, or names two by that
// name — fails, rather than pausing the Run again and again.
func (s *Syncer) addedRepositories(ctx context.Context, r phaseRun, spec lux.Spec, in *lux.ResumeInput) error {
	if !r.RepoApproved {
		return nil
	}
	type approved struct{ ID, Name, Access string }
	var reqs []approved
	var have []string
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT lux_repositories FROM runs WHERE id = $1`, r.ID).Scan(&have); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT q.id, repo.name, q.access::text FROM repository_requests q
			JOIN repositories repo ON repo.id = q.repository_id WHERE q.run_id = $1 AND q.status = 'approved' ORDER BY q.created_at`, r.ID)
		if err != nil {
			return err
		}
		reqs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[approved])
		return err
	}); err != nil {
		return err
	}
	byName := map[string][]lux.Repository{}
	if spec.Git != nil {
		for _, repo := range spec.Git.Repositories {
			byName[repo.Name] = append(byName[repo.Name], repo)
		}
	}
	var told []string
	var carried, failed []string
	for _, q := range reqs {
		name := lux.SpecName(q.Name)
		if slices.Contains(have, name) {
			continue
		}
		if len(byName[name]) != 1 {
			failed = append(failed, q.ID)
			continue
		}
		repo := byName[name][0]
		in.AddRepositories = append(in.AddRepositories, repo)
		carried = append(carried, q.ID)
		// Written before lux clones it, so hedged: settleClone tells a failure.
		told = append(told, approvedRepoTold(q.Name, repo.Path, q.Access == "write"))
	}
	if len(failed) > 0 {
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE repository_requests SET status = 'failed',
				error = 'the task no longer names it, or names another repository by that name'
				WHERE id = ANY($1) AND status = 'approved'`, failed)
			return err
		}); err != nil {
			return err
		}
	}
	if len(carried) > 0 {
		in.RequestID = carried[0]
		in.Input = strings.TrimSpace(approvedTold(told) + "\n\n" + in.Input)
	}
	return nil
}

// deliverDirectives sends a person's steering to the running agent.
func (s *Syncer) deliverDirectives(ctx context.Context, r phaseRun) (bool, error) {
	if r.Status != statusRunning || r.LuxState != "running" {
		return false, nil
	}
	var upTo *time.Time
	// A continuing writer hears its round only on the round's head; one
	// whose checkout did not get there starts fresh in its slot.
	if hold, why, err := s.roundSyncLanded(ctx, r); hold || err != nil {
		return false, err
	} else if why != "" {
		if replaced, err := s.replaceRound(ctx, r, why); replaced || err != nil {
			return true, err
		}
	}
	if r.conductor() {
		// A wake note waits for the conductor's checkout to be brought
		// current, and says how that went (edits.go).
		hold, issued, cutoff, err := s.keepCurrent(ctx, r)
		if hold || err != nil {
			return issued, err
		}
		upTo = cutoff
	}
	type directive struct {
		ID, Text  string
		Interrupt bool
		// Resends: the root of an "Interrupt now" (QueueDirective), "" for
		// any other directive.
		Resends string
	}
	var pending []directive
	if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// What was held for an answer goes after it (HeldBack), and so
		// does what came after the Run's park was held for news
		// (queuedAfterHold).
		rows, err := tx.Query(ctx, `SELECT id, text, interrupt, COALESCE(resends, '')
			FROM directives d WHERE run_id = $1 AND sent_at IS NULL AND failed_at IS NULL AND NOT `+delivery.HeldBack+`
			  AND NOT `+queuedAfterHold+`
			  AND ($2::timestamptz IS NULL OR created_at <= $2) ORDER BY held_for IS NOT NULL, created_at`, r.ID, upTo)
		if err != nil {
			return err
		}
		pending, err = pgx.CollectRows(rows, pgx.RowToStructByPos[directive])
		return err
	}); err != nil || len(pending) == 0 {
		return false, err
	}
	for _, d := range pending {
		text, alone := d.Text, false
		if d.Resends != "" {
			only, err := s.interruptOnly(ctx, r, d.ID)
			if err != nil {
				return true, err
			}
			if only {
				text, alone = "", true
			}
		}
		// The words' images go with the words (an image may be all there
		// is); an interrupt alone carries neither.
		var images []lux.Attachment
		if !alone {
			var sent []delivery.SentAttachment
			if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
				var err error
				sent, err = delivery.DirectiveAttachments(ctx, tx, d.ID)
				return err
			}); err != nil {
				return true, err
			}
			var reason string
			var err error
			if images, reason, err = s.readAttachments(ctx, sent); err != nil {
				return true, s.retryLater(ctx, r, err)
			}
			if reason != "" {
				return true, s.failDirective(ctx, r, d.ID, reason)
			}
			if r.SessionID != "" {
				// A session's agent may put what it was shown on a task it proposes, by id.
				text = delivery.WithSharedImageIDs(text, sent)
			}
		}
		// Claimed just before the send, against its state now, not the
		// batch's: a wake note's retry withdrawn since is not sent, and one
		// claimed is not withdrawn (delivery.heardTx). A claim survives a
		// failed send, so the retry with the same request id may go. Not
		// guarded on delivered_at: an interrupt alone is delivered with its
		// words' read and is still sent.
		var claimed bool
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `WITH c AS (UPDATE directives SET claimed_at = COALESCE(claimed_at, now())
				WHERE id = $1 AND sent_at IS NULL AND failed_at IS NULL RETURNING 1)
				SELECT EXISTS (SELECT 1 FROM c)`, d.ID).Scan(&claimed)
		}); err != nil {
			return true, err
		}
		if !claimed {
			continue
		}
		// The directive id is the request id, so a retried send is delivered
		// once.
		err := s.Lux.Input(ctx, r.LuxRunID, lux.InputRequest{Text: text, RequestID: d.ID, Interrupt: d.Interrupt, Attachments: images})
		if reason := attachmentsRefused(err); reason != "" {
			return true, s.failDirective(ctx, r, d.ID, reason)
		}
		if err != nil {
			return true, s.retryLater(ctx, r, err)
		}
		if err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE directives SET sent_at = now() WHERE id = $1`, d.ID); err != nil {
				return err
			}
			// lux sends no receipt for an interrupt alone: one whose words
			// the agent already has is delivered now; otherwise with the
			// directive carrying them (directiveReceipt).
			return settleInterrupts(ctx, tx, s, r, nil,
				`UPDATE directives d SET delivered_at = now(), accepted_at = COALESCE(d.accepted_at, now())
				WHERE d.id = $1 AND d.interrupt_only AND d.delivered_at IS NULL AND d.failed_at IS NULL
				  AND EXISTS (SELECT 1 FROM directives c WHERE c.run_id = d.run_id AND `+carrierOf+`
				    AND c.delivered_at IS NOT NULL)
				RETURNING d.id`, d.ID)
		}); err != nil {
			return true, err
		}
	}
	return true, nil
}

// readAttachments reads what an input carries from storage. A reason, and
// no error, when they cannot be sent at all: the bucket is gone from the
// configuration, an object is missing, or storage refuses the read. An
// error may pass, and is retried as retryOrFail retries lux: storage
// unreachable or failing (5xx, 429).
func (s *Syncer) readAttachments(ctx context.Context, sent []delivery.SentAttachment) ([]lux.Attachment, string, error) {
	if len(sent) == 0 {
		return nil, "", nil
	}
	if s.Objects == nil {
		return nil, "its images could not be read: " + objects.ErrUnconfigured.Error(), nil
	}
	out := make([]lux.Attachment, 0, len(sent))
	for _, a := range sent {
		data, err := s.Objects.Get(ctx, a.ObjectKey, lux.MaxAttachmentBytes)
		if errors.Is(err, objects.ErrNotFound) {
			return nil, fmt.Sprintf("its image %s is gone from storage", a.Name), nil
		}
		var refused *objects.RefusedError
		if errors.As(err, &refused) || errors.Is(err, objects.ErrTooLarge) {
			return nil, fmt.Sprintf("its image %s could not be read: %s", a.Name, err.Error()), nil
		}
		if err != nil {
			return nil, "", err
		}
		out = append(out, lux.Attachment{Name: a.Name, ContentType: a.ContentType, Data: data})
	}
	return out, "", nil
}

// attachmentsRefused is why lux will never take an input's images, as a
// person reads it, or "" when err is anything else.
func attachmentsRefused(err error) string {
	le, ok := lux.AsError(err)
	if !ok {
		return ""
	}
	switch le.Code {
	case lux.CodeAttachmentsUnsupported:
		return "this agent cannot take images"
	case lux.CodeInvalidAttachment:
		return "lux refused its images: " + le.Message
	}
	return ""
}

// failDirective records that a directive will never reach the agent, with
// why (failDirectiveTx).
func (s *Syncer) failDirective(ctx context.Context, r phaseRun, id, reason string) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error { return failDirectiveTx(ctx, tx, s, r, id, reason) })
}

// failDirectiveTx fails directive id of Run r with reason, once: a
// delivered or already failed directive is left as it is. It writes
// run.directive.failed, and an interrupt alone relying on its words fails
// with it once no other directive carrying them is left to deliver them.
func failDirectiveTx(ctx context.Context, tx pgx.Tx, s *Syncer, r phaseRun, id, reason string) error {
	tag, err := tx.Exec(ctx, `UPDATE directives SET failed_at = now(), error = $3
		WHERE id = $1 AND run_id = $2 AND delivered_at IS NULL AND failed_at IS NULL`, id, r.ID, reason)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if err := s.event(ctx, tx, r, evDirectiveFailed, ledger.ActorSystem, map[string]any{"directiveId": id, "error": reason}); err != nil {
		return err
	}
	if err := delivery.SteerSettledTx(ctx, tx, r.Org, id, false, reason); err != nil {
		return err
	}
	if err := delivery.RequeueWakesTx(ctx, tx, id); err != nil {
		return err
	}
	if err := delivery.FeedbackUnheardTx(ctx, tx, id); err != nil {
		return err
	}
	return settleInterrupts(ctx, tx, s, r, &reason, `UPDATE directives d SET failed_at = now(), error = $3
		FROM directives f WHERE `+interruptAloneOf+` AND d.failed_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM directives c WHERE c.run_id = d.run_id AND `+carrierOf+` AND c.failed_at IS NULL)
		RETURNING d.id`, id, r.ID, reason)
}

// Why a Run's unread directives fail when it ends (FailUnreadTx).
const (
	UnreadRunFinished = "the run finished before the agent read it"
	UnreadRunFailed   = "the run failed before the agent read it"
	UnreadRunAborted  = delivery.UnreadRunAborted
)

// FailUnreadTx is delivery.FailUnreadTx: what the agent of Run r, ending
// in this transaction, never read fails.
func FailUnreadTx(ctx context.Context, tx pgx.Tx, r delivery.RunRef, at time.Time, why string) error {
	return delivery.FailUnreadTx(ctx, tx, r, at, why)
}

// failUnread is FailUnreadTx for a phase Run the syncer ends. A conductor's
// unread wake notes are not failed: HandOver gives them to its successor.
func (s *Syncer) failUnread(ctx context.Context, tx pgx.Tx, r phaseRun, why string) error {
	if r.talker() {
		return nil
	}
	return FailUnreadTx(ctx, tx, delivery.RunRef{Org: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID}, s.at(), why)
}

// failedTx records Run r, marked failed in tx, as failed with reason: its
// unread directives (failUnread), then run.failed.
func (s *Syncer) failedTx(ctx context.Context, tx pgx.Tx, r phaseRun, reason string) error {
	return s.failedTxWith(ctx, tx, r, reason, nil)
}

// failedTxWith is failedTx with more said in run.failed (a failed start's stage).
func (s *Syncer) failedTxWith(ctx context.Context, tx pgx.Tx, r phaseRun, reason string, more map[string]any) error {
	if r.brainstorm() {
		if err := delivery.StopSessionChildrenTx(ctx, tx, r.ID); err != nil {
			return err
		}
	}
	if err := s.failUnread(ctx, tx, r, UnreadRunFailed); err != nil {
		return err
	}
	payload := map[string]any{"status": "failed", "error": reason}
	for k, v := range more {
		payload[k] = v
	}
	return s.event(ctx, tx, r, "run.failed", ledger.ActorSystem, payload)
}

// at is the time the syncer's events say, zero for now.
func (s *Syncer) at() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Time{}
}

// carrierOf (SQL): c is a directive carrying the words of d's instruction,
// its root or a resend sent with them (d an "Interrupt now", resends set).
const carrierOf = `(c.id = d.resends OR c.resends = d.resends) AND c.id <> d.id AND c.interrupt_only IS FALSE`

// interruptOnly decides, at an "Interrupt now"'s first send attempt,
// whether it goes as the interrupt alone: when a directive carrying its
// words is with lux and has not failed. Otherwise (the root failed, or
// never went) it carries them. Stored then, so every retry of the request
// is the same.
func (s *Syncer) interruptOnly(ctx context.Context, r phaseRun, id string) (only bool, err error) {
	err = s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// Locked, so a failure of the words committing meanwhile either is
		// seen here or sees this decision and fails the interrupt with it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM directives d JOIN directives c ON c.run_id = d.run_id AND `+carrierOf+`
			WHERE d.id = $1 FOR UPDATE OF c`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE directives d SET interrupt_only = EXISTS (SELECT 1 FROM directives c
				WHERE c.run_id = d.run_id AND `+carrierOf+` AND c.sent_at IS NOT NULL AND c.failed_at IS NULL)
			WHERE d.id = $1 AND d.interrupt_only IS NULL`, id); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT interrupt_only FROM directives WHERE id = $1`, id).Scan(&only)
	})
	return only, err
}

// settleInterrupts runs update, which moves interrupt-only directives with
// the directive carrying their words and returns their ids, and writes an
// event for each: run.directive.delivered (flagged interruptOnly, never
// read), or with fail, run.directive.failed with fail as its error.
func settleInterrupts(ctx context.Context, tx pgx.Tx, s *Syncer, r phaseRun, fail *string, update string, args ...any) error {
	rows, err := tx.Query(ctx, update, args...)
	if err != nil {
		return err
	}
	moved, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range moved {
		typ, payload := evDirectiveDelivered, map[string]any{"directiveId": id, "interruptOnly": true}
		if fail != nil {
			typ, payload = evDirectiveFailed, map[string]any{"directiveId": id, "error": *fail}
		}
		if err := s.event(ctx, tx, r, typ, ledger.ActorSystem, payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) unfollow(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.following[runID]; ok {
		f.cancel()
		delete(s.following, runID)
	}
}

// unfollowWait is unfollow, returning once the follower has exited: no
// batch of its can commit after, overwriting what the caller writes of
// the Run's harness_state or cursor.
func (s *Syncer) unfollowWait(ctx context.Context, runID string) error {
	s.mu.Lock()
	f, ok := s.following[runID]
	if ok {
		f.cancel()
		delete(s.following, runID)
	}
	s.mu.Unlock()
	if !ok || f.done == nil {
		return nil
	}
	select {
	case <-f.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// fail ends a Run as failed, and its lux Run with it: for a reason a
// resume would only meet again (lux refused it, it cannot be built).
func (s *Syncer) fail(ctx context.Context, r phaseRun, reason string) error {
	s.unfollow(r.ID)
	if r.LuxRunID != "" && !lux.Terminal(r.LuxState) {
		_ = s.Lux.Cancel(ctx, r.LuxRunID)
	}
	return s.failed(ctx, r, reason, false)
}

// failKept ends a Run as failed and keeps its lux Run (end), for a person
// to resume: what it had not pushed is still in its workspace.
func (s *Syncer) failKept(ctx context.Context, r phaseRun, reason string) error {
	s.unfollow(r.ID)
	return s.failed(ctx, r, reason, true)
}

func (s *Syncer) failed(ctx context.Context, r phaseRun, reason string, keep bool) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if r.conductor() {
			if err := delivery.LockChat(ctx, tx, r.TaskID); err != nil {
				return err
			}
			if err := delivery.MarkChildParentEndedTx(ctx, tx, r.TaskID, r.ID); err != nil {
				return err
			}
		}
		closed, err := closeFailedQuestions(ctx, tx, r)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', error = $2, ended_at = now(), keep = $3
			WHERE id = $1 AND status NOT IN ('completed', 'failed', 'aborted')`, r.ID, reason, keep)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.questionsClosed(ctx, tx, r, reason, closed); err != nil {
			return err
		}
		return s.failedTx(ctx, tx, r, reason)
	})
}

// ask stops the Run's lux Run if it is still going.
func (s *Syncer) ask(ctx context.Context, r phaseRun, call func(context.Context, string) error) error {
	if r.LuxRunID == "" || lux.Terminal(r.LuxState) {
		return nil
	}
	return s.askControl(ctx, r, call)
}

// askControl retries transient failures; a definitive refusal counts as done.
func (s *Syncer) askControl(ctx context.Context, r phaseRun, call func(context.Context, string) error) error {
	err := call(ctx, r.LuxRunID)
	if le, ok := lux.AsError(err); err == nil || ok && !le.Retryable() {
		return nil
	}
	if rerr := s.retryLater(ctx, r, err); rerr != nil {
		return rerr
	}
	return errRetry
}

// resumeNudge is what a resumed agent is told when nobody said anything
// while it was paused.
var resumeNudge = delivery.MustText("notices/resumed").Render(nil)

// idleNudge is what an agent quiet mid-turn for the idle limit is told.
var idleNudge = delivery.MustText("notices/idle").Render(nil)

// Events of dude parking a Run and taking it back up.
const (
	evParked     = "run.parked"
	evUnparked   = "run.unparked"
	evIdleNudged = "run.idle_nudged"
	// A conductor's turn stopped after its model went silent
	// (interruptSilentTalkers); a session's is session.turn_stopped.
	evTurnStopped = "run.turn_stopped"
)

// errForge: the forge's credentials could not be read. Passing, and asked
// again, rather than the Run built without them.
type errForge struct{ err error }

func (e errForge) Error() string { return "reading the forge's credentials: " + e.err.Error() }
func (e errForge) Unwrap() error { return e.err }

// forgeFailure is err from minting a Run's forge token or reading its bot:
// GitHub's refusal (the App not installed on the owner, a key not the
// App's) as it is, which fails the submit or resume with GitHub's reason;
// anything else errForge, asked again.
func forgeFailure(err error) error {
	if forge.Refused(err) {
		return err
	}
	return errForge{err}
}

// errRegistry: no registry login could be had now (ECR unreachable, the
// role's credentials expiring). Passing, like errForge.
type errRegistry struct{ err error }

func (e errRegistry) Error() string {
	return "logging in to the agent image's registry: " + e.err.Error()
}
func (e errRegistry) Unwrap() error { return e.err }

// errNoModel: the Run's role names no tier, or one that names no model; it
// is the reason the Run fails, in words, as it is.
type errNoModel string

func (e errNoModel) Error() string { return string(e) }

// passing: err is a credential that could not be had now, and may be later.
func passing(err error) bool {
	return errors.As(err, new(errForge)) || errors.As(err, new(errRegistry))
}

// errLoginUnavailable: lux's stored spec names a registry login this
// orchestrator cannot supply — logins are off (Configured is ""), or it
// logs in to another registry. Lasts until the configuration is restored.
type errLoginUnavailable struct{ Registry, Configured string }

func (e errLoginUnavailable) Error() string {
	now := "DUDE_REGISTRY_AUTH is none"
	if e.Configured != "" {
		now = "this orchestrator logs in to " + e.Configured
	}
	return fmt.Sprintf("the Run was started with a login for %s and %s: restore DUDE_REGISTRY_AUTH (and DUDE_REGISTRY or DUDE_AGENT_IMAGE) for %s to resume it",
		e.Registry, now, e.Registry)
}

// LoginRetry is how long a Run or preview waiting for its registry login is
// left before the next check: a configuration change needs a restart anyway.
const LoginRetry = time.Minute

// IsLoginUnavailable says whether err, from LoginFor, is a resume's login
// this orchestrator is not configured to supply.
func IsLoginUnavailable(err error) bool { return errors.As(err, new(errLoginUnavailable)) }

// waitForLogin leaves a Run paused, still due to resume, until its login
// is configured again.
func (s *Syncer) waitForLogin(ctx context.Context, r phaseRun, cause errLoginUnavailable) error {
	s.Log.Warn("paused Run not resumed: "+cause.Error(), "run", r.ID)
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE runs SET next_attempt_at = now() + make_interval(secs => $2) WHERE id = $1`,
			r.ID, LoginRetry.Seconds())
		return err
	})
}

// errCannotResume: the resume's spec cannot be built, and will not be.
type errCannotResume struct{ err error }

func (e errCannotResume) Error() string { return e.err.Error() }
func (e errCannotResume) Unwrap() error { return e.err }

// errRetry ends a step that will be tried again after a back-off.
var errRetry = errors.New("retrying later")

// retryOrFail: a request lux refused, and would refuse again, fails the Run
// with lux's reason; anything else is tried again later.
func (s *Syncer) retryOrFail(ctx context.Context, r phaseRun, cause error, refused string) error {
	if le, ok := lux.AsError(cause); ok && !le.Retryable() {
		return s.fail(ctx, r, fmt.Sprintf("%s: %s", refused, le.Message))
	}
	return s.retryLater(ctx, r, cause)
}

// Back-off of retryLater: retryBase doubling with each failure in a row, up
// to retryMax. A failure is in a row with the last when it comes within
// retryGrace of the retry that one scheduled being due, with no successful
// retry in between (Sweep's resetRetries). retryMax is short because a
// person's pause, resume or message waits for next_attempt_at too (dueQuery);
// a longer wait GitHub asks for still comes through forge.RetryAfter.
const (
	retryBase  = 5 * time.Second
	retryMax   = time.Minute
	retryGrace = time.Minute
)

// retryStreak is a Run's failures in a row counting this one (SQL; the
// row's values before the UPDATE that sets them).
const retryStreak = `(CASE WHEN retry_due_at IS NOT NULL AND now() <= retry_due_at + make_interval(secs => $5)
	THEN retry_failures + 1 ELSE 1 END)`

// retryWait is the back-off for retryStreak, or the forge's wait ($4) when
// longer: GitHub penalises requests made during a limit it asked to be
// waited out.
const retryWait = `GREATEST(LEAST(make_interval(secs => $2 * power(2, LEAST(` + retryStreak + ` - 1, 16))),
	make_interval(secs => $3)), make_interval(secs => $4))`

// stoppedWait is parkStopped's back-off, as retryWait is retryLater's:
// retryBase ($4, in seconds) doubling with each earlier stop in a row
// (delivery.StoppedInARow before the UPDATE adds one), up to retryMax ($5).
const stoppedWait = `LEAST(make_interval(secs => $4 * power(2, LEAST(` + delivery.StoppedInARow + `, 16))), make_interval(secs => $5))`

// retryLater backs a Run off after a failure that may pass. A lux Run lux
// no longer has will not come back, whichever call found out: that fails
// the Run instead of retrying it forever.
func (s *Syncer) retryLater(ctx context.Context, r phaseRun, cause error) error {
	if lux.IsNotFound(cause) {
		if r.conductor() {
			return s.lostConductor(ctx, r, "")
		}
		// The follower can see a lost lux Run before whilePaused does: a
		// continuation is replaced in its slot by a replay all the same.
		if replaced, err := s.replaceRound(ctx, r, "lux no longer has the run"); replaced || err != nil {
			return err
		}
		return s.fail(ctx, r, "lux no longer has this Run")
	}
	s.Log.Info("lux call failed; retrying later", "run", r.ID, "error", cause)
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		// Both SETs read the old row, so retry_due_at = next_attempt_at.
		_, err := tx.Exec(ctx, `UPDATE runs SET retry_failures = `+retryStreak+`,
				retry_due_at = now() + `+retryWait+`, next_attempt_at = now() + `+retryWait+`
			WHERE id = $1`,
			r.ID, retryBase.Seconds(), retryMax.Seconds(), forge.RetryAfter(cause).Seconds(), retryGrace.Seconds())
		return err
	})
}

// resetRetries ends r's back-off streak after an advance that returned no
// error. Only if retry_due_at is still what the sweep read: a retry that
// failed again went through retryLater, which moved it, and stays counted.
func (s *Syncer) resetRetries(ctx context.Context, r phaseRun) {
	err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE runs SET retry_failures = 0, retry_due_at = NULL
			WHERE id = $1 AND retry_due_at = $2`, r.ID, r.RetryDueAt)
		return err
	})
	if err != nil {
		s.Log.Warn("resetting a run's retry back-off failed", "run", r.ID, "error", err)
	}
}

func (s *Syncer) event(ctx context.Context, tx pgx.Tx, r phaseRun, typ, actor string, payload map[string]any) error {
	var at time.Time
	if s.Now != nil {
		at = s.Now()
	}
	if r.AutomationRunID != "" {
		_, err := ledger.Append(ctx, tx, ledger.Event{Type: typ, OrganizationID: r.Org, ProjectID: r.ProjectID,
			AutomationRunID: r.AutomationRunID, OccurredAt: at, ActorType: actor, ActorID: r.AutomationRunID,
			Source: ledger.SourceRunner, Payload: payload})
		return err
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{
		Type: typ, OrganizationID: r.Org, ProjectID: r.ProjectID, TaskID: r.TaskID, RunID: r.ID, SessionID: r.SessionID, OccurredAt: at,
		ActorType: actor, ActorID: r.ID, Source: ledger.SourceRunner, CorrelationID: r.ref().Event("", "", nil).CorrelationID, Payload: payload,
	})
	return err
}

// RecordFindings stores a review's findings, and resolves the earlier ones
// the re-review judged fixed.
//
// Resolution is what lets the loop converge: a finding stays open until
// something closes it. What closes it is the reviewer of its category, shown
// the finding after a fix and asked, reading the code — not the absence of
// the finding from a new review, nor a fix having touched its file, both of
// which close findings nobody checked.
func RecordFindings(ctx context.Context, database *db.DB, org, runID string, findings []delivery.Finding,
	verdicts map[string]bool, questions []delivery.ReviewQuestion) error {
	return database.InOrg(ctx, org, func(tx pgx.Tx) error {
		return recordFindingsTx(ctx, tx, org, runID, findings, verdicts, questions)
	})
}

func recordFindingsTx(ctx context.Context, tx pgx.Tx, org, runID string, findings []delivery.Finding, verdicts map[string]bool,
	questions []delivery.ReviewQuestion) error {
	var projectID, taskID, phase, category string
	var shown []string
	if err := tx.QueryRow(ctx, `SELECT project_id, task_id, phase::text, COALESCE(category, ''), COALESCE(finding_ids, '{}')
			FROM runs WHERE id = $1`, runID).
		Scan(&projectID, &taskID, &phase, &category, &shown); err != nil {
		return err
	}
	// Only a review or test Run may report: a fixer reporting findings
	// could manufacture the evidence that its own work is finished.
	if phase != delivery.PhaseReview && phase != delivery.PhaseTest {
		return fmt.Errorf("a %s run may not report findings", phase)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM review_findings WHERE run_id = $1`, runID); err != nil {
		return err
	}
	// The reviewer's judgement of what it was shown: fixed is resolved;
	// still stays open, for the next fix. One it said nothing about stays
	// as it was. All of it is kept on the Run, replacing an earlier report's.
	said := map[string]string{}
	for id, fixed := range verdicts {
		said[id] = "still"
		if fixed {
			said[id] = "fixed"
		}
	}
	saidJSON, _ := json.Marshal(said)
	if _, err := tx.Exec(ctx, `UPDATE runs SET verdicts = $2::jsonb WHERE id = $1`, runID, saidJSON); err != nil {
		return err
	}
	for id, fixed := range verdicts {
		if !fixed {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE review_findings SET status = 'resolved', resolved_by_run_id = $2,
				resolution_note = 'judged fixed by the re-review', updated_at = now()
				WHERE id = $1 AND status = 'open'`, id, runID); err != nil {
			return err
		}
	}
	// The layer's fact, never the reviewer's: a finding on lines the fix
	// this review follows changed (its kept hunks) names that fix.
	fix, err := delivery.ReviewedFixTx(ctx, tx, runID)
	if err != nil {
		return err
	}
	counts, unverified := map[string]int{}, 0
	for _, f := range findings {
		var touches *string
		if fix.Touches(f.Repo, f.File, f.Line) {
			touches = &fix.RunID
		}
		counts[f.Severity]++
		if f.Unverified {
			unverified++
		}
		// The category is the reviewer's flavour, what re-review routing
		// groups by; a word of the reviewer's own is its topic. A test
		// Run has no flavour: its word is the category.
		cat, topic := f.Category, ""
		if category != "" && f.Category != category {
			cat, topic = category, f.Category
		}
		if _, err := tx.Exec(ctx, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, topic,
				severity, repo, file, line, title, description, suggested_fix, acceptance, caused_by_fix,
				trivial, introduced, evidence_kind, evidence, scenario, unverified, review_round, touches_fix_run_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7::finding_severity, $8, $9, $10, $11, $12, $13, $14, $15,
				$16, $17, $18, $19, $20, $21, (SELECT review_round FROM runs WHERE id = $4), $22)`,
			ids.New(ids.Finding), org, taskID, runID, cat, db.Nullable(topic), f.Severity,
			db.Nullable(f.Repo), db.Nullable(f.File), nullableInt(f.Line), f.Title, f.Description, f.SuggestedFix,
			db.Nullable(f.Acceptance), f.CausedByFix,
			f.Trivial, f.Introduced, db.Nullable(f.EvidenceKind), db.Nullable(f.Evidence), db.Nullable(f.Scenario), f.Unverified,
			touches); err != nil {
			return err
		}
	}
	// A reviewer's questions, a tester's never (it reports blocked). Kept
	// across reports, unlike the findings above: a question answered
	// between two reports of the Run keeps its answer.
	if phase == delivery.PhaseReview {
		// A conductor's child reviewer has no category and reviews to the
		// correctness contract; EarlierQuestionsTx reads "" the same way.
		if category == "" {
			category = "correctness"
		}
		// Conductor-first: its conductor's while one decides the delivery
		// and is available; the person's otherwise.
		addressee := delivery.HolderPerson
		if len(questions) > 0 {
			if addressee, err = delivery.ReviewQuestionAddresseeTx(ctx, tx, taskID); err != nil {
				return err
			}
		}
		for i, q := range questions {
			var finding *string
			if q.About > 0 && q.About <= len(shown) {
				finding = &shown[q.About-1]
			}
			id := ids.New(ids.ReviewQuestion)
			tag, err := tx.Exec(ctx, `INSERT INTO review_questions (id, organization_id, task_id, run_id, n, category, finding_id,
					question, why_it_matters, evidence_checked, needed_from, addressee)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT (run_id, n) DO NOTHING`,
				id, org, taskID, runID, i+1, category, finding, q.Question, q.Why, q.Evidence, q.NeededFrom, addressee)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			payload := map[string]any{"questionId": id, "n": i + 1, "category": category, "neededFrom": q.NeededFrom, "addressee": addressee}
			if finding != nil {
				payload["findingId"] = *finding
			}
			if _, err := ledger.Append(ctx, tx, ledger.Event{
				Type: delivery.EvReviewQuestionRaised, OrganizationID: org, ProjectID: projectID, TaskID: taskID, RunID: runID,
				ActorType: ledger.ActorAgent, ActorID: runID, Source: ledger.SourceRunner, CorrelationID: taskID, Payload: payload,
			}); err != nil {
				return err
			}
		}
	}
	_, err = ledger.Append(ctx, tx, ledger.Event{
		Type: delivery.EvReviewCompleted, OrganizationID: org, ProjectID: projectID, TaskID: taskID, RunID: runID,
		ActorType: ledger.ActorAgent, ActorID: runID, Source: ledger.SourceRunner, CorrelationID: taskID,
		Payload: map[string]any{"phase": phase, "count": len(findings), "bySeverity": counts, "unverified": unverified},
	})
	return err
}

// NotifyFinished signals each workflow whose phase Run has finished but has
// not yet been told. A sweep rather than a hook on the status change, so a
// Run ended by any path — including one this process never saw — still
// wakes its workflow. The signal's key makes a repeat harmless.
//
// key names this finish, for the signal's idempotency: a Run taken back up
// after it failed or was aborted finishes again, and that is a new signal.
func NotifyFinished(ctx context.Context, database *db.DB, signal func(ctx context.Context, org, workflowRunID, runID, status, key string) error) (int, error) {
	children, err := settleCollectedChildren(ctx, &delivery.Store{DB: database})
	if err != nil {
		return 0, err
	}
	type finished struct{ ID, Org, Status, WorkflowRunID, Key string }
	var runs []finished
	if err := database.InSystem(ctx, "phase-notifier", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.organization_id, r.status::text, w.id,
				'phase-finished:' || r.id || CASE WHEN r.finishes > 0 THEN ':' || r.finishes ELSE '' END
			FROM runs r
			-- The delivery of the Run's own attempt: one started over is
			-- not told of an earlier attempt's Runs. (A delivery from
			-- before attempts were kept in its state is any attempt's.)
			JOIN workflow_runs w ON w.task_id = r.task_id AND w.organization_id = r.organization_id
			  AND COALESCE(NULLIF(w.state->>'attempt', '')::int, r.attempt) = r.attempt
			WHERE r.phase IS NOT NULL AND r.source_kind IS NULL AND r.status IN ('completed', 'failed', 'aborted')
			  AND r.phase_notified_at IS NULL AND w.status = 'waiting'
			  -- Work that changes no code is judged by what it published, so
			  -- that waits for lux to report it. Work on code is judged by its
			  -- commits, and does not wait on lux's snapshot upload.
			  AND (r.artifacts_due_at IS NULL OR EXISTS (SELECT 1 FROM task_repositories wr
			       WHERE wr.task_id = r.task_id AND wr.access = 'write'))
			ORDER BY r.ended_at LIMIT 50`)
		if err != nil {
			return err
		}
		runs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[finished])
		return err
	}); err != nil {
		return 0, err
	}
	handled := children
	for _, r := range runs {
		if err := signal(ctx, r.Org, r.WorkflowRunID, r.ID, r.Status, r.Key); err != nil {
			// One workflow that cannot be signalled must not stall the rest.
			continue
		}
		if err := database.InSystem(ctx, "phase-notifier", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE runs SET phase_notified_at = now() WHERE id = $1`, r.ID)
			return err
		}); err != nil {
			return handled, err
		}
		handled++
	}
	return handled, nil
}

func nullableInt(n int) any {
	if n <= 0 {
		return nil
	}
	return n
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// approvedRepoTold is what an agent is told of a repository a person
// approved for it, checked out at path; write, when it may change it.
func approvedRepoTold(name, path string, write bool) string {
	return approvedRepo.Render(struct {
		Name, Path string
		Write      bool
	}{name, path, write})
}

// approvedTold is what an agent is told when a person approved its
// requests for repositories: each one's approvedRepoTold.
func approvedTold(told []string) string { return approved.Render(told) }

// What a Run is told of repositories a person approved for it.
var (
	approved     = delivery.MustText("notices/told/approved")
	approvedRepo = delivery.MustText("notices/told/approved-repo")
)
