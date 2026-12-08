// Package fakelux is a stand-in for lux, for dude's tests.
//
// It implements the endpoints dude calls, records every RunSpec it is sent,
// and plays each Run from a script instead of starting a container: the
// agent takes its task, "writes" the reply the test chose, optionally
// "commits", and goes idle. A push lands a real commit in a real git
// repository, so the forge side of a test — fast-forward, compare, pull
// request — runs against real history.
//
// It exists so dude tests what it sends lux and what it does with lux's
// answers, without testing lux itself. The contract between the two is
// pinned separately, against a real lux.
package fakelux

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/fakeagent"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
	"github.com/marciomartins/dude/orchestrator/internal/registry"
)

// Behaviour is what a Run's agent does. Chosen per Run by the test, from the
// spec it was submitted with.
type Behaviour struct {
	// Command executes in the workspace on every placement before the simulated
	// agent runs; its output is buffered and emitted once on completion, and errors fail the Run.
	Command []string
	// The agent's reply, streamed as message chunks.
	Reply string
	// The checks report its reply ends with, and the shell commands it
	// runs first, each [command, output, exit code]: a non-zero exit is
	// reported failing as its harness reports one.
	Checks   string
	Commands [][3]string
	// The scripted checks model whose commands and report each later turn
	// plays (fakeagent.ChecksTurn); "" repeats Commands and Checks.
	ChecksModel string
	// It ends its reply with no checks report: by default a writer
	// (implement, fix, simplify) whose Checks is empty reports none run
	// (fakeagent.NoChecks), as its role tells it to.
	NoChecksReport bool
	// Files to commit, path → content; none means the agent changes nothing.
	// "<repo>:<path>" commits in that repository, "*:<path>" in every one
	// the Run may push, and a bare path in the first of those.
	Commit map[string]string
	// The commit's message.
	Message string
	// Tool calls to report before replying.
	Tools []string
	// What the agent thinks before it acts, streamed as thought chunks.
	Thought string
	// Tool output, per tool name, reported on completion as OpenCode's bash
	// tool does: both streams merged, and the exit code in metadata.
	ToolOutput map[string]string
	// Never finish the turn: for steering, pausing and aborting a live agent.
	Hang bool
	// Exit instead of going idle, as a crashed agent does.
	Crash bool
	// Exit right after finishing the turn, as a container stopped from
	// outside would: done, but no longer running when dude looks.
	ExitAfterTurn bool
	// Ask a person with dude's ask_person tool (these are its JSON
	// arguments) and end the first turn there; do the rest (Reply, Commit)
	// in the turn the answer starts.
	Ask string
	// Ask to move machine with dude's request_machine (these are its JSON
	// arguments) in the first turn; accepted, the turn ends there and the
	// rest is done in the turn the resume starts. Refused, it carries on.
	Machine string
	// Tools start and do not finish: a long command.
	KeepToolsOpen bool
	// Files the agent publishes as it finishes its turn, name → content
	// (with LegacyArtifacts, written into $LUX_ARTIFACTS and collected when
	// its container exits).
	Publish map[string]string
	// What each published file is for, by name.
	Descriptions map[string]string
	// Fail before the agent starts (a bad image, a failed clone): lux
	// reports such an exit without a snapshot, ever.
	FailToStart bool
	// dude tools to call, in order, before replying: tool name → JSON
	// arguments. Called as lux's service proxy would, with the header the
	// spec's services name, so dude sees an agent in its container.
	CallTools [][2]string
	// Files the agent writes into its checkout, path → content, each with
	// an edit tool call, in its first turn: uncommitted work, which exec
	// sees and the live diff shows. Paths are in the first repository.
	Edits map[string]string
	// Files published in its first turn, as it works — before a Hang —
	// rather than as it finishes (Publish).
	PublishNow map[string]string
	// Files written into its checkout in the turn that finishes, after a
	// Hang is woken.
	FinishEdits map[string]string
	// Every turn fails at once with this error, as lux's ACP adapter reports
	// a session/prompt the agent answered with a JSON-RPC error (a model it
	// cannot reach): turn_end carries it, formatted "session/prompt:
	// <message> (<code>)", and the agent goes idle.
	TurnError string
	// The agent's first turns fail at once, one with each of these errors
	// in order (as TurnError does), before it works as the rest says.
	FirstTurnErrors []string
	// A Hang is woken by any input, not only one after a resume.
	WakeOnInput bool
	// A Hang is never woken, a resume's input included: fakeagent.HangModel,
	// whose workload on lux sleeps until it is stopped (fakeagent.Script).
	NeverWake bool
	// dude tools to call each time the agent reads input, after reading it:
	// {{inbox.last}} names the newest peer message among its inputs. Such an
	// agent reads input at its next step even while its turn hangs.
	InputTools [][2]string
	// fakeagent.PeerModel: on its first turn, a peer with a live Run is
	// asked fakeagent.PeerQuestion and waited on (CallTools); with none, the
	// agent hangs and answers each peer message it reads (InputTools).
	Peer bool
	// A task's conductor: each turn's reply quotes its briefing and the
	// input it answers (fakeagent.ConductorReply), in place of Reply.
	Conductor bool
	// A conductor on fakeagent.DefaultsModel: at each later decision it is
	// woken for, it takes Deliver's defaults (decide next).
	Defaults bool
	// Its briefing said it decides quietly (fakeagent.QuietLabel).
	Quiet bool
	// Tool calls to open before a Hang, each as OpenCode reports it:
	// [title, kind, raw input as JSON]. They stay open, as a call that
	// never settles does.
	OpenCalls [][3]string
	// A verifier: commands run with sh in its first checkout, each
	// reported as a bash call, then its reply is fakeagent.VerifyReply of
	// their exit codes and outputs.
	Verify []string
	// Names the agent looks up in its first turn, before its tools: each
	// distinct one is a dns event, as lux's resolver records it.
	Lookups []Lookup
	// Its first turn starts a task subagent, as lux-fake's script line
	// says ("subagent", "subagent ask"; children.go playSubagent).
	Subagent string
}

// Lookup is a name the agent looks up, and whether lux lets it resolve.
type Lookup struct {
	Name    string
	Allowed bool
}

// Exec answers for `ps` in a Run's container: the fake has no processes,
// so a test says what lux's exec would print (PS), or that exec fails
// (ExecFails, with lux's refusal). Usage is what GET /v1/runs/{id} reports
// as the Run's usage, by lux Run id; none reports no usage.
type execPlay struct {
	PS        func(runID string) string
	ExecFails string
	Usage     map[string]lux.Usage
}

type Run struct {
	ID   string
	Spec json.RawMessage
	// What dude's tool server answered its scripted calls (ToolAnswers).
	toolAnswers []string
	State       string
	StateReason string
	stage       string
	stageSince  *time.Time
	stageReason string
	Epoch       int
	SessionID   string
	Inputs      []string
	// Names its agent looked up: lux records each once (lookUp).
	looked map[string]bool
	// Some repository got a commit from a push.
	Pushed bool
	// Per repository, the commit this Run last pushed: lux's lease for its
	// next push (runs.pushed).
	pushedTo map[string]string
	// dude tools the agent called: "tool status".
	ToolCalls []string
	// The id the agent's last dude tool call answered with: CallTools'
	// arguments name it as {{last.id}} (a message it then waits on); and
	// that answer whole, whose fields they name as {{last.PATH}}.
	lastID      string
	lastAnswer  []byte
	Cancelled   bool
	Stopped     int
	Resumed     int
	Interrupted int
	// Each input request's body as received (refused ones too), by request
	// id, in order: a retry of one request adds another.
	InputBodies map[string][]string
	// What each accepted input carried as images, by request id.
	attachments map[string][]attachmentMeta
	// Request ids of input taken.
	taken map[string]bool
	// The secrets each accepted resume carried, in order, decoded and as
	// sent (every field of each descriptor).
	ResumeSecrets    [][]lux.Secret
	ResumeSecretsRaw []json.RawMessage
	// The input text each accepted resume carried, in order: "" for none.
	ResumeInputs []string
	// Forgotten: lux lost it. Open streams drop, as lux's connection would.
	Forgotten bool
	// What was asked of it, in order: "exec", "stop", "cancel", "resume".
	Calls []string
	// Each resume's sync and each POST /sync's, as received.
	ResumeSyncs [][]lux.SyncRef
	Syncs       [][]lux.SyncRef
	// The credentials each accepted push and POST /sync carried, in order:
	// nil for none. lux names them by its repository names.
	PushCredentials, SyncCredentials []map[string]string
	// Where each checkout is, by repository: its clone, then its syncs.
	at map[string]string
	// A resume's sync, applied when its placement starts.
	pendingSync []lux.SyncRef
	// The resize of the resume it is resuming from; nil when that resume
	// asked for none, or lux resumed it itself (a move).
	pendingResize *lux.Resize
	// Each accepted resume's resources, as received; nil for none.
	ResumeResources []json.RawMessage
	// Each accepted resume's placement.poolId; "" for none.
	ResumePlacements []string
	// Where the resume it is resuming from rebound it; nil for none.
	pendingPlacement *lux.ResumePlacement

	// Its servers (servers.go).
	servers []*server
	// The values of its secrets lux holds for its next placement: the
	// submit's, then each resume's for the names the Run declared, as lux
	// keeps them in memory (secretValues).
	secretValues map[string]string
	// What GET /cost answers; nil is lux's answer before any plugin priced
	// anything: pending, no amounts.
	cost *lux.RunCost
	// What lux kept of each repository's checkout at its last placement's
	// end, by spec name (checkpoints.go).
	checkpoints map[string]checkpoint

	// Starts of the Run, as lux lists them; the last is the current one.
	placements []*placement
	// When lux accepted the submit or resume its next placement is for.
	acceptedAt *time.Time
	// The epoch a resume's placement is for, until lux assigns it a host:
	// Epoch stays the stopped one till then, as lux's runs.current_epoch
	// does. 0 when none is pending.
	assigning int
	// The start lux accepted last (submit, resume or migrate), counted up:
	// a start under way goes on only while it is still the latest one.
	starts  int
	command *workloadCommand
	// Its next placement goes to another host (a migrate).
	moveNext bool
	// Its host was lost before it uploaded its snapshot (LoseBeforeUpload):
	// nothing holds the snapshot any more.
	snapshotGone bool
	// It was lost with its snapshot still available but not yet uploaded
	// and on no host (LoseUploadPending). Cleared when it runs again.
	uploadPending bool
	artifacts     []*artifact
	// LegacyArtifacts only: written into $LUX_ARTIFACTS by the agent's
	// turns and not yet collected.
	published map[string]string

	// Its checkout, a real git clone made when first needed: the
	// container's /workspace. root is that directory before anything is
	// cloned into it: init writes there without paying for a clone.
	workspace, root string
	// Placements that ran its spec's init (InitsOf).
	inits int
	// Edit tool calls made, so each has an id of its own.
	edits int
	// The agent's last sync_base did not bring every base in (pending,
	// failed or refused): its integrate step merges nothing.
	baseUnfetched bool

	busy  bool
	woken bool
	// Child sessions its agent started (children.go playSubagent).
	children int
	// How its agent speaks (dialect.go), and what it is saying meanwhile.
	speaks  string
	harness *harnessSay
	// Turns the agent finished (went idle after), for TurnsEnded.
	turnsEnded int
	// A writer's next round was just told it (writerRound): its tool calls
	// are this turn's, once, as a first turn's are.
	roundCalls bool
	// The Behaviour's FirstTurnErrors already played.
	firstFailed int
	// Its next failTurns turns fail at once with failWith (FailTurns).
	failTurns int
	failWith  string
	// Its next resume cannot reload the agent's session (LoseSession).
	loseSession bool
	// Tool calls started and not finished (KeepToolsOpen), until FinishTools.
	openTools []string
	queued    []queuedInput
	records   []record
	events    []event
	behavior  Behaviour
	cond      *sync.Cond
}

// queuedInput is input the agent has not read yet. accepted: its accepted
// receipt is on the stream already.
type queuedInput struct {
	text, requestID string
	accepted        bool
	attachments     []attachmentMeta
}

// accept acknowledges input the harness took, as lux's shim does, once: in
// the legacy contract there is no accepted receipt, only the delivery.
// Callers hold s.mu.
func (s *Server) accept(run *Run, in *queuedInput) {
	if s.LegacyInput || in.accepted {
		return
	}
	in.accepted = true
	s.recordAccepted(run, in.requestID, in.text, in.attachments)
}

// recordAccepted writes the harness's accepted answer, with a read receipt
// to follow, and the metadata of any images it carried. Callers hold s.mu.
func (s *Server) recordAccepted(run *Run, requestID, text string, attachments []attachmentMeta) {
	lands := "next_step"
	if s.NextTurnInput {
		lands = "next_turn"
	}
	record := map[string]any{"requestId": requestID, "phase": lux.InputAccepted, "receipt": true,
		"lands": lands, "text": text}
	if len(attachments) > 0 {
		record["attachments"] = records(attachments)
	}
	s.recordEvent(run, lux.RecordInput, record)
}

// recordFailed writes the failure of input the agent never read, in the
// shape this lux writes it. Callers hold s.mu.
func (s *Server) recordFailed(run *Run, in queuedInput, reason string) {
	record := map[string]any{"requestId": in.requestID, "error": reason}
	if len(in.attachments) > 0 && !s.LegacyInput {
		record["attachments"] = records(in.attachments)
	}
	switch {
	case s.LegacyInput:
		s.recordEvent(run, lux.RecordInput, record)
	case in.accepted:
		s.recordEvent(run, lux.RecordInputFailed, record)
	default:
		record["phase"] = lux.InputFailed
		s.recordEvent(run, lux.RecordInput, record)
	}
}

// completeOpenTools finishes the tool calls KeepToolsOpen left running.
// Callers hold s.mu.
func (s *Server) completeOpenTools(run *Run) {
	for _, call := range run.openTools {
		s.agent(run, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call, "status": "completed"})
	}
	run.openTools = nil
}

// consume is the agent's step reading everything queued: its read receipt
// (or, from a legacy lux, its one acknowledgement). Callers hold s.mu.
func (s *Server) consume(run *Run) {
	read := len(run.queued) > 0
	for _, in := range run.queued {
		run.Inputs = append(run.Inputs, in.text)
		if s.LegacyInput {
			s.recordEvent(run, lux.RecordInput, map[string]any{"requestId": in.requestID, "text": in.text})
		} else {
			s.recordEvent(run, lux.RecordInputConsumed, map[string]any{"requestId": in.requestID})
		}
	}
	run.queued = nil
	if read && len(run.behavior.InputTools) > 0 {
		// After the receipt is out, as an agent acts on what it read at a
		// later step: never inside the request that delivered it.
		s.goBG(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.isClosed() {
				return
			}
			for _, c := range run.behavior.InputTools {
				s.callTool(run, c[0], c[1])
			}
		})
	}
}

// FinishTools completes the Run's open tool calls (KeepToolsOpen), as a
// long command finishing: the agent's next step starts, and reads what it
// was steered with while the tool ran, in the same turn — unless the
// harness reads input only between turns, or the lux is a legacy one that
// holds it until then. A Hang agent carries on hanging.
func (s *Server) FinishTools(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[id]
	if run == nil || run.State != "running" {
		return
	}
	s.completeOpenTools(run)
	if run.busy && !s.NextTurnInput && !s.LegacyInput {
		s.consume(run)
	}
}

// FailInput is the harness failing input the agent has not read (an agent
// error), as lux reports it: lux.input.failed after its accepted answer,
// else a failed first answer (an older lux: lux.input with the error).
func (s *Server) FailInput(id, requestID, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[id]
	if run == nil {
		return
	}
	for i, q := range run.queued {
		if q.requestID == requestID {
			run.queued = slices.Delete(run.queued, i, i+1)
			s.recordFailed(run, q, reason)
			return
		}
	}
}

// FailTurn ends a busy agent's turn now with err, as a turn the model
// failed (TurnError's shape), and the agent goes idle.
func (s *Server) FailTurn(id, err string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[id]
	if run == nil || run.State != "running" || !run.busy {
		return
	}
	s.turnEnd(run, map[string]any{"stopReason": "", "error": err}, true)
	run.busy = false
}

// EndTurn ends a busy agent's turn as the agent would on its own (a Hang
// agent finishing, not interrupted): what it was steered with and has not
// read is read now, as the input of its next turn.
func (s *Server) EndTurn(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[id]
	if run == nil || run.State != "running" || !run.busy {
		return
	}
	s.completeOpenTools(run)
	s.turnEnd(run, map[string]any{"stopReason": "end_turn"}, true)
	run.busy = false
	run.turnsEnded++
	s.deliverQueued(run)
}

type placement struct {
	Epoch int
	// The host it ran on: host-1 first; a resume stays on its host, as
	// lux's scheduler prefers, unless the Run is migrated (or
	// MoveOnResume), when it goes to host-<epoch>.
	HostName string
	// assigned, starting, running, then exited.
	State string
	// How far its start got, as lux reports each, in order.
	AcceptedAt, AssignedAt, ImageReadyAt, VolumesRestoredAt, ReposReadyAt, ContainerStartedAt, WorkloadStartedAt *time.Time
	// How it ended, in order: asked to stop (by a stop or a migrate), its
	// container gone, its snapshot taken, then uploaded.
	StopRequestedAt, ExitedAt, SnapshotDoneAt, UploadedAt *time.Time
	SnapshotBytes                                         int64
	// The memory its spec asked for when it was placed (a later resize is
	// the next placement's), and the peak disk use reported at its exit.
	memory   int64
	peakDisk *int64
}

// newPlacement is lux assigning the Run's current epoch a host, now: the
// one it was on unless it moves. Callers hold s.mu.
func (s *Server) newPlacement(run *Run) *placement {
	host := fmt.Sprintf("host-%d", run.Epoch)
	if n := len(run.placements); n > 0 && !run.moveNext && !s.MoveOnResume {
		host = run.placements[n-1].HostName
	}
	run.moveNext = false
	now := time.Now()
	accepted := run.acceptedAt
	if accepted == nil {
		accepted = &now
	}
	p := &placement{Epoch: run.Epoch, HostName: host, State: "assigned", AcceptedAt: accepted, AssignedAt: &now,
		memory: specResources(run.Spec).Memory}
	run.placements = append(run.placements, p)
	return p
}

