package phases

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// OpenCode 2.x child sessions. OpenCode 2 has no event bus for lux to
// follow, so there are no opencode.* records (translate_opencode.go is
// 1.x's); it says a subagent's session over ACP itself, and lux v0.1.65
// relays each notification unchanged as an acp.opencode/session/child_update
// event (lux docs/agent-protocols.md "OpenCode 2.x"; OpenCode
// packages/cli/src/acp/child.ts):
//
//	{rootSessionId, childSessionId, parentSessionId, depth, title,
//	 type: "status", status: created|running|completed|failed|interrupted, error?: {type, message}}
//	{…the same ids…, type: "update", update: <the child's ACP session/update>}
//
// In an update a tool call's toolCallId is "<childSessionId>:<id>" and its
// title "<child title>: <title>"; both are cut back to the child's own. A
// child's text streams as agent_message_chunk under a messageId with no
// end: it is kept per child and recorded when the next message, tool call
// or status comes. Its model, cost and tokens are never said, and are left
// out rather than guessed.
//
// Which parent call started a child is said only by that call's
// completion: rawOutput.metadata.sessionID (OpenCode core
// tool/plugin/subagent.ts). The child's created status comes just before
// it and is held until then; parallel subagents are told apart by that
// session id. Subagents always run in the background on 2.x: the parent's
// call completes at once, and the child ends on its own status, not with
// the call (parentCallEnded). A child that ended and runs again is a new
// round of it, a child of its own (oc2Round): while an open subagent call
// (the Run's or a child's) names its session in its input (sessionID),
// taken up again by that call, held until the call's completion binds it;
// otherwise woken by its own background work's end (subagent-completion.ts),
// carried on at once under the call that started it. A child's permission ask is
// an ordinary session/request_permission of the Run's session, which lux
// answers itself and records as acp.permission, the child named in
// toolCall._meta["opencode/child-session"].

// oc2State is what the translator keeps of OpenCode 2 between batches, in
// harness_state.
type oc2State struct {
	// The Run's own open calls' tool names, by call id, from their
	// announcements: OpenCode 2 names a tool (ACP's name) only there.
	OC2Names map[string]string `json:"oc2Names,omitempty"`
	// The session each of the Run's open subagent calls takes up again,
	// by call id, from its input (rawInput.sessionID, said in its
	// in_progress): a call naming none starts a new child. Kept and
	// cleared as OC2Names is; a child's own are its Reuses.
	OC2Reuses map[string]string `json:"oc2Reuses,omitempty"`
	// Each OpenCode child session's current round, by session id: the id
	// of the child recorded for it (the session id, or a later round's).
	OC2Live map[string]string `json:"oc2Live,omitempty"`
	// lux's idle, held while a child runs or the Run's session, woken by
	// one that ended, may still be working (oc2Settle); and when the agent
	// last did anything while it is held, on the syncer's clock.
	OC2Idle      bool      `json:"oc2Idle,omitempty"`
	OC2QuietFrom time.Time `json:"oc2QuietFrom,omitzero"`
	// A child ended since the turn's start: the loop OpenCode wakes the
	// Run's session for may be still to come.
	OC2Owed bool `json:"oc2Owed,omitempty"`
}

// oc2ChildUpdate is one acp.opencode/session/child_update.
type oc2ChildUpdate struct {
	RootSessionID   string `json:"rootSessionId"`
	ChildSessionID  string `json:"childSessionId"`
	ParentSessionID string `json:"parentSessionId"`
	Title           string `json:"title"`
	Type            string `json:"type"`
	Status          string `json:"status"`
	Error           *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
	Update map[string]any `json:"update"`
}

// oc2InputLimit is how much of a child's tool input is kept: what lux
// keeps of a 1.x part's (300 bytes of its JSON), so a 2.x child's call
// reads as a 1.x one did.
const oc2InputLimit = 300

// oc2HeldLimit bounds the updates kept of a child whose call is not known
// yet; OpenCode says the call a moment after the child's creation.
const oc2HeldLimit = 64

