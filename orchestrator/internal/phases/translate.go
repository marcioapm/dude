package phases

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/capabilities"
	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// Events the translator writes: the vocabulary the chat view renders.
const (
	evAgentMessage       = "agent.message"
	evAgentThought       = "agent.thought"
	evPromptDelivered    = "agent.prompt.delivered"
	evToolCalled         = "agent.tool.called"
	evToolCompleted      = "agent.tool.completed"
	evPlanUpdated        = "agent.plan.updated"
	evModelRequestDone   = "agent.model.request.completed"
	evSessionStarted     = "agent.session.started"
	evSessionReplaced    = "agent.session.replaced"
	evAgentWarning       = "agent.warning"
	evSessionStopped     = "agent.session.stopped"
	evRunStarted         = "run.started"
	evRuntimeStopped     = "runtime.stopped"
	evDirectiveDelivered = "run.directive.delivered"
	evDirectiveAccepted  = "run.directive.accepted"
	evDirectiveFailed    = "run.directive.failed"
	evNetworkRefused     = "agent.network.refused"
	// A child session's (subagent's) life, nested under the parent's call
	// that started it (translate_children.go).
	evChildStarted       = "agent.child.started"
	evChildToolCalled    = "agent.child.tool.called"
	evChildToolCompleted = "agent.child.tool.completed"
	evChildMessage       = "agent.child.message"
	evChildWaiting       = "agent.child.waiting"
	evChildEnded         = "agent.child.ended"
	// inputConsumed: directiveReceipt's name for a lux.input.consumed.
	inputConsumed = "consumed"
)

// translator turns one lux Run's output into dude's ledger, and into the
// Run's own state: whether its turn is done, what its checkout started from,
// what its push did.
//
// It sees frames in order, in batches, each batch inside the transaction
// that advances the cursor past it. What it keeps in memory between frames
// (the reply being streamed, the tool calls seen) is either saved with the
// cursor or rebuilt from the database when following starts, so a restart
// neither repeats nor loses anything.
type translator struct {
	childOutputGeneration int64
	run                   phaseRun
	// The placement whose agent session is established. A resumed agent
	// replays its conversation while it loads, and that replay is already in
	// the ledger.
	sessionEpoch int
	// Reply text streamed since the last complete message. Chunks are
	// fragments of words; the ledger records messages.
	message strings.Builder
	// Thinking streamed since the last complete thought, kept the same way.
	thought strings.Builder
	// Tool calls already recorded, by id, with the name they were recorded
	// under: a command that streams many progress updates is one call in the
	// ledger, and its completion — which carries no title — keeps the name.
	// A plan's calls are here too, as planCall, so their completions are
	// known for what they are.
	seenCalls map[string]string
	// ACP calls' names from their pending announcements, by id, until they
	// end: a GitHub read whose later updates name no tool is still one.
	// Not kept across a restart; the read's output says what it is too.
	announced map[string]string
	// The task is recorded once per Run, whatever lux acknowledges again.
	promptSeen bool
	// What the agent reported using, written with the cursor.
	usage runUsage
	// The agent did something in this batch: it is not idle.
	active bool
	// Tool calls started and not yet finished, by id, written with the
	// cursor: an agent in a long command is working, however quiet.
	openCalls map[string]bool
	// The Run's own Codex wait calls, by id, with the child ids each waits
	// on (receiverThreadIds); empty is all its spawned agents, as Codex
	// 0.144.1 sends it. Rebuilt by load from the calls' recorded input.
	waitsOn map[string][]string
	// The epochs whose first busy and first output were looked for and
	// settled, so each is looked for once per placement and not on every
	// chunk; and those looked for in this batch and not settled yet, looked
	// for again in the next (resumes.go).
	busyEpoch, outputEpoch int
	unsettled              map[unsettledKey]bool
	// Resumes to follow up once the batch commits, by epoch: true to read
	// lux's placements first (resumes.go).
	resumes map[int]bool
	// Stamps this batch could not write in its budget, for the follow-up
	// to write once it commits (resumes.go).
	late []lateStamp
	// A session's refused names said so far (refused).
	sessionRefused map[string]bool
	// The placement the last record came from: the one a turn failed in.
	epoch int
	// What a Claude Code or Codex turn needs remembered between batches,
	// saved as runs.harness_state.
	harnessState
	// What this batch did to runs.children, written by save.
	facts childFacts
	// The Run records no project secret names: its text has nothing to
	// redact. Fixed once its lux Run exists (recordGiven), so load reads it.
	noSecrets bool
	// Adds to a completion of the Run's own call before it is recorded
	// (AutomationFeed: dude's record of the call); nil for a Run.
	completing func(ctx context.Context, tx pgx.Tx, payload map[string]any) error
	// An automation run's calls its end already aborted: a later start or
	// completion of one (a final read after a cancel) records nothing.
	closed map[string]bool
}

// harnessState is runs.harness_state: Claude Code's running cost for its
// session, the last of it recorded, and its plan as TaskCreate and
// TaskUpdate built it, with the number the next task gets; the half of a
// Claude turn's end that has arrived (claudeTurnEnd), and the idle held
// until the other half; the tokens of the Codex turn in progress; and why
// the turn in progress failed, from a harness line that said so, which its
// end fails the Run with.
type harnessState struct {
	claudeCost     float64
	claudeCostSeen float64
	claudeTasks    []map[string]any
	claudeTaskNext int
	claudeHalf     string
	claudeUsage    *claudeUsage
	claudeIdle     bool
	codexTurn      codexTokens
	turnError      string
	// The child sessions seen (translate_children.go), by child id; the
	// Run's own Codex thread; and, per Codex thread, its spawn calls whose
	// agent has not said which thread it is yet.
	Children    map[string]*childState
	codexThread string
	codexSpawns map[string][]codexSpawn
	talkerState
	stopState
	// What the Run's init printed, and a setup script that failed in it.
	init InitOutput
	// OpenCode 2 (translate_opencode2.go): its tools' names from their
	// announcements, by open call, and its child sessions.
	oc2State
	// The cost earlier ACP sessions of this Run's harness recorded: the
	// current session's running total (usageUpdate) counts on top of it.
	// Set when lux replaces the session (acpSessionStarted).
	acpCostBase float64
}

// talkerState is the part of harness_state a conductor or session agent
// keeps across its parks and resumes, stored under these JSON names as they
// are (harnessStateJSON embeds it).
type talkerState struct {
	// An automation run's calls still running: their output so far, by
	// call id, shown live and kept on an aborted completion.
	PartialTools map[string]map[string]any `json:"partialTools,omitempty"`
	// Its turns failed in a row (turnFailed), and whether the turn that
	// ended last was one: a turn that did not fail resets the count.
	FailedTurns int  `json:"failedTurns,omitempty"`
	LastFailed  bool `json:"lastFailed,omitempty"`
	// The retries of the turn in progress after temporary model errors
	// (retryTurn); a turn that ends without failing resets it.
	TurnRetries int `json:"turnRetries,omitempty"`
	// What lux last warned about the agent (lux.warning), and in which
	// placement: the reason for a session replaced in that placement only.
	Warning      string `json:"warning,omitempty"`
	WarningEpoch int    `json:"warningEpoch,omitempty"`
	// The agent's current harness session (session), "" on a Run from
	// before it was kept here.
	SessionID string `json:"sessionId,omitempty"`
}

type codexTokens struct {
	Input, Cached, Output int64
}

type harnessStateJSON struct {
	ClaudeCost     float64                 `json:"claudeCost,omitempty"`
	ClaudeCostSeen float64                 `json:"claudeCostSeen,omitempty"`
	ClaudeTasks    []map[string]any        `json:"claudeTasks,omitempty"`
	ClaudeTaskNext int                     `json:"claudeTaskNext,omitempty"`
	ClaudeHalf     string                  `json:"claudeHalf,omitempty"`
	ClaudeUsage    *claudeUsage            `json:"claudeUsage,omitempty"`
	ClaudeIdle     bool                    `json:"claudeIdle,omitempty"`
	CodexTurn      *codexTokens            `json:"codexTurn,omitempty"`
	TurnError      string                  `json:"turnError,omitempty"`
	Children       map[string]*childState  `json:"children,omitempty"`
	CodexThread    string                  `json:"codexThread,omitempty"`
	CodexSpawns    map[string][]codexSpawn `json:"codexSpawns,omitempty"`
	Init           *InitOutput             `json:"init,omitempty"`
	AcpCostBase    float64                 `json:"acpCostBase,omitempty"`
	talkerState
	stopState
	oc2State
}

func (h harnessState) MarshalJSON() ([]byte, error) {
	j := harnessStateJSON{ClaudeCost: h.claudeCost, ClaudeCostSeen: h.claudeCostSeen, ClaudeTasks: h.claudeTasks,
		ClaudeTaskNext: h.claudeTaskNext, ClaudeHalf: h.claudeHalf, ClaudeUsage: h.claudeUsage, ClaudeIdle: h.claudeIdle, TurnError: h.turnError,
		Children: h.Children, CodexThread: h.codexThread, CodexSpawns: h.codexSpawns, AcpCostBase: h.acpCostBase,
		talkerState: h.talkerState, stopState: h.stopState, oc2State: h.oc2State}
	if h.codexTurn != (codexTokens{}) {
		j.CodexTurn = &h.codexTurn
	}
	if h.init != (InitOutput{}) {
		j.Init = &h.init
	}
	return json.Marshal(j)
}