// currentPlacement is the placement of the Run's current epoch; nil before
// lux assigned it. Callers hold s.mu.
func (run *Run) currentPlacement() *placement {
	if n := len(run.placements); n > 0 && run.placements[n-1].Epoch == run.Epoch {
		return run.placements[n-1]
	}
	return nil
}

// placing is lux starting the Run's placement of epoch, over after: a host
// assigned, its image ready, its volumes restored, its container started,
// each a moment after the last, as a runner reports them. The workload
// starts when the Run is running (setStateWith). It stops, and says so
// (false), once that start is over: the Run ended (cancelled, stopped)
// or moved on to another epoch or start meanwhile.
func (s *Server) placing(run *Run, epoch, start int, after time.Duration) bool {
	step := after / 5
	if !s.delay(step) {
		return false
	}
	s.mu.Lock()
	assign := s.beforeAssign
	s.mu.Unlock()
	if assign != nil {
		assign(run.ID)
	}
	s.hold(epoch, holdAssign)
	s.mu.Lock()
	if s.isClosed() || !run.starting(epoch, start) {
		s.mu.Unlock()
		return false
	}
	if run.assigning == epoch {
		// The scheduler's assign: the Run's epoch moves to the placement's.
		run.Epoch, run.assigning = epoch, 0
	}
	p := run.currentPlacement()
	if p == nil {
		p = s.newPlacement(run)
	}
	// lux's image since is the runner's accept; the fake's nearest is the
	// assignment (its AcceptedAt is the Run's submit or resume).
	s.setStage(run, "image", p.AssignedAt, "")
	s.mu.Unlock()
	s.atStage(epoch, "image")
	stages := [...]string{"volumes", "repositories", "container", "running"}
	for i, stamp := range []**time.Time{&p.ImageReadyAt, &p.VolumesRestoredAt, &p.ReposReadyAt, &p.ContainerStartedAt} {
		if !s.delay(step) {
			return false
		}
		s.mu.Lock()
		if s.isClosed() || !run.starting(epoch, start) {
			s.mu.Unlock()
			return false
		}
		now := time.Now()
		*stamp, p.State = &now, "starting"
		s.setStage(run, stages[i], &now, "")
		s.mu.Unlock()
		s.atStage(epoch, stages[i])
	}
	if !s.delay(step) {
		return false
	}
	return true
}

// starting says the Run's start into epoch, accepted as start, is still
// under way, assigned or not: a later accepted start ends it even before
// its own epoch is assigned. Callers hold s.mu.
func (run *Run) starting(epoch, start int) bool {
	return run.starts == start && (run.Epoch == epoch || run.assigning == epoch) && !lux.Terminal(run.State)
}

// Where a start can be held by a test (Server.onStart).
const (
	holdAssign   = "assign"   // before its host is assigned
	holdWorkload = "workload" // placed, before its workload starts
	holdOver     = "over"     // the start has gone as far as it will
)

// hold lets a test stop a start at point, without the fake's lock.
func (s *Server) hold(epoch int, point string) {
	if s.onStart != nil {
		s.onStart(epoch, point)
	}
}

// atStage lets a test hold a Run at a stage boundary (OnStage), without
// the fake's lock.
func (s *Server) atStage(epoch int, stage string) {
	if s.OnStage != nil {
		s.OnStage(epoch, stage)
	}
}

// stopRequested stamps the current placement asked to stop. Callers hold
// s.mu.
func (run *Run) stopRequested() {
	if p := run.currentPlacement(); p != nil && p.StopRequestedAt == nil {
		now := time.Now()
		p.StopRequestedAt = &now
	}
}

type artifact struct {
	ID, Path, ContentType, SHA256 string
	// 1 for the first at its path, counting up; 0 from LegacyArtifacts,
	// as an older lux lists none.
	Version     int
	Description string
	Epoch       int
	Size        int64
	Content     string
	// Uploaded, so it can be downloaded.
	Available bool
}

// deliverQueued hands queued input to an idle agent, which takes it as a
// new turn. Callers hold s.mu.
func (s *Server) deliverQueued(run *Run) {
	if s.isClosed() {
		return
	}
	if len(run.queued) == 0 || run.State != "running" || run.command != nil {
		return
	}
	for i := range run.queued {
		s.accept(run, &run.queued[i])
		if s.scriptedAgent && strings.HasPrefix(run.queued[i].text, "## A new round") {
			s.writerRound(run, run.queued[i].text)
		}
	}
	s.consume(run)
	// Input after a resume is what a paused agent was waiting for: it
	// finishes its work this time. Without input it waits, as a real one
	// does. WakeOnInput has any input wake it, a nudge included; NeverWake
	// none.
	run.woken = (run.Resumed > 0 || run.behavior.WakeOnInput) && !run.behavior.NeverWake
	s.turn(run)
}

type record struct {
	Seq   int64
	Epoch int
	Event map[string]any
	// A plain output record (Event nil): its channel, stdout or stderr.
	Ch, Data string
}

type event struct {
	ID    int64
	Epoch int
	Type  string
	Data  map[string]any
	Time  time.Time
}

type Server struct {
	// Decide is the scripted agent (New with no decide): a resumed
	// reviewer or tester plays its step for its new tree (replay).
	scriptedAgent bool
	// ManualChecks leaves checks wakes to the test's explicit decide_checks
	// calls (or a deliberately unanswered deadline test).
	ManualChecks bool
	// fixerChecks, when set (SetFixerChecks), is the checks model
	// (fakeagent.ChecksTurn) every fix Run decided from then on plays,
	// whatever its own model. Guarded by mu.
	fixerChecks string
	// NoNestedHost: no host in the pool offers nested containers, so a Run
	// asking for them waits, submitted, saying so in its stateReason, as
	// lux's scheduler does (internal/server/hostfit.go).
	NoNestedHost bool
	mu           sync.Mutex
	runs         map[string]*Run
	byKey        map[string]string
	next         int
	nextEv       int64
	nextArt      int
	// Decide chooses each Run's behaviour from its spec.
	Decide func(spec map[string]any) Behaviour
	// Repo is a bare git repository pushes land in, as `git push` would.
	Repo string
	// RepoFor, when set, finds the repository from a Run's spec instead: one
	// fake lux serving tests that each have their own repository.
	RepoFor func(url string) string
	// CloneError, when set, is the error a resume's clone of url fails
	// with, as lux reports git's: the clone fails even when the ref
	// exists. Unset, or "", fails only a ref not found, with "ref not
	// found".
	CloneError func(url string) string
	// Key is the API key the fake accepts.
	Key string
	// Workspaces is where each Run's checkout is made; "" is the system's
	// temporary directory.
	Workspaces string
	// HostDirs are the caller's own directories, which a command's
	// /workspace paths in them name as they are rather than in the Run's
	// checkout (rewriteWorkspace): a test's log directory on a host whose
	// own checkout is under /workspace, as a lux Run's is.
	HostDirs []string
	// How long a started server with a command takes to be ready; zero is
	// 30ms.
	ServerReadyAfter time.Duration
	// How long a submitted or resumed Run takes to start; zero is 20ms.
	StartAfter time.Duration
	// Every resume is placed on another host, as when its host was drained
	// or is full; by default a resume stays on its host, as lux prefers.
	MoveOnResume bool
	// The preview domain servers' URLs are under; "" gives them none, as a
	// lux without previews configured.
	PreviewDomain string
	// Previews optionally advertises the relative-naming capability in whoami.
	Previews *bool
	// ServerInject is a lux from v0.1.32: whoami says serverInject, and
	// servers take inject. Without it a create or patch naming inject is
	// refused, as an older lux refuses a property it does not know.
	ServerInject bool
	// The port in preview URLs, when not the scheme's (a local demo).
	PreviewPort int
	// How often idle servers are looked for; zero is 100ms.
	IdleCheck time.Duration
	// Tenant servers deleted or expired, in order.
	DeletedServers []string
	// Preview tickets minted and not yet used (UseTicket), by ticket: the Run each signs in to.
	tickets map[string]string
	// Each ticket's number: never reused, so a spent ticket stays spent.
	ticketSeq int
	// Preview cookies issued (Preview), by value: the Run each signs in to.
	previewCookies map[string]string
	// Preview requests lux answered itself and those it let through, by Run.
	previewCalls map[string][]string
	// What happened to tenant servers, in order (TenantCalls).
	tenantCalls []string
	// Their create and patch bodies, in order (TenantBodies).
	tenantBodies []TenantBody
	// The tenant's servers and its event feed (tenant.go).
	feedState
	// How lux acknowledges input. By default as lux does now: "accepted"
	// when the harness takes it (at once, even mid-turn), "consumed" when
	// the agent's next step reads it — after the tool it was running
	// finishes, or at the turn's end. A Hang agent mid-step with no tool
	// open reaches no boundary until its turn ends.
	//
	// LegacyInput is a lux from before the two receipts: input to a busy
	// agent waits for its turn to end, and is acknowledged once, with no
	// phase, when handed over. NextTurnInput is a harness that reads input
	// only between turns: accepted at once with lands "next_turn", read
	// when the turn ends.
	LegacyInput, NextTurnInput bool
	// FailUnreadOnInterrupt is a lux from before interrupts carried unread
	// input over: an interrupt fails what the harness took and the agent had
	// not read ("the turn was cancelled before the agent read it"), rather
	// than starting the next turn with it. With LegacyInput, which is what
	// production lux is today, that is everything queued, failed with a
	// phase-less lux.input {requestId, error}.
	FailUnreadOnInterrupt bool
	// NoSyncModes is a lux from before sync modes: a sync or resume naming
	// fast-forward or fetch is refused with a 409.
	NoSyncModes bool
	// CancelledState is a lux from before terminate: a Run ended for good
	// is "cancelled", and a succeeded Run is final too. By default it is
	// "terminated", and succeeded resumes as stopped does.
	CancelledState bool
	// NoCheckpoints is a lux that keeps no checkpoint of a Run's checkouts:
	// GET /checkpoints lists none.
	NoCheckpoints bool
	// Runs whose checkpoints are never uploaded (CheckpointNotUploaded).
	notUploaded map[string]bool
	// HoldPushes is a lux that accepts a push and never reports it: no
	// git.push follows, until ReleasePushes.
	HoldPushes bool
	heldPushes []func()
	// HoldSyncs is a lux that accepts a running Run's sync and does not
	// report it: no git.sync or sync.done follows, until ReleaseSyncs.
	HoldSyncs bool
	heldSyncs []func()
	// CheckoutLag, set by a test before any Run, is how long a Run's
	// first start holds each git.checkout event back, by its spec: lux's
	// lifecycle stream trailing the agent's records. The agent runs
	// meanwhile; zero emits it at once.
	CheckoutLag func(spec map[string]any) time.Duration
	// How long the scripted agent calls sync_base again while it answers
	// pending; zero is fakeagent.SyncBaseRetryFor.
	SyncBaseRetryFor time.Duration
	// NoOperationCredentials is a runner from before credentials on push
	// and sync: one carrying them is refused, 409
	// git_credentials_unsupported.
	NoOperationCredentials bool
	// HostUnreachable is how many credentialed pushes or syncs to refuse
	// next, 503 host_unreachable, as a luxd with no connection to the Run's
	// host answers when several luxds share no sticky routing.
	HostUnreachable int
	// BeforeInput, when set, runs as each input request arrives, before the
	// fake acts on it; false refuses the request (503), as a lux that is
	// briefly unavailable. Called without the fake's lock.
	BeforeInput func(runID, requestID string) bool
	// InputGate, when set, holds what input starts in an idle agent (its
	// receipts, and the turn it takes) until the channel is closed. The
	// request is answered first, as lux answers the POST before the
	// agent's records arrive.
	InputGate chan struct{}
	// onStart, set by a test before any Run, is called by each start at
	// its hold points (hold), and may block to order it against others.
	onStart func(epoch int, point string)
	// OnStage, set by a test before any Run, is called at each stage
	// boundary after the stage is set, without the fake's lock, and may
	// block to hold the Run there. Exported, unlike onStart, because
	// dude's tests outside this package hold stages.
	OnStage func(epoch int, stage string)
	// LegacyStages is a lux from before stages: its GET and events carry
	// no stage fields.
	LegacyStages bool

	// Pools is what GET /v1/pools lists; nil is DefaultPools. POST
	// /v1/pools adds one, or updates the one of its name; DELETE
	// /v1/pools/{name} removes one. A submit naming a placement.poolId not
	// in it is refused (422 unknown_pool), as lux does.
	Pools    []lux.Pool
	nextPool int
	// MemoryShare is the part of what a Run asks for that its container is
	// given, reported as each placement's memoryLimit (a newer lux); zero
	// reports none, as today's lux.
	MemoryShare float64
	// DiskUse is the peak disk use, in bytes, each placement reports at
	// its exit (a lost one reports none); zero is 512 MiB. A resume's
	// smaller disk applies only down to it plus max(25%, 1 GiB).
	DiskUse int64
	// NoResize is a lux from before resizing on resume (lux#51): a
	// resume's resources may carry only disk, applied as asked, and
	// anything else in them is an unknown field (400).
	NoResize bool
	// NoPlacement is a lux from before lux#93: placement and validateOnly
	// on a resume are unknown fields (400).
	NoPlacement bool
	// ImagePlatforms is what each placement reports its image offered
	// (lux#91), by the spec's image ref; absent reports none.
	ImagePlatforms map[string][]string
	// OnResume, when set, runs as each resume request arrives (validateOnly
	// or not), before the fake acts on it, without its lock.
	OnResume func(runID string, validateOnly bool)
	// Starts still to fail, by spec label "key=value" (FailStarts), and
	// the state each ends in.
	failStarts map[string]int
	failAs     map[string]string
	// Test hooks for stream delivery, placement starts, and event pages.
	beforeEvent         func(runID string, eventID int64, typ string)
	beforeStart         func(runID string)
	beforeAssign        func(runID string)
	afterPlacement      func(runID string, epoch int)
	beforeCommandResult func(epoch int)
	afterExited         func(runID string)
	beforeStopped       func()
	afterStopped        func()
	eventPages          func(runID string, after int64, ids []int64) int
	// closed ends everything the fake waits on in the background (Close).
	closed    chan struct{}
	ctx       context.Context
	cancelBG  context.CancelFunc
	closeOnce sync.Once
	commands  sync.WaitGroup
	bgMu      sync.Mutex
	bg        sync.WaitGroup
	closing   bool
	// What exec and GET say of a Run's processes and usage (execPlay).
	execPlay
	// fakeagent.StallModel's and SilentModel's reviewers so far, by task.
	stallReviews map[string]int
	// LegacyArtifacts is a lux before artifact-publish (lux#77): no
	// lux-shim publish and no artifact.published; what is written into
	// $LUX_ARTIFACTS is collected when the container exits, and listed with
	// no version or description.
	LegacyArtifacts bool
	// GrowingCost has each scripted turn report the Run's cumulative cost
	// as 0.01 per turn ended so far, as a harness's running total does.
	// Off: every turn reports a cumulative 0.01.
	GrowingCost bool
	// The stand-in lux-shim commands in a checkout run (publish.go).
	shimOnce sync.Once
	shimPath string
}

// SetUsage is what lux reports as the Run's usage from now on.
func (s *Server) SetUsage(luxRunID string, u lux.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Usage == nil {
		s.Usage = map[string]lux.Usage{}
	}
	s.Usage[luxRunID] = u
}

// SetPS is what `ps` prints in a Run's container ("" fails exec with
// reason ExecFails when that is set).
func (s *Server) SetPS(ps func(luxRunID string) string, execFails string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PS, s.ExecFails = ps, execFails
}

// goBG admits workers atomically with Close's admission barrier. Never hold
// bgMu while acquiring mu; callers may already hold mu.
func (s *Server) goBG(fn func()) bool {
	if !s.admit() {
		return false
	}
	go func() {
		defer s.bg.Done()
		fn()
	}()
	return true
}

func (s *Server) admit() bool {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.closing {
		return false
	}
	s.bg.Add(1)
	return true
}

func (s *Server) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// delay is interrupted by shutdown; callers still recheck under mu before
// changing state, since a timer and shutdown can become ready together.
func (s *Server) delay(after time.Duration) bool {
	timer := time.NewTimer(after)
	defer timer.Stop()
	select {
	case <-s.closed:
		return false
	case <-timer.C:
		return true
	}
}

// Close closes admission and wakes/cancels all normal waits before joining
// workers outside both locks. Test hooks remain synchronous: tests must release
// any hooks they deliberately block before shutdown can finish.
// Close belongs to the external owner, never to a worker or internal callback:
// those must return on closed/context cancellation, not join themselves.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.bgMu.Lock()
		s.closing = true
		close(s.closed)
		s.cancelBG()
		s.bgMu.Unlock()
		s.mu.Lock()
		for _, run := range s.runs {
			if run.command != nil {
				run.command.cancel()
			}
			run.cond.Broadcast()
		}
		if s.feedCond != nil {
			s.feedCond.Broadcast()
		}
		s.mu.Unlock()
		s.bg.Wait()
		s.commands.Wait()
	})
}

// New serves a fake lux. With decide nil, every Run plays dude's scripted
// agent (fakeagent), as a real lux running lux-fake would.
func New(repo, key string, decide func(map[string]any) Behaviour) *Server {
	s := &Server{runs: map[string]*Run{}, byKey: map[string]string{}, Decide: decide, Repo: repo, Key: key,
		closed: make(chan struct{})}
	s.ctx, s.cancelBG = context.WithCancel(context.Background())
	s.feedInit()
	if decide == nil {
		s.Decide = s.scripted
		s.scriptedAgent = true
	}
	return s
}