// oc2HeldBytes bounds them by size too: a child's update (a long output)
// can be large, and they are kept in harness_state until played.
const oc2HeldBytes = 256 << 10

// oc2MessageLimit bounds the text kept per child while its message streams.
const oc2MessageLimit = 2 * childTextLimit

// oc2Child is the current round of the OpenCode session id, nil for none.
func (t *translator) oc2Child(session string) *childState {
	if id, ok := t.OC2Live[session]; ok {
		return t.child(id)
	}
	return nil
}

// oc2Known is the current round of session, made when first heard of.
func (t *translator) oc2Known(session string) *childState {
	if c := t.oc2Child(session); c != nil {
		return c
	}
	if t.OC2Live == nil {
		t.OC2Live = map[string]string{}
	}
	t.OC2Live[session] = session
	return t.addChild(&childState{ID: session, Session: session, Kind: childTask, V2: true})
}

// oc2Round starts a new round of a child that ended: a child of its own,
// under the call that took it up again, its parent and title kept.
func (t *translator) oc2Round(was *childState) *childState {
	n := 2
	for t.child(fmt.Sprintf("%s~%d", was.Session, n)) != nil {
		n++
	}
	c := t.addChild(&childState{ID: fmt.Sprintf("%s~%d", was.Session, n), Session: was.Session, Kind: childTask, V2: true,
		Title: was.Title, AgentType: was.AgentType, ParentChildID: was.ParentChildID})
	t.OC2Live[was.Session] = c.ID
	return c
}

// opencode2Event translates one acp.opencode/session/child_update.
func (t *translator) opencode2Event(ctx context.Context, tx pgx.Tx, s *Syncer, raw []byte) error {
	var e oc2ChildUpdate
	if json.Unmarshal(raw, &e) != nil || e.ChildSessionID == "" {
		return nil
	}
	t.oc2ChildActive(s)
	c := t.oc2Known(e.ChildSessionID)
	woken := false
	if c.Ended && e.Type == "status" && e.Status == "running" {
		was := c
		c = t.oc2Round(c)
		if !t.oc2Reused(was.Session) {
			// Woken by its own background work's end (OpenCode's
			// subagent-completion.ts), with no open call naming its
			// session: it carries on under the call that started it,
			// whatever other subagent calls are open. A call whose
			// in_progress has not come yet names no session, and cannot
			// be the one taking it up: OpenCode runs a reused session
			// (subagent.ts, input.sessionID) only once the call's input
			// is known, which ACP says in that in_progress first.
			c.CallID, c.Created, woken = was.CallID, true, true
		}
		// Otherwise taken up again by a later subagent call naming it: a
		// new round, held until that call's completion binds it.
	}
	c.Title = cmp.Or(c.Title, e.Title)
	if c.ParentChildID == "" && e.ParentSessionID != "" && e.ParentSessionID != e.RootSessionID {
		if p := t.oc2Child(e.ParentSessionID); p != nil {
			c.ParentChildID = p.ID
		}
	}
	if woken {
		if err := t.startChild(ctx, tx, s, c); err != nil {
			return err
		}
	}
	if e.Type == "status" {
		return t.oc2Status(ctx, tx, s, c, e)
	}
	if !c.Started && !c.Ended {
		// Its call is not known yet: played once it is (oc2Bind).
		// Past the bounds the later ones are dropped, and counted.
		held := 0
		for _, h := range c.Held {
			held += len(h)
		}
		if len(c.Held) < oc2HeldLimit && held+len(raw) <= oc2HeldBytes {
			c.Held = append(c.Held, json.RawMessage(raw))
		} else {
			c.HeldDropped++
		}
		return nil
	}
	u := e.Update
	str := func(k string) string { v, _ := u[k].(string); return v }
	switch kind := str("sessionUpdate"); kind {
	case "agent_message_chunk":
		content, _ := u["content"].(map[string]any)
		text, _ := content["text"].(string)
		if content["type"] != "text" || text == "" {
			return nil
		}
		if id := str("messageId"); id != c.MsgID {
			if err := t.oc2Flush(ctx, tx, s, c); err != nil {
				return err
			}
			c.MsgID = id
		}
		if len(c.Msg)+len(text) > oc2MessageLimit {
			text, c.MsgCut = cutRunes(text[:max(0, min(len(text), oc2MessageLimit-len(c.Msg)))], false), true
		}
		c.Msg += text
		t.touchChild(c, "step", nil)
		return nil
	case "tool_call", "tool_call_update":
		if err := t.oc2Flush(ctx, tx, s, c); err != nil {
			return err
		}
		return t.oc2Tool(ctx, tx, s, c, u)
	}
	return nil
}