func (h *harnessState) UnmarshalJSON(b []byte) error {
	var j harnessStateJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*h = harnessState{claudeCost: j.ClaudeCost, claudeCostSeen: j.ClaudeCostSeen, claudeTasks: j.ClaudeTasks,
		claudeTaskNext: j.ClaudeTaskNext, claudeHalf: j.ClaudeHalf, claudeUsage: j.ClaudeUsage, claudeIdle: j.ClaudeIdle, turnError: j.TurnError,
		Children: j.Children, codexThread: j.CodexThread, codexSpawns: j.CodexSpawns, acpCostBase: j.AcpCostBase,
		talkerState: j.talkerState, stopState: j.stopState, oc2State: j.oc2State}
	// Legacy tasks used their original one-based position as identity.
	for i, task := range h.claudeTasks {
		id, _ := task["id"].(string)
		if id == "" {
			id = strconv.Itoa(i + 1)
			task["id"] = id
		}
		if n, err := strconv.Atoi(id); err == nil {
			h.claudeTaskNext = max(h.claudeTaskNext, n)
		}
	}
	if j.CodexTurn != nil {
		h.codexTurn = *j.CodexTurn
	}
	if j.Init != nil {
		h.init = *j.Init
	}
	return nil
}

// replaying: a resumed agent loading its session replays the conversation,
// which is already recorded.
func (t *translator) replaying(epoch int) bool {
	return epoch > t.sessionEpoch && t.sessionEpoch != 0
}

// runUsage is the Run's usage as the agent reported it. Context is the
// conversation's latest size — stamped on each message, so the chat shows
// how full it was then — and cost the running total; the token counts are
// sums over its turns.
type runUsage struct {
	cost                                 float64
	context                              int64
	input, output, cacheRead, cacheWrite int64
}

// planCall marks a plan's calls in seenCalls: recorded as plans, not tools.
const planCall = "(plan)"

// promptRequestID is the id lux acknowledges the task itself under, as
// opposed to a person's steering.
const promptRequestID = "prompt"

// load restores what the translator keeps between batches.
func (t *translator) load(ctx context.Context, tx pgx.Tx) error {
	var message, thought string
	var open []string
	var state []byte
	u := &t.usage
	// Store this row's share: the harness total less its inherited base.
	if err := tx.QueryRow(ctx, `SELECT agent_session_epoch, agent_message_buffer, agent_thought_buffer, open_tool_calls,
		(agent_cost_usd + agent_cost_base)::float8, context_tokens, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, harness_state,
		cardinality(project_secret_names) = 0
		FROM runs WHERE id = $1`, t.run.ID).
		Scan(&t.sessionEpoch, &message, &thought, &open, &u.cost, &u.context, &u.input, &u.output, &u.cacheRead, &u.cacheWrite, &state,
			&t.noSecrets); err != nil {
		return err
	}
	if err := json.Unmarshal(state, &t.harnessState); err != nil {
		return err
	}
	t.message.WriteString(message)
	t.thought.WriteString(thought)
	t.openCalls = make(map[string]bool, len(open))
	for _, id := range open {
		t.openCalls[id] = true
	}
	rows, err := tx.Query(ctx, `SELECT event_type, COALESCE(payload->>'callId', ''), COALESCE(payload->>'tool', ''),
		COALESCE(payload->'input'->'agents', '[]')
		FROM events WHERE run_id = $1 AND event_type IN ($2, $3, $4)`, t.run.ID, evToolCalled, evPlanUpdated, evPromptDelivered)
	if err != nil {
		return err
	}
	seen, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Type, ID, Tool string
		Agents         []string
	}])
	t.seenCalls = make(map[string]string, len(seen))
	t.waitsOn = map[string][]string{}
	for _, e := range seen {
		switch e.Type {
		case evToolCalled:
			t.seenCalls[e.ID] = e.Tool
			if e.Tool == "wait" && t.openCalls[e.ID] {
				t.waitsOn[e.ID] = e.Agents
			}
		case evPlanUpdated:
			t.seenCalls[e.ID] = planCall
		case evPromptDelivered:
			t.promptSeen = true
		}
	}
	return err
}

// save records what the translator holds — the reply and thought in
// progress, the usage so far, the tool calls still running, whether the
// agent did anything — with the cursor past the frames that produced it,
// in one update in the batch's transaction. cursor "" keeps the stored one.
func (t *translator) save(ctx context.Context, tx pgx.Tx, cursor string, afterEvent int64) error {
	u := t.usage
	open := slices.Sorted(maps.Keys(t.openCalls))
	state, err := json.Marshal(t.harnessState)
	if err != nil {
		return err
	}
	// The harness's task list is the agent's text too. The message and
	// thought buffers are not redacted here: a value split across chunks
	// is whole only when flushText records it, and the buffers are never
	// shown.
	red, err := ledger.Redactor(ctx, tx, t.run.ID)
	if err != nil {
		return err
	}
	state = red.JSON(state)
	touched, dropped, allGone, kept := t.facts.args()
	// Each open call keeps the time it was first seen open
	// (open_tool_calls_at): what "open for how long" is measured from. A
	// child's line (runs.children) is stamped when its event was saved.
	_, err = tx.Exec(ctx, `UPDATE runs SET agent_message_buffer = $2, agent_thought_buffer = $3,
		agent_cost_usd = GREATEST($4 - agent_cost_base, 0), context_tokens = $5, input_tokens = $6, output_tokens = $7,
		cache_read_tokens = $8, cache_write_tokens = $9, open_tool_calls = $10,
		open_tool_calls_at = COALESCE((SELECT jsonb_object_agg(c, COALESCE(open_tool_calls_at->c, to_jsonb(now())))
			FROM unnest($10::text[]) c), '{}'),
		agent_active_at = CASE WHEN $11 THEN now() ELSE agent_active_at END,
		idle_nudged_at = CASE WHEN $11 THEN NULL ELSE idle_nudged_at END,
		stuck_fingerprint = CASE WHEN $11 AND stuck_fingerprint LIKE 'silent:%' THEN NULL ELSE stuck_fingerprint END,
		lux_cursor = COALESCE(NULLIF($12, ''), lux_cursor), lux_after_event = GREATEST(lux_after_event, $13),
		-- Keeps the row's stoppedInARow (parkStopped's), which a
		-- follower that loaded the row before the park must not write back.
		harness_state = $14::jsonb || CASE WHEN harness_state ? 'stoppedInARow'
			THEN jsonb_build_object('stoppedInARow', harness_state->'stoppedInARow') ELSE '{}' END,
		children = (CASE WHEN $17 THEN COALESCE((SELECT jsonb_object_agg(key, value) FROM jsonb_each(children)
					WHERE $18::jsonb ? key), '{}') ELSE children - $16::text[] END)
			|| COALESCE((SELECT jsonb_object_agg(key, value || jsonb_build_object('lastEventAt', now()))
				FROM jsonb_each($18::jsonb) WHERE NOT (children ? key)), '{}')
			|| COALESCE((SELECT jsonb_object_agg(key, value || jsonb_build_object('lastEventAt', now()))
				FROM jsonb_each($15::jsonb)), '{}')
		WHERE id = $1`,
		t.run.ID, t.message.String(), t.thought.String(), u.cost, u.context, u.input, u.output, u.cacheRead, u.cacheWrite,
		db.NonNil(open), t.active, cursor, afterEvent, state, touched, dropped, allGone, kept)
	t.active = false
	t.facts = childFacts{}
	t.unsettled = nil
	return err
}

func (t *translator) apply(ctx context.Context, tx pgx.Tx, s *Syncer, f lux.Frame) error {
	switch f.Kind {
	case "lux":
		return t.luxEvent(ctx, tx, s, f)
	case "record":
		if f.Epoch > 0 {
			t.epoch = f.Epoch
		}
		was := t.init
		t.init.Record(f)
		if err := t.setupProgress(ctx, tx, s, f, was); err != nil {
			return err
		}
		if f.Event != nil {
			return t.agentEvent(ctx, tx, s, f)
		}
		// Plain stdout is the reply text, which the structured events already
		// carry; stderr is diagnostics, not conversation.
		return nil
	case "gap":
		return s.event(ctx, tx, t.run, evRuntimeStopped, ledger.ActorSystem,
			map[string]any{"status": "lost", "reason": f.Reason})
	}
	return nil
}

// backFromAway (SQL, over runs) is a stall clock column moved on by the
// time the Run was away from running (left_running_at), capped at now();
// NULL stays NULL (LEAST alone would make it now()), and a Run never away
// keeps it.
func backFromAway(col string) string {
	return `CASE WHEN ` + col + ` IS NULL OR left_running_at IS NULL THEN ` + col +
		` ELSE LEAST(` + col + ` + (now() - left_running_at), now()) END`
}