// writerRound is a scripted implementer's or fixer's next round, told it
// by a round message: a fixer's step, its commit naming the round so each
// is a change, carrying out the "tool: NAME {json}" lines the message's
// feedback names, as a fresh scripted fixer does from its prompt
// (CallsLabel). Callers hold s.mu.
func (s *Server) writerRound(run *Run, message string) {
	var spec map[string]any
	_ = json.Unmarshal(run.Spec, &spec)
	labels, _ := spec["labels"].(map[string]any)
	phase, _ := labels["dude.phase"].(string)
	model, _ := labels["dude.model"].(string)
	if phase != "implement" && phase != "fix" {
		return
	}
	round := map[string]any{"dude.phase": "fix", "dude.model": model,
		"dude.run": fmt.Sprintf("%s-round-%d", run.ID, run.turnsEnded)}
	if calls := fakeagent.ConductorCalls(message); len(calls) > 0 {
		raw, _ := json.Marshal(calls)
		round[fakeagent.CallsLabel] = string(raw)
	}
	run.behavior = s.Decide(map[string]any{"labels": round})
	run.roundCalls = len(run.behavior.CallTools) > 0
	run.woken = true
}

// replay decides a resumed Run's behaviour again (scripted), from its spec
// with each repository at the commit its checkout is at now. Only a
// reviewer's or tester's: their step depends on the tree they check.
// Callers hold s.mu.
func (s *Server) replay(run *Run, spec map[string]any) {
	labels, _ := spec["labels"].(map[string]any)
	if phase, _ := labels["dude.phase"].(string); phase != "review" && phase != "test" {
		return
	}
	raw, _ := json.Marshal(spec)
	var now map[string]any
	_ = json.Unmarshal(raw, &now)
	git, _ := now["git"].(map[string]any)
	list, _ := git["repositories"].([]any)
	for _, item := range list {
		r, _ := item.(map[string]any)
		name, _ := r["name"].(string)
		if at := run.at[name]; at != "" {
			r["ref"] = at
		}
	}
	run.behavior = s.Decide(now)
	run.behavior.withChecks(now)
}

// defaultsTaker says spec is a conductor's on fakeagent.DefaultsModel.
func defaultsTaker(spec map[string]any) bool {
	labels, _ := spec["labels"].(map[string]any)
	phase, _ := labels["dude.phase"].(string)
	model, _ := labels["dude.model"].(string)
	return phase == fakeagent.Conductor && model == fakeagent.DefaultsModel
}

// scripted plays fakeagent's step for the Run's phase, deciding the
// reviewer's verdict from the tree it checks out.
func (s *Server) scripted(spec map[string]any) Behaviour {
	labels, _ := spec["labels"].(map[string]any)
	str := func(k string) string { v, _ := labels[k].(string); return v }
	// The fix is in if any repository the reviewer checked out holds it.
	fixed := slices.ContainsFunc(specRepos(spec), func(r specRepo) bool {
		if there, ok := hasPath(s.repoPath(r.URL), r.Ref, fakeagent.FixedFile); ok {
			return there
		}
		return exec.Command("git", "-C", s.repoPath(r.URL), "cat-file", "-e", r.Ref+":"+fakeagent.FixedFile).Run() == nil
	})
	step := fakeagent.For(str("dude.phase"), str("dude.model"), str("dude.run"), fixed)
	if str("dude.phase") == "test" {
		// Its criteria from the label the spec carries for it, and how
		// many fixes are in the tree it checked out.
		criteria, err := strconv.Atoi(str("dude.criteria"))
		if err != nil {
			// A real model's tester: its prompt lists them.
			workload, _ := spec["workload"].(map[string]any)
			prompt, _ := workload["prompt"].(string)
			criteria = fakeagent.Criteria(prompt)
		}
		fixes := 0
		for _, r := range specRepos(spec) {
			out, _ := exec.Command("git", "-C", s.repoPath(r.URL), "rev-list", "--count", r.Ref, "--", fakeagent.FixedFile).Output()
			n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
			fixes = max(fixes, n)
		}
		step = fakeagent.Tester(str("dude.model"), criteria, fixes)
		step.PrintEnv = str("dude.model") == fakeagent.PrintSecretsModel
	}
	if str("dude.integration") == "true" {
		step.Commit = nil
		step.Tools = fakeagent.IntegrationCalls(str("dude.integration.prompt"))
	}
	if raw := str(fakeagent.CallsLabel); raw != "" {
		var calls [][2]string
		_ = json.Unmarshal([]byte(raw), &calls)
		step.Tools = append(step.Tools, calls...)
	}
	var verify []string
	if raw := str(fakeagent.VerifyLabel); raw != "" {
		_ = json.Unmarshal([]byte(raw), &verify)
		verify = append([]string{}, verify...)
	}
	if str("dude.phase") == "review" && len(specRepos(spec)) == 0 {
		// No checkout: the reviewer reads what was published, and the
		// scripted one is content with it.
		step.Reply = fakeagent.NothingToReview
	}
	files := map[string]string{}
	for path, line := range step.Commit {
		files[path] = line + "\n"
	}
	published := map[string]string{}
	for name, text := range step.Publish {
		published[name] = text + "\n"
	}
	descriptions := map[string]string{}
	for _, files := range []map[string]string{step.Publish, step.PublishNow} {
		for name := range files {
			descriptions[name] = fakeagent.Description(name)
		}
	}
	tools := []string{"todowrite", "read"}
	if step.LongCommand {
		tools = []string{"bash"}
	}
	var toolOutput map[string]string
	if step.PrintEnv || step.CommitEnv != "" {
		// What its process's environment holds of the Run's env secrets,
		// as the spec it was submitted with gives them.
		lines := envSecretLines(spec)
		if step.PrintEnv {
			lines += envSecretEncodings(spec)
			tools = append(tools, "bash")
			toolOutput = map[string]string{"bash": lines}
			if step.Ask != "" {
				step.Reply = "Connected with these:\n" + lines + step.Reply
			}
		}
		if step.CommitEnv != "" {
			// In its checkout, then committed there, as an agent does: what
			// lux pushes is the checkout's HEAD.
			args, _ := json.Marshal(map[string]string{"path": step.CommitEnv, "content": lines})
			step.Tools = append(step.Tools, [2]string{fakeagent.LocalWrite, string(args)},
				[2]string{fakeagent.LocalCommit, `{"message":"Add the connection settings"}`})
		}
	}
	var open [][3]string
	if str("dude.model") == fakeagent.StallModel && str("dude.phase") == fakeagent.Brainstorm {
		step.Hang = true
		open = [][3]string{fakeagent.StallCall}
	}
	if m := str("dude.model"); (m == fakeagent.StallModel || m == fakeagent.SilentModel) && str("dude.phase") == "review" {
		// The task's first reviewer hangs, in its open call or silent;
		// later ones review. Decide is called with s.mu held.
		if s.stallReviews == nil {
			s.stallReviews = map[string]int{}
		}
		s.stallReviews[str("dude.task")]++
		if s.stallReviews[str("dude.task")] == 1 {
			step.Hang = true
			if m == fakeagent.StallModel {
				open = [][3]string{fakeagent.StallCall}
			}
		}
	}
	// Its lookups are decided by the Run's own network, as lux's resolver
	// decides them.
	var network *lux.Network
	if raw, err := json.Marshal(spec["network"]); err == nil {
		_ = json.Unmarshal(raw, &network)
	}
	var lookups []Lookup
	for _, name := range step.Lookups {
		lookups = append(lookups, Lookup{Name: name, Allowed: network.Allows(name)})
	}
	checksModel := str("dude.model")
	if s.fixerChecks != "" && str("dude.phase") == "fix" && !step.Hang {
		if commands, report, ok := fakeagent.ChecksTurn(s.fixerChecks, 0); ok {
			checksModel, step.Commands, step.Checks = s.fixerChecks, commands, report
		}
	}
	// Every phase plans and looks around first, as an agent does.
	return Behaviour{Subagent: step.Subagent, Lookups: lookups, Reply: step.Reply, Checks: step.Checks, Commands: step.Commands,
		ChecksModel: checksModel, Thought: step.Thought, Commit: files, Message: step.Message, Hang: step.Hang, Ask: step.Ask, Machine: step.Machine,
		Publish: published, Descriptions: descriptions, Tools: tools, ToolOutput: toolOutput, KeepToolsOpen: step.LongCommand, CallTools: step.Tools, Peer: step.Peer, Edits: step.Edits, PublishNow: step.PublishNow,
		FinishEdits: step.FinishEdits, Conductor: str("dude.phase") == fakeagent.Conductor || str("dude.phase") == fakeagent.Brainstorm, OpenCalls: open,
		Verify: verify, NeverWake: str("dude.model") == fakeagent.HangModel, Defaults: str("dude.model") == fakeagent.DefaultsModel,
		Quiet: str(fakeagent.QuietLabel) == "true"}
}

// envSecretsOf are a submitted spec's env secrets, name and value, in the
// spec's order.
func envSecretsOf(spec map[string]any) [][2]string {
	list, _ := spec["secrets"].([]any)
	var out [][2]string
	for _, raw := range list {
		s, _ := raw.(map[string]any)
		name, _ := s["name"].(string)
		value, _ := s["value"].(string)
		if as, _ := s["as"].(string); as == "env" && name != "" {
			out = append(out, [2]string{name, value})
		}
	}
	return out
}

// envSecretLines are a submitted spec's env secrets as NAME=value lines,
// in the spec's order.
func envSecretLines(spec map[string]any) string {
	var b strings.Builder
	for _, s := range envSecretsOf(spec) {
		b.WriteString(s[0] + "=" + s[1] + "\n")
	}
	return b.String()
}

// envSecretEncodings is each env secret again as an agent's tools might
// print it: NAME_B64, NAME_HEX, NAME_URL (query-escaped) and NAME_JSON (a
// JSON string body, as json.Marshal escapes it), one line each.
func envSecretEncodings(spec map[string]any) string {
	var b strings.Builder
	for _, s := range envSecretsOf(spec) {
		name, value := s[0], s[1]
		quoted, _ := json.Marshal(value)
		fmt.Fprintf(&b, "%s_B64=%s\n%s_HEX=%s\n%s_URL=%s\n%s_JSON=%s\n",
			name, base64.StdEncoding.EncodeToString([]byte(value)), name, hex.EncodeToString([]byte(value)),
			name, url.QueryEscape(value), name, quoted[1:len(quoted)-1])
	}
	return b.String()
}

// Runs returns every Run submitted, in order.
func (s *Server) Runs() []*Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Run, 0, len(s.runs))
	for i := 1; i <= s.next; i++ {
		out = append(out, s.runs[fmt.Sprintf("lrun_%d", i)])
	}
	return out
}

// Records is what lux recorded of a Run, in order: each {type, data}.
func (s *Server) Records(id string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[id]
	if run == nil {
		return nil
	}
	out := make([]map[string]any, len(run.records))
	for i, rec := range run.records {
		out[i] = rec.Event
	}
	return out
}

// SetFixerChecks has every fix Run decided from now on play the checks
// model's turns (fakeagent.ChecksTurn) whatever its own model:
// ChecksFixedModel reports a failing check passing, and backs it once
// sent back, so a fixer's first turn never publishes.
func (s *Server) SetFixerChecks(model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fixerChecks = model
}

// CallsOf is what was asked of a Run, in order: "exec", "stop", "cancel".
func (s *Server) CallsOf(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return slices.Clone(run.Calls)
	}
	return nil
}

// ResumeSecretsOf is the secrets each accepted resume of a Run gave, values
// included, in order.
func (s *Server) ResumeSecretsOf(id string) [][]lux.Secret {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return slices.Clone(run.ResumeSecrets)
	}
	return nil
}

// ResumeInputs is the input text each accepted resume of a Run carried.
func (s *Server) ResumeInputs(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return slices.Clone(run.ResumeInputs)
	}
	return nil
}

// Inputs is each input the Run's agent was given after its prompt, in
// order: a resume's, and each steer or directive.
func (s *Server) Inputs(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return slices.Clone(run.Inputs)
	}
	return nil
}

// InputBodies is each body POSTed to a Run's /input with requestID.
func (s *Server) InputBodies(id, requestID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return slices.Clone(run.InputBodies[requestID])
	}
	return nil
}

// TurnsEnded is closed once the Run's agent has finished n turns and gone
// idle: a lifecycle boundary a test waits on instead of a sleep.
func (s *Server) TurnsEnded(id string, n int) <-chan struct{} {
	done := make(chan struct{})
	s.goBG(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for {
			if s.isClosed() {
				return
			}
			run := s.runs[id]
			if run != nil && run.turnsEnded >= n {
				close(done)
				return
			}
			if run == nil || run.Forgotten || lux.Terminal(run.State) {
				return
			}
			run.cond.Wait()
		}
	})
	return done
}

// ended is the state of a Run ended for good, by this lux's name for it.
func (s *Server) ended() string {
	if s.CancelledState {
		return "cancelled"
	}
	return "terminated"
}

// CancelInLux cancels a Run as an operator would in lux itself: nothing of
// it is left to resume.
func (s *Server) CancelInLux(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.Cancelled = true
		s.stoppedUnread(run)
		s.setState(run, s.ended())
	}
}

// FailStarts makes the next n starts (a submit's or a resume's placement)
// of Runs whose spec has the label "key=value" fail before the workload
// runs, as lux reports a container that would not start; n <= 0 clears it.
func (s *Server) FailStarts(label string, n int) { s.failStartsAs(label, n, "failed") }

// LoseStarts is FailStarts with the host lost mid-start: the Run is lost.
func (s *Server) LoseStarts(label string, n int) { s.failStartsAs(label, n, "lost") }

func (s *Server) failStartsAs(label string, n int, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failStarts == nil {
		s.failStarts, s.failAs = map[string]int{}, map[string]string{}
	}
	if n <= 0 {
		delete(s.failStarts, label)
		return
	}
	s.failStarts[label], s.failAs[label] = n, state
}

// takeFailStart uses up one of FailStarts' for a Run of this spec: the
// state the start ends in, "" for none. Callers hold s.mu.
func (s *Server) takeFailStart(spec map[string]any) string {
	labels, _ := spec["labels"].(map[string]any)
	for k, v := range labels {
		key := fmt.Sprintf("%s=%v", k, v)
		if s.failStarts[key] > 0 {
			s.failStarts[key]--
			return s.failAs[key]
		}
	}
	return ""
}

// BeforeEvent has every Run's output stream call fn before it sends each
// lifecycle event, without the fake's lock: a test holds a follower there
// while the Run moves on. nil clears it.
func (s *Server) BeforeEvent(fn func(runID string, eventID int64, typ string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeEvent = fn
}

// AfterExited has a run-to-end workload's Run call fn once lux has
// recorded its exited event and before the Run takes its terminal state,
// without the fake's lock: while fn blocks, the Run is still running with
// its exit code in its output. nil clears it.
func (s *Server) AfterExited(fn func(runID string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterExited = fn
}

// BeforeStart has every placement (a submit's, a resume's) call fn as it
// starts, before it runs or fails, without the fake's lock. nil clears it.
func (s *Server) BeforeStart(fn func(runID string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeStart = fn
}

// BeforeAssign has every placement call fn before lux assigns it a host,
// without the fake's lock: while it blocks the Run has no live placement,
// so a stop finds nothing to stop. nil clears it.
func (s *Server) BeforeAssign(fn func(runID string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeAssign = fn
}

// AfterPlacement calls fn without the fake's lock when a placement attempt
// finishes, including cancellation. Each attempt keeps the hook it began with.
func (s *Server) AfterPlacement(fn func(runID string, epoch int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterPlacement = fn
}

// PageEvents has every GET /v1/runs/{id}/events ask fn, without the fake's
// lock, how many of the events past after (ids, at most lux's page of
// eventsPage) its page carries: fewer is a short page, one that blocks is a
// slow request, a negative answer fails it (503). An empty page while there
// are events past after is lux recording them after the page's query. nil
// clears it.
func (s *Server) PageEvents(fn func(runID string, after int64, ids []int64) int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventPages = fn
}

// EventState is the state a Run's state event reported; "" for another.
func (s *Server) EventState(runID string, eventID int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[runID]; run != nil {
		for _, e := range run.events {
			if e.ID == eventID {
				st, _ := e.Data["state"].(string)
				return st
			}
		}
	}
	return ""
}

// State is the Run's state now.
func (s *Server) State(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return run.State
	}
	return ""
}

// Lose ends a Run as lux does when its host stops answering: lost,
// resumable from its last snapshot.
func (s *Server) Lose(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.busy = false
		s.dropQueued(run)
		s.setStateWith(run, "lost", "host lost")
	}
}

// LoseBeforeUpload is Lose with the host gone before it uploaded the Run's
// snapshot (lux's hostsGone: no host's copy, never uploaded, unavailable).
// GET says so in its resume, and every resume is lost again at once, as
// lux's scheduler ends it (noHost: "its snapshot is no longer available").
func (s *Server) LoseBeforeUpload(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.busy = false
		run.snapshotGone = true
		s.dropQueued(run)
		s.setStateWith(run, "lost", "host lost: missed heartbeats")
	}
}

// LoseUploadPending is Lose of a Run whose snapshot is still available but
// not yet uploaded and held by no host: in lux, a restore on its own host
// clears the snapshot's host_copy while its upload is pending
// (internal/server/lifecycle.go, runner.go), and the placement is then
// lost without hostsGone (a runner restart, a lease expiry), so the
// snapshot stays available. GET's resume says it was never uploaded and no
// host holds it; a resume is accepted and places and runs as any other
// (the upload completes, or the host returns).
func (s *Server) LoseUploadPending(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.busy = false
		run.uploadPending = true
		s.dropQueued(run)
		s.setStateWith(run, "lost", "lease expired")
	}
}

// SnapshotUnavailableBlocker and UploadPendingBlocker are lux's GET resume
// blockers (lux internal/server/api.go, resumability, at d7716b07) for a
// snapshot no longer available and for one available but never uploaded
// and on no host.
const (
	SnapshotUnavailableBlocker = SnapshotUnavailableReason + ": resume --from-snapshot an older one if lux snapshots lists one available"
	UploadPendingBlocker       = "its snapshot was never uploaded and no host holds it"
)

// SnapshotUnavailableReason is lux's state reason for a resumed Run whose
// snapshot no host or blob store holds (lux internal/server/scheduler.go,
// snapshotUnavailableReason).
const SnapshotUnavailableReason = "its snapshot is no longer available"

// dropQueued is a harness gone with its process: input it took and the
// agent never read is lost, and its request ids with it. lux dedupes input
// only in the container's shim (internal/shim/shim.go, Shim.delivered,
// checked in deliver); neither luxd's postInput nor the runner's MsgInput
// does, and host_messages are per host and epoch, acked once the shim took
// them. So a send under the same id after a resume is new input. Callers
// hold s.mu.
func (s *Server) dropQueued(run *Run) {
	for _, q := range run.queued {
		delete(run.taken, q.requestID)
	}
	run.queued = nil
}

// stoppedUnread is how lux's adapter for the Run's harness fails input it
// accepted, with a receipt, and the agent never read, when lux stops the
// Run (lux internal/adapter: claude.go lifecycleFrame, adapter.go
// errStoppedUnread for Codex and OpenCode). Input not yet accepted stays
// queued. Claude's reason models a lux before lux#89; from #89 on, lux
// fails Claude's input with errStoppedUnread too. Callers hold s.mu.
func (s *Server) stoppedUnread(run *Run) {
	reason := "the Run stopped before the agent read it"
	if run.dialect() == dialectClaude {
		reason = "claude: the message was cancelled"
	}
	s.failAccepted(run, reason)
}

// Wait has a Run wait for a host with reason, as lux's scheduler does when
// its pool asks a provider for one: state provisioning, with the reason.
func (s *Server) Wait(id, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		s.setStateWith(run, "provisioning", reason)
	}
}