// oc2Status is a child's status: created and running hold it until its
// call is known; its end ends it.
func (t *translator) oc2Status(ctx context.Context, tx pgx.Tx, s *Syncer, c *childState, e oc2ChildUpdate) error {
	switch e.Status {
	case "created", "running":
		// OpenCode says it runs: only now does it hold the turn. A round
		// a call bound that OpenCode never says runs (a session of the
		// process before a resume, which the new one does not relay)
		// holds nothing.
		c.Created = true
		if c.Started {
			if !c.Ended && c.ParentChildID == "" {
				t.openCalls[c.ID] = true
			}
			t.touchChild(c, e.Status, nil)
		}
		return nil
	case "completed", "failed", "interrupted":
		if err := t.oc2Flush(ctx, tx, s, c); err != nil {
			return err
		}
		summary := ""
		if e.Error != nil {
			summary = e.Error.Message
		}
		if !c.Started {
			// Never tied to a call (its subagent call failed): nothing
			// was recorded of it, and nothing is now.
			c.Ended, c.Held = true, nil
			return nil
		}
		return t.endChild(ctx, tx, s, c, e.Status, summary, nil, 0)
	}
	return nil
}

// oc2Flush records the message a child has been streaming, if any.
func (t *translator) oc2Flush(ctx context.Context, tx pgx.Tx, s *Syncer, c *childState) error {
	text, cut := c.Msg, c.MsgCut
	c.Msg, c.MsgCut = "", false
	if strings.TrimSpace(text) == "" || !c.Started {
		return nil
	}
	return t.childMessage(ctx, tx, s, c, text, 0, nil, cut)
}

// oc2Tool is a child's tool call update, its id and title the child's own.
func (t *translator) oc2Tool(ctx context.Context, tx pgx.Tx, s *Syncer, c *childState, u map[string]any) error {
	str := func(k string) string { v, _ := u[k].(string); return v }
	callID := strings.TrimPrefix(str("toolCallId"), c.Session+":")
	title := str("title")
	if c.Title != "" {
		title = strings.TrimPrefix(title, c.Title+": ")
	}
	own := map[string]any{}
	for k, v := range u {
		own[k] = v
	}
	own["title"] = title
	name := toolName(own)
	if announced := c.Names[callID]; announced != "" {
		name = announced
	}
	switch str("status") {
	case "pending":
		if n := oc2ToolName(str("name")); n != "" {
			if c.Names == nil {
				c.Names = map[string]string{}
			}
			c.Names[callID] = n
		}
		t.touchChild(c, name+" pending", nil)
		return nil
	case "in_progress":
		called := map[string]any{"tool": name, "callId": callID, "title": title}
		oc2Input(called, u["rawInput"])
		if name == "task" {
			oc2Reuse(&c.Reuses, callID, u["rawInput"])
		}
		return t.callStarted(ctx, tx, s, c, called)
	case "completed", "failed":
		if _, open := c.Calls[callID]; !open {
			called := map[string]any{"tool": name, "callId": callID, "title": title}
			oc2Input(called, u["rawInput"])
			if err := t.callStarted(ctx, tx, s, c, called); err != nil {
				return err
			}
		}
		st := "completed"
		if str("status") == "failed" {
			st = "error"
		}
		payload := map[string]any{"tool": name, "callId": callID, "status": st, "title": title}
		for k, v := range toolResult(u) {
			payload[k] = v
		}
		if raw, _ := u["rawOutput"].(map[string]any); payload["output"] == nil {
			if msg, _ := raw["error"].(string); msg != "" {
				payload["output"] = capOutput(msg)
			}
		}
		delete(c.Names, callID)
		delete(c.Reuses, callID)
		// A subagent the child started (depth 2): its call says which.
		if err := t.oc2Bind(ctx, tx, s, u, callID, c); err != nil {
			return err
		}
		return t.callEnded(ctx, tx, s, c, payload)
	}
	return nil
}