// luxEvent handles lux's own lifecycle events.
func (t *translator) luxEvent(ctx context.Context, tx pgx.Tx, s *Syncer, f lux.Frame) error {
	var d map[string]any
	_ = json.Unmarshal(f.EventData, &d)
	str := func(k string) string { v, _ := d[k].(string); return v }

	switch f.EventType {
	case "state":
		// A Run lux is moving to another host stops on the way, and is
		// resumed by lux itself: recorded as resuming, not over.
		state := lux.Recorded(str("state"), str("reason"))
		// The stall clocks count only time running. Leaving running stamps
		// left_running_at; the next entry into running moves each clock on
		// by the time away, capped at now, so a move between hosts keeps
		// the running time before it and drops its wait. The clocks: no
		// change in files (files_changed_at), the agent's last activity
		// (agent_active_at), and the last report (stall_reported_at, so
		// run_stalled still compares like with like), and each open call
		// and its child's last event.
		// A first start, never away, dates its files now.
		// A silent report's facts end in its silence's start (stallFacts):
		// when that is the silence the clocks move on, it moves with them,
		// so a move is not a change of facts. Another silence stays put.
		var was string
		var away bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(lux_state, ''), left_running_at IS NOT NULL FROM runs WHERE id = $1 FOR UPDATE`,
			t.run.ID).Scan(&was, &away); err != nil {
			return err
		}
		var facts, since *string
		if state == "running" {
			if err := tx.QueryRow(ctx, `SELECT r.stall_fingerprint, extract(epoch FROM `+silentSince+`)::text
				FROM runs r WHERE r.id = $1 AND r.left_running_at IS NOT NULL`, t.run.ID).Scan(&facts, &since); err != nil && err != pgx.ErrNoRows {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE runs r SET lux_state = $2,
			started_at = CASE WHEN $2 = 'running' THEN COALESCE(started_at, now()) ELSE started_at END,
			files_changed_at = CASE WHEN $2 = 'running' THEN COALESCE(`+backFromAway("files_changed_at")+`, now())
				ELSE files_changed_at END,
			agent_active_at = CASE WHEN $2 = 'running' THEN `+backFromAway("agent_active_at")+` ELSE agent_active_at END,
			stall_reported_at = CASE WHEN $2 = 'running' THEN `+backFromAway("stall_reported_at")+` ELSE stall_reported_at END,
			open_tool_calls_at = CASE WHEN $2 = 'running' AND left_running_at IS NOT NULL
				THEN COALESCE((SELECT jsonb_object_agg(key, to_jsonb(`+backFromAway("value::timestamptz")+`))
					FROM jsonb_each_text(open_tool_calls_at)), '{}') ELSE open_tool_calls_at END,
			children = CASE WHEN $2 = 'running' AND left_running_at IS NOT NULL
				THEN COALESCE((SELECT jsonb_object_agg(key, value || jsonb_build_object('lastEventAt',
					`+backFromAway("(value->>'lastEventAt')::timestamptz")+`)) FROM jsonb_each(children)), '{}') ELSE children END,
			left_running_at = CASE WHEN $2 = 'running' THEN NULL
				WHEN lux_state = 'running' THEN now() ELSE left_running_at END,
			status = CASE WHEN $2 = 'running' AND status IN ('scheduled', 'starting') THEN 'running'::run_status ELSE status END
			WHERE id = $1`, t.run.ID, state); err != nil {
			return err
		}
		// Waiting for a host, or no longer: the Run page reads why again
		// (its waitingReason), as a preview's state change has it do. Back
		// from away (left_running_at set: a move or a resume, often through
		// scheduled or starting rather than a wait) is announced once, so
		// the chat's start ends even if the agent stays idle.
		if lux.Waiting(state) || lux.Waiting(was) || state == "running" && away {
			if err := s.event(ctx, tx, t.run, EvServersChanged, ledger.ActorSystem,
				map[string]any{"taskId": t.run.TaskID, "runId": t.run.ID, "change": "state", "luxState": state}); err != nil {
				return err
			}
		}
		if facts != nil && since != nil && strings.HasSuffix(*facts, "|"+*since) {
			if _, err := tx.Exec(ctx, `UPDATE runs r SET stall_fingerprint = $2 || extract(epoch FROM `+silentSince+`)::text
				WHERE r.id = $1`, t.run.ID, strings.TrimSuffix(*facts, *since)); err != nil {
				return err
			}
		}
		if state == "running" {
			t.resumeRunning(ctx, tx, s, f.Epoch)
		}
		if state == "running" && t.run.Status == statusScheduled {
			t.run.Status = statusRunning
			if err := t.stateSeen(ctx, tx, s, state, str("reason"), f.Epoch); err != nil {
				return err
			}
			return s.event(ctx, tx, t.run, evRunStarted, ledger.ActorSystem, map[string]any{"status": statusRunning})
		}
		if lux.Terminal(state) {
			// Stopped, parked or paused: a turn retry pending is over with
			// the turn (the sweep's pause clears the stored count too; this
			// save must not write it back).
			t.TurnRetries = 0
			// A start that failed names the stage it failed in.
			stage, err := t.failedStage(ctx, tx, f.Epoch, was)
			if err != nil {
				return err
			}
			return t.ended(ctx, tx, s, state, str("reason"), stage, f.Epoch)
		}
		return t.stateSeen(ctx, tx, s, state, str("reason"), f.Epoch)
	case evLuxDiskExceeded:
		var d struct{ UsedBytes, LimitBytes int64 }
		_ = json.Unmarshal(f.EventData, &d)
		return t.stopSeen(ctx, tx, s, luxStop{Reason: "disk", Epoch: f.Epoch, UsedBytes: d.UsedBytes, LimitBytes: d.LimitBytes})
	case evLuxOOMKill:
		var d struct {
			Count      int   `json:"count"`
			LimitBytes int64 `json:"limitBytes"`
		}
		_ = json.Unmarshal(f.EventData, &d)
		return t.oomKilled(ctx, tx, s, f.Epoch, d.Count, d.LimitBytes)
	case "exited":
		if str("reason") == "oom" {
			return t.stopSeen(ctx, tx, s, luxStop{Reason: "oom", Epoch: f.Epoch})
		}
	case "stage":
		return t.stage(ctx, tx, s, f)
	case "git.clone":
		if err := s.event(ctx, tx, t.run, "git.clone", ledger.ActorSystem, d); err != nil {
			return err
		}
		// A repository added at a resume (only those carry a request id):
		// the approval for it, on this Run, is settled by name — cloned, or
		// failed, when lux has dropped it and the agent goes on without it.
		if str("requestId") == "" {
			return nil
		}
		if err := t.settleClone(ctx, tx, s, str("repo"), str("status"), str("error")); err != nil {
			return err
		}
		// The turn it held, if it ended waiting on this one, is done now.
		return t.turnDone(ctx, tx, s, true)
	case "git.checkout":
		// What each checkout started from, the first time it was made; a
		// resume leaves the checkout as the agent left it.
		if _, err := tx.Exec(ctx, `UPDATE runs SET base_shas = jsonb_build_object($2::text, $3::text) || base_shas
			WHERE id = $1`, t.run.ID, str("repo"), str("base")); err != nil {
			return err
		}
		return s.event(ctx, tx, t.run, "git.checkout", ledger.ActorSystem, d)
	case "git.push":
		if t.run.conductor() {
			// A publish the conductor asked for (edits.go).
			return publishPushed(ctx, tx, str("requestId"), "", f.EventData)
		}
		// Only the push this finish asked for — recorded or not yet (lux can
		// answer before dude has written that it asked): one an earlier turn
		// asked for, before the Run was aborted and taken back up, is not
		// this work.
		if str("requestId") != cmp.Or(t.run.PushRequestID, pushRequest(t.run)) {
			return nil
		}
		raw, _ := json.Marshal(d)
		_, err := tx.Exec(ctx, `UPDATE runs SET push_result = $2::jsonb WHERE id = $1`, t.run.ID, raw)
		return err
	case "git.sync":
		if err := recordSyncedBase(ctx, tx, t.run.ID, f.EventData); err != nil {
			return err
		}
		if err := syncedBase(ctx, tx, t.run, d); err != nil {
			return err
		}
		if t.run.conductor() {
			return t.checkoutSynced(ctx, tx, f.EventData)
		}
	case "dns":
		if allowed, _ := d["allowed"].(bool); !allowed {
			return t.refused(ctx, tx, s, strings.TrimSuffix(strings.ToLower(str("name")), "."))
		}
	case "artifact.published":
		return t.artifactPublished(ctx, tx, f)
	}
	if strings.HasPrefix(f.EventType, "server.") {
		// A server of the agent's Run changed (a person started it, it became
		// ready, the Run moved and it stopped): the browser reads it again.
		r := t.run
		return ServerEvent(ctx, tx, r.Org, r.ProjectID, r.TaskID, r.ID, f.EventType, f.EventData)
	}
	return nil
}

// artifactPublished records a file the agent published as soon as lux can
// serve it, while the Run goes on. The final diff is left to the stop-time
// sweep, which records it as the Run's diff; anything outside
// PublishedPrefix (artifacts.paths) is not for people.
func (t *translator) artifactPublished(ctx context.Context, tx pgx.Tx, f lux.Frame) error {
	var ev struct {
		ID string `json:"artifactId"`
		lux.Artifact
	}
	if json.Unmarshal(f.EventData, &ev) != nil || ev.ID == "" ||
		!strings.HasPrefix(ev.Path, lux.PublishedPrefix) || strings.HasPrefix(ev.Path, FinalDiffPrefix) {
		return nil
	}
	art := ev.Artifact
	art.ID, art.Epoch = ev.ID, cmp.Or(f.Epoch, 1)
	return recordArtifact(ctx, tx, artifactRun{
		Org: t.run.Org, ProjectID: t.run.ProjectID, TaskID: t.run.TaskID, SessionID: t.run.SessionID, ID: t.run.ID,
	}, art)
}

// refused records a name lux would not resolve for the Run's agent: kept
// for its project's Network page, and said on the Run the first time. lux
// reports each distinct lookup once, but a replayed stream reports it
// again. What it answered is not kept. Past maxRefusedNames distinct names
// a Run's are neither kept nor said: lux does not bound refused lookups,
// and an agent resolving random names would fill the table and the Run.
// A session's Run has no project page to list them: it is only told, its
// names counted in this follow alone.
func (t *translator) refused(ctx context.Context, tx pgx.Tx, s *Syncer, name string) error {
	if name == "" || len(name) > 253 {
		return nil
	}
	role := delivery.PromptRoleFor(t.run.Phase, t.run.Role)
	if t.run.ProjectID == "" {
		if t.sessionRefused[name] || len(t.sessionRefused) >= maxRefusedNames {
			return nil
		}
		if t.sessionRefused == nil {
			t.sessionRefused = map[string]bool{}
		}
		t.sessionRefused[name] = true
	} else {
		err := tx.QueryRow(ctx, `INSERT INTO agent_egress_refusals (run_id, name, organization_id, project_id, role)
			SELECT $1, $2, $3, $4, $5
			WHERE (SELECT count(*) FROM agent_egress_refusals WHERE run_id = $1) < $6
			ON CONFLICT (run_id, name) DO NOTHING
			RETURNING true`, t.run.ID, name, t.run.Org, t.run.ProjectID, role, maxRefusedNames).Scan(new(bool))
		if err == pgx.ErrNoRows {
			return nil // seen before, or past the cap
		} else if err != nil {
			return err
		}
	}
	return s.event(ctx, tx, t.run, evNetworkRefused, ledger.ActorSystem, map[string]any{"name": name, "role": role})
}

// maxRefusedNames is how many distinct refused names a Run keeps.
const maxRefusedNames = 100