// Place assigns a waiting Run a host, as lux's scheduler does: state
// scheduled, with no reason. The fake starts nothing on it.
func (s *Server) Place(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		s.setState(run, "scheduled")
	}
}

// Crash ends a Run's agent as a dead container would: a resume finds it
// idle, as lux restarts the harness, and what it had not read is gone.
// What its harness had accepted fails as lux's adapters fail it once the
// agent exits without lux stopping it (lux internal/adapter/adapter.go
// errExitedUnread, chosen by unreadWhy(false) in claude.go exited, acp.go
// exited and codex.go Run); the rest is dropped.
func (s *Server) Crash(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.busy = false
		s.failAccepted(run, "the agent exited before it read it")
		s.dropQueued(run)
		s.setState(run, "failed")
	}
}

// failAccepted fails, with reason, the queued input the harness accepted,
// freeing its request id; input not yet accepted stays queued. Callers
// hold s.mu.
func (s *Server) failAccepted(run *Run, reason string) {
	if s.LegacyInput {
		return
	}
	kept := run.queued[:0]
	for _, q := range run.queued {
		if !q.accepted {
			kept = append(kept, q)
			continue
		}
		delete(run.taken, q.requestID)
		s.recordFailed(run, q, reason)
	}
	run.queued = kept
}

// Succeed ends a Run as lux does when its workload exits 0 on its own.
func (s *Server) Succeed(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.busy = false
		s.setState(run, "succeeded")
	}
}

// LoseSession has the Run's next resume start the agent in a new session,
// as lux does when session/load or thread/resume fails: a lux.warning,
// then a lux.session with another id.
func (s *Server) LoseSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.loseSession = true
	}
}

// FailTurns has the Run's next n turns fail at once with err, as
// TurnError does for every turn.
func (s *Server) FailTurns(id string, n int, err string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.failTurns, run.failWith = n, err
	}
}

// StopOnItsOwn stops a Run nobody asked to stop, with no reason, as lux
// reports a container stopped from outside it: resumable, with what its
// harness had not read gone.
func (s *Server) StopOnItsOwn(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.busy = false
		s.dropQueued(run)
		s.setState(run, "stopped")
	}
}

// SetCost sets what lux's cost API answers for a Run, as its cost plugins
// would have priced it.
func (s *Server) SetCost(id string, cost lux.RunCost) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		cost.RunID = id
		// lux always sends every amount; a test that set none means zero.
		for i := range cost.ByFamily {
			f := &cost.ByFamily[i]
			zeroIfUnset(&f.Amount)
			zeroIfUnset(&f.Final, &f.Estimate)
		}
		for i := range cost.Totals {
			t := &cost.Totals[i]
			zeroIfUnset(&t.Amount, &t.Final, &t.Estimate)
		}
		for i := range cost.Lines {
			zeroIfUnset(&cost.Lines[i].Amount)
		}
		run.cost = &cost
	}
}

func zeroIfUnset[T ~string](amounts ...*T) {
	for _, a := range amounts {
		if *a == "" {
			*a = "0"
		}
	}
}

func (s *Server) getCost(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := lux.RunCost{RunID: run.ID, Status: lux.CostPending, Basis: "list",
		Totals: []lux.CostAmount{}, ByFamily: []lux.FamilyCost{}, Lines: []lux.CostLine{}, Sources: []lux.CostSource{}}
	if run.cost != nil {
		out = *run.cost
	}
	writeJSON(w, 200, out)
}

// Forget drops every Run, as a lux that lost its data would.
func (s *Server) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.runs {
		run.Forgotten = true
		run.cond.Broadcast()
	}
	s.runs = map[string]*Run{}
	s.byKey = map[string]string{}
}

// ForgetRun drops one Run, as a lux that lost it would: it answers 404.
func (s *Server) ForgetRun(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		run.Forgotten = true
		run.cond.Broadcast()
		delete(s.runs, id)
		for k, v := range s.byKey {
			if v == id {
				delete(s.byKey, k)
			}
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", s.submit)
	mux.HandleFunc("GET /v1/runs/{id}", s.get)
	mux.HandleFunc("GET /v1/runs/{id}/output", s.output)
	mux.HandleFunc("GET /v1/runs/{id}/events", s.events)
	mux.HandleFunc("POST /v1/runs/{id}/input", s.input)
	mux.HandleFunc("POST /v1/runs/{id}/push", s.push)
	mux.HandleFunc("POST /v1/runs/{id}/stop", s.stop)
	mux.HandleFunc("POST /v1/runs/{id}/cancel", s.cancel)
	mux.HandleFunc("POST /v1/runs/{id}/terminate", s.terminate)
	mux.HandleFunc("POST /v1/runs/{id}/resume", s.resume)
	mux.HandleFunc("GET /v1/runs/{id}/artifacts", s.listArtifacts)
	mux.HandleFunc("GET /v1/artifacts/{aid}", s.downloadArtifact)
	mux.HandleFunc("GET /v1/runs/{id}/exec", s.exec)
	mux.HandleFunc("GET /v1/runs/{id}/servers", s.listServers)
	mux.HandleFunc("POST /v1/runs/{id}/servers", s.addServer)
	mux.HandleFunc("PUT /v1/runs/{id}/servers/{name}", s.putServer)
	mux.HandleFunc("POST /v1/runs/{id}/servers/{name}/{action}", s.serverAction)
	mux.HandleFunc("DELETE /v1/runs/{id}/servers/{name}", s.removeServer)
	mux.HandleFunc("GET /v1/runs/{id}/servers/{name}/log", s.serverLog)
	mux.HandleFunc("GET /v1/runs/{id}/cost", s.getCost)
	mux.HandleFunc("GET /v1/runs/{id}/checkpoints", s.listCheckpoints)
	mux.HandleFunc("POST /v1/runs/{id}/tickets", s.mintTicket)
	mux.HandleFunc("GET /v1/pools", s.listPools)
	mux.HandleFunc("POST /v1/pools", s.putPool)
	mux.HandleFunc("DELETE /v1/pools/{name}", s.deletePool)
	mux.HandleFunc("POST /v1/runs/{id}/sync", s.syncRun)
	mux.HandleFunc("GET /v1/servers", s.listTenantServers)
	mux.HandleFunc("POST /v1/servers", s.createTenantServer)
	mux.HandleFunc("GET /v1/servers/{sid}", s.getTenantServer)
	mux.HandleFunc("DELETE /v1/servers/{sid}", s.deleteTenantServer)
	mux.HandleFunc("PATCH /v1/servers/{sid}", s.patchTenantServer)
	mux.HandleFunc("POST /v1/servers/{sid}/attach", s.attachTenantServer)
	mux.HandleFunc("POST /v1/servers/{sid}/detach", s.detachTenantServer)
	mux.HandleFunc("GET /v1/events", s.feedHandler)
	mux.HandleFunc("GET /v1/whoami", s.whoami)
	// Test hooks, not lux's: a signed-in browser request to a server's
	// hostname, and lux finding it idle.
	mux.HandleFunc("POST /fake/servers/{sid}/request", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"served": s.RequestServer(r.PathValue("sid"), r.URL.Query().Get("path"))})
	})
	mux.HandleFunc("POST /fake/servers/{sid}/idle", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"idle": s.Idle(r.PathValue("sid"))})
	})
	// What each input of a Run carried as images, by request id: lux's
	// record of them (name, type, size, sha256), never the bytes.
	mux.HandleFunc("GET /fake/runs/{id}/attachments", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		run := s.runs[r.PathValue("id")]
		if run == nil {
			writeErr(w, 404, "not_found", "no such run")
			return
		}
		out := map[string]any{}
		for id, ms := range run.attachments {
			out[id] = records(ms)
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /fake/fail-starts", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		s.FailStarts(r.URL.Query().Get("label"), n)
		writeJSON(w, 200, map[string]any{"label": r.URL.Query().Get("label"), "n": n})
	})
	// A Run's long command finishing (FinishTools): its next step reads
	// what it was steered with meanwhile.
	mux.HandleFunc("POST /fake/runs/{id}/finish-tools", func(w http.ResponseWriter, r *http.Request) {
		s.FinishTools(r.PathValue("id"))
		writeJSON(w, 200, map[string]any{"finished": true})
	})
	// A child session of a Run's agent, one step at a time (children.go).
	mux.HandleFunc("POST /fake/runs/{id}/child", s.childHandler)
	// lux losing a Run (ForgetRun): every call about it answers 404.
	mux.HandleFunc("POST /fake/runs/{id}/forget", func(w http.ResponseWriter, r *http.Request) {
		s.ForgetRun(r.PathValue("id"))
		writeJSON(w, 200, map[string]any{"forgotten": true})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+s.Key {
			writeErr(w, 401, "unauthorized", "invalid API key")
			return
		}
		// Mutations and exec can write real checkouts, including while an
		// HTTP call releases mu. Streams/read-only handlers keep their own
		// shutdown semantics and are not part of this writer join.
		if r.Method != http.MethodGet || strings.HasSuffix(r.URL.Path, "/exec") {
			if !s.admit() {
				writeErr(w, 503, "unavailable", "fake lux is closed")
				return
			}
			defer s.bg.Done()
			ctx, cancel := context.WithCancel(r.Context())
			stop := context.AfterFunc(s.ctx, cancel)
			defer stop()
			defer cancel()
			r = r.WithContext(ctx)
		}
		mux.ServeHTTP(w, r)
	})
}

// MaxBody is luxd's limit on a request body: an input or a submit larger
// is refused before it is read as JSON.
const MaxBody = 8 << 20

// readBody reads a request body as luxd does, answering 400 for one over
// MaxBody. On an error the answer is written.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		writeErr(w, 400, "bad_request", "request body too large or unreadable: "+err.Error())
	}
	return body, err
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		return
	}
	var raw json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		writeErr(w, 400, "bad_request", err.Error())
		return
	}
	var spec map[string]any
	_ = json.Unmarshal(raw, &spec)
	if msg := registryAuthProblem(raw); msg != "" {
		writeErr(w, 422, "invalid_spec", msg)
		return
	}
	if msg := specNameProblems(raw); msg != "" {
		writeErr(w, 422, "invalid_spec", msg)
		return
	}
	// As lux's submit (requireSecrets): every secret needs a non-empty value.
	var submitted lux.Spec
	_ = json.Unmarshal(raw, &submitted)
	if msg := missingSecrets(raw, submitted.Secrets); len(msg) > 0 {
		writeErr(w, 422, "secrets_required", "secret values required: "+strings.Join(msg, ", "))
		return
	}
	// The prompt's images, checked at submit as lux does.
	var withImages struct {
		Workload struct {
			Attachments json.RawMessage `json:"attachments"`
		} `json:"workload"`
	}
	_ = json.Unmarshal(raw, &withImages)
	promptImages, problem := checkAttachments(withImages.Workload.Attachments)
	if problem != "" {
		writeErr(w, 400, lux.CodeInvalidAttachment, "workload."+problem)
		return
	}
	if len(promptImages) > 0 && generic(spec) {
		writeErr(w, 400, lux.CodeAttachmentsUnsupported, "a generic workload cannot take images")
		return
	}
	s.mu.Lock()
	if id, ok := s.byKey[r.Header.Get("Idempotency-Key")]; ok && id != "" {
		run := s.runs[id]
		view := s.view(run)
		s.mu.Unlock()
		writeJSON(w, 200, view)
		return
	}
	if msg := s.placementProblem(raw); msg != "" {
		s.mu.Unlock()
		writeErr(w, 422, lux.CodeUnknownPool, msg)
		return
	}
	// A repository cloned from a checkpoint is cloned at its head.
	resolved, msg := s.fromCheckpoints(raw)
	if msg != "" {
		s.mu.Unlock()
		writeErr(w, 422, lux.CodeInvalidSpec, msg)
		return
	}
	raw = resolved
	_ = json.Unmarshal(raw, &spec)
	s.next++
	run := &Run{ID: fmt.Sprintf("lrun_%d", s.next), Spec: raw, State: "submitted", Epoch: 1, starts: 1,
		secretValues: secretValues(raw, nil)}
	if len(promptImages) > 0 {
		run.attachments = map[string][]attachmentMeta{"prompt": promptImages}
	}
	start := run.starts
	accepted := time.Now()
	run.acceptedAt = &accepted
	run.cond = sync.NewCond(&s.mu)
	if generic(spec) {
		run.behavior = Behaviour{}
		if runsToEnd(spec) {
			// A command that runs and exits (an automation's): its workload
			// is the command, and the Run ends with it.
			w, _ := spec["workload"].(map[string]any)
			for _, a := range w["command"].([]any) {
				arg, _ := a.(string)
				run.behavior.Command = append(run.behavior.Command, arg)
			}
		}
	} else if defaultsTaker(spec) {
		// A conductor on fakeagent.DefaultsModel is the scripted agent
		// whatever a test's Decide plays: the model is its script, which
		// takes Deliver's defaults, so a quiet delivery a test drives with
		// its own agents goes on as Deliver alone would.
		run.behavior = s.scripted(spec)
	} else {
		run.behavior = s.Decide(spec)
		run.behavior.withChecks(spec)
	}
	s.specServers(run, spec)
	s.runs[run.ID] = run
	s.setStage(run, "waiting", run.acceptedAt, "")
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		s.byKey[k] = run.ID
	}
	// Read before play starts: placing writes the Run under s.mu.
	view := s.view(run)
	s.mu.Unlock()
	s.goBG(func() { s.play(run, 1, start, spec, false) })
	writeJSON(w, 201, view)
}