// oc2Input sets a child call's input as a 1.x part's was kept: the
// object, or past oc2InputLimit bytes of JSON its start, cut, as a string.
func oc2Input(payload map[string]any, in any) {
	m, _ := in.(map[string]any)
	if len(m) == 0 {
		return
	}
	b, _ := json.Marshal(m)
	if len(b) <= oc2InputLimit {
		payload["input"] = m
		return
	}
	n := oc2InputLimit
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	payload["input"], payload["truncated"] = string(b[:n]), true
}

// oc2Bind ties the child a subagent call started to that call, from the
// call's completion (rawOutput.metadata.sessionID): the Run's own call
// (parent nil) or a child's. The child starts here; a child taken up again
// under another call starts a new round.
func (t *translator) oc2Bind(ctx context.Context, tx pgx.Tx, s *Syncer, u map[string]any, callID string, parent *childState) error {
	raw, _ := u["rawOutput"].(map[string]any)
	meta, _ := raw["metadata"].(map[string]any)
	session, _ := meta["sessionID"].(string)
	if session == "" || callID == "" {
		return nil
	}
	c := t.oc2Known(session)
	if c.CallID != "" && c.CallID != callID {
		if !c.Ended {
			return nil // a follow-up joined its running round
		}
		c = t.oc2Round(c)
	}
	c.CallID = callID
	if parent != nil {
		c.ParentChildID = parent.ID
	}
	if c.AgentType == "" || c.Title == "" {
		if parent == nil {
			t.opencodeTaskInput(ctx, tx, c)
		}
	}
	if c.Ended || c.Started {
		return nil
	}
	if err := t.startChild(ctx, tx, s, c); err != nil {
		return err
	}
	// What it did before its call was known.
	held := c.Held
	c.Held = nil
	for _, raw := range held {
		if err := t.opencode2Event(ctx, tx, s, raw); err != nil {
			return err
		}
	}
	return nil
}