// ended: the container stopped without dude asking — the agent crashed,
// timed out, or its host died. A phase whose turn was already done is
// finished by the sweep, and one dude stopped is dude's business; any other
// has failed. One lux stopped at its time limit is not kept: its running
// time is spent, so a resume would be stopped again at once. A start that
// failed before the agent ran says the stage it was in (stage, "" when
// unknown) and lux's own reason. A reason lux gave for stopping the Run
// (luxStopWords) is said first, the agent's held failure after it.
func (t *translator) ended(ctx context.Context, tx pgx.Tx, s *Syncer, state, reason, stage string, epoch int) error {
	// A conductor or session agent lux can resume, with a session to
	// reload, is parked by the sweep (betweenTurns), not failed.
	if t.run.talker() && !lux.Terminated(state) && t.sessionEpoch > 0 {
		return nil
	}
	if reason == "" {
		reason = state
	}
	why, event := "the agent's run ended before finishing its task: "+reason, reason
	stop, broken := t.stopOf(state, reason, epoch), t.Broken
	var more map[string]any
	var setup *SetupFailure
	switch {
	case stop != nil:
		failure, agentErr := "", ""
		if broken != nil {
			failure, agentErr = broken.Error, broken.AgentError
		}
		sized, held, err := t.holdForLux(ctx, tx, *stop, failure, agentErr)
		if held || err != nil {
			return err
		}
		stop = &sized
		why = luxStopWords(*stop, s.timeout())
		if failure != "" {
			why += "; " + failure
		}
		if lux.Moved(stop.Reason) {
			// A move lux ended the Run at instead (a resumePolicy that does
			// not resume it): lux's own reason says so.
			why += "; then its run ended: " + reason
		}
		event, more = why, stopPayload(*stop, agentErr)
	case broken != nil && broken.Moved == "" && broken.Epoch == epoch && t.run.oomResizable():
		// lux can end the Run before its memory.oom_kill is read: the turn
		// stays held for heldWait, for the kill or failBroken to decide.
		broken.Ended = reason
		return nil
	case broken != nil:
		why = broken.Error + "; then its run ended: " + reason
		event, more = why, map[string]any{"agentError": broken.AgentError}
	case t.init.Failed != nil && t.init.Failed.Epoch == epoch:
		// init-failed: lux's reason is only "exit code N".
		setup = t.init.Failed
		why = setup.Reason()
		event = why
	}
	t.Broken = nil
	keep := stop == nil || stop.Reason != luxTimeout
	red, err := ledger.Redactor(ctx, tx, t.run.ID)
	if err != nil {
		return err
	}
	// The harness's own words can quote what the agent ran, and a setup
	// script's output anything its repository printed.
	why, event = red.String(why), red.String(event)
	if setup != nil {
		more = map[string]any{"setup": map[string]any{"repository": setup.Repository, "exitCode": setup.ExitCode, "output": red.String(setup.Output)}}
	}
	tag, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', error = $2, ended_at = now(), keep = $3
		WHERE id = $1 AND status NOT IN ('completed', 'failed', 'aborted', 'paused')
		  AND lux_stop_reason IS NULL AND turn_done_at IS NULL`,
		t.run.ID, why, keep)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if stage != "" {
		if more == nil {
			more = map[string]any{}
		}
		more["stage"], more["reason"] = stage, reason
	}
	return s.failedTxWith(ctx, tx, t.run, event, more)
}

// luxTimeout is the reason lux gives a Run it failed past its spec's timeout.
const luxTimeout = "timeout"

// shimEvent handles what lux's shim reports about the agent. These come in
// the record stream, in order with the agent's own messages — unlike lux's
// lifecycle events, which trail them. The order matters: "idle" must be
// seen after the reply it ends, or the reply is read before it is recorded.
func (t *translator) shimEvent(ctx context.Context, tx pgx.Tx, s *Syncer, typ string, data map[string]any, epoch int) error {
	str := func(k string) string { v, _ := data[k].(string); return v }
	switch typ {
	case "lux.session":
		return t.session(ctx, tx, s, str("sessionId"), epoch)
	case "lux.warning":
		// What lux says went wrong around the agent, as it says it: a
		// session it could not reload among them (session).
		t.Warning, t.WarningEpoch = str("message"), epoch
		return s.event(ctx, tx, t.run, evAgentWarning, ledger.ActorSystem, map[string]any{"message": t.Warning})
	case "lux.activity":
		return t.activity(ctx, tx, s, str("activity"), epoch)
	case recordCompacted:
		return t.recordLuxCompaction(ctx, tx, s, data)
	case lux.RecordInputConsumed, lux.RecordInputFailed:
		if str("requestId") == promptRequestID {
			return t.briefingReceipt(ctx, tx, typ, data)
		}
		return t.directiveReceipt(ctx, tx, s, typ, data)
	case lux.RecordInput:
		// The task itself: recorded when the agent has it, as lux delivered
		// it — from its first answer.
		if str("requestId") == promptRequestID {
			if err := t.briefingReceipt(ctx, tx, typ, data); err != nil {
				return err
			}
			// Only a first answer that has the task: accepted, or an older
			// lux's phase-less handoff. Failed and unknown phases are not.
			if phase := str("phase"); str("error") != "" || (phase != "" && phase != lux.InputAccepted) {
				return nil
			}
			// Once per Run: an agent resumed on another host is not given its
			// task again, but a lux that acknowledged it again would repeat it.
			if t.promptSeen {
				return nil
			}
			t.promptSeen = true
			// lux caps the text it relays; a prompt it cut says so.
			payload := map[string]any{"text": str("text")}
			if truncated, _ := data["truncated"].(bool); truncated {
				payload["truncated"] = true
			}
			// Where this harness lands input: what the composer promises a steer.
			if lands := landsOf(data); lands != "" {
				payload["lands"] = lands
			}
			// The images it was given with the task, for the prompt turn.
			images, err := delivery.PromptAttachmentInfo(ctx, tx, t.run.ID)
			if err != nil {
				return err
			}
			if len(images) > 0 {
				payload["attachments"] = images
			}
			return s.event(ctx, tx, t.run, evPromptDelivered, ledger.ActorSystem, payload)
		}
		return t.directiveReceipt(ctx, tx, s, typ, data)
	}
	return nil
}

// briefingReceipt applies a receipt for a conductor's first prompt to the
// wake note dude started it with, on directiveReceipt's precedence: heard
// on consumption, or on an acceptance with no receipt to follow, or an
// older lux's handoff; an acceptance with a receipt to follow is not
// heard yet. A failure puts its reasons back to pending. A consumption or
// handoff after a failure wins; an acceptance does not.
func (t *translator) briefingReceipt(ctx context.Context, tx pgx.Tx, typ string, data map[string]any) error {
	if !t.run.conductor() {
		return nil
	}
	phase, _ := data["phase"].(string)
	msg, _ := data["error"].(string)
	receipt, _ := data["receipt"].(bool)
	switch {
	case typ == lux.RecordInputConsumed:
		return delivery.BriefingHeardTx(ctx, tx, t.run.ID, true)
	case typ == lux.RecordInputFailed, phase == lux.InputFailed, phase == "" && msg != "":
		return delivery.BriefingFailedTx(ctx, tx, t.run.ID)
	case phase == "":
		return delivery.BriefingHeardTx(ctx, tx, t.run.ID, true)
	case phase == lux.InputAccepted && !receipt:
		return delivery.BriefingHeardTx(ctx, tx, t.run.ID, false)
	}
	return nil
}

// interruptAloneOf (SQL): d is an undelivered "Interrupt now" sent as the
// interrupt alone, resending the instruction whose words f ($1, of Run $2)
// carries: it settles with f.
const interruptAloneOf = `f.id = $1 AND f.run_id = $2 AND f.interrupt_only IS FALSE
	AND d.run_id = f.run_id AND d.resends = COALESCE(f.resends, f.id) AND d.interrupt_only AND d.delivered_at IS NULL`

// directiveReceipt records what lux says became of a person's steer, typ
// being the record (lux.RecordInput and those following it):
//
//   - lux.input phase "accepted": the harness took it; lands says when the
//     agent reads it (next_step, or next_turn for a harness that reads only
//     between turns). With receipt false no lux.input.consumed follows, so
//     it is delivered now.
//   - lux.input.consumed: the agent's next model step has it in context.
//   - lux.input with no phase and no error: a lux from before the phases,
//     which acknowledges once, on handoff. Delivered then, as it always was.
//   - lux.input phase "failed" (never accepted), lux.input.failed (after
//     it was), or an older lux's lux.input with an error: it will not reach
//     the agent. Except a talker's accepted input lux cancelled because it
//     stopped the Run or its agent exited (unreadAtStop): that is unread,
//     not failed.
//
// Each transition happens once per directive and Run however often lux
// repeats a receipt (a reconnect, a resumed shim): the update is guarded on
// the state it moves from, and the event is written only when a row moved.
//
// Delivered is final: a failure after it changes nothing. A failure is
// final against "accepted" (with or without receipt), which only says the
// harness took it. A delivery (consumed, or an older lux's handoff) after a
// failure wins: it is the agent's own report that it has the words, so the
// failure and its error are cleared with it and run.directive.delivered is
// written.
func (t *translator) directiveReceipt(ctx context.Context, tx pgx.Tx, s *Syncer, typ string, data map[string]any) error {
	id, _ := data["requestId"].(string)
	msg, _ := data["error"].(string)
	var phase string
	switch typ {
	case lux.RecordInputConsumed:
		phase = inputConsumed
	case lux.RecordInputFailed:
		phase = lux.InputFailed
	default:
		phase, _ = data["phase"].(string)
		if phase != "" && phase != lux.InputAccepted && phase != lux.InputFailed {
			return nil // lux.input carries no other phase
		}
		if phase == "" && msg != "" {
			phase = lux.InputFailed
		}
	}
	if phase == lux.InputFailed {
		if msg == "" {
			msg = "lux could not deliver it"
		}
		if typ == lux.RecordInputFailed && t.run.talker() && unreadAtExit(msg) {
			return unreadAtStop(ctx, tx, s, t.run, id, msg)
		}
		return failDirectiveTx(ctx, tx, s, t.run, id, msg)
	}
	receipt, _ := data["receipt"].(bool)
	if phase == lux.InputAccepted {
		lands := landsOf(data)
		tag, err := tx.Exec(ctx, `UPDATE directives SET accepted_at = now(), lands = NULLIF($3, '')
			WHERE id = $1 AND run_id = $2 AND accepted_at IS NULL AND delivered_at IS NULL AND failed_at IS NULL`, id, t.run.ID, lands)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			payload := map[string]any{"directiveId": id, "receipt": receipt}
			if lands != "" {
				payload["lands"] = lands
			}
			if err := s.event(ctx, tx, t.run, evDirectiveAccepted, ledger.ActorSystem, payload); err != nil {
				return err
			}
		}
		if receipt {
			return nil
		}
	}
	// Accepted with no receipt to follow is delivered now, unless it failed
	// first; a consumed or handoff receipt delivers even a failed one.
	overridesFailure := phase != lux.InputAccepted
	tag, err := tx.Exec(ctx, `UPDATE directives SET delivered_at = now(), accepted_at = COALESCE(accepted_at, now()),
			failed_at = NULL, error = NULL
		WHERE id = $1 AND run_id = $2 AND delivered_at IS NULL AND (failed_at IS NULL OR $3)`, id, t.run.ID, overridesFailure)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	payload := map[string]any{"directiveId": id}
	// Only a consumed receipt says when the agent read it; the other two
	// say only that it was handed over.
	if phase == inputConsumed {
		payload["read"] = true
	}
	if err := s.event(ctx, tx, t.run, evDirectiveDelivered, ledger.ActorSystem, payload); err != nil {
		return err
	}
	// A conductor's steer, read: the conductor is told.
	if err := delivery.SteerSettledTx(ctx, tx, t.run.Org, id, true, ""); err != nil {
		return err
	}
	// A peer's message, or a note change, read: recorded where it was read.
	if err := delivery.CoordinationReadTx(ctx, tx, t.run.Org, id); err != nil {
		return err
	}
	// A wake note read after its failure was counted: its reasons, back to
	// pending, are heard and not told again.
	if err := delivery.WakesHeardTx(ctx, tx, id); err != nil {
		return err
	}
	// A person's feedback it carried is the agent's now.
	if err := delivery.FeedbackHeardTx(ctx, tx, t.run.Org, id); err != nil {
		return err
	}
	// An "Interrupt now" sent as the interrupt alone (interrupt_only, see
	// deliverDirectives) has no receipt of its own: it is delivered with
	// the directive carrying its words, on the same precedence, with an
	// event flagged interruptOnly: the words were read once, here.
	return settleInterrupts(ctx, tx, s, t.run, nil, `UPDATE directives d
			SET delivered_at = now(), accepted_at = COALESCE(d.accepted_at, now()), failed_at = NULL, error = NULL
		FROM directives f WHERE `+interruptAloneOf+` AND (d.failed_at IS NULL OR $3)
		RETURNING d.id`, id, t.run.ID, overridesFailure)
}

// landsOf is where an accepted answer says the harness lands input,
// next_step or next_turn; "" for anything else.
func landsOf(data map[string]any) string {
	if lands, _ := data["lands"].(string); lands == "next_step" || lands == "next_turn" {
		return lands
	}
	return ""
}

// stopCancelled says msg is how lux's adapters fail an input they accepted
// and the agent never read because lux is stopping the Run: Claude Code's
// line cancelled or discarded (lux internal/adapter/claude.go
// lifecycleFrame), and every adapter's errStoppedUnread
// (internal/adapter/adapter.go). An older lux sends the same "claude: the
// message was cancelled" when Claude Code gives up on a line after three
// interrupts on a live Run; that one is read as unread too, but the live
// shim drops the resend of its request id, so it waits, neither delivered
// nor failed, until the talker's Run ends and hands it on. A lux that says
// so ("cancelled N times by interrupts") is not matched: that message
// fails.
func stopCancelled(msg string) bool {
	switch msg {
	case "claude: the message was cancelled", "claude: the message was discarded",
		"the Run stopped before the agent read it":
		return true
	}
	return false
}

// unreadAtExit says msg fails an accepted input because the agent's process
// is gone: lux stopping the Run (stopCancelled), or the agent exiting on its
// own (errExitedUnread, lux internal/adapter/adapter.go unreadWhy). Either
// way the container ends with it: the shim's only workload exiting ends
// the shim (internal/shim/shim.go run), and with it the container, run
// with --restart=no (internal/runner/placement.go hardening). The shim's
// delivered map dies with it, so a resume or a hand-over sends the input
// again as new. A Claude stdout that breaks off on a live process (a line
// past the scanner's buffer, a read error) gives the same reason; the
// message then waits unread until the talker is parked or ended.
func unreadAtExit(msg string) bool {
	return stopCancelled(msg) || msg == "the agent exited before it read it"
}

// unreadAtStop keeps a talker's message lux accepted and cancelled as the
// Run stopped, or as its agent exited, as it was: accepted, neither
// delivered nor failed, so the Run's end hands it on (delivery.HandOver,
// SessionHandOver) and a resume sends it again. Unsent here, as
// unsendUnread does at a park: the harness that held it is gone with its
// request ids. Nothing is written to the ledger, so a person's Chat shows
// it waiting, not failed with a Retry. One not accepted, or already
// settled, is failed as any other.
func unreadAtStop(ctx context.Context, tx pgx.Tx, s *Syncer, r phaseRun, id, msg string) error {
	tag, err := tx.Exec(ctx, `UPDATE directives SET sent_at = NULL, claimed_at = NULL
		WHERE id = $1 AND run_id = $2 AND accepted_at IS NOT NULL AND delivered_at IS NULL AND failed_at IS NULL
		  AND interrupt_only IS NOT TRUE`, id, r.ID)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	return failDirectiveTx(ctx, tx, s, r, id, msg)
}

// session records the placement the agent's session is established in. The
// first establishes the session; later ones are resumes, which continue it.
func (t *translator) session(ctx context.Context, tx pgx.Tx, s *Syncer, id string, epoch int) error {
	if id == "" || epoch <= t.sessionEpoch {
		return nil
	}
	first := t.sessionEpoch == 0
	t.sessionEpoch = epoch
	if _, err := tx.Exec(ctx, `UPDATE runs SET agent_session_epoch = $2 WHERE id = $1`, t.run.ID, epoch); err != nil {
		return err
	}
	if !first {
		// A new process: a Claude turn whose result never came ends with
		// what it had, before the resume can start a new session.
		if t.claudeHalf != "" {
			if err := t.claudeTurnEnd(ctx, tx, s); err != nil {
				return err
			}
		}
		t.claudeProcessStarted()
		// OpenCode 2's children ran in the process that is gone.
		if err := t.oc2ProcessStarted(ctx, tx, s); err != nil {
			return err
		}
		// The resumed agent has its session back: lux reports it running.
		// Its state event says so too, but trails the agent's records on
		// the stream, the first busy included.
		t.resumeRunning(ctx, tx, s, epoch)
		return t.sessionKept(ctx, tx, s, id, epoch)
	}
	t.Warning, t.SessionID = "", id
	role := t.run.Phase
	if t.run.talker() {
		role = t.run.Role
	}
	return s.event(ctx, tx, t.run, evSessionStarted, ledger.ActorAgent,
		map[string]any{"role": role, "externalSessionId": id})
}

// sessionKept checks a resumed agent's session is the one it had. lux
// starts a blank one when the harness cannot reload its own (session/load,
// thread/resume failed), says why in a lux.warning, and reports the new id:
// recorded as agent.session.replaced, and a talker is briefed again, its
// briefing queued as its next input (delivery.Rebriefing). The resume's own
// input (a person's message, or the resume nudge) went first: the session
// is known only after it was sent. The reason is lux's warning in this
// placement, if it gave one.
func (t *translator) sessionKept(ctx context.Context, tx pgx.Tx, s *Syncer, id string, epoch int) error {
	reason := ""
	if t.WarningEpoch == epoch {
		reason = t.Warning
	}
	t.Warning = ""
	had := t.SessionID
	// A Run from before the session was kept: the last one its events name,
	// or, for a Run that took its predecessor's lux Run over, the
	// predecessor's.
	if had == "" {
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT CASE event_type WHEN $2 THEN payload->>'externalSessionId' ELSE payload->>'to' END
		FROM events WHERE run_id IN ($1, (SELECT continues_run_id FROM runs WHERE id = $1 AND continues_how = 'resume'))
		  AND event_type IN ($2, $3) ORDER BY cursor DESC LIMIT 1), '')`,
			t.run.ID, evSessionStarted, evSessionReplaced).Scan(&had); err != nil {
			return err
		}
	}
	t.SessionID = id
	if had == "" || had == id {
		return nil
	}
	// A new session: its running cost starts from zero.
	t.claudeSessionStarted()
	t.acpSessionStarted()
	payload := map[string]any{"from": had, "to": id, "reason": reason}
	if t.run.talker() {
		ref := t.run.ref()
		briefing, err := delivery.Rebriefing(ctx, tx, ref, reason)
		if err != nil {
			return err
		}
		// A blank session has no other prompt: the briefing goes as the
		// first did, with how it works, its checkouts and tools. The
		// task's images are not sent again; their references read as such.
		text, err := s.talkerPrompt(ctx, tx, t.run, briefing, nil)
		if err != nil {
			return err
		}
		directiveID, _, err := delivery.QueueDirective(ctx, tx, ref, delivery.Directive{Text: text, Scope: "run"})
		if err != nil {
			return err
		}
		// Sent before the messages still waiting (deliverDirectives sends
		// by created_at): the agent reads who it is before what they say.
		if _, err := tx.Exec(ctx, `UPDATE directives d SET created_at = LEAST(d.created_at,
				(SELECT min(o.created_at) - interval '1 millisecond' FROM directives o
				 WHERE o.run_id = d.run_id AND o.id <> d.id AND o.sent_at IS NULL AND o.failed_at IS NULL))
			WHERE d.id = $1`, directiveID); err != nil {
			return err
		}
		payload["directiveId"] = directiveID
	}
	return s.event(ctx, tx, t.run, evSessionReplaced, ledger.ActorSystem, payload)
}