// play is the agent's life: start, check out, take the task, work, go idle.
// start is the accepted start it plays (Run.starts).
func (s *Server) play(run *Run, epoch, start int, spec map[string]any, resumed bool) {
	s.mu.Lock()
	finished := s.afterPlacement
	s.mu.Unlock()
	if finished != nil {
		defer finished(run.ID, epoch)
	}
	defer s.hold(epoch, holdOver)
	if resumed {
		s.mu.Lock()
		gone := run.snapshotGone && !s.isClosed() && run.starting(epoch, start)
		if gone {
			// As lux's scheduler: unmetPrerequisite finds the snapshot
			// unavailable, and noHost ends the Run lost before it places.
			s.setStateWith(run, "lost", SnapshotUnavailableReason)
		} else if run.starting(epoch, start) {
			// LoseUploadPending's snapshot is available: the resume
			// places and runs, and its next snapshot is a new one.
			run.uploadPending = false
		}
		s.mu.Unlock()
		if gone {
			return
		}
	}
	if sb, _ := spec["sandbox"].(map[string]any); s.NoNestedHost && sb["nestedContainers"] == true {
		s.mu.Lock()
		if !s.isClosed() {
			run.StateReason = "waiting for capacity: 1 host in its pool does not support nested containers"
		}
		s.mu.Unlock()
		return
	}
	s.atStage(epoch, "waiting")
	after := s.StartAfter
	if after <= 0 {
		after = 20 * time.Millisecond
	}
	if !s.placing(run, epoch, start, after) {
		return // cancelled, stopped or moved on before it started
	}
	s.hold(epoch, holdWorkload)
	s.mu.Lock()
	hook := s.beforeStart
	s.mu.Unlock()
	if hook != nil {
		hook(run.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed() || !run.starting(epoch, start) {
		return
	}
	if run.behavior.FailToStart {
		s.setState(run, "failed")
		return
	}
	switch s.takeFailStart(spec) {
	case "failed":
		// As lux's runner reports a container that would not start (exit
		// 125): the placement never ran its workload, and the Run is failed.
		s.setStateWith(run, "failed", "start-failed")
		return
	case "lost":
		s.setStateWith(run, "lost", "host lost")
		return
	}
	// Lifecycle running precedes checkout/sync, as in the baseline.
	s.setState(run, "running")
	if !resumed {
		for _, repo := range specRepos(spec) {
			base := head(s.repoPath(repo.URL), repo.Ref)
			if base == "" {
				s.luxEvent(run, "git.clone", map[string]any{"repo": repo.Name, "ref": repo.Ref, "status": "failed", "error": "ref not found"})
				s.setState(run, "failed")
				return
			}
			s.luxEvent(run, "git.clone", map[string]any{"repo": repo.Name, "ref": repo.Ref, "status": "cloned", "commit": base})
			checkout := map[string]any{"repo": repo.Name, "ref": repo.Ref, "base": base}
			if lag := s.checkoutLag(spec); lag > 0 {
				s.goBG(func() {
					if !s.delay(lag) {
						return
					}
					s.mu.Lock()
					defer s.mu.Unlock()
					if s.isClosed() {
						return
					}
					s.luxEvent(run, "git.checkout", checkout)
				})
			} else {
				s.luxEvent(run, "git.checkout", checkout)
			}
			if run.at == nil {
				run.at = map[string]string{}
			}
			run.at[repo.Name] = base
		}
		run.SessionID = fmt.Sprintf("ses_%s", run.ID)
	}
	if resumed && run.pendingSync != nil {
		// Restored checkouts move before init, as a resume's sync does.
		if s.applySync(run, run.pendingSync, "") && s.scriptedAgent {
			// A scripted reviewer or tester taken over for a new round plays
			// its step for the tree it now has, not the one it started on.
			s.replay(run, spec)
		}
		run.pendingSync = nil
	}
	// Init runs on every placement, before the servers and the workload.
	if !s.runInit(run, spec) {
		return
	}
	// Every start of the Run starts its spec's servers.
	s.placementStarted(run)
	if !s.behaviourCommand(run, spec, epoch, start) {
		return
	}
	if generic(spec) {
		if runsToEnd(spec) {
			s.setState(run, "succeeded")
		}
		// No agent: the workload (sleep infinity) runs until stopped.
		return
	}
	// As lux's shim does: in the record stream, in order with the agent's
	// own messages. A harness that cannot reload its session gets a new
	// one, and lux says why first.
	if resumed && run.loseSession {
		run.loseSession = false
		run.SessionID = fmt.Sprintf("ses_%s_%d", run.ID, epoch)
		run.say().cost = 0
		s.recordEvent(run, "lux.warning", map[string]any{"message": "session/load failed, starting a new session: session not found"})
	}
	s.recordEvent(run, "lux.session", map[string]any{"sessionId": run.SessionID})
	s.recordEvent(run, "lux.activity", map[string]any{"activity": "idle"})
	if !resumed {
		// The task, acknowledged when the agent takes it, with what it got.
		prompt, _ := spec["workload"].(map[string]any)["prompt"].(string)
		if s.LegacyInput {
			s.recordEvent(run, lux.RecordInput, map[string]any{"requestId": "prompt", "text": prompt})
		} else {
			s.recordAccepted(run, "prompt", prompt, run.attachments["prompt"])
			s.recordEvent(run, lux.RecordInputConsumed, map[string]any{"requestId": "prompt"})
		}
	}
	if resumed {
		// A resumed agent has its conversation back and waits for input, as
		// lux resumes one; what it is given next is a new turn.
		s.deliverQueued(run)
		return
	}
	s.turn(run)
}

// turn is the agent working on what it was given, and going idle.
// Callers hold s.mu.
func (s *Server) turn(run *Run) {
	s.recordEvent(run, "lux.activity", map[string]any{"activity": "busy"})
	run.busy = true
	run.openTools = nil
	b := run.behavior
	if run.failTurns > 0 {
		run.failTurns--
		s.turnEnd(run, map[string]any{"stopReason": "", "error": run.failWith}, true)
		run.busy = false
		return
	}
	if run.firstFailed < len(b.FirstTurnErrors) {
		run.firstFailed++
		s.turnEnd(run, map[string]any{"stopReason": "", "error": b.FirstTurnErrors[run.firstFailed-1]}, true)
		run.busy = false
		return
	}
	if b.TurnError != "" {
		s.turnEnd(run, map[string]any{"stopReason": "", "error": b.TurnError}, true)
		run.busy = false
		return
	}
	for _, chunk := range chunks(b.Thought, 7) {
		s.agent(run, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": chunk}})
	}
	// A first turn that failed (FirstTurnErrors) did none of its work: the
	// turn retrying it is its first, its retry input aside.
	first := len(run.Inputs) <= run.firstFailed
	if first {
		s.lookUp(run, b.Lookups)
		s.playSubagent(run, b.Subagent)
		// A writer kept in its turn says its checks report before it acts,
		// so however that turn ends (EndTurn, an interrupt, a test marking
		// it done) the checks gate has one; its tool calls flush it.
		if b.Hang && b.Checks != "" && !b.Conductor && b.Ask == "" {
			for _, chunk := range chunks(b.Checks, 7) {
				s.agent(run, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": chunk}})
			}
		}
	}
	for i, tool := range b.Tools {
		id := fmt.Sprintf("call_%d", i)
		input := map[string]any{"cmd": tool}
		if tool == "todowrite" {
			input = map[string]any{"todos": []any{map[string]any{"content": "do it", "status": "in_progress"}}}
		}
		s.agent(run, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "title": tool, "kind": "execute", "status": "in_progress", "rawInput": input})
		if b.KeepToolsOpen {
			run.openTools = append(run.openTools, id)
			continue
		}
		// As OpenCode reports it: the completion names neither the tool nor
		// its kind, and a command's result is its merged output and exit code.
		done := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "completed"}
		if out, ok := b.ToolOutput[tool]; ok {
			done["content"] = []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": out}}}
			done["rawOutput"] = map[string]any{"output": out, "metadata": map[string]any{"output": out, "exit": 3, "truncated": false}}
		}
		s.agent(run, done)
	}
	// Its tools are part of its first turn's work, not repeated on every
	// turn after; asking a person is one of them, and ends that turn.
	if first && b.Peer {
		s.choosePeerPart(run)
		b = run.behavior
	}
	asking := b.Ask != "" && first
	if first {
		for _, c := range b.CallTools {
			s.callTool(run, c[0], c[1])
		}
		if s.isClosed() {
			return
		}
		s.edit(run, b.Edits)
		s.save(run, b.PublishNow, b.Descriptions)
	} else if run.roundCalls {
		run.roundCalls = false
		for _, c := range b.CallTools {
			s.callTool(run, c[0], c[1])
		}
	}
	if asking {
		s.callTool(run, "ask_person", b.Ask)
	}
	if b.Machine != "" && first && !asking {
		// Its move accepted, it ends its turn as the tool's answer says,
		// its work left for the turn the resume starts.
		asking = s.requestMachine(run, b.Machine) == http.StatusOK
	}
	if b.Conductor {
		// The tools the input asks the scripted conductor for: its first
		// prompt's (its script), then each later input's.
		input := run.Prompt()
		if !first {
			input = run.Inputs[len(run.Inputs)-1]
		}
		calls := fakeagent.ConductorCalls(conductorAsked(input, first))
		// Checks are a gate on every pushing turn, independent of the
		// chatty/quiet delivery decisions. Explicit scripts keep priority.
		manual := s.ManualChecks || strings.Contains(run.Prompt(), fakeagent.ManualChecks)
		for _, in := range run.Inputs {
			manual = manual || strings.Contains(in, fakeagent.ManualChecks)
		}
		if first && s.ManualChecks {
			// The first turn's script may carry the defaults' answer to a
			// checks wake its briefing holds (fakeagent.ChecksAnswer, written
			// before the prompt reached lux): the test decides checks itself.
			calls = slices.DeleteFunc(calls, fakeagent.DefaultChecksCall)
		}
		if !first && !manual && !b.Defaults {
			calls = append(calls, fakeagent.ChecksAnswer(input, calls)...)
		}
		for _, c := range calls {
			s.callTool(run, c[0], c[1])
		}
		// Deliver's defaults, taken at a later input it is woken for (its
		// first prompt's script carries them already:
		// fakeagent.ConductorScriptFor).
		if b.Defaults && !first {
			// An explicit decide_checks in the input owns that decision.
			defaults := [][2]string{}
			if fakeagent.QuietSince(b.Quiet, run.Inputs) && fakeagent.TakesDefaults(input) {
				defaults = append(defaults, fakeagent.DefaultsCall)
			}
			if !manual {
				defaults = append(defaults, fakeagent.ChecksAnswer(input, calls)...)
			}
			for _, c := range defaults {
				s.callTool(run, c[0], c[1])
			}
		}
	}
	if s.isClosed() {
		return
	}
	if b.Hang && !run.woken && (first || !b.Conductor || len(b.OpenCalls) == 0) {
		if first {
			for i, c := range b.OpenCalls {
				var input any
				_ = json.Unmarshal([]byte(c[2]), &input)
				id := fmt.Sprintf("open_%d", i)
				s.agent(run, map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": c[0], "kind": c[1],
					"status": "pending"})
				s.agent(run, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "title": c[0], "kind": c[1],
					"status": "in_progress", "rawInput": input})
				run.openTools = append(run.openTools, id)
			}
		}
		return
	}
	if b.Crash {
		s.setState(run, "failed")
		return
	}
	if run.woken {
		s.edit(run, b.FinishEdits)
	}
	commands, checks := b.Commands, b.Checks
	turn := run.turnsEnded
	if b.ChecksModel == fakeagent.ChecksDeferredModel && (len(run.Inputs) == 0 || !strings.HasPrefix(run.Inputs[len(run.Inputs)-1], fakeagent.ChecksSentBack)) {
		// It runs the check it deferred only when its report was sent
		// back: any other turn reports as its first.
		turn = 0
	}
	if c, report, ok := fakeagent.ChecksTurn(b.ChecksModel, turn); ok && checks != "" && b.Commands != nil {
		commands, checks = c, report
	}
	if !asking {
		for i, c := range commands {
			c[0] = s.atCommits(run, c[0])
			s.command(run, fmt.Sprintf("check_%d_%d", run.turnsEnded, i), c)
		}
	}
	reply := b.Reply
	if checks != "" && !asking && !b.Conductor {
		reply = strings.TrimSpace(reply + "\n\n" + checks)
	}
	if b.Verify != nil && first {
		reply = s.verifyCommands(run, b.Verify)
	}
	if s.isClosed() {
		return
	}
	if b.Conductor {
		reply = run.Prompt()[strings.LastIndex(run.Prompt(), "echo ")+len("echo "):]
		if !first {
			reply = fakeagent.ConductorTurn(run.Prompt(), run.Inputs[len(run.Inputs)-1])
		}
	}
	if asking {
		reply = "I asked; waiting for the answer."
		if b.Machine != "" {
			reply = fakeagent.MachineEndedTurn
		}
	}
	for _, chunk := range chunks(reply, 7) {
		s.agent(run, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": chunk}})
	}
	if !asking {
		s.save(run, b.Publish, b.Descriptions)
	}
	cost := 0.01
	if s.GrowingCost {
		cost = 0.01 * float64(run.turnsEnded+1)
	}
	s.agent(run, map[string]any{"sessionUpdate": "usage_update", "cost": map[string]any{"amount": cost, "currency": "USD"}, "used": 1000, "size": 200000})
	// The prompt's response, as the ACP adapter relays it: with the turn's
	// token usage.
	s.turnEnd(run, map[string]any{"stopReason": "end_turn", "usage": map[string]any{
		"inputTokens": 12, "outputTokens": 34, "totalTokens": 1046, "cachedReadTokens": 900, "cachedWriteTokens": 100}}, true)
	run.busy = false
	run.turnsEnded++
	if b.ExitAfterTurn {
		s.setState(run, "failed")
		return
	}
	s.deliverQueued(run)
}

// lookUp records each distinct name as lux's resolver does (lux
// internal/runner/network.go): a dns event, allowed or not, with the
// addresses it answered. Callers hold s.mu.
func (s *Server) lookUp(run *Run, lookups []Lookup) {
	if run.looked == nil {
		run.looked = map[string]bool{}
	}
	for _, l := range lookups {
		if run.looked[l.Name] {
			continue
		}
		run.looked[l.Name] = true
		answers := []string{}
		if l.Allowed {
			answers = []string{"192.0.2.10"}
		}
		s.luxEvent(run, "dns", map[string]any{"name": l.Name, "allowed": l.Allowed, "answers": answers})
	}
}

// conductorAsked is what a scripted conductor's input asks of it, as
// fakeagent.ConductorCalls reads it: a later input as it came; the first,
// its script's tool calls (lux-fake's "http dude POST /tools/NAME ARGS"
// lines) put back as "tool: NAME ARGS".
func conductorAsked(input string, first bool) string {
	if !first {
		return input
	}
	var lines []string
	for _, line := range strings.Split(input, "\n") {
		if rest, ok := strings.CutPrefix(line, "http dude POST /tools/"); ok {
			lines = append(lines, fakeagent.ConductorCallPrefix+rest)
		}
	}
	return strings.Join(lines, "\n")
}

// requestMachine calls request_machine as the agent would, once dude has
// recorded the Run live: a real agent's first call comes after its
// container is up, which dude knows by then, while the fake plays the turn
// the moment the submit is accepted. Waits up to 5 s, without s.mu, while
// dude answers not_live. Callers hold s.mu.
func (s *Server) requestMachine(run *Run, args string) int {
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, body, err := s.toolRequest(run, "request_machine", args)
		var refused struct{ Code string }
		_ = json.Unmarshal(body, &refused)
		if refused.Code != "not_live" || time.Now().After(deadline) {
			s.saidOfTool(run, "request_machine", status, err)
			return status
		}
		s.mu.Unlock()
		alive := s.delay(20 * time.Millisecond)
		s.mu.Lock()
		if !alive || s.isClosed() {
			return 0
		}
	}
}

// callTool calls one of dude's tools as the agent's container would through
// lux's service proxy: the spec's "dude" service, its header filled in from
// the secret's value lux holds for the current placement, which a resume
// replaces, as lux's shim starts its service proxies with the placement's
// values. (The CLI's own path through a socket is tested in agenttools.)
// Callers hold s.mu; the call is made without it, since dude may be slow. A
// failure is said in the agent's reply. Its HTTP status, 0 when it never
// got one.
func (s *Server) callTool(run *Run, tool, args string) int {
	if s.isClosed() {
		return 0
	}
	if tool == fakeagent.LocalIntegrate && run.baseUnfetched {
		// As the brief says: no merge of a lux/<base> never fetched.
		return http.StatusOK
	}
	id, from := InboxLast(run.Inputs)
	args = strings.NewReplacer("{{last.id}}", run.lastID, "{{inbox.last}}", id, "{{inbox.from}}", from).Replace(args)
	args = lastFields(run.lastAnswer, args)
	if fakeagent.Local(tool) {
		s.localCall(run, tool, args)
		return http.StatusOK
	}
	var activityID string
	var spec lux.Spec
	_ = json.Unmarshal(run.Spec, &spec)
	if spec.Labels["dude.kind"] == "automation" {
		activityID = fmt.Sprintf("automation-tool-%d", len(run.records))
		var input any
		_ = json.Unmarshal([]byte(args), &input)
		s.agent(run, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": activityID, "title": tool,
			"kind": "other", "status": "in_progress", "rawInput": input})
	}
	status, body, err := s.toolRequest(run, tool, args)
	if tool == "start_phase" && run.behavior.Conductor {
		// The conductor's tool instructions distinguish this short lease
		// refusal from permanent 422s. Retry that request, not every tool or
		// refusal. Each HTTP transaction has ended before waiting, and the
		// fake's mutex is released so the poller can make progress.
		for retries := 0; err == nil && startPhaseLeaseRefusal(status, body, args); retries++ {
			if retries == 20 {
				// One report: saidOfTool below says it, not also "answered 422".
				err = fmt.Errorf("retry limit reached after 21 attempts: %s", body)
				break
			}
			s.mu.Unlock()
			alive := s.delay(100 * time.Millisecond)
			s.mu.Lock()
			if !alive || s.isClosed() {
				return 0
			}
			status, body, err = s.toolRequest(run, tool, args)
		}
	}
	if s.isClosed() {
		return 0
	}
	if activityID != "" {
		outcome := "completed"
		if err != nil || status >= 400 {
			outcome = "failed"
		}
		s.agent(run, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": activityID, "title": tool,
			"status": outcome, "rawOutput": map[string]any{"output": string(body)}})
	}
	if tool == "sync_base" {
		// As an agent following sync_base's answers, it calls again while
		// dude has not yet recorded its Run as running (refused), and while
		// lux has not reported the fetch (pending): merging before would
		// merge a lux/<base> that is missing or old.
		deadline := time.Now().Add(cmp.Or(s.SyncBaseRetryFor, fakeagent.SyncBaseRetryFor))
		for time.Now().Before(deadline) {
			var wait time.Duration
			switch {
			case status == 422 && strings.Contains(string(body), "container is not running"):
				wait = 20 * time.Millisecond
			case status == 200 && fakeagent.SyncBasePending(body):
				wait = fakeagent.SyncBaseRetryEvery
			}
			if wait == 0 {
				break
			}
			s.mu.Unlock()
			alive := s.delay(wait)
			s.mu.Lock()
			if !alive || s.isClosed() {
				return 0
			}
			status, body, err = s.toolRequest(run, tool, args)
			if s.isClosed() {
				return 0
			}
		}
		run.baseUnfetched = err != nil || status != 200 || !fakeagent.SyncBaseLanded(body)
	}
	s.saidOfTool(run, tool, status, err)
	if err == nil && status != 0 && status < 300 {
		var answer struct{ ID string }
		_ = json.Unmarshal(body, &answer)
		run.lastID, run.lastAnswer = answer.ID, body
	}
	return status
}

// startPhaseLeaseRefusal deliberately matches the whole retry instruction:
// a different 422, a transport error, or another tool is not safe to replay.
// This refusal currently exposes no typed code through agenttools.
func startPhaseLeaseRefusal(status int, body []byte, args string) bool {
	if status != http.StatusUnprocessableEntity {
		return false
	}
	var in struct{ Phase string }
	var out struct{ Error string }
	if json.Unmarshal([]byte(args), &in) != nil || json.Unmarshal(body, &out) != nil || strings.TrimSpace(in.Phase) == "" {
		return false
	}
	return out.Error == "the delivery is reading what changed on its pull requests now; start "+strings.TrimSpace(in.Phase)+" again in a moment"
}

var lastField = regexp.MustCompile(`\{\{last\.([A-Za-z0-9_.]+)\}\}`)

// lastFields puts the fields of the last answer that args name
// ({{last.items.0.number}}) in its place, as JSON string content: a
// string's characters escaped, without its quotes; "" for one not there.
func lastFields(answer []byte, args string) string {
	var tree any
	_ = json.Unmarshal(answer, &tree)
	return lastField.ReplaceAllStringFunc(args, func(m string) string {
		v := tree
		for _, key := range strings.Split(lastField.FindStringSubmatch(m)[1], ".") {
			switch t := v.(type) {
			case map[string]any:
				v = t[key]
			case []any:
				i, err := strconv.Atoi(key)
				if err != nil || i < 0 || i >= len(t) {
					return ""
				}
				v = t[i]
			default:
				return ""
			}
		}
		if s, ok := v.(string); ok {
			b, _ := json.Marshal(s)
			return string(b[1 : len(b)-1])
		}
		b, _ := json.Marshal(v)
		return string(b)
	})
}