// oc2Permission records an acp.permission lux answered for a child of
// OpenCode 2: agent.child.waiting, answered, holding nothing.
func (t *translator) oc2Permission(ctx context.Context, tx pgx.Tx, s *Syncer, raw []byte) error {
	var p struct {
		Request struct {
			ToolCall struct {
				ToolCallID string         `json:"toolCallId"`
				Name       string         `json:"name"`
				Kind       string         `json:"kind"`
				Title      string         `json:"title"`
				RawInput   map[string]any `json:"rawInput"`
				Meta       map[string]struct {
					ID string `json:"id"`
				} `json:"_meta"`
			} `json:"toolCall"`
		} `json:"request"`
		Selected string `json:"selected"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	tc := p.Request.ToolCall
	c := t.oc2Child(tc.Meta["opencode/child-session"].ID)
	if c == nil || !c.Started {
		return nil
	}
	callID := strings.TrimPrefix(tc.ToolCallID, c.Session+":")
	title := strings.TrimPrefix(tc.Title, c.Title+": ")
	permission := oc2ToolName(tc.Name)
	if permission == "" {
		permission = cmp.Or(tc.Kind, "tool")
	}
	var patterns []string
	if cmd, _ := tc.RawInput["command"].(string); cmd != "" {
		patterns = []string{cmd}
	} else if title != "" {
		patterns = []string{title}
	}
	answered := "none"
	if p.Selected == "once" || p.Selected == "always" {
		answered = "allow"
	} else if p.Selected != "" {
		answered = p.Selected
	}
	return t.childWaiting(ctx, tx, s, c, callID, permission, patterns, answered)
}

// oc2Open says an OpenCode 2 child is still running: one OpenCode said
// was created or runs that has not ended. One no call has said is its own
// counts only while a subagent call is open that may yet say so: created
// and then its call failed (subagent.ts: sessions.prompt refused), it is
// never said to end.
func (t *translator) oc2Open() bool {
	var taskOpen *bool
	for _, c := range t.Children {
		if !c.V2 || c.Ended || !c.Created {
			continue
		}
		if c.Started || c.CallID != "" {
			return true
		}
		if taskOpen == nil {
			open := t.oc2TaskCallOpen()
			taskOpen = &open
		}
		if *taskOpen {
			return true
		}
	}
	return false
}

// oc2Reused says an open subagent call, the Run's own or a running
// child's, names session in its input: it takes that session up again.
func (t *translator) oc2Reused(session string) bool {
	for id, s := range t.OC2Reuses {
		if s == session && t.openCalls[id] {
			return true
		}
	}
	for _, c := range t.Children {
		if !c.V2 || c.Ended {
			continue
		}
		for _, s := range c.Reuses {
			if s == session {
				return true
			}
		}
	}
	return false
}

// oc2Reuse keeps (or with an empty session, forgets) the session an open
// subagent call names in its input, in reuses by call id.
func oc2Reuse(reuses *map[string]string, callID string, in any) {
	m, _ := in.(map[string]any)
	session, _ := m["sessionID"].(string)
	if session == "" || callID == "" {
		return
	}
	if *reuses == nil {
		*reuses = map[string]string{}
	}
	(*reuses)[callID] = session
}

// oc2TaskCallOpen says a subagent call is open, the Run's own or a
// child's: its completion may still name a child. A child created and not
// yet bound may be any open call's (a new session is named by none's
// input), so it holds while one is (oc2Open).
func (t *translator) oc2TaskCallOpen() bool {
	for id := range t.openCalls {
		if t.seenCalls[id] == "task" || t.OC2Names[id] == "task" {
			return true
		}
	}
	for _, c := range t.Children {
		if !c.V2 || c.Ended {
			continue
		}
		for _, name := range c.Calls {
			if name == "task" {
				return true
			}
		}
		for _, name := range c.Names {
			if name == "task" {
				return true
			}
		}
	}
	return false
}

// oc2ChildUpdateMethod is the notification OpenCode 2 says a child's
// session in, as lux relays it: acp.<method>.
const oc2ChildUpdateMethod = "opencode/session/child_update"

// oc2SettleQuiet is how long the Run's agent must have done nothing, with
// no child running, before an idle held for OpenCode 2's children ends
// its turn. A child that ends after the Run's turn wakes the Run's session
// itself: its loop (the child's result read, the agent's answer) streams as
// ordinary acp.* updates with no busy before it and no turn end or idle
// after it, so nothing says when it is over but its quiet. In 2.6.4 that
// loop's first update comes within a second or two of the child's end; a
// minute covers a slow model's first token, and holds a turn that ends
// with no such loop no longer than that.
const oc2SettleQuiet = time.Minute

// oc2Hold says lux's idle is held for OpenCode 2's children: one of them
// is running, or one ended since the turn's start (the loop it wakes may
// still come). Its quiet starts now.
func (t *translator) oc2Hold(s *Syncer) bool {
	if !t.oc2Open() && !t.OC2Owed {
		t.OC2Idle = false
		return false
	}
	t.OC2Idle, t.OC2QuietFrom = true, s.clock()
	return true
}

// oc2Woke is the Run's own session doing something: while its idle is
// held, its quiet starts again. Whether the loop a child's end wakes has
// come is not told from it (a child that ended mid-turn may still wake the
// Run after the turn): only the quiet after the idle settles it.
func (t *translator) oc2Woke(s *Syncer) {
	if t.OC2Idle {
		t.OC2QuietFrom = s.clock()
	}
}

// oc2Busy is a new turn: whatever was held for is its now.
func (t *translator) oc2Busy() {
	t.OC2Idle, t.OC2Owed, t.OC2QuietFrom = false, false, time.Time{}
}

// oc2ChildActive is a child doing something: the Run's quiet starts again.
func (t *translator) oc2ChildActive(s *Syncer) {
	if t.OC2Idle {
		t.OC2QuietFrom = s.clock()
	}
}

// oc2SettleDue is how long until a held idle may end its turn (oc2Settle),
// and false when none is held.
// While something blocks it (oc2Blocked) none is due: what unblocks it
// comes as a frame, and the timer is armed again after that batch.
func (t *translator) oc2SettleDue(now time.Time) (time.Duration, bool) {
	if !t.OC2Idle || t.oc2Blocked() {
		return 0, false
	}
	return max(0, t.OC2QuietFrom.Add(oc2SettleQuiet).Sub(now)), true
}

// oc2Blocked says a held idle may not end its turn however quiet: a child
// runs, or a call of the Run's own is open.
func (t *translator) oc2Blocked() bool {
	if t.oc2Open() {
		return true
	}
	for id := range t.openCalls {
		if c := t.child(id); c == nil || !c.V2 {
			return true
		}
	}
	return false
}

// oc2Settle ends the turn whose idle was held for OpenCode 2's children,
// once none runs, none of the Run's own calls is open, and the agent has
// been quiet for oc2SettleQuiet: the idle lux reported then, now.
func (t *translator) oc2Settle(ctx context.Context, tx pgx.Tx, s *Syncer) error {
	if !t.OC2Idle || t.oc2Blocked() || s.clock().Sub(t.OC2QuietFrom) < oc2SettleQuiet {
		return nil
	}
	t.OC2Idle, t.OC2Owed, t.OC2QuietFrom = false, false, time.Time{}
	return t.idle(ctx, tx, s)
}

// oc2KeepOpen keeps each running OpenCode 2 child among the Run's open
// calls, under its own id: its parent's call ended when it started, and
// the child is what the agent is waiting on — a long command in it is not
// the agent gone quiet (quiet), and its line in runs.children (by the same
// id, busyCalls) dates its progress for the stall detector (callSince).
//
// Its line is kept as it was, with its last activity's time (or what the
// batch touched of it before, prev): one is written only where it has none.
func (t *translator) oc2KeepOpen(prev map[string]childFact) {
	for id, c := range t.Children {
		if c.V2 && c.Started && c.Created && !c.Ended && c.ParentChildID == "" {
			t.openCalls[id] = true
			if f, ok := prev[id]; ok {
				t.facts.touch(id, f)
			} else if _, touched := t.facts.touched[id]; !touched {
				t.facts.keep(id, childFact{ChildID: c.ID, Kind: c.Kind, Title: c.Title, LastEvent: "running"})
			}
		}
	}
}

// oc2ProcessStarted is a new agent process (a resume): OpenCode 2's
// children ran in the one that is gone, and end interrupted; nothing is
// held for them any more.
func (t *translator) oc2ProcessStarted(ctx context.Context, tx pgx.Tx, s *Syncer) error {
	for _, id := range slices.Sorted(maps.Keys(t.Children)) {
		c := t.Children[id]
		if !c.V2 || c.Ended {
			continue
		}
		if !c.Started {
			c.Ended, c.Held = true, nil
			continue
		}
		// What it was saying when the process went is kept.
		if err := t.oc2Flush(ctx, tx, s, c); err != nil {
			return err
		}
		if err := t.endChild(ctx, tx, s, c, "interrupted", "", nil, 0); err != nil {
			return err
		}
	}
	t.OC2Idle, t.OC2Owed, t.OC2QuietFrom = false, false, time.Time{}
	return nil
}