// activity tracks the agent's turn. Busy means it took its task; idle after
// busy means it finished. Idle before busy is the agent waiting for its
// first input, and means nothing.
func (t *translator) activity(ctx context.Context, tx pgx.Tx, s *Syncer, activity string, epoch int) error {
	switch activity {
	case "busy":
		// A new turn: an idle held for a Claude turn's end, or for
		// OpenCode 2's children, is past.
		t.claudeIdle = false
		t.oc2Release()
		t.LastFailed = false
		if err := t.oomSurvived(ctx, tx, s, epoch); err != nil {
			return err
		}
		// Working again in a later placement: a move that broke its turn is over.
		if t.Broken != nil && epoch > t.Broken.Epoch {
			t.Broken = nil
		}
		// Working again: no longer waiting, and whatever it was waiting on
		// has been given to it. A new turn has nothing running yet, and its
		// quiet is counted from its start — but only the model doing
		// something answers a nudge, not a turn the nudge itself started.
		clear(t.openCalls)
		clear(t.waitsOn)
		clear(t.OC2Names)
		clear(t.OC2Reuses)
		prev := t.facts.touched
		t.facts = childFacts{clear: true}
		t.oc2KeepOpen(prev)
		t.resumeBusy(ctx, tx, s, epoch)
		// The agent took a turn, so its resume worked: a talker's stops in
		// a row (delivery.StoppedInARow) are over. Not on lux's running: a
		// resume can run and be lost before its agent reads anything.
		_, err := tx.Exec(ctx, `UPDATE runs SET agent_busy_at = COALESCE(agent_busy_at, now()), turn_done_at = NULL,
			waiting_since = NULL, agent_active_at = now(), harness_state = harness_state - 'stoppedInARow' WHERE id = $1`, t.run.ID)
		return err
	case "idle":
		// Between the halves of a Claude turn's end: held for the second.
		if t.claudeHalf != "" {
			t.claudeIdle = true
			return nil
		}
		// While an OpenCode 2 child runs, or the loop its end wakes may:
		// held until both are over (oc2Settle).
		if t.oc2Hold(s) {
			if err := t.flush(ctx, tx, s); err != nil {
				return err
			}
			// The turn's own calls are over, as at any idle (idle); the
			// running children stay open, and a call the woken loop opens
			// after this still holds the settle.
			for id := range t.openCalls {
				if c := t.child(id); c == nil || !c.V2 {
					t.facts.drop(id)
				}
			}
			clear(t.openCalls)
			clear(t.waitsOn)
			clear(t.OC2Names)
			clear(t.OC2Reuses)
			t.oc2KeepOpen(nil)
			return nil
		}
		return t.idle(ctx, tx, s)
	}
	return nil
}