// saidOfTool says a failed call in the agent's reply, as an agent would
// report a tool it ran. Callers hold s.mu.
func (s *Server) saidOfTool(run *Run, tool string, status int, err error) {
	if s.isClosed() {
		return
	}
	switch {
	case err != nil:
		s.agent(run, map[string]any{"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{"type": "text", "text": "dude " + tool + " failed: " + err.Error() + "\n"}})
	case status >= 300:
		s.agent(run, map[string]any{"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{"type": "text", "text": fmt.Sprintf("dude %s answered %d\n", tool, status)}})
	}
}

// toolRequest is one call of a dude tool through the spec's "dude"
// service: its status and body. Callers hold s.mu; it is released for
// the call. Status 0 with no error: the spec has no such service.
func (s *Server) toolRequest(run *Run, tool, args string) (status int, body []byte, err error) {
	s.withDude(run, func(send func(tool, args string) (*http.Response, error)) {
		res, sendErr := send(tool, args)
		if sendErr != nil {
			err = sendErr
			return
		}
		defer res.Body.Close()
		status = res.StatusCode
		body, _ = io.ReadAll(res.Body)
	})
	if status != 0 {
		run.toolAnswers = append(run.toolAnswers, fmt.Sprintf("%s %d %s", tool, status, bytes.TrimSpace(body)))
	}
	return status, body, err
}

// ToolAnswers is what dude's tool server answered the Run's scripted
// calls, in order: "<tool> <status> <body>", the body a refusal's reason.
func (s *Server) ToolAnswers(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		return slices.Clone(run.toolAnswers)
	}
	return nil
}

// withDude gives fn a way to call dude's tools as the Run's container
// would, through the spec's "dude" service with its header filled in from
// the secret's value lux holds for the current placement; nothing when the
// spec has no such service. Callers
// hold s.mu; each call is made without it.
func (s *Server) withDude(run *Run, fn func(send func(tool, args string) (*http.Response, error))) {
	var spec struct {
		Workload struct {
			Services []lux.Service `json:"services"`
		} `json:"workload"`
	}
	_ = json.Unmarshal(run.Spec, &spec)
	for _, svc := range spec.Workload.Services {
		if svc.Name != "dude" {
			continue
		}
		headers := make(http.Header)
		for _, h := range svc.Headers {
			if v, ok := run.secretValues[h.Secret]; ok {
				headers.Set(h.Name, v)
			}
		}
		s.mu.Unlock()
		func() {
			defer s.mu.Lock()
			fn(func(tool, args string) (*http.Response, error) {
				req, err := http.NewRequestWithContext(s.ctx, "POST", strings.TrimRight(svc.URL, "/")+"/tools/"+tool, strings.NewReader(args))
				if err != nil {
					return nil, err
				}
				req.Header = headers.Clone()
				return http.DefaultClient.Do(req)
			})
		}()
	}
}

// choosePeerPart makes the lower-numbered task ask the higher-numbered
// peer, independently of which Run starts first. Callers hold s.mu.
func (s *Server) choosePeerPart(run *Run) {
	b := &run.behavior
	b.Peer = false
	var live string
	s.withDude(run, func(send func(tool, args string) (*http.Response, error)) {
		live = higherPeer(send)
	})
	if s.isClosed() {
		return
	}
	if live != "" {
		b.CallTools = append([][2]string{
			{"message", fmt.Sprintf(`{"to":%q,"text":%q}`, live, fakeagent.PeerQuestion)},
			{"wait_for_reply", `{"message":"{{last.id}}"}`},
		}, b.CallTools...)
		return
	}
	b.Hang = true
	b.InputTools = [][2]string{{"message", fmt.Sprintf(`{"to":"{{inbox.from}}","text":%q,"replyTo":"{{inbox.last}}"}`, fakeagent.PeerAnswer)}}
}

// peerInput is how a peer's message opens as the recipient reads it
// (delivery.MessageDirective): "Message pm_… from ABS-1's …" or
// "Reply to pm_… pm_… from ABS-1's …".
var peerInput = regexp.MustCompile(`^(?:Message|Reply to \S+) (pm_\S+) from ([A-Za-z0-9]+-\d+)'s `)

// InboxLast is the newest peer message the agent has read among its
// inputs, by id, and the task that sent it: what CallTools and InputTools
// name as {{inbox.last}} and {{inbox.from}}. "" when it has read none.
func InboxLast(inputs []string) (id, from string) {
	for i := len(inputs) - 1; i >= 0; i-- {
		if m := peerInput.FindStringSubmatch(inputs[i]); m != nil {
			return m[1], m[2]
		}
	}
	return "", ""
}

// higherPeer is the first peer with a greater task number than self.
func higherPeer(send func(tool, args string) (*http.Response, error)) string {
	res, err := send("list_tasks", `{"peers":true}`)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var out struct {
		Tasks []struct {
			Key  string
			Self bool
			Run  string
		}
	}
	if res.StatusCode >= 300 || json.NewDecoder(res.Body).Decode(&out) != nil {
		return ""
	}
	number := func(key string) int {
		parts := strings.Split(key, "-")
		n, _ := strconv.Atoi(parts[len(parts)-1])
		return n
	}
	self := 0
	for _, t := range out.Tasks {
		if t.Self {
			self = number(t.Key)
		}
	}
	for _, t := range out.Tasks {
		if !t.Self && number(t.Key) > self {
			return t.Key
		}
	}
	return ""
}

// Prompt is what the Run's agent was told.
func (r *Run) Prompt() string {
	var spec struct {
		Workload struct {
			Prompt string `json:"prompt"`
		} `json:"workload"`
	}
	_ = json.Unmarshal(r.Spec, &spec)
	return spec.Workload.Prompt
}

// chunks splits s into pieces of at most n characters, never inside one:
// each piece goes out as a JSON string, where a split character is U+FFFD.
func chunks(s string, n int) []string {
	var out []string
	r := []rune(s)
	for len(r) > n {
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	if len(r) > 0 {
		out = append(out, string(r))
	}
	return out
}

// Callers hold s.mu.
func (s *Server) setState(run *Run, state string) { s.setStateWith(run, state, "") }

// setStage records the Run's stage and announces a change of it, as lux's
// stage event; since nil is now. Callers hold s.mu.
func (s *Server) setStage(run *Run, stage string, since *time.Time, reason string) {
	if run.stage == stage {
		return
	}
	if since == nil {
		now := time.Now()
		since = &now
	}
	run.stage, run.stageSince, run.stageReason = stage, since, reason
	if !s.LegacyStages {
		s.luxEvent(run, "stage", map[string]any{"stage": stage, "since": since, "epoch": run.Epoch, "reason": reason})
	}
}

// setStateWith records a state with lux's reason for it. Callers hold s.mu.
func (s *Server) setStateWith(run *Run, state, reason string) {
	if (state == "stopping" || lux.Terminal(state)) && run.command != nil {
		run.command.cancel()
	}
	run.State, run.StateReason = state, reason
	if state == "running" {
		p := run.currentPlacement()
		if p == nil {
			p = s.newPlacement(run)
		}
		if p.WorkloadStartedAt == nil {
			now := time.Now()
			p.WorkloadStartedAt, p.State = &now, "running"
		}
	}
	if state == "stopping" {
		run.stopRequested()
	}
	if lux.Terminal(state) {
		s.exited(run)
		s.placementEnded(run, state, reason)
		s.recordCheckpoints(run)
	}
	if lux.Terminated(state) || (state == "succeeded" && s.CancelledState) {
		// Never runs again: its owner servers are detached, as lux does.
		defer s.ownerRunEnded(run)
	}
	data := map[string]any{"state": state}
	if reason != "" {
		data["reason"] = reason
	}
	s.luxEvent(run, "state", data)
	// Each stage's since, as lux's deriveStage takes it (the fake's own
	// marks stand in for lux's columns):
	//	waiting  run.acceptedAt: the submit or resume, a move's included
	//	         (lux: waiting_since, needs_host_since, last end, created)
	//	image    the placement's AssignedAt (placing; lux: its acceptedAt,
	//	         which the fake's run-level AcceptedAt does not model)
	//	volumes, repositories, container  imageReadyAt, volumesRestoredAt, reposReadyAt
	//	running  containerStartedAt
	//	stopping stopRequestedAt, with the stop's reason
	//	resting  now: the state change (lux: state_changed_at)
	switch {
	case state == "submitted" || state == "resuming":
		s.setStage(run, "waiting", run.acceptedAt, "")
	case state == "stopping":
		var since *time.Time
		if p := run.currentPlacement(); p != nil {
			since = p.StopRequestedAt
		}
		s.setStage(run, "stopping", since, reason)
	case state == "running":
		s.setStage(run, "running", run.currentPlacement().ContainerStartedAt, "")
	case state == "stopped" && lux.Moved(reason):
		// A move's stopped and its resume are one change in lux: it goes
		// from stopping to waiting, never stopped.
	case lux.Terminal(state):
		s.setStage(run, state, nil, "")
	}
}

// exited is the container going away: a moment later the host reports it,
// and with LegacyArtifacts what the agent put in $LUX_ARTIFACTS is
// collected then. The report trails the exit, as it does in lux, so dude
// must wait for it. Callers hold s.mu.
func (s *Server) exited(run *Run) {
	if len(run.placements) == 0 {
		return
	}
	p := run.placements[len(run.placements)-1]
	if p.ExitedAt != nil {
		return
	}
	now := time.Now()
	p.ExitedAt, p.State = &now, "exited"
	published := run.published
	run.published = nil
	if p.WorkloadStartedAt == nil {
		return // never started: lux sends no snapshot for it
	}
	if run.State != "lost" {
		// The exit status carries the final disk sample; a lost host
		// reports none.
		peak := s.peakDisk()
		p.peakDisk = &peak
	}
	s.goBG(func() {
		if !s.delay(5 * time.Millisecond) {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.isClosed() {
			return
		}
		for name, content := range published {
			s.addArtifact(run, name, content, p.Epoch).Available = true
		}
		done := time.Now()
		p.SnapshotDoneAt = &done
		p.SnapshotBytes = int64(4<<20 + 4096*len(run.records))
		// Uploaded a moment after it was taken, as a runner's upload trails
		// its snapshot.
		s.goBG(func() {
			if !s.delay(5 * time.Millisecond) {
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.isClosed() {
				return
			}
			up := time.Now()
			p.UploadedAt = &up
		})
	})
}

// mimeFor guesses a type from a name, as lux does from the file. Go reads
// its extension table from the host (/etc/mime.types), and macOS has no
// entry for Markdown, so the type an agent's notes need is fixed here, as
// lux's Linux hosts give it.
func mimeFor(name string) string {
	if ext := path.Ext(name); ext == ".md" || ext == ".markdown" {
		return "text/markdown; charset=utf-8"
	}
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

func (s *Server) checkoutLag(spec map[string]any) time.Duration {
	if s.CheckoutLag == nil {
		return 0
	}
	return s.CheckoutLag(spec)
}

// luxEvent is one of a Run's events: on its stream and on the tenant's
// feed. Callers hold s.mu.
func (s *Server) luxEvent(run *Run, typ string, data map[string]any) {
	s.emit(run, "", typ, data)
}

func (s *Server) recordEvent(run *Run, typ string, data map[string]any) {
	run.records = append(run.records, record{Seq: int64(len(run.records) + 1), Epoch: run.Epoch, Event: map[string]any{"type": typ, "data": data}})
	run.cond.Broadcast()
}

// head resolves ref (a branch or sha; "" is the default branch) in repo.
func head(repo, ref string) string {
	if ref == "" {
		ref = "HEAD"
	}
	if sha, ok := resolved(repo, ref); ok {
		return sha
	}
	out, err := exec.Command("git", "-C", repo, "rev-parse", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (s *Server) view(run *Run) map[string]any {
	placements := []any{}
	host := ""
	for _, p := range run.placements {
		view := map[string]any{"epoch": p.Epoch, "hostName": p.HostName, "state": p.State,
			"acceptedAt": p.AcceptedAt, "assignedAt": p.AssignedAt, "imageReadyAt": p.ImageReadyAt,
			"volumesRestoredAt": p.VolumesRestoredAt, "reposReadyAt": p.ReposReadyAt, "containerStartedAt": p.ContainerStartedAt,
			"workloadStartedAt": p.WorkloadStartedAt, "stopRequestedAt": p.StopRequestedAt,
			"exitedAt": p.ExitedAt, "snapshotDoneAt": p.SnapshotDoneAt, "uploadedAt": p.UploadedAt}
		// Absent until reached, as lux leaves them out.
		for k, v := range view {
			if t, ok := v.(*time.Time); ok && t == nil {
				delete(view, k)
			}
		}
		if p.SnapshotDoneAt != nil {
			view["snapshotBytes"] = p.SnapshotBytes
		}
		if limit := s.memoryLimit(p); limit != nil {
			view["memoryLimit"] = *limit
		}
		if p.peakDisk != nil {
			view["peakDiskBytes"] = *p.peakDisk
		}
		if ps := s.imagePlatforms(run); ps != nil && p.ImageReadyAt != nil {
			view["imagePlatforms"] = ps
		}
		placements = append(placements, view)
		if p.Epoch == run.Epoch && p.ExitedAt == nil {
			host = p.HostName
		}
	}
	// The stored spec, as lux returns it: every secret's value dropped, its
	// as normalized and a credential marked runnerOnly (lux's Normalize).
	var spec map[string]any
	_ = json.Unmarshal(run.Spec, &spec)
	// lux's RunSpec.Sandbox is a struct: a Run that asked for nothing is
	// returned with "sandbox": {}, never without it.
	if _, ok := spec["sandbox"]; !ok && spec != nil {
		spec["sandbox"] = map[string]any{}
	}
	runnerOnly := runnerOnlySecrets(run.Spec)
	if secrets, ok := spec["secrets"].([]any); ok {
		for _, sec := range secrets {
			if m, ok := sec.(map[string]any); ok {
				delete(m, "value")
				name, _ := m["name"].(string)
				if as, _ := m["as"].(string); as == "" {
					m["as"] = "env"
					if runnerOnly[name] {
						m["as"] = "none"
					}
				}
				if runnerOnly[name] {
					m["runnerOnly"] = true
				}
			}
		}
	}
	out := map[string]any{"id": run.ID, "state": run.State, "stateReason": run.StateReason, "epoch": run.Epoch, "sessionId": run.SessionID,
		"host": host, "placements": placements, "servers": s.serverViews(run), "spec": spec}
	if id := s.poolOf(run); id != "" {
		out["poolId"] = id
	}
	if !s.LegacyStages {
		out["stage"], out["stageSince"], out["stageReason"] = run.stage, run.stageSince, run.stageReason
	}
	if u, ok := s.Usage[run.ID]; ok {
		out["usage"] = u
	}
	if resume := s.resumability(run); resume != nil {
		out["resume"] = resume
	}
	return out
}

// resumability is lux's GET resume of a Run at rest that ran: its latest
// placement's snapshot, as lux d7716b07's resumability reports it: on its
// host at rest, uploaded; lost (Lose), uploaded and on no host (hostsGone
// clears host_copy); LoseBeforeUpload's and LoseUploadPending's never
// uploaded and on no host, each with lux's blocker. Callers hold s.mu.
func (s *Server) resumability(run *Run) map[string]any {
	if run.State != "stopped" && run.State != "lost" && run.State != "failed" && run.State != "succeeded" {
		return nil
	}
	var ran *placement
	for _, p := range run.placements {
		if p.WorkloadStartedAt != nil {
			ran = p
		}
	}
	if ran == nil {
		return nil
	}
	snap := fmt.Sprintf("snap_%s_%d", run.ID, ran.Epoch)
	switch {
	case run.snapshotGone:
		// lux's hostsGone: unavailable, never uploaded, no host's copy.
		return map[string]any{"snapshot": snap, "uploaded": false, "onHosts": []string{}, "secretsHeld": false,
			"blockers": []string{SnapshotUnavailableBlocker}}
	case run.uploadPending:
		return map[string]any{"snapshot": snap, "uploaded": false, "onHosts": []string{}, "secretsHeld": false,
			"blockers": []string{UploadPendingBlocker}}
	case run.State == "lost":
		// A host lost after the upload: hostsGone clears host_copy, and lux
		// fills onHosts only from host copies.
		return map[string]any{"snapshot": snap, "uploaded": true, "onHosts": []string{}, "secretsHeld": false}
	}
	return map[string]any{"snapshot": snap, "uploaded": true, "onHosts": []string{ran.HostName}, "secretsHeld": false}
}

// generic: the spec's workload is a plain command, no agent (a branch
// preview's sleep infinity).
func generic(spec map[string]any) bool {
	w, _ := spec["workload"].(map[string]any)
	return w["adapter"] == "generic"
}

// runsToEnd: a generic workload that ends when its command exits, as lux
// ends every generic Run. The fake plays that only for an automation's
// command (label dude.kind=automation): its other generic Runs' tests
// submit `true` as a stand-in for a server's sleep infinity.
func runsToEnd(spec map[string]any) bool {
	labels, _ := spec["labels"].(map[string]any)
	w, _ := spec["workload"].(map[string]any)
	cmd, _ := w["command"].([]any)
	return generic(spec) && labels["dude.kind"] == "automation" && len(cmd) > 0 && !(len(cmd) == 2 && cmd[0] == "sleep")
}

func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.runs {
		for _, a := range run.artifacts {
			if a.ID == r.PathValue("aid") {
				w.Header().Set("Content-Type", a.ContentType)
				w.Header().Set("X-Lux-SHA256", a.SHA256)
				_, _ = w.Write([]byte(a.Content))
				return
			}
		}
	}
	writeErr(w, 404, "not_found", "no such artifact")
}

func (s *Server) find(w http.ResponseWriter, r *http.Request) *Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[r.PathValue("id")]
	if run == nil {
		writeErr(w, 404, "not_found", "not found")
	}
	return run
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	if run := s.find(w, r); run != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, s.view(run))
	}
}

func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	var in struct {
		Text        string          `json:"text"`
		RequestID   string          `json:"requestId"`
		Interrupt   bool            `json:"interrupt"`
		Attachments json.RawMessage `json:"attachments"`
	}
	body, err := readBody(w, r)
	if err != nil {
		return
	}
	_ = json.Unmarshal(body, &in)
	s.mu.Lock()
	if run.InputBodies == nil {
		run.InputBodies = map[string][]string{}
	}
	run.InputBodies[in.RequestID] = append(run.InputBodies[in.RequestID], string(body))
	s.mu.Unlock()
	if s.BeforeInput != nil && !s.BeforeInput(run.ID, in.RequestID) {
		writeErr(w, 503, "unavailable", "try again")
		return
	}
	images, problem := checkAttachments(in.Attachments)
	if problem != "" {
		writeErr(w, 400, lux.CodeInvalidAttachment, problem)
		return
	}
	var spec map[string]any
	_ = json.Unmarshal(run.Spec, &spec)
	if len(images) > 0 && generic(spec) {
		writeErr(w, 400, lux.CodeAttachmentsUnsupported, "a generic workload cannot take images")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// lux takes input for a Run that is live or about to be, and delivers
	// it once the agent can take it.
	switch run.State {
	case "running", "resuming", "submitted", "scheduled", "starting":
	default:
		writeErr(w, 409, "not_running", "run is "+run.State)
		return
	}
	// One request id is one input while the harness that took it lives, as
	// lux's shim drops a repeat (dropQueued): a retry is answered, not queued.
	if run.taken[in.RequestID] && in.RequestID != "" {
		writeJSON(w, 202, map[string]any{"requestId": in.RequestID})
		return
	}
	if run.taken == nil {
		run.taken = map[string]bool{}
	}
	run.taken[in.RequestID] = true
	run.Calls = append(run.Calls, "input")
	if len(images) > 0 {
		if run.attachments == nil {
			run.attachments = map[string][]attachmentMeta{}
		}
		run.attachments[in.RequestID] = images
	}
	// A busy agent: lux (the harness) takes input at once and the agent
	// reads it at its next step (FinishTools, or the turn's end). A legacy
	// lux, as its ACP adapter did, holds it until the turn ends and
	// acknowledges it only then. An interrupt with no text only stops the
	// turn, as lux's interrupt message does: nothing to deliver.
	if in.Text != "" || len(images) > 0 {
		run.queued = append(run.queued, queuedInput{text: in.Text, requestID: in.RequestID, attachments: images})
		if run.busy && run.State == "running" {
			s.accept(run, &run.queued[len(run.queued)-1])
			// An agent that acts on what it reads takes it at its next step.
			if len(run.behavior.InputTools) > 0 && !s.NextTurnInput && !s.LegacyInput {
				s.consume(run)
			}
		}
	}
	if in.Interrupt && run.busy && run.State == "running" {
		// The turn is cancelled, and the agent is free to hear it. What the
		// harness took and the agent had not read starts the next turn,
		// under the same request ids; FailUnreadOnInterrupt fails it instead.
		run.Interrupted++
		s.turnEnd(run, map[string]any{"stopReason": "cancelled"}, false)
		run.busy = false
		if s.FailUnreadOnInterrupt {
			// A legacy lux holds input it never acknowledges; it fails it
			// with a phase-less lux.input carrying the error.
			kept := run.queued[:0]
			for _, q := range run.queued {
				if q.requestID == in.RequestID || !(q.accepted || s.LegacyInput) {
					kept = append(kept, q)
					continue
				}
				s.recordFailed(run, q, "the turn was cancelled before the agent read it")
			}
			run.queued = kept
		}
		// Nothing left to hear: the agent goes idle, as lux's interrupt
		// alone starts no turn.
		if len(run.queued) == 0 {
			s.recordEvent(run, "lux.activity", map[string]any{"activity": "idle"})
			run.turnsEnded++
		}
	}
	if !run.busy {
		if gate := s.InputGate; gate != nil {
			s.goBG(func() {
				select {
				case <-gate:
				case <-s.closed:
					return
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				if !s.isClosed() && !run.busy {
					s.deliverQueued(run)
				}
			})
		} else {
			s.deliverQueued(run)
		}
	}
	writeJSON(w, 202, map[string]any{"requestId": in.RequestID})
}

// push commits the Run's files to its push branch in the repository, from
// the commit it checked out.
func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	var in struct {
		RequestID   string            `json:"requestId"`
		Credentials map[string]string `json:"credentials"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	var spec map[string]any
	_ = json.Unmarshal(run.Spec, &spec)
	if msg, status, code := s.credentialsProblem(spec, in.Credentials); msg != "" {
		writeErr(w, status, code, msg)
		return
	}
	git, _ := spec["git"].(map[string]any)
	push, _ := git["push"].(map[string]any)
	branch, _ := push["branch"].(string)
	if branch == "" {
		writeErr(w, 409, "no_push", "the run's spec has no git.push branch")
		return
	}
	s.mu.Lock()
	run.PushCredentials = append(run.PushCredentials, in.Credentials)
	s.mu.Unlock()
	writeJSON(w, 202, map[string]any{"requestId": in.RequestID})
	s.goBG(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.isClosed() {
			return
		}
		if s.HoldPushes {
			s.heldPushes = append(s.heldPushes, func() { s.pushNow(run, spec, branch, in.RequestID) })
			return
		}
		s.pushNow(run, spec, branch, in.RequestID)
	})
}

// SetHoldPushes sets HoldPushes under the fake's lock: a test changing it
// while a push goroutine reads it.
func (s *Server) SetHoldPushes(hold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.HoldPushes = hold
}

// ReleasePushes makes the pushes HoldPushes held, now, each reported with
// its git.push as lux would have.
func (s *Server) ReleasePushes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.heldPushes
	s.heldPushes = nil
	for _, push := range held {
		push()
	}
}

// AgentSays records one ACP session update of a Run's agent (its
// sessionUpdate names the kind), in the Run's harness dialect, as if the
// agent had sent it now.
func (s *Server) AgentSays(id string, update map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		s.agent(run, update)
	}
}

// AddEvents records n lifecycle events of typ on a Run, as a long-lived
// Run's history.
func (s *Server) AddEvents(id, typ string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[id]; run != nil {
		for range n {
			s.luxEvent(run, typ, map[string]any{})
		}
	}
}

// pushNow pushes the Run's checkouts to branch and reports it. Callers
// hold s.mu.
func (s *Server) pushNow(run *Run, spec map[string]any, branch, requestID string) {
	// Each repository, in the spec's order, as lux pushes them: its own
	// result, "skipped" for one that is never pushed.
	repos := specRepos(spec)
	first := ""
	for _, repo := range repos {
		if repo.Push && first == "" {
			first = repo.Name
		}
	}
	var results []any
	for _, repo := range repos {
		result := map[string]any{"repo": repo.Name}
		if !repo.Push {
			result["status"] = "skipped"
			results = append(results, result)
			continue
		}
		result["branch"] = branch
		files := scriptedFiles(run.behavior.Commit, repo.Name, first)
		path := s.repoPath(repo.URL)
		base := head(path, repo.Ref)
		if run.pushedTo[repo.Name] != "" && run.at[repo.Name] != "" {
			// A later round's: its checkout moved on from the spec's ref.
			base = run.at[repo.Name]
		}
		var sha string
		var err error
		work, op := "", ""
		if repo.From {
			// A checkpoint's clone: its HEAD goes to the branch, whatever the
			// branch has; up to date only when it is there already.
			if _, err := s.checkout(run, spec); err != nil {
				result["status"], result["error"] = "failed", err.Error()
				results = append(results, result)
				continue
			}
			base = head(path, "refs/heads/"+branch)
		}
		if run.workspace != "" {
			work = filepath.Join(run.workspace, "repos", repo.Name)
			if op, err = operation(work); err != nil {
				result["status"], result["error"] = "failed", operationUnknown(err)
				results = append(results, result)
				continue
			}
		}
		if op != "" {
			// As lux: nothing of a checkout mid-operation is bundled.
			result["status"], result["operation"] = lux.PushRefused, op
			result["error"] = fmt.Sprintf("a %s is in progress in the checkout: finish or abort it, then push", op)
			results = append(results, result)
			continue
		}
		if tip := head(path, "refs/heads/"+branch); leaseFails(run, repo.Name, tip, base, work, files) {
			// As lux's explicit lease: the branch must be where this Run last
			// pushed it, or absent the first time.
			result["status"], result["error"] = "rejected", "the branch moved since this Run last pushed it: not overwritten"
			results = append(results, result)
			continue
		}
		if len(files) == 0 && work != "" {
			// What the agent committed in its checkout itself, as lux
			// pushes a checkout's HEAD.
			sha, err = pushWorkspace(work, path, branch, base)
		} else {
			sha, err = commit(path, base, branch, files, run.behavior.Message)
			if err == nil && work != "" && sha != base {
				// lux pushes what is in the checkout: the scripted commit
				// made in the repository is the checkout's too.
				err = committedIn(work, path, sha)
			}
		}
		switch {
		case err != nil:
			result["status"], result["error"] = "failed", err.Error()
		case sha == base:
			result["status"], result["commit"] = "up-to-date", sha
		default:
			result["status"], result["commit"] = "pushed", sha
			run.Pushed = true
		}
		if tip := head(path, "refs/heads/"+branch); err == nil && tip != "" && tip == sha {
			if run.pushedTo == nil {
				run.pushedTo = map[string]string{}
			}
			run.pushedTo[repo.Name] = sha
			if run.at == nil {
				run.at = map[string]string{}
			}
			// The checkout is at what it pushed.
			run.at[repo.Name] = sha
		}
		results = append(results, result)
	}
	s.luxEvent(run, "git.push", map[string]any{"requestId": requestID, "results": results})
}

// leaseFails is whether a push that would move branch from tip finds it
// not where this Run last pushed it ("" before its first push: absent).
// One that would leave it unchanged (nothing committed over base) is not
// a push and never fails.
func leaseFails(run *Run, repo, tip, base, work string, files map[string]string) bool {
	if len(files) == 0 {
		if work == "" {
			return false
		}
		out, err := exec.Command("git", "-C", work, "rev-parse", "HEAD").Output()
		if err != nil || strings.TrimSpace(string(out)) == base {
			return false
		}
	}
	return tip != run.pushedTo[repo]
}

type specRepo struct {
	Name, URL, Ref string
	Push           bool
	// Cloned from a checkpoint (checkpoints.go): pushed as its checkout is.
	From bool
}

// scriptedFiles are the files of a scripted step's Commit that go to repo:
// "repo:path" or "*:path" by name, a bare path to first, the first pushed.
func scriptedFiles(commit map[string]string, repo, first string) map[string]string {
	files := map[string]string{}
	for path, content := range commit {
		if name, rest, ok := strings.Cut(path, ":"); ok && (name == repo || name == "*") {
			files[rest] = content
		} else if !ok && repo == first {
			files[path] = content
		}
	}
	return files
}

// writeScripted leaves a scripted step's Commit in its checkouts as the
// agent's turn ends, as an agent that wrote its work there has: dude
// inspects the checkouts then (whether the turn changed anything), and the
// push commits them as before. A file already as scripted is left alone.
// Callers hold s.mu.
func (s *Server) writeScripted(run *Run) {
	if len(run.behavior.Commit) == 0 {
		return
	}
	var spec map[string]any
	_ = json.Unmarshal(run.Spec, &spec)
	repos := specRepos(spec)
	first := ""
	for _, repo := range repos {
		if repo.Push && first == "" {
			first = repo.Name
		}
	}
	dir, err := s.checkout(run, spec)
	if err != nil {
		return
	}
	for _, repo := range repos {
		if !repo.Push {
			continue
		}
		for path, content := range scriptedFiles(run.behavior.Commit, repo.Name, first) {
			full := filepath.Join(dir, "repos", repo.Name, path)
			if old, err := os.ReadFile(full); err == nil && string(old) == content {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			_ = os.WriteFile(full, []byte(content), 0o644)
		}
	}
}

// credentialsProblem refuses a push's or sync's credentials as lux does: a
// runner from before them (NoOperationCredentials) refuses any, 409; a
// luxd without the Run's host (HostUnreachable), 503; a name that is not
// one of the Run's repositories, or an empty token, is invalid, 422.
func (s *Server) credentialsProblem(spec map[string]any, creds map[string]string) (string, int, string) {
	if len(creds) == 0 {
		return "", 0, ""
	}
	s.mu.Lock()
	old := s.NoOperationCredentials
	elsewhere := s.HostUnreachable > 0
	if elsewhere {
		s.HostUnreachable--
	}
	s.mu.Unlock()
	if old {
		return "this runner cannot take credentials on a push or sync", 409, lux.CodeCredentialsUnsupported
	}
	if elsewhere {
		return "this luxd has no connection to the run's host", 503, lux.CodeHostUnreachable
	}
	for name, token := range creds {
		if !slices.ContainsFunc(specRepos(spec), func(r specRepo) bool { return r.Name == name }) {
			return fmt.Sprintf("credentials: the run has no repository %q", name), 422, "invalid_request"
		}
		if token == "" {
			return fmt.Sprintf("credentials: %q is empty", name), 422, "invalid_request"
		}
	}
	return "", 0, ""
}

// workloadCredential refuses, as lux does, a repository credential that is
// a secret the workload sees: a secret the spec declares that none of its
// own repositories uses as a credential. added are the repositories a
// resume brings.
func workloadCredential(rawSpec json.RawMessage, added []lux.Repository) string {
	var spec lux.Spec
	_ = json.Unmarshal(rawSpec, &spec)
	credentials := runnerOnlySecrets(rawSpec)
	for _, a := range spec.Image.RegistryAuth {
		delete(credentials, a.Secret)
	}
	declared := map[string]bool{}
	for _, sec := range spec.Secrets {
		declared[sec.Name] = true
	}
	for _, r := range added {
		if c := r.Credential; c != "" && declared[c] && !credentials[c] {
			return fmt.Sprintf("invalid spec: credential %q is a secret the workload sees: use a secret of its own", c)
		}
	}
	return ""
}

// registryAuthProblem refuses, as lux's spec validation does, a registry
// lux's validRegistry would not take, a login naming a secret the spec
// does not declare, or a registry twice.
func registryAuthProblem(rawSpec json.RawMessage) string {
	var spec lux.Spec
	_ = json.Unmarshal(rawSpec, &spec)
	seen := map[string]bool{}
	for i, a := range spec.Image.RegistryAuth {
		if !registry.ValidRegistry(a.Registry) {
			return fmt.Sprintf("image.registryAuth[%d].registry: %q is not a registry host", i, a.Registry)
		}
		if seen[a.Registry] {
			return fmt.Sprintf("image.registryAuth: duplicate registry %q", a.Registry)
		}
		seen[a.Registry] = true
		if !slices.ContainsFunc(spec.Secrets, func(s lux.Secret) bool { return s.Name == a.Secret }) {
			return fmt.Sprintf("image.registryAuth[%d].secret: no secret named %q", i, a.Secret)
		}
	}
	return ""
}

// missingSecrets are the Run's secrets given no value, or an empty one, as
// lux's requireSecrets names them: given is the submitted spec's own
// secrets at submit, and a resume's, since lux keeps no value.
func missingSecrets(rawSpec json.RawMessage, given []lux.Secret) []string {
	var spec lux.Spec
	_ = json.Unmarshal(rawSpec, &spec)
	var missing []string
	for _, sec := range spec.Secrets {
		if !slices.ContainsFunc(given, func(g lux.Secret) bool { return g.Name == sec.Name && g.Value != "" }) {
			missing = append(missing, sec.Name)
		}
	}
	return missing
}

// resumeDeclares are the secrets a resume supplies under names the stored
// spec lacks, as lux's RunSpec.ResumeSecrets reads them: each is declared
// (stored with no value), except a name in git.droppedCredentials, which
// is skipped, and refused when sent as env or file. A credential of a
// repository the resume adds is that repository's, declared with it.
func resumeDeclares(rawSpec json.RawMessage, given []lux.Secret, adding []lux.Repository) ([]lux.Secret, string) {
	var spec struct {
		Secrets []lux.Secret `json:"secrets"`
		Git     *struct {
			DroppedCredentials []string `json:"droppedCredentials"`
		} `json:"git"`
	}
	_ = json.Unmarshal(rawSpec, &spec)
	var out []lux.Secret
	var problems []string
	for i, g := range given {
		switch {
		case slices.ContainsFunc(spec.Secrets, func(s lux.Secret) bool { return s.Name == g.Name }),
			slices.ContainsFunc(adding, func(r lux.Repository) bool { return r.Credential == g.Name }):
		case spec.Git != nil && slices.Contains(spec.Git.DroppedCredentials, g.Name):
			if g.As != "" && g.As != "none" {
				problems = append(problems, fmt.Sprintf("secrets[%d]: %q was a git credential: use a secret of its own", i, g.Name))
			}
		case slices.ContainsFunc(out, func(s lux.Secret) bool { return s.Name == g.Name }):
			problems = append(problems, fmt.Sprintf("secrets: duplicate %q", g.Name))
		default:
			out = append(out, lux.Secret{Name: g.Name, As: cmp.Or(g.As, "env"), Path: g.Path})
		}
	}
	return out, strings.Join(problems, "; ")
}

// specRepos are a spec's repositories as lux reads them.
func specRepos(spec map[string]any) []specRepo {
	git, _ := spec["git"].(map[string]any)
	list, _ := git["repositories"].([]any)
	var out []specRepo
	for _, item := range list {
		r, _ := item.(map[string]any)
		name, _ := r["name"].(string)
		url, _ := r["url"].(string)
		ref, _ := r["ref"].(string)
		push, set := r["push"].(bool)
		_, from := r["from"].(map[string]any)
		out = append(out, specRepo{Name: name, URL: url, Ref: ref, Push: push || !set, From: from})
	}
	return out
}

// repoPath is where a spec's repository lives for this fake.
func (s *Server) repoPath(url string) string {
	if s.RepoFor != nil {
		return s.RepoFor(url)
	}
	return s.Repo
}

// commit writes files on top of base and points branch at the result: at
// base itself when the files are already as base has them, as lux pushes
// an unchanged checkout's HEAD.
func commit(repo, base, branch string, files map[string]string, message string) (string, error) {
	if message == "" {
		message = "agent work"
	}
	if len(files) == 0 {
		return base, nil
	}
	if sha, ok := commitInProcess(repo, base, files, message); ok {
		_, err := exec.Command("git", "-C", repo, "update-ref", "refs/heads/"+branch, sha).CombinedOutput()
		return sha, err
	}
	env := []string{"GIT_AUTHOR_NAME=agent", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=agent", "GIT_COMMITTER_EMAIL=a@x",
		"GIT_INDEX_FILE=" + repo + "/fakelux.index"}
	git := func(args ...string) (string, error) {
		c := exec.Command("git", append([]string{"-C", repo}, args...)...)
		c.Env = append(c.Environ(), env...)
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if _, err := git("read-tree", base); err != nil {
		return "", err
	}
	for path, content := range files {
		blob := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
		blob.Stdin = strings.NewReader(content)
		out, err := blob.Output()
		if err != nil {
			return "", err
		}
		if _, err := git("update-index", "--add", "--cacheinfo", "100644,"+strings.TrimSpace(string(out))+","+path); err != nil {
			return "", err
		}
	}
	tree, err := git("write-tree")
	if err != nil {
		return "", err
	}
	if was, err := git("rev-parse", base+"^{tree}"); err == nil && was == tree {
		// Nothing changed: as lux, which pushes the checkout's HEAD, base.
		_, err = git("update-ref", "refs/heads/"+branch, base)
		return base, err
	}
	sha, err := git("commit-tree", tree, "-p", base, "-m", message)
	if err != nil {
		return "", err
	}
	_, err = git("update-ref", "refs/heads/"+branch, sha)
	return sha, err
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	run.Calls = append(run.Calls, "stop")
	run.Stopped++
	run.busy = false
	if run.State == "running" {
		s.beforeStop(run)
		s.stoppedUnread(run)
		// As lux does: stopping at once, stopped once the container has
		// gone — a moment later, on the stream.
		s.setState(run, "stopping")
		s.goBG(func() {
			if s.afterStopped != nil {
				defer s.afterStopped()
			}
			if !s.delay(30 * time.Millisecond) {
				return
			}
			if s.beforeStopped != nil {
				s.beforeStopped()
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.isClosed() && run.State == "stopping" {
				s.setState(run, "stopped")
			}
		})
	} else if p := run.currentPlacement(); p != nil && p.ExitedAt == nil && !lux.Terminal(run.State) {
		// A placement lux assigned and has not started yet is live too
		// (lux requestStop: assigned, starting): its start is called off
		// and the Run stops. Before one is assigned there is nothing to stop.
		run.starts++
		s.setState(run, "stopping")
		s.setState(run, "stopped")
	}
	writeJSON(w, 202, s.view(run))
}

// cancel is the deprecated alias of terminate, and a CancelledState lux's
// only one.
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	s.end(w, run, "cancel")
}

func (s *Server) terminate(w http.ResponseWriter, r *http.Request) {
	if s.CancelledState {
		http.NotFound(w, r)
		return
	}
	run := s.find(w, r)
	if run == nil {
		return
	}
	s.end(w, run, "terminate")
}

// end ends a Run for good, asked as call.
func (s *Server) end(w http.ResponseWriter, run *Run, call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.Calls = append(run.Calls, call)
	run.Cancelled = true
	s.beforeStop(run)
	if !lux.Terminated(run.State) {
		s.stoppedUnread(run)
		s.setState(run, s.ended())
	}
	writeJSON(w, 202, s.view(run))
}

// resume starts a new placement; the agent continues its session.
func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	var in struct {
		Secrets []lux.Secret `json:"secrets"`
		Input   *struct {
			Text string `json:"text"`
		} `json:"input"`
		RequestID string `json:"requestId"`
		Git       *struct {
			Repositories []map[string]any `json:"repositories"`
		} `json:"git"`
		Sync      []lux.SyncRef  `json:"sync"`
		Resources *resizeRequest `json:"resources"`
		Placement *struct {
			PoolID string `json:"poolId"`
		} `json:"placement"`
		ValidateOnly bool `json:"validateOnly"`
	}
	body, _ := io.ReadAll(r.Body)
	var raw struct {
		Secrets      json.RawMessage `json:"secrets"`
		Resources    json.RawMessage `json:"resources"`
		Placement    json.RawMessage `json:"placement"`
		ValidateOnly json.RawMessage `json:"validateOnly"`
	}
	_ = json.Unmarshal(body, &raw)
	if err := json.Unmarshal(body, &in); err != nil {
		// lux decodes the body strictly: a size it cannot read is a 400.
		writeErr(w, 400, "bad_request", "invalid JSON body: "+err.Error())
		return
	}
	if s.NoPlacement && (raw.Placement != nil || raw.ValidateOnly != nil) {
		// A lux from before lux#93: its decoder refuses an unknown field.
		field := "placement"
		if raw.Placement == nil {
			field = "validateOnly"
		}
		writeErr(w, 400, "bad_request", fmt.Sprintf("invalid JSON body: json: unknown field %q", field))
		return
	}
	if s.NoResize && in.Resources != nil && (in.Resources.CPUs != nil || in.Resources.Memory != nil) {
		// A lux from before lux#51: its resources took only disk, and its
		// decoder refuses an unknown field.
		field := "cpus"
		if in.Resources.CPUs == nil {
			field = "memory"
		}
		writeErr(w, 400, "bad_request", fmt.Sprintf("invalid JSON body: json: unknown field %q", field))
		return
	}
	var requested lux.Resources
	var problem string
	if in.Resources != nil && !s.NoResize {
		requested, problem = in.Resources.requested()
	}
	targetPool := ""
	if in.Placement != nil {
		targetPool = in.Placement.PoolID
	}
	if s.OnResume != nil {
		s.OnResume(run.ID, in.ValidateOnly)
	}
	s.mu.Lock()
	// As lux's resumeRun: a Run resuming already answers as the first
	// resume did; every other 409 means it was not resumed. Its resources
	// are checked, then compared with what the resume it waits on asked
	// for: the same get that resume's resize, none get none, others are
	// refused.
	resumable := run.State == "stopped" || run.State == "failed" || run.State == "lost" ||
		run.State == "succeeded" && !s.CancelledState
	// validateOnly judges a live Run as if it were stopped.
	live := run.State == "scheduled" || run.State == "starting" || run.State == "running" || run.State == "stopping"
	switch {
	case resumable:
	case in.ValidateOnly && live:
	case run.State == "resuming":
		if problem != "" {
			s.mu.Unlock()
			writeErr(w, 422, "invalid_spec", problem)
			return
		}
		// Its own pool (the one its resume moved it to) is a retry; any
		// other is refused.
		if targetPool != "" && targetPool != s.poolOf(run) {
			s.mu.Unlock()
			writeErr(w, 409, "not_resumable", "run is resuming already into another pool")
			return
		}
		view := s.view(run)
		if requested != (lux.Resources{}) {
			var first lux.Resources
			if run.pendingResize != nil {
				first = run.pendingResize.Requested
			}
			if requested != first {
				s.mu.Unlock()
				writeErr(w, 409, "not_resumable", "run is resuming already with other resources: they can only change before it is resumed")
				return
			}
			view["resize"] = run.pendingResize
		}
		if targetPool != "" {
			view["placement"] = run.pendingPlacement
		}
		s.mu.Unlock()
		writeJSON(w, 202, view)
		return
	case lux.Terminal(run.State):
		s.mu.Unlock()
		writeErr(w, 409, "not_resumable", "run is "+run.State)
		return
	default:
		s.mu.Unlock()
		writeErr(w, 409, "not_resumable", "run is "+run.State+": stop it first")
		return
	}
	// As lux's resumeRun: a supplied name the spec lacks is declared
	// (ResumeSecrets), then every secret the Run has, those included, must
	// come with a non-empty value (requireSecrets), since lux kept none. A
	// dry run checks only the names sent.
	var adding []lux.Repository
	if in.Git != nil {
		rawRepos, _ := json.Marshal(in.Git.Repositories)
		_ = json.Unmarshal(rawRepos, &adding)
	}
	declares, msg := resumeDeclares(run.Spec, in.Secrets, adding)
	if msg != "" {
		s.mu.Unlock()
		writeErr(w, 422, "invalid_spec", msg)
		return
	}
	missing := missingSecrets(run.Spec, in.Secrets)
	for _, d := range declares {
		if !slices.ContainsFunc(in.Secrets, func(g lux.Secret) bool { return g.Name == d.Name && g.Value != "" }) {
			missing = append(missing, d.Name)
		}
	}
	if len(missing) > 0 && !in.ValidateOnly {
		s.mu.Unlock()
		writeErr(w, 422, "secrets_required", "secret values required: "+strings.Join(missing, ", "))
		return
	}
	if msg := s.syncModeProblem(in.Sync); msg != "" {
		s.mu.Unlock()
		writeErr(w, 409, "sync_mode_unsupported", msg)
		return
	}
	if problem != "" {
		s.mu.Unlock()
		writeErr(w, 422, "invalid_spec", problem)
		return
	}
	var moved *lux.ResumePlacement
	if targetPool != "" {
		var code, msg string
		moved, code, msg = s.checkPool(run, targetPool, in.Resources, requested)
		if code != "" {
			s.mu.Unlock()
			writeErr(w, 422, code, msg)
			return
		}
	}
	if in.ValidateOnly {
		// Every check passed; nothing changes. The resize it would apply is
		// worked out on the stored spec, which is then put back.
		answer := map[string]any{"valid": true}
		if live {
			answer["stateUnchecked"] = run.State
		}
		if in.Resources != nil && !s.NoResize {
			kept := run.Spec
			answer["resize"] = s.resize(run, *in.Resources, requested)
			run.Spec = kept
		}
		if moved != nil {
			answer["placement"] = moved
		}
		run.Calls = append(run.Calls, "validate")
		s.mu.Unlock()
		writeJSON(w, 200, answer)
		return
	}
	if in.Git != nil && len(in.Git.Repositories) > 0 {
		// Added to the Run's spec, as lux does, and cloned before it starts:
		// each reported with the resume's request id.
		var spec map[string]any
		_ = json.Unmarshal(run.Spec, &spec)
		var added []lux.Repository
		raw, _ := json.Marshal(in.Git.Repositories)
		_ = json.Unmarshal(raw, &added)
		msg := workloadCredential(run.Spec, added)
		if msg == "" {
			msg = addedRepoProblems(run.Spec, added)
		}
		if msg != "" {
			s.mu.Unlock()
			writeErr(w, 422, "invalid_spec", msg)
			return
		}
		git, _ := spec["git"].(map[string]any)
		if git == nil {
			git = map[string]any{}
			spec["git"] = git
		}
		repos, _ := git["repositories"].([]any)
		for i, repo := range in.Git.Repositories {
			name, _ := repo["name"].(string)
			ref, _ := repo["ref"].(string)
			url, _ := repo["url"].(string)
			base := head(s.repoPath(url), ref)
			cloneErr := "ref not found"
			if s.CloneError != nil {
				if e := s.CloneError(url); e != "" {
					base, cloneErr = "", e
				}
			}
			event := map[string]any{"requestId": in.RequestID, "repo": name, "status": "cloned", "commit": base}
			if base == "" {
				// Dropped from the Run, as lux drops a repository whose clone failed.
				event = map[string]any{"requestId": in.RequestID, "repo": name, "status": "failed", "error": cloneErr}
			} else {
				repos = append(repos, repo)
				s.luxEvent(run, "git.checkout", map[string]any{"repo": name, "ref": ref, "base": base})
			}
			s.luxEvent(run, "git.clone", event)
			// As lux's addRepositories: the credential stays declared for
			// every later resume, whether or not the clone succeeded.
			spec["secrets"] = keepCredential(spec["secrets"], added[i].Credential)
		}
		git["repositories"] = repos
		run.Spec, _ = json.Marshal(spec)
	}
	var rz *lux.Resize
	switch {
	case in.Resources == nil:
	case s.NoResize:
		// Before lux#51: a disk asked for is written as it is, larger or
		// smaller, with nothing said in the answer.
		if d := int64(in.Resources.Disk); d < 0 {
			s.mu.Unlock()
			writeErr(w, 422, "invalid_spec", "resources.disk must not be negative")
			return
		} else if d > 0 {
			cur := specResources(run.Spec)
			cur.Disk = d
			s.setResources(run, cur)
		}
	default:
		rz = s.resize(run, *in.Resources, requested)
	}
	run.pendingResize = rz
	run.pendingPlacement = moved
	if moved != nil {
		s.setPool(run, moved.PoolID)
	}
	run.ResumeResources = append(run.ResumeResources, raw.Resources)
	run.ResumePlacements = append(run.ResumePlacements, targetPool)
	run.Resumed++
	if len(declares) > 0 {
		// As lux's resumeRun: the names declared join the stored spec, so
		// every later resume must give them too.
		var spec map[string]any
		_ = json.Unmarshal(run.Spec, &spec)
		list, _ := spec["secrets"].([]any)
		for _, d := range declares {
			entry := map[string]any{"name": d.Name, "as": d.As}
			if d.Path != "" {
				entry["path"] = d.Path
			}
			list = append(list, entry)
		}
		spec["secrets"] = list
		run.Spec, _ = json.Marshal(spec)
	}
	run.secretValues = secretValues(run.Spec, in.Secrets)
	run.ResumeSecrets = append(run.ResumeSecrets, in.Secrets)
	run.ResumeSecretsRaw = append(run.ResumeSecretsRaw, raw.Secrets)
	run.ResumeSyncs = append(run.ResumeSyncs, in.Sync)
	run.pendingSync = in.Sync
	run.Calls = append(run.Calls, "resume")
	// As lux's resumeRun: the answer carries the Run's current epoch, the
	// stopped one; the new one is set when the placement is assigned
	// (placing).
	run.assigning = run.Epoch + 1
	run.starts++
	accepted := time.Now()
	run.acceptedAt = &accepted
	resumeInput := ""
	if in.Input != nil {
		resumeInput = in.Input.Text
	}
	run.ResumeInputs = append(run.ResumeInputs, resumeInput)
	if in.Input != nil {
		// Delivered once the agent is back, as lux does: it is the input the
		// resumed agent was waiting for.
		run.queued = append(run.queued, queuedInput{text: in.Input.Text, requestID: "resume"})
	}
	s.setState(run, "resuming")
	var spec map[string]any
	_ = json.Unmarshal(run.Spec, &spec)
	epoch, start := run.assigning, run.starts
	view := s.view(run)
	if rz != nil {
		view["resize"] = rz
	}
	if moved != nil {
		view["placement"] = moved
	}
	s.mu.Unlock()
	s.goBG(func() { s.play(run, epoch, start, spec, true) })
	writeJSON(w, 202, view)
}

// output streams a Run's records and events as lux does: from a cursor,
// following until the Run stops.
func (s *Server) output(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	var sinceEpoch int
	var sinceSeq int64
	if c := r.URL.Query().Get("since"); c != "" {
		fmt.Sscanf(c, "%d.%d", &sinceEpoch, &sinceSeq)
	}
	var afterEvent int64
	fmt.Sscan(r.URL.Query().Get("afterEvent"), &afterEvent)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	send := func(kind string, v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	done := make(chan struct{})
	handlerDone := make(chan struct{})
	defer close(handlerDone)
	if !s.goBG(func() {
		select {
		case <-r.Context().Done():
		case <-s.closed:
		case <-handlerDone:
			return
		}
		s.mu.Lock()
		close(done)
		run.cond.Broadcast()
		s.mu.Unlock()
	}) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sentRec := 0
	for {
		select {
		case <-done:
			return
		case <-s.closed:
			return
		default:
		}
		if run.Forgotten {
			return
		}
		// Records first, then lifecycle events, as lux relays them: its
		// lifecycle events are flushed on a timer and trail the agent's own
		// records. A client that assumes the other order is wrong on lux.
		for ; sentRec < len(run.records); sentRec++ {
			rec := run.records[sentRec]
			if rec.Epoch < sinceEpoch || rec.Epoch == sinceEpoch && rec.Seq <= sinceSeq {
				continue
			}
			cursor := fmt.Sprintf("%d.%d", rec.Epoch, rec.Seq)
			frame := map[string]any{"cursor": cursor, "epoch": rec.Epoch, "seq": rec.Seq, "ch": "event", "event": rec.Event}
			if rec.Event == nil {
				frame = map[string]any{"cursor": cursor, "epoch": rec.Epoch, "seq": rec.Seq, "ch": rec.Ch, "data": rec.Data}
			}
			if !send("record", frame) {
				return
			}
		}
		for i := 0; i < len(run.events); i++ {
			e := run.events[i]
			if e.ID <= afterEvent {
				continue
			}
			afterEvent = e.ID
			if hook := s.beforeEvent; hook != nil {
				s.mu.Unlock()
				hook(run.ID, e.ID, e.Type)
				s.mu.Lock()
			}
			if !send("lux", map[string]any{"id": e.ID, "epoch": e.Epoch, "type": e.Type, "data": e.Data}) {
				return
			}
		}
		if lux.Terminal(run.State) {
			send("end", map[string]any{"cursor": "", "state": run.State, "afterEvent": afterEvent})
			return
		}
		// s.mu is released around the BeforeEvent hook, so done may have
		// closed, and its Broadcast been missed, since the check at the top
		// of the loop; Wait would then never return.
		select {
		case <-done:
			return
		case <-s.closed:
			return
		default:
		}
		run.cond.Wait()
	}
}

// eventsPage is how many events lux's GET /v1/runs/{id}/events returns at
// most.
const eventsPage = 1000

// events is GET /v1/runs/{id}/events: the Run's lifecycle events after an
// id, in id order, a page at a time, as lux lists them.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	run := s.find(w, r)
	if run == nil {
		return
	}
	var after int64
	fmt.Sscan(r.URL.Query().Get("after"), &after)
	s.mu.Lock()
	var out []event
	for _, e := range run.events {
		if e.ID > after && len(out) < eventsPage {
			out = append(out, e)
		}
	}
	pages := s.eventPages
	s.mu.Unlock()
	if pages != nil {
		ids := make([]int64, len(out))
		for i, e := range out {
			ids[i] = e.ID
		}
		n := pages(run.ID, after, ids)
		if n < 0 {
			writeErr(w, 503, "unavailable", "events unavailable")
			return
		}
		out = out[:min(n, len(out))]
	}
	list := make([]map[string]any, 0, len(out))
	for _, e := range out {
		list = append(list, map[string]any{"id": e.ID, "epoch": e.Epoch, "type": e.Type, "data": e.Data, "time": e.Time})
	}
	writeJSON(w, 200, map[string]any{"events": list})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