// idle: the agent's turn is over.
func (t *translator) idle(ctx context.Context, tx pgx.Tx, s *Syncer) error {
	if err := t.flush(ctx, tx, s); err != nil {
		return err
	}
	clear(t.openCalls)
	clear(t.waitsOn)
	clear(t.OC2Names)
	clear(t.OC2Reuses)
	prev := t.facts.touched
	t.facts = childFacts{clear: true}
	t.oc2KeepOpen(prev)
	if t.run.AutomationRunID != "" {
		return nil
	}
	// A turn's end is when an agent's edits settle.
	s.pokeDiff(t.run.ID)
	// A failed turn's idle: the turn is over, not done (turnFailed).
	if t.LastFailed {
		return nil
	}
	if err := t.oomSurvived(ctx, tx, s, t.epoch); err != nil {
		return err
	}
	t.FailedTurns = 0
	t.TurnRetries = 0
	// A message may have started a successful turn during retry back-off.
	// Its success makes any held retry obsolete, even if this Run parks.
	if _, err := tx.Exec(ctx, `UPDATE directives SET failed_at = now(), error = 'the turn succeeded before its retry was sent'
		WHERE run_id = $1 AND deliver_after IS NOT NULL AND sent_at IS NULL AND failed_at IS NULL`, t.run.ID); err != nil {
		return err
	}
	// A turn that ends with a question to a peer unanswered waits on it,
	// as if the agent had run `dude wait`: otherwise it would complete,
	// and move to review, before the answer could land.
	if t.run.Phase != "" {
		if _, err := delivery.WaitOnUnansweredTx(ctx, tx, t.run.ref()); err != nil {
			return err
		}
	}
	// A turn that ended with something open for a person — a question, a
	// repository it asked for — or a peer's reply is not done: the agent
	// waits, and the answer starts its next turn. The syncer parks it if
	// the wait is long.
	tag, err := tx.Exec(ctx, `UPDATE runs r SET waiting_since = COALESCE(r.waiting_since, now())
		WHERE r.id = $1 AND r.agent_busy_at IS NOT NULL AND `+delivery.HoldsTurn, t.run.ID)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	return t.turnDone(ctx, tx, s, false)
}

// turnDone marks the agent's turn done, once. settling: only a turn that
// ended waiting on a repository that has now arrived (or failed to), with
// nothing else holding it — lux reports the clone after the agent's own
// records, so the resumed turn can end before it.
func (t *translator) turnDone(ctx context.Context, tx pgx.Tx, s *Syncer, settling bool) error {
	tag, err := tx.Exec(ctx, `UPDATE runs r SET turn_done_at = now(), waiting_since = NULL
		WHERE r.id = $1 AND r.status IN ('scheduled', 'starting', 'running')
		  AND r.agent_busy_at IS NOT NULL AND r.turn_done_at IS NULL
		  AND (NOT $2 OR (r.waiting_since IS NOT NULL AND NOT `+delivery.HoldsTurn+`))`, t.run.ID, settling)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	payload := map[string]any{"reason": "turn_complete"}
	if t.run.conductor() && t.run.TaskID != "" && !s.NoIdleTurnWake {
		// Seen in this transaction: a wait or question the turn opened
		// holds it.
		idle, err := delivery.IdleTurnTx(ctx, tx, t.run.ref())
		if err != nil {
			return err
		}
		maps.Copy(payload, idle)
	}
	return s.event(ctx, tx, t.run, evSessionStopped, ledger.ActorAgent, payload)
}

// settleClone records what became of a repository added at a resume: the
// approval for it, on this Run, is settled by name — cloned, or failed,
// when lux has dropped it and the agent goes on without it. repo is the
// name lux reports, the spec's (lux_name of the repository's).
func (t *translator) settleClone(ctx context.Context, tx pgx.Tx, s *Syncer, repo, status, cloneErr string) error {
	if status != "failed" {
		_, err := tx.Exec(ctx, `WITH done AS (
				UPDATE repository_requests q SET status = 'cloned' FROM repositories repo
				WHERE repo.id = q.repository_id AND q.run_id = $1 AND lux_name(repo.name) = $2 AND q.status = 'approved')
			UPDATE runs SET lux_repositories = array_append(lux_repositories, $2),
				lux_pushes = CASE WHEN EXISTS (SELECT 1 FROM task_repositories wr JOIN repositories repo ON repo.id = wr.repository_id
					WHERE wr.task_id = runs.task_id AND lux_name(repo.name) = $2 AND wr.access = 'write')
					THEN array_append(lux_pushes, $2) ELSE lux_pushes END
			WHERE id = $1 AND NOT ($2 = ANY (lux_repositories))`, t.run.ID, repo)
		return err
	}
	// The approved request's repository by name: none when this git.clone
	// was translated before (the request is failed already).
	rows, err := tx.Query(ctx, `UPDATE repository_requests q SET status = 'failed', error = $3
		FROM repositories repo WHERE repo.id = q.repository_id AND q.run_id = $1 AND lux_name(repo.name) = $2
		  AND q.status = 'approved'
		RETURNING repo.name, repo.url`, t.run.ID, repo, cloneErr)
	if err != nil {
		return err
	}
	type requestedRepo struct{ Name, URL string }
	requested, err := pgx.CollectRows(rows, pgx.RowToStructByPos[requestedRepo])
	if err != nil {
		return err
	}
	var repoURL string
	if len(requested) > 0 {
		repoURL = requested[0].URL
		// The task's agent was told it is checked out unless dude said otherwise.
		if !t.run.brainstorm() {
			if _, _, err := delivery.QueueDirective(ctx, tx, t.run.ref(),
				delivery.Directive{Text: cloneFailedNote(requested[0].Name, cloneErr, taskCloneRemedy), Scope: "run"}); err != nil {
				return err
			}
		}
	}
	// Not checked out after all: the task stops naming it.
	if _, err := tx.Exec(ctx, `DELETE FROM task_repositories wr USING repository_requests q, repositories repo
		WHERE q.run_id = $1 AND q.status = 'failed' AND repo.id = q.repository_id AND lux_name(repo.name) = $2
		  AND wr.task_id = q.task_id AND wr.repository_id = q.repository_id`, t.run.ID, repo); err != nil {
		return err
	}
	// A session's: unlinked, or the next resume would try it again for good.
	// Its project stays linked: its tasks, epics and pull requests are read
	// without a checkout, and the rail shows it with nothing checked out.
	// The session's live agent first, as a member's link write locks it
	// before touching these rows: this Run may be an old one swapped out
	// (ReplaceBrainstorm), and taking the live one only in TellBrainstorm,
	// after the delete, would deadlock with that writer.
	if t.run.brainstorm() {
		if err := delivery.LockLiveBrainstorm(ctx, tx, t.run.SessionID); err != nil {
			return err
		}
	}
	var key, name, linkedURL string
	err = tx.QueryRow(ctx, `DELETE FROM session_repositories sr USING runs r, repositories repo, projects p
		WHERE r.id = $1 AND sr.session_id = r.session_id AND repo.id = sr.repository_id AND p.id = repo.project_id
		  AND `+delivery.SessionSpecNameSQL+` = $2
		RETURNING p.key_prefix, repo.name, repo.url`, t.run.ID, repo).Scan(&key, &name, &linkedURL)
	if err != nil && !db.IsNotFound(err) {
		return err
	}
	if linkedURL != "" {
		repoURL = linkedURL
	}
	payload := map[string]any{"repository": repo, "error": cloneErr, "reason": cloneReason(repoURL, cloneErr)}
	if t.run.brainstorm() && name != "" {
		// The session's agent was told it is checked out unless dude said otherwise.
		grants, err := capabilities.Resolve(ctx, tx, capabilities.Agent{Role: delivery.RoleBrainstorm, Org: t.run.Org,
			Run: t.run.ID, Session: t.run.SessionID})
		if err != nil {
			return err
		}
		remedy := sessionRemedy(grants.Tool("refresh_checkout"))
		if err := delivery.TellBrainstorm(ctx, tx, t.run.Org, t.run.SessionID, cloneFailedNote(key+"/"+name, cloneErr, remedy)); err != nil {
			return err
		}
		payload["key"], payload["name"] = key, name
	}
	return s.event(ctx, tx, t.run, "repository.clone_failed", ledger.ActorSystem, payload)
}

// agentEvent translates the agent's own protocol messages: ACP (OpenCode
// and the scripted agent), Claude Code's stream-json (claude.*,
// translate_claude.go), Codex's app-server (codex.*, translate_codex.go)
// and OpenCode's child sessions: 1.x's from its event bus (opencode.*
// records, translate_opencode.go), 2.x's over ACP itself
// (acp.opencode/session/child_update, translate_opencode2.go). An unknown
// event type is ignored rather than guessed at.
func (t *translator) agentEvent(ctx context.Context, tx pgx.Tx, s *Syncer, f lux.Frame) error {
	if strings.HasPrefix(f.Event.Type, "lux.") {
		var d map[string]any
		_ = json.Unmarshal(f.Event.Data, &d)
		return t.shimEvent(ctx, tx, s, f.Event.Type, d, f.Epoch)
	}
	if typ, ok := strings.CutPrefix(f.Event.Type, "claude."); ok {
		return t.claudeEvent(ctx, tx, s, typ, f)
	}
	if typ, ok := strings.CutPrefix(f.Event.Type, "codex."); ok {
		return t.codexEvent(ctx, tx, s, typ, f)
	}
	if typ, ok := strings.CutPrefix(f.Event.Type, "opencode."); ok {
		return t.opencodeEvent(ctx, tx, s, typ, f)
	}
	typ, ok := strings.CutPrefix(f.Event.Type, "acp.")
	if !ok {
		return nil
	}
	// While a resumed agent loads its session it replays the conversation;
	// that replay is already recorded.
	if t.replaying(f.Epoch) {
		return nil
	}
	switch typ {
	case oc2ChildUpdateMethod:
		// OpenCode 2's child sessions (translate_opencode2.go).
		return t.opencode2Event(ctx, tx, s, f.Event.Data)
	case "permission":
		// A permission lux answered: one of an OpenCode 2 child is said
		// on the child; the Run's own asks are not recorded.
		return t.oc2Permission(ctx, tx, s, f.Event.Data)
	}
	var u map[string]any
	_ = json.Unmarshal(f.Event.Data, &u)
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	// What the model says, thinks or does is activity; a usage report or a
	// turn ending (a nudge cancels one) is not.
	if slices.Contains([]string{"agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update", "plan"}, typ) {
		t.active = true
		// The Run's own session working while its idle is held: the loop
		// OpenCode 2 woke it for once a child ended (oc2Settle).
		t.oc2Woke(s)
	}
	// The first thing it says or does after a resume ends the resume's
	// timing.
	if slices.Contains([]string{"agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update"}, typ) {
		t.resumeOutput(ctx, tx, s, f.Epoch)
	}

	switch typ {
	case "agent_message_chunk":
		// A reply ends a thought.
		if err := t.flushText(ctx, tx, s, &t.thought, evAgentThought); err != nil {
			return err
		}
		content, _ := u["content"].(map[string]any)
		if str(content, "type") == "text" {
			t.message.WriteString(str(content, "text"))
		}
		return nil

	case "agent_thought_chunk":
		if err := t.flushText(ctx, tx, s, &t.message, evAgentMessage); err != nil {
			return err
		}
		content, _ := u["content"].(map[string]any)
		if str(content, "type") == "text" {
			t.thought.WriteString(str(content, "text"))
		}
		return nil

	case "tool_call", "tool_call_update":
		if err := t.flush(ctx, tx, s); err != nil {
			return err
		}
		status, title, callID := str(u, "status"), str(u, "title"), str(u, "toolCallId")
		input := u["rawInput"]
		// A plan is a milestone, not a tool call: the agent rewrites the whole
		// list each time, and naming the tool is this layer's job.
		if isPlanTool(title) || t.seenCalls[callID] == planCall {
			if todos := planTodos(input); todos != nil && status == "in_progress" {
				t.seenCalls[callID] = planCall
				return s.event(ctx, tx, t.run, evPlanUpdated, ledger.ActorAgent, map[string]any{"todos": todos, "callId": callID})
			}
			return nil
		}
		switch status {
		case "pending":
			// Announced before its input is known; in_progress follows. Its
			// name, when the announcement's title is one, is kept for the end.
			t.openCalls[callID] = true
			// OpenCode 2 names its tools (ACP's name) only here: kept
			// for the call's later updates, which carry none.
			if name := oc2ToolName(str(u, "name")); name != "" {
				if t.OC2Names == nil {
					t.OC2Names = map[string]string{}
				}
				t.OC2Names[callID] = name
			}
			if title != "" && !strings.ContainsAny(title, " /.") {
				if t.announced == nil {
					t.announced = map[string]string{}
				}
				t.announced[callID] = title
			}
		case "in_progress":
			if result := toolResult(u); len(result) > 0 && t.run.AutomationRunID != "" {
				if t.PartialTools == nil {
					t.PartialTools = map[string]map[string]any{}
				}
				withholdGitHubRead([]string{t.acpToolName(u, callID), t.seenCalls[callID]}, result)
				t.PartialTools[callID] = result
			}
			t.openCalls[callID] = true
			// An OpenCode 2 subagent call taking a session up again names
			// it here (translate_opencode2.go, oc2Reused).
			if t.acpToolName(u, callID) == "task" {
				oc2Reuse(&t.OC2Reuses, callID, input)
			}
			return t.callStarted(ctx, tx, s, nil, map[string]any{"tool": t.acpToolName(u, callID), "callId": callID, "input": input, "title": title})
		case "completed", "failed":
			st := "completed"
			if status == "failed" {
				st = "error"
			}
			// A tool some agents report only once it has finished has no
			// recorded start; its completion is the whole call, under the
			// name it would have had.
			payload := map[string]any{"tool": t.acpToolName(u, callID), "callId": callID, "status": st, "title": title}
			delete(t.OC2Names, callID)
			delete(t.OC2Reuses, callID)
			maps.Copy(payload, toolResult(u))
			// An OpenCode 2 subagent call's completion says which child
			// session it started (translate_opencode2.go).
			if err := t.oc2Bind(ctx, tx, s, u, callID, nil); err != nil {
				return err
			}
			return t.callEnded(ctx, tx, s, nil, payload)
		}

	case "usage_update":
		return t.usageUpdate(ctx, tx, s, u)

	case "turn_end":
		if err := t.flush(ctx, tx, s); err != nil {
			return err
		}
		if err := t.turnUsage(ctx, tx, s, u); err != nil {
			return err
		}
		// lux sets error when the agent answered the turn's session/prompt
		// with an error rather than a stop reason: the turn never happened,
		// or broke off. A turn dude cancelled (a nudge, an interrupt) ends
		// with stopReason "cancelled" and no error, and is not a failure.
		if e := str(u, "error"); e != "" {
			return t.turnFailed(ctx, tx, s, e)
		}
	}
	return nil
}

// The failure and stream cursor commit together, before a following idle or
// queued input can turn a failed prompt into completed work.
func (t *translator) turnFailed(ctx context.Context, tx pgx.Tx, s *Syncer, agentErr string) error {
	// An automation run's failed turn is the automations loop's to end
	// (its readOutput sees the same turn end).
	if t.run.AutomationRunID != "" {
		return nil
	}
	var model, tier string
	var produced bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(model, ''), COALESCE(model_tier, ''), EXISTS (SELECT 1 FROM events
		WHERE run_id = $1 AND event_type IN ($2, $3, $4, $5)) FROM runs WHERE id = $1`,
		t.run.ID, evAgentMessage, evAgentThought, evToolCalled, evPlanUpdated).Scan(&model, &tier, &produced); err != nil {
		return err
	}
	reason := turnFailure(agentErr, tier, model, produced)
	// A talker's turn is lux's only when lux is moving its placement: any
	// other stop, or an exit lux has not explained, is parked below as the
	// agent's failure.
	if !t.run.talker() || t.movingNow() {
		if held, err := t.luxStoppedTurn(ctx, tx, s, agentErr, reason); held || err != nil {
			return err
		}
	} else if strings.Contains(agentErr, "process exited") {
		// A talker is not held for lux's reason, but the OOM killer's,
		// read already, is said.
		if words, err := t.talkerOOM(ctx, tx); err != nil {
			return err
		} else if words != "" {
			reason = words + "; " + reason
		}
	}
	// A temporary model error (a rate limit, an overloaded upstream, a
	// dropped stream) is waited out and the turn retried, any role's, as
	// long as the role's limit allows; past it a phase Run is parked
	// (parkForModel), a talker parked below, saying it was retried.
	if retried, err := t.retryTurn(ctx, tx, s, agentErr); retried || err != nil {
		return err
	}
	reason = retriedReason(reason, t.TurnRetries)
	t.TurnRetries = 0
	if t.run.talker() {
		t.LastFailed = true
		if t.FailedTurns < maxFailedTurnResumes {
			return t.parkFailed(ctx, tx, s, reason)
		}
		t.FailedTurns++
	}
	red, err := ledger.Redactor(ctx, tx, t.run.ID)
	if err != nil {
		return err
	}
	reason = red.String(reason)
	tag, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', error = $2, ended_at = now(), turn_done_at = NULL, keep = true
		WHERE id = $1 AND status IN ('scheduled', 'starting', 'running') AND lux_stop_reason IS NULL`, t.run.ID, reason)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return s.failedTx(ctx, tx, t.run, reason)
}

// maxFailedTurnResumes is how many times in a row a talker whose turn
// failed is parked to be resumed; a failure past it (a context overflow
// that fails every turn) ends it, as any Run's. Any turn that ends without
// failing resets the count (idle), a resume nudge's included: the bound
// is on consecutive failures, and a person's Resume, whose nudge turn can
// succeed, may start a new count.
const maxFailedTurnResumes = 2

// parkFailed keeps a talker whose turn failed: the failure is said as any
// Run's (run.failed, kept), and the Run is paused as its warm period's end
// parks it, its lux Run stopped and kept, so the next message resumes it.
// Under a control already pending (a person's pause, a repository's) the
// failure is still said, and that control stops the Run: not parked for
// the failure, it is not counted towards maxFailedTurnResumes.
func (t *translator) parkFailed(ctx context.Context, tx pgx.Tx, s *Syncer, reason string) error {
	tag, err := tx.Exec(ctx, `UPDATE runs r SET control = 'pause_graceful', control_requested_at = now(), control_reason = $2,
			dude_pause = $3, turn_done_at = NULL
		WHERE r.id = $1 AND `+delivery.Unasked, t.run.ID, "parked after its turn failed", t.run.parkKind())
	if err != nil {
		return err
	}
	failed := map[string]any{"status": "failed", "error": reason, "kept": true}
	if tag.RowsAffected() == 0 {
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1
			AND status IN ('scheduled', 'starting', 'running') AND control <> 'none')`, t.run.ID).Scan(&pending); err != nil || !pending {
			return err
		}
		return s.event(ctx, tx, t.run, "run.failed", ledger.ActorSystem, failed)
	}
	t.FailedTurns++
	failed["failedTurns"] = t.FailedTurns
	if err := s.event(ctx, tx, t.run, "run.failed", ledger.ActorSystem, failed); err != nil {
		return err
	}
	return s.event(ctx, tx, t.run, evParked, ledger.ActorSystem,
		map[string]any{"reason": t.run.parkKind(), "message": "its turn failed", "failedTurns": t.FailedTurns})
}

// turnFailure says why a turn failed, for a person. OpenCode answers a
// model the proxy will not serve with a generic API error (-32603, "Cannot
// connect to API"), which reads as a network fault, and OpenCode 2 a key
// the proxy refused with "Authentication required … (-32000)"; when the
// agent did nothing at all, the model its tier requested is the likelier
// cause, and both are named.
func turnFailure(agentErr, tier, model string, produced bool) string {
	refused := strings.Contains(agentErr, "-32603") || strings.Contains(agentErr, "APIError") ||
		strings.Contains(agentErr, "Authentication required") && strings.Contains(agentErr, "-32000")
	if !produced && model != "" && refused {
		on := fmt.Sprintf("model %q", model)
		if tier != "" {
			on = fmt.Sprintf("%s, which requested %q from the LLM proxy", tier, model)
		}
		return fmt.Sprintf("the agent could not start its turn on %s (check the tier's model in Models, "+
			"or send it a test message there): %s", on, agentErr)
	}
	return "the agent's turn failed: " + agentErr
}

// flushEnded records the reply or thought an ended Run's stream left
// buffered: a stream that stops mid-message (no tool call, idle or turn end
// after it) never flushes it, and a child's parent is sent its final reply
// from the recorded messages.
func (s *Syncer) flushEnded(ctx context.Context, r phaseRun) error {
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT agent_message_buffer <> '' OR agent_thought_buffer <> ''
			FROM runs WHERE id = $1 FOR UPDATE`, r.ID).Scan(&pending); err != nil || !pending {
			return err
		}
		t := &translator{run: r}
		if err := t.load(ctx, tx); err != nil {
			return err
		}
		if err := t.flush(ctx, tx, s); err != nil {
			return err
		}
		return t.save(ctx, tx, "", 0)
	})
}

// flush records whatever reply or thought was streaming: something else
// happening ends both.
func (t *translator) flush(ctx context.Context, tx pgx.Tx, s *Syncer) error {
	if err := t.flushText(ctx, tx, s, &t.thought, evAgentThought); err != nil {
		return err
	}
	return t.flushText(ctx, tx, s, &t.message, evAgentMessage)
}

// flushText records the text streamed into buf since it was last recorded,
// as one event, with the context size at that point.
func (t *translator) flushText(ctx context.Context, tx pgx.Tx, s *Syncer, buf *strings.Builder, event string) error {
	text := buf.String()
	buf.Reset()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	payload := map[string]any{"text": text}
	if t.usage.context > 0 {
		payload["contextTokens"] = t.usage.context
	}
	return s.event(ctx, tx, t.run, event, ledger.ActorAgent, payload)
}

// flushWhole records text a harness sent whole (Claude Code's and Codex's
// messages and thoughts) into buf's event, ending whatever was before.
func (t *translator) flushWhole(ctx context.Context, tx pgx.Tx, s *Syncer, buf *strings.Builder, event, text string) error {
	if err := t.flush(ctx, tx, s); err != nil {
		return err
	}
	buf.WriteString(text)
	return t.flushText(ctx, tx, s, buf, event)
}

// usageUpdate: ACP's running report of the conversation's size, and of cost
// when the agent knows prices. Recorded whenever either moves — a cost of
// zero means unknown, not free, and must not hide the tokens. The cost is
// the session's running total, on top of what earlier sessions of the Run
// cost (acpCostBase); a total below what is recorded refunds nothing.
func (t *translator) usageUpdate(ctx context.Context, tx pgx.Tx, s *Syncer, u map[string]any) error {
	used := int64(number(u["used"]))
	cost, _ := u["cost"].(map[string]any)
	amount := number(cost["amount"])
	delta := t.acpCostBase + amount - t.usage.cost
	if (used == 0 || used == t.usage.context) && delta <= 0 {
		return nil
	}
	if used > 0 {
		t.usage.context = used
	}
	payload := map[string]any{"contextTokens": t.usage.context, "contextWindow": int64(number(u["size"]))}
	if delta > 0 {
		t.usage.cost += delta
		payload["costUsd"] = delta
	}
	return s.event(ctx, tx, t.run, evModelRequestDone, ledger.ActorAgent, payload)
}

// acpSessionStarted: the resumed agent is in a new session (sessionKept):
// an ACP agent's running cost starts from zero there, on top of all the
// Run recorded so far. The recorded total itself is kept.
func (t *translator) acpSessionStarted() {
	t.acpCostBase = t.usage.cost
}

// turnUsage: the tokens a whole turn used, which ACP reports only with the
// turn's end. Summed onto the Run; the event carries the turn's own numbers.
func (t *translator) turnUsage(ctx context.Context, tx pgx.Tx, s *Syncer, u map[string]any) error {
	usage, _ := u["usage"].(map[string]any)
	if usage == nil {
		return nil
	}
	in, out := int64(number(usage["inputTokens"])), int64(number(usage["outputTokens"]))
	cr, cw := int64(number(usage["cachedReadTokens"])), int64(number(usage["cachedWriteTokens"]))
	t.usage.input += in
	t.usage.output += out
	t.usage.cacheRead += cr
	t.usage.cacheWrite += cw
	return s.event(ctx, tx, t.run, evModelRequestDone, ledger.ActorAgent, map[string]any{
		"turn": true, "contextTokens": t.usage.context,
		"tokens": map[string]any{"input": in, "output": out, "cacheRead": cr, "cacheWrite": cw}})
}

func number(v any) float64 {
	f, _ := v.(float64)
	return f
}

// toolName: ACP carries a kind (read, edit, execute…) and a title that for
// OpenCode 1.x starts as the tool's own name. The title is what a person
// recognises, so it is the name when it is a single word. OpenCode 2 says
// the tool's canonical name (ACP's name) on a call's announcement, which
// wins, under 1.x's name where it has another (oc2ToolName).
func toolName(u map[string]any) string {
	if name := oc2ToolName(stringOf(u["name"])); name != "" {
		return name
	}
	// OpenCode's task tool: kind think, the description as title; 2.x's
	// subagent tool names its agent where 1.x's task named a type.
	if in, _ := u["rawInput"].(map[string]any); u["kind"] == "think" && (in["subagent_type"] != nil || in["agent"] != nil) {
		return "task"
	}
	title, _ := u["title"].(string)
	if title != "" && !strings.ContainsAny(title, " /.") {
		return title
	}
	if kind, _ := u["kind"].(string); kind != "" && kind != "other" {
		return kind
	}
	return "tool"
}

// acpToolName is toolName for the Run's own call callID, named by its
// announcement when OpenCode 2 named it there.
func (t *translator) acpToolName(u map[string]any, callID string) string {
	if name := t.OC2Names[callID]; name != "" {
		return name
	}
	return toolName(u)
}

// oc2ToolName is an OpenCode 2 tool's canonical name as dude has known it
// since 1.x, so the chat's cards, counts and history read the same:
// shell is bash, subagent is task; any other is its own. "" stays "".
func oc2ToolName(name string) string {
	switch name {
	case "shell":
		return "bash"
	case "subagent":
		return "task"
	}
	return name
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func isPlanTool(name string) bool {
	switch strings.ToLower(strings.ReplaceAll(name, "_", "")) {
	case "todowrite", "updateplan", "todo":
		return true
	}
	return false
}

func planTodos(input any) []any {
	m, _ := input.(map[string]any)
	todos, _ := m["todos"].([]any)
	return todos
}
