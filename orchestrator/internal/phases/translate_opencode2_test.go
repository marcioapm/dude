package phases

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakelux"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// OpenCode 2 names a tool canonically (ACP's name) on its announcement:
// shell and subagent are recorded under 1.x's names, bash and task; any
// other name is kept; 2.x's subagent input (agent) reads as 1.x's task
// (subagent_type).
func TestOpenCode2ToolNamesAreOpenCode1s(t *testing.T) {
	for _, tc := range []struct {
		u    map[string]any
		want string
	}{
		{map[string]any{"name": "shell", "title": "shell", "kind": "execute"}, "bash"},
		{map[string]any{"name": "subagent", "title": "subagent", "kind": "think"}, "task"},
		{map[string]any{"name": "websearch", "title": "Search the web", "kind": "fetch"}, "websearch"},
		{map[string]any{"name": "read", "title": "a.go", "kind": "read"}, "read"},
		{map[string]any{"kind": "think", "title": "Echo check", "rawInput": map[string]any{"agent": "general", "description": "Echo check"}}, "task"},
	} {
		if got := toolName(tc.u); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.u, got, tc.want)
		}
	}
}

// A real OpenCode 2.6.4 shell call: its announcement names it (shell), its
// updates do not (the command as title, kind execute); recorded as bash
// from start to end, across a restart between them.
func TestAnOpenCode2ShellCallIsBashThroughout(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(map[string]any{"type": "acp.tool_call", "data": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "toolu_1",
		"name": "shell", "title": "shell", "kind": "execute", "status": "pending", "rawInput": map[string]any{}}})
	w.restart()
	w.feed(map[string]any{"type": "acp.tool_call_update", "data": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "toolu_1",
		"status": "in_progress", "kind": "execute", "title": "echo one", "rawInput": map[string]any{"command": "echo one", "cwd": "/w"}}},
		map[string]any{"type": "acp.tool_call_update", "data": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "toolu_1",
			"status": "completed", "content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "one\n"}}},
			"rawOutput": map[string]any{"metadata": map[string]any{"status": "completed", "truncated": false, "exit": float64(0)}}}})
	events := w.events()
	called, done := ofType(events, evToolCalled), ofType(events, evToolCompleted)
	if len(called) != 1 || called[0].Payload["tool"] != "bash" {
		t.Fatalf("called %v", called)
	}
	if len(done) != 1 || done[0].Payload["tool"] != "bash" || done[0].Payload["exitCode"] != float64(0) {
		t.Fatalf("completed %v", done)
	}
}

// oc2 builders: the records lux v0.1.65 relays for OpenCode 2.6.4, in the
// shapes of testdata/opencode2-child.jsonl.
const oc2Root = "ses_root"

func oc2Status(child, parent, title, status string) map[string]any {
	return map[string]any{"type": "acp.opencode/session/child_update", "data": map[string]any{"rootSessionId": oc2Root,
		"childSessionId": child, "parentSessionId": parent, "depth": 1, "title": title, "type": "status", "status": status}}
}

func oc2Update(child, parent, title string, u map[string]any) map[string]any {
	u["_meta"] = map[string]any{"opencode/child-session": map[string]any{"id": child, "parentID": parent, "depth": 1, "title": title}}
	return map[string]any{"type": "acp.opencode/session/child_update", "data": map[string]any{"rootSessionId": oc2Root,
		"childSessionId": child, "parentSessionId": parent, "depth": 1, "title": title, "type": "update", "update": u}}
}

// oc2Shell is a child's shell call, announced, run and completed with out.
func oc2Shell(child, parent, title, id, command, out string) []map[string]any {
	cid := child + ":" + id
	return []map[string]any{
		oc2Update(child, parent, title, map[string]any{"sessionUpdate": "tool_call", "toolCallId": cid, "name": "shell",
			"title": title + ": shell", "kind": "execute", "status": "pending", "rawInput": map[string]any{"cwd": "/workspace"}}),
		oc2Update(child, parent, title, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": cid, "status": "in_progress",
			"kind": "execute", "title": title + ": " + command, "rawInput": map[string]any{"command": command, "cwd": "/workspace"}}),
		oc2Update(child, parent, title, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": cid, "status": "completed",
			"content":   []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": out}}},
			"rawOutput": map[string]any{"metadata": map[string]any{"status": "completed", "truncated": false, "exit": float64(0)}}}),
	}
}

func oc2Say(child, parent, title, msg, text string) map[string]any {
	return oc2Update(child, parent, title, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": msg,
		"content": map[string]any{"type": "text", "text": text}})
}

// oc2Subagent is the Run's (or with from a child's) subagent call up to its
// completion naming the child session, the child's created status between.
func oc2Subagent(call, child, title, agent string, extra map[string]any) []map[string]any {
	in := map[string]any{"agent": agent, "description": title, "prompt": "do " + title}
	for k, v := range extra {
		in[k] = v
	}
	return []map[string]any{
		{"type": "acp.tool_call", "data": map[string]any{"sessionUpdate": "tool_call", "toolCallId": call, "name": "subagent",
			"title": "subagent", "kind": "think", "status": "pending", "rawInput": map[string]any{}}},
		{"type": "acp.tool_call_update", "data": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call,
			"status": "in_progress", "kind": "think", "title": "subagent", "rawInput": in}},
		oc2Status(child, oc2Root, title, "created"),
		{"type": "acp.tool_call_update", "data": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call, "status": "completed",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text",
				"text": "The subagent is working in the background (sessionID: " + child + ")."}}},
			"rawOutput": map[string]any{"metadata": map[string]any{"sessionID": child, "status": "running", "truncated": false}}}},
		oc2Status(child, oc2Root, title, "running"),
	}
}

func oc2Records(groups ...[]map[string]any) []map[string]any {
	var out []map[string]any
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func oneRec(r map[string]any) []map[string]any { return []map[string]any{r} }

func activity(a string) map[string]any {
	return map[string]any{"type": "lux.activity", "data": map[string]any{"activity": a}}
}

func ownChunk(msg, text string) map[string]any {
	return map[string]any{"type": "acp.agent_message_chunk", "data": map[string]any{"sessionUpdate": "agent_message_chunk",
		"messageId": msg, "content": map[string]any{"type": "text", "text": text}}}
}

// turnDone says whether the Run's turn is recorded done.
func (w *harnessWorld) turnDone() bool {
	w.t.Helper()
	var done bool
	if err := w.owner.QueryRow(context.Background(), `SELECT turn_done_at IS NOT NULL FROM runs WHERE id = $1`, w.run.ID).Scan(&done); err != nil {
		w.t.Fatal(err)
	}
	return done
}

// openCalls is the Run's runs.open_tool_calls.
func (w *harnessWorld) openCalls() []string {
	w.t.Helper()
	var open []string
	if err := w.owner.QueryRow(context.Background(), `SELECT open_tool_calls FROM runs WHERE id = $1`, w.run.ID).Scan(&open); err != nil {
		w.t.Fatal(err)
	}
	return open
}

// fakeClock makes the syncer's clock now and returns a way to move it on.
func (w *harnessWorld) fakeClock() func(time.Duration) {
	now := time.Now()
	w.s.Now = func() time.Time { return now }
	return func(d time.Duration) { now = now.Add(d) }
}

// quiet is the follower's empty batch, as its settle timer runs it.
func (w *harnessWorld) quiet() {
	w.t.Helper()
	if err := w.s.applyBatch(context.Background(), w.tr, nil); err != nil {
		w.t.Fatal(err)
	}
}

const oc2RealParent, oc2RealChild, oc2RealCall = "ses_d6b838f4affes2cvJrOGm9P1Fy", "ses_d6b838a86ffeezb2di3SpmSwEU", "toolu_01WY64ZPXGDKoh9e5a2pfVRi"

// A real OpenCode 2.6.4 turn (testdata/opencode2-child.jsonl, as lux
// v0.1.65 records it): its subagent call is task, completed at once; the
// background child's shell call is bash, its id and title its own, with
// its output; its message is recorded; it ends on its own completed status
// after the Run's turn ended, and the turn is done only once the loop
// OpenCode woke the Run for has settled.
func TestARealOpenCode2SubagentIsRecordedAsTheParentCallsChild(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	mustExecH(t, w, `UPDATE runs SET agent_busy_at = NULL WHERE id = $1`)
	w.feed(recorded(t, "opencode2-child.jsonl")...)
	events := w.events()
	noChildCallAsTheParents(t, events)
	const shell = "toolu_01VyxRYjwWowvsVdiVPxqV9g"
	if got := ownCalls(events); !slices.Equal(got, []any{oc2RealCall}) {
		t.Errorf("the Run's own calls %v", got)
	}
	if p := ofType(events, evToolCalled)[0].Payload; p["tool"] != "task" {
		t.Errorf("parent call %v", p)
	}
	life := childLife(events)
	for _, e := range life {
		if e["type"] == evChildToolCompleted {
			e["output"] = strings.TrimSpace(e["output"].(string))
		}
	}
	sameLife(t, life, []map[string]any{
		{"type": evChildStarted, "childId": oc2RealChild, "callId": oc2RealCall, "kind": "task", "title": "Echo check", "agentType": "general"},
		{"type": evChildToolCalled, "childId": oc2RealChild, "callId": shell, "parentCallId": oc2RealCall, "tool": "bash",
			"input": map[string]any{"command": "echo child-ok", "cwd": "/workspace"}},
		{"type": evChildToolCompleted, "childId": oc2RealChild, "callId": shell, "parentCallId": oc2RealCall, "tool": "bash",
			"status": "completed", "output": "child-ok"},
		{"type": evChildMessage, "childId": oc2RealChild, "callId": oc2RealCall, "text": "child-ok"},
		{"type": evChildEnded, "childId": oc2RealChild, "callId": oc2RealCall, "status": "completed", "summary": "child-ok"},
	})
	if p := ofType(events, evChildToolCalled)[0].Payload; p["title"] != "echo child-ok" {
		t.Errorf("the child's call's title %v", p["title"])
	}
	if p := ofType(events, evChildToolCompleted)[0].Payload; p["exitCode"] != float64(0) {
		t.Errorf("the child's call's exit %v", p)
	}
	if p := ofType(events, evChildStarted)[0].Payload; p["model"] != nil || p["costUsd"] != nil {
		t.Errorf("a 2.x child's model or cost invented: %v", p)
	}
	// The woken loop's reply streams after the idle, and holds the turn.
	if w.turnDone() {
		t.Fatal("the turn is done while the loop OpenCode woke streams")
	}
	advance(oc2SettleQuiet - time.Second)
	w.quiet()
	if w.turnDone() {
		t.Fatal("the turn is done before its quiet")
	}
	advance(2 * time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatal("the turn is not done once the woken loop settled")
	}
	msgs := ofType(w.events(), evAgentMessage)
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Payload["text"].(string), `echoed back "child-ok"`) {
		t.Errorf("the woken loop's reply %v", msgs)
	}
}

// A background child that outlives the turn: lux's idle is held while it
// runs, across a restart; its calls keep the Run open and its activity is
// the agent's; its end and the loop it wakes (no busy) settle the turn
// only after the quiet; the 1.x path is not touched.
func TestAnOpenCode2BackgroundChildHoldsTheTurn(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	const kid, title = "ses_kid", "Long check"
	w.feed(oc2Records(oneRec(map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}}),
		oneRec(activity("busy")),
		oc2Subagent("call_1", kid, title, "general", nil),
		oneRec(ownChunk("m1", "Launched it.")),
		oneRec(map[string]any{"type": "acp.turn_end", "data": map[string]any{"stopReason": "end_turn"}}),
		oneRec(activity("idle")))...)
	if w.turnDone() {
		t.Fatal("the turn is done while its child runs")
	}
	if open := w.openCalls(); !slices.Equal(open, []string{kid}) {
		t.Errorf("open calls %v, want the child's", open)
	}
	advance(10 * oc2SettleQuiet)
	w.quiet()
	if w.turnDone() {
		t.Fatal("a running child's quiet ended the turn")
	}
	w.restart()
	w.feed(oc2Shell(kid, oc2Root, title, "t1", "sleep 1", "")...)
	if c := w.children()[kid]; c == nil || !strings.HasPrefix(c["lastEvent"].(string), "bash") {
		t.Errorf("the child's line %v", w.children())
	}
	w.feed(oc2Say(kid, oc2Root, title, "km1", "done"), oc2Status(kid, oc2Root, title, "completed"))
	if len(w.openCalls()) != 0 {
		t.Errorf("open calls after the child ended %v", w.openCalls())
	}
	advance(oc2SettleQuiet / 2)
	w.feed(ownChunk("m2", "The child said done."))
	advance(oc2SettleQuiet - time.Second)
	w.quiet()
	if w.turnDone() {
		t.Fatal("the turn is done before the woken loop's quiet")
	}
	advance(2 * time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatal("the turn is not done after its child and the woken loop")
	}
	events := w.events()
	if e := ofType(events, evChildEnded); len(e) != 1 || e[0].Payload["status"] != "completed" || e[0].Payload["summary"] != "done" {
		t.Errorf("ended %v", e)
	}
	if m := ofType(events, evAgentMessage); len(m) != 2 || m[1].Payload["text"] != "The child said done." {
		t.Errorf("woken loop's message %v", m)
	}
}

// Two subagents at once: each child is its own call's, told apart by the
// session id its call's completion names, whatever order they speak in;
// one interrupted ends as dude's interrupted; the turn waits for both.
func TestParallelOpenCode2SubagentsAreEachTheirOwnCallsChild(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	a, b := oc2Subagent("call_a", "ses_a", "Check A", "general", nil), oc2Subagent("call_b", "ses_b", "Check B", "explore", nil)
	// Both calls announced and running before either's child is known.
	w.feed(oc2Records(oneRec(activity("busy")), a[:2], b[:2], b[2:3], a[2:3], b[3:], a[3:],
		oc2Shell("ses_b", oc2Root, "Check B", "x", "ls b", "b\n"),
		oc2Shell("ses_a", oc2Root, "Check A", "x", "ls a", "a\n"),
		oneRec(activity("idle")),
		oneRec(oc2Status("ses_a", oc2Root, "Check A", "completed")))...)
	if w.turnDone() {
		t.Fatal("the turn is done while B runs")
	}
	w.feed(oc2Status("ses_b", oc2Root, "Check B", "interrupted"))
	advance(oc2SettleQuiet + time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatal("not done after both")
	}
	events := w.events()
	noChildCallAsTheParents(t, events)
	got := map[string]string{}
	for _, e := range ofType(events, evChildToolCalled) {
		got[e.Payload["childId"].(string)] = e.Payload["parentCallId"].(string) + " " + e.Payload["input"].(map[string]any)["command"].(string)
	}
	if got["ses_a"] != "call_a ls a" || got["ses_b"] != "call_b ls b" {
		t.Errorf("child calls %v", got)
	}
	ended := map[string]any{}
	for _, e := range ofType(events, evChildEnded) {
		ended[e.Payload["childId"].(string)] = e.Payload["status"]
	}
	if ended["ses_a"] != "completed" || ended["ses_b"] != "interrupted" {
		t.Errorf("ended %v", ended)
	}
	for _, e := range ofType(events, evChildStarted) {
		if (e.Payload["childId"] == "ses_b") != (e.Payload["agentType"] == "explore") {
			t.Errorf("started %v", e.Payload)
		}
	}
}

// A child taken up again by a later subagent call (its sessionID): a new
// round of it, a child of its own under that call, with no created.
func TestAReusedOpenCode2ChildIsANewRoundUnderItsCall(t *testing.T) {
	w := newHarnessWorld(t)
	first := oc2Subagent("call_1", "ses_kid", "Check", "general", nil)
	w.feed(oc2Records(first, oneRec(oc2Say("ses_kid", oc2Root, "Check", "k1", "one")),
		oneRec(oc2Status("ses_kid", oc2Root, "Check", "completed")))...)
	again := oc2Subagent("call_2", "ses_kid", "Check", "general", map[string]any{"sessionID": "ses_kid"})
	again = append(again[:2], again[3:]...) // no created for a reused child
	// running comes before the call's completion here: the order of a reuse.
	again[2], again[3] = again[3], again[2]
	w.feed(again...)
	// Said to run before its call bound it, the round holds once bound.
	if open := w.openCalls(); !slices.Equal(open, []string{"ses_kid~2"}) {
		t.Errorf("open %v", open)
	}
	w.feed(oc2Records(oc2Shell("ses_kid", oc2Root, "Check", "s2", "echo two", "two\n"),
		oneRec(oc2Say("ses_kid", oc2Root, "Check", "k2", "two")),
		oneRec(oc2Status("ses_kid", oc2Root, "Check", "completed")))...)
	events := w.events()
	var life []string
	for _, e := range events {
		if strings.HasPrefix(e.Type, "agent.child.") {
			call := e.Payload["callId"]
			if p, ok := e.Payload["parentCallId"]; ok {
				call = p
			}
			life = append(life, e.Type+" "+e.Payload["childId"].(string)+" "+call.(string))
		}
	}
	want := []string{
		evChildStarted + " ses_kid call_1", evChildMessage + " ses_kid call_1", evChildEnded + " ses_kid call_1",
		evChildStarted + " ses_kid~2 call_2", evChildToolCalled + " ses_kid~2 call_2", evChildToolCompleted + " ses_kid~2 call_2",
		evChildMessage + " ses_kid~2 call_2", evChildEnded + " ses_kid~2 call_2",
	}
	if !slices.Equal(life, want) {
		t.Errorf("life\n%v\nwant\n%v", strings.Join(life, "\n"), strings.Join(want, "\n"))
	}
}

// A child's own subagent (depth 2): nested under the child that started
// it, by its parentSessionId and its call's completion; its permission
// ask, answered by lux (acp.permission), is said and holds nothing.
func TestAnOpenCode2GrandchildNestsUnderItsChild(t *testing.T) {
	w := newHarnessWorld(t)
	const kid, grand = "ses_kid", "ses_grand"
	sub := kid + ":inner"
	w.feed(oc2Records(oc2Subagent("call_1", kid, "Outer", "general", nil),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call", "toolCallId": sub, "name": "subagent",
			"title": "Outer: subagent", "kind": "think", "status": "pending", "rawInput": map[string]any{}})),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": sub, "status": "in_progress",
			"kind": "think", "title": "Outer: subagent", "rawInput": map[string]any{"agent": "explore", "description": "Inner", "prompt": "x"}})),
		oneRec(oc2Status(grand, kid, "Inner", "created")),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": sub, "status": "completed",
			"rawOutput": map[string]any{"metadata": map[string]any{"sessionID": grand, "status": "running"}}})),
		oneRec(oc2Status(grand, kid, "Inner", "running")),
		oneRec(map[string]any{"type": "acp.permission", "data": map[string]any{"selected": "once", "request": map[string]any{
			"sessionId": oc2Root, "options": []any{}, "toolCall": map[string]any{"toolCallId": grand + ":g1", "name": "shell",
				"title": "Inner: cat /etc/hostname", "kind": "execute", "rawInput": map[string]any{"command": "cat /etc/hostname"},
				"_meta": map[string]any{"opencode/child-session": map[string]any{"id": grand, "parentID": kid, "depth": 2}}}}}}),
		oc2Shell(grand, kid, "Inner", "g1", "cat /etc/hostname", "box\n"),
		oneRec(oc2Status(grand, kid, "Inner", "completed")))...)
	events := w.events()
	started := ofType(events, evChildStarted)
	if len(started) != 2 || started[1].Payload["childId"] != grand || started[1].Payload["parentChildId"] != kid ||
		started[1].Payload["callId"] != "inner" {
		t.Fatalf("started %v", started)
	}
	if c := ofType(events, evChildToolCalled); len(c) != 2 || c[0].Payload["tool"] != "task" || c[1].Payload["childId"] != grand ||
		c[1].Payload["callId"] != "g1" {
		t.Errorf("child calls %v", c)
	}
	waiting := ofType(events, evChildWaiting)
	if len(waiting) != 1 || waiting[0].Payload["childId"] != grand || waiting[0].Payload["answered"] != "allow" ||
		waiting[0].Payload["held"] != false || waiting[0].Payload["permission"] != "bash" {
		t.Errorf("waiting %v", waiting)
	}
	if open := w.openCalls(); !slices.Equal(open, []string{kid}) {
		t.Errorf("open calls %v, want the outer child only", open)
	}
}

// fakeOpenCode2 is a fake lux Run whose agent is OpenCode 2, hung in its
// first turn, and a way to drive its children.
func fakeOpenCode2(t *testing.T) (*fakelux.Server, string) {
	t.Helper()
	fake := fakelux.New("", "k", func(map[string]any) fakelux.Behaviour { return fakelux.Behaviour{Hang: true, OpenCode2: true} })
	srv := httptest.NewServer(fake.Handler())
	t.Cleanup(func() { srv.Close(); fake.Close() })
	lr, err := lux.New(srv.URL, "k").Submit(context.Background(), lux.Spec{Name: "t", Image: lux.Image{Ref: "img"},
		Workload: lux.Workload{Adapter: "opencode", Prompt: "go"}}, "oc2-"+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !slices.ContainsFunc(fake.Records(lr.ID), func(r map[string]any) bool {
		return r["type"] == "lux.activity"
	}); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the fake Run never started")
		}
	}
	return fake, lr.ID
}

func drive(t *testing.T, fake *fakelux.Server, id string, steps ...fakelux.ChildStep) {
	t.Helper()
	for _, st := range steps {
		if err := fake.Child(id, st); err != nil {
			t.Fatal(err)
		}
	}
}

// newRecords are the fake Run's records after the first n.
func newRecords(fake *fakelux.Server, id string, n *int) []map[string]any {
	recs := fake.Records(id)
	out := recs[*n:]
	*n = len(recs)
	return out
}

// The fake lux's OpenCode 2 dialect, end to end through the translator: a
// subagent with a shell call is the call's child with its part and
// message; it outlives the turn, which is done only once it ended and the
// loop OpenCode woke the Run for has been quiet; the fake says no
// opencode.* record.
func TestTheFakeLuxsOpenCode2ChildOutlivesTheTurn(t *testing.T) {
	fake, id := fakeOpenCode2(t)
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	seen := 0
	drive(t, fake, id,
		fakelux.ChildStep{Op: "start", CallID: "call_1", ChildID: "ses_kid", Title: "Echo check", AgentType: "general"},
		fakelux.ChildStep{Op: "tool", CallID: "call_1", ChildID: "ses_kid", Title: "Echo check", ToolCallID: "t1", Tool: "bash",
			Input: map[string]any{"command": "echo child-ok"}, Done: true, Output: "child-ok\n"})
	fake.EndTurn(id)
	w.feed(newRecords(fake, id, &seen)...)
	if w.turnDone() {
		t.Fatal("the turn is done while its child runs")
	}
	drive(t, fake, id,
		fakelux.ChildStep{Op: "message", CallID: "call_1", ChildID: "ses_kid", Title: "Echo check", Text: "child-ok"},
		fakelux.ChildStep{Op: "end", CallID: "call_1", ChildID: "ses_kid", Title: "Echo check"},
		fakelux.ChildStep{Op: "wake", CallID: "call_1", ChildID: "ses_kid", Text: "The child said child-ok."})
	w.feed(newRecords(fake, id, &seen)...)
	advance(oc2SettleQuiet - time.Second)
	w.quiet()
	if w.turnDone() {
		t.Fatal("the turn is done before the woken loop's quiet")
	}
	advance(2 * time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatal("the turn is not done after the child and the woken loop")
	}
	for _, r := range fake.Records(id) {
		if strings.HasPrefix(r["type"].(string), "opencode.") {
			t.Errorf("an OpenCode 2 Run said %v", r)
		}
	}
	events := w.events()
	noChildCallAsTheParents(t, events)
	life := childLife(events)
	for _, e := range life {
		if e["type"] == evChildToolCompleted {
			e["output"] = strings.TrimSpace(e["output"].(string))
		}
	}
	sameLife(t, life, []map[string]any{
		{"type": evChildStarted, "childId": "ses_kid", "callId": "call_1", "kind": "task", "title": "Echo check", "agentType": "general"},
		{"type": evChildToolCalled, "childId": "ses_kid", "callId": "t1", "parentCallId": "call_1", "tool": "bash",
			"input": map[string]any{"command": "echo child-ok", "cwd": "/workspace"}},
		{"type": evChildToolCompleted, "childId": "ses_kid", "callId": "t1", "parentCallId": "call_1", "tool": "bash",
			"status": "completed", "output": "child-ok"},
		{"type": evChildMessage, "childId": "ses_kid", "callId": "call_1", "text": "child-ok"},
		{"type": evChildEnded, "childId": "ses_kid", "callId": "call_1", "status": "completed", "summary": "child-ok"},
	})
	if m := ofType(events, evAgentMessage); len(m) == 0 || m[len(m)-1].Payload["text"] != "The child said child-ok." {
		t.Errorf("the woken loop's reply %v", m)
	}
}

// Through the fake: parallel subagents each under their own call, a
// child's own subagent nested under it (depth 2) with lux's answered ask,
// and a reused child as a new round under the call that took it up.
func TestTheFakeLuxsOpenCode2ParallelNestedAndReusedChildren(t *testing.T) {
	fake, id := fakeOpenCode2(t)
	w := newHarnessWorld(t)
	step := func(op, call, child, title string, more ...func(*fakelux.ChildStep)) fakelux.ChildStep {
		st := fakelux.ChildStep{Op: op, CallID: call, ChildID: child, Title: title, AgentType: "general"}
		for _, m := range more {
			m(&st)
		}
		return st
	}
	shell := func(id, cmd string) func(*fakelux.ChildStep) {
		return func(st *fakelux.ChildStep) {
			st.ToolCallID, st.Tool, st.Input, st.Done, st.Output = id, "bash", map[string]any{"command": cmd}, true, cmd+"\n"
		}
	}
	drive(t, fake, id,
		step("start", "call_a", "ses_a", "A"),
		step("start", "call_b", "ses_b", "B"),
		step("tool", "call_b", "ses_b", "B", shell("tb", "echo b")),
		step("tool", "call_a", "ses_a", "A", shell("ta", "echo a")),
		step("start", "inner", "ses_g", "G", func(st *fakelux.ChildStep) { st.ParentChildID = "ses_a" }),
		step("wait", "inner", "ses_g", "G", func(st *fakelux.ChildStep) {
			st.ParentChildID, st.ToolCallID, st.Tool, st.Permission, st.Patterns = "ses_a", "tg", "bash", "bash", []string{"cat /etc/hostname"}
		}),
		step("tool", "inner", "ses_g", "G", shell("tg", "cat /etc/hostname"), func(st *fakelux.ChildStep) { st.ParentChildID = "ses_a" }),
		step("end", "inner", "ses_g", "G", func(st *fakelux.ChildStep) { st.ParentChildID = "ses_a" }),
		step("end", "call_a", "ses_a", "A"),
		step("end", "call_b", "ses_b", "B", func(st *fakelux.ChildStep) { st.Status = "interrupted" }),
		step("start", "call_c", "ses_a", "A", func(st *fakelux.ChildStep) { st.Reuse = true }),
		step("tool", "call_c", "ses_a", "A", shell("ta2", "echo again")),
		step("end", "call_c", "ses_a", "A"),
	)
	w.feed(fake.Records(id)...)
	events := w.events()
	noChildCallAsTheParents(t, events)
	if got := ownCalls(events); !slices.Equal(got, []any{"call_a", "call_b", "call_c"}) {
		t.Errorf("the Run's own calls %v", got)
	}
	var calls []string
	for _, e := range ofType(events, evChildToolCalled) {
		calls = append(calls, fmt.Sprint(e.Payload["childId"], " ", e.Payload["parentCallId"], " ", e.Payload["tool"], " ", e.Payload["callId"]))
	}
	want := []string{"ses_b call_b bash tb", "ses_a call_a bash ta", "ses_a call_a task inner", "ses_g inner bash tg", "ses_a~2 call_c bash ta2"}
	if !slices.Equal(calls, want) {
		t.Errorf("child calls\n%v\nwant\n%v", calls, want)
	}
	for _, e := range ofType(events, evChildStarted) {
		if e.Payload["childId"] == "ses_g" && e.Payload["parentChildId"] != "ses_a" {
			t.Errorf("grandchild %v", e.Payload)
		}
	}
	ended := map[any]any{}
	for _, e := range ofType(events, evChildEnded) {
		ended[e.Payload["childId"]] = e.Payload["status"]
	}
	if !reflect.DeepEqual(ended, map[any]any{"ses_a": "completed", "ses_b": "interrupted", "ses_g": "completed", "ses_a~2": "completed"}) {
		t.Errorf("ended %v", ended)
	}
	if wt := ofType(events, evChildWaiting); len(wt) != 1 || wt[0].Payload["childId"] != "ses_g" || wt[0].Payload["held"] != false {
		t.Errorf("waiting %v", wt)
	}
}

// A session agent's OpenCode 2 background child, open long past the
// stuck-call limit under its own id, is no stuck call of the agent's: there
// is no turn to interrupt for it. A call of the agent's own is one.
func TestAnOpenCode2BackgroundChildIsNoStuckBrainstormCall(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Subagent("call_1", "ses_kid", "Look", "general", nil)...)
	ctx := context.Background()
	if _, err := w.owner.Exec(ctx, `INSERT INTO sessions (id, organization_id, title) VALUES ('ssn_'||$1, $1, 'S')`, w.run.Org); err != nil {
		t.Fatal(err)
	}
	stuck := func() bool {
		t.Helper()
		var n int
		if err := w.owner.QueryRow(ctx, `SELECT count(*) FROM `+stuckBrainstorms+` AND r.id = $2`, brainstormCallLimit.Seconds(), w.run.ID).
			Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	if _, err := w.owner.Exec(ctx, `UPDATE runs SET role = 'brainstorm', phase = NULL, task_id = NULL, session_id = 'ssn_'||organization_id,
		open_tool_calls_at = (SELECT jsonb_object_agg(k, now() - interval '1 hour') FROM jsonb_object_keys(open_tool_calls_at) k)
		WHERE id = $1`, w.run.ID); err != nil {
		t.Fatal(err)
	}
	if open := w.openCalls(); !slices.Equal(open, []string{"ses_kid"}) {
		t.Fatalf("open calls %v", open)
	}
	if stuck() {
		t.Error("a background child is a stuck call")
	}
	if _, err := w.owner.Exec(ctx, `UPDATE runs SET open_tool_calls_at = open_tool_calls_at || jsonb_build_object('own', now() - interval '1 hour')
		WHERE id = $1`, w.run.ID); err != nil {
		t.Fatal(err)
	}
	if !stuck() {
		t.Error("the agent's own call open an hour is not stuck")
	}
}

// A resumed agent is a new process: an OpenCode 2 child of the one that is
// gone ends interrupted, and holds nothing.
func TestAResumeEndsTheOpenCode2ChildrenOfTheProcessBefore(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}}),
		oc2Subagent("call_1", "ses_kid", "Look", "general", nil), oneRec(activity("idle")))...)
	if w.turnDone() {
		t.Fatal("done while the child runs")
	}
	w.feedAt(2, map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}})
	if e := ofType(w.events(), evChildEnded); len(e) != 1 || e[0].Payload["status"] != "interrupted" {
		t.Errorf("ended %v", e)
	}
	if len(w.openCalls()) != 0 || w.tr.OC2Idle {
		t.Errorf("open %v, held %v", w.openCalls(), w.tr.OC2Idle)
	}
}

// A child mid-message at a resume: what it had said is recorded before it
// ends interrupted.
func TestAResumeKeepsTheMessageAnOpenCode2ChildWasSaying(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}}),
		oc2Subagent("call_1", "ses_kid", "Look", "general", nil),
		oneRec(oc2Say("ses_kid", oc2Root, "Look", "k1", "half way")), oneRec(activity("idle")))...)
	w.feedAt(2, map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}})
	var got []string
	for _, e := range w.events() {
		if e.Type == evChildMessage || e.Type == evChildEnded {
			got = append(got, fmt.Sprint(e.Type, " ", e.Payload["text"], e.Payload["status"]))
		}
	}
	if want := []string{evChildMessage + " half way<nil>", evChildEnded + " <nil>interrupted"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A child reused after a resume: the new OpenCode process never says the
// old session's events (its translator drops unknown children), so the
// round its call opens is never said to run, and holds nothing.
func TestAChildReusedAfterAResumeHoldsNoTurn(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}}),
		oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil), oneRec(activity("idle")))...)
	again := oc2Subagent("call_2", "ses_kid", "Look", "general", map[string]any{"sessionID": "ses_kid"})
	w.feedAt(2, oc2Records(oneRec(map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}}),
		oneRec(activity("busy")), again[:2], again[3:4],
		oneRec(map[string]any{"type": "acp.turn_end", "data": map[string]any{"stopReason": "end_turn"}}),
		oneRec(activity("idle")))...)
	if !w.turnDone() {
		t.Fatalf("the turn is held by a round never said to run: open %v, held %v", w.openCalls(), w.tr.OC2Idle)
	}
	if len(w.openCalls()) != 0 {
		t.Errorf("open calls %v", w.openCalls())
	}
}

// A child created whose subagent call then failed (sessions.prompt
// refused, subagent.ts): the call names no session, and OpenCode says no
// end of it; once no subagent call is open it holds nothing.
func TestProbeCreatedNeverBoundNeverEnds(t *testing.T) {
	w := newHarnessWorld(t)
	sub := oc2Subagent("call_1", "ses_kid", "Look", "general", nil)
	w.feed(oc2Records(oneRec(activity("busy")), sub[:3],
		oneRec(map[string]any{"type": "acp.tool_call_update", "data": map[string]any{"sessionUpdate": "tool_call_update",
			"toolCallId": "call_1", "status": "failed", "rawOutput": map[string]any{"error": "prompt refused"}}}),
		oneRec(map[string]any{"type": "acp.turn_end", "data": map[string]any{"stopReason": "end_turn"}}),
		oneRec(activity("idle")))...)
	if !w.turnDone() {
		t.Fatalf("a child whose call failed holds the turn: open %v, held %v", w.openCalls(), w.tr.OC2Idle)
	}
}

// With parallel subagents, a child created while another's call is open
// still holds until that call says it is its own: an idle before B's call
// completes is held for it.
func TestACreatedChildHoldsWhileItsParallelCallIsOpen(t *testing.T) {
	w := newHarnessWorld(t)
	a, b := oc2Subagent("call_a", "ses_a", "A", "general", nil), oc2Subagent("call_b", "ses_b", "B", "general", nil)
	w.feed(oc2Records(oneRec(activity("busy")), a[:2], b[:3],
		oneRec(map[string]any{"type": "acp.tool_call_update", "data": map[string]any{"sessionUpdate": "tool_call_update",
			"toolCallId": "call_a", "status": "failed", "rawOutput": map[string]any{"error": "refused"}}}),
		oneRec(activity("idle")))...)
	if w.turnDone() {
		t.Fatal("done while B, created, waits for its call")
	}
	w.feed(b[3:]...)
	if w.turnDone() {
		t.Fatal("done while B runs")
	}
	if open := w.openCalls(); !slices.Equal(open, []string{"ses_b"}) {
		t.Errorf("open %v", open)
	}
}

// A call of the Run's own announced and never completed when its turn
// ended: the idle ends it, as an idle with no child does, and it blocks
// no settle once the child ran and the quiet passed.
func TestAnOwnCallLeftOpenAtAHeldIdleBlocksNoSettle(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil),
		oneRec(map[string]any{"type": "acp.tool_call", "data": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "own_1",
			"name": "read", "title": "read", "kind": "read", "status": "pending", "rawInput": map[string]any{}}}),
		oneRec(map[string]any{"type": "acp.turn_end", "data": map[string]any{"stopReason": "end_turn"}}),
		oneRec(activity("idle")),
		oneRec(oc2Status("ses_kid", oc2Root, "Look", "completed")))...)
	advance(oc2SettleQuiet + time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatalf("an own call open at the idle holds the turn: open %v", w.openCalls())
	}
}

// A call the woken loop opens after the held idle still blocks the settle.
func TestACallOfTheWokenLoopBlocksTheSettle(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil),
		oneRec(activity("idle")), oneRec(oc2Status("ses_kid", oc2Root, "Look", "completed")),
		oneRec(map[string]any{"type": "acp.tool_call", "data": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "own_2",
			"name": "read", "title": "read", "kind": "read", "status": "pending", "rawInput": map[string]any{}}}))...)
	advance(oc2SettleQuiet + time.Second)
	w.quiet()
	if w.turnDone() {
		t.Fatal("done while the woken loop's call is open")
	}
}

// No settle timer is armed while a child runs past the quiet (or a call
// of the Run's own is open): its end comes as a frame, which arms it.
func TestNoSettleTimerWhileAnOpenCode2ChildRuns(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil), oneRec(activity("idle")))...)
	advance(2 * oc2SettleQuiet)
	if due, held := w.tr.oc2SettleDue(w.s.clock()); held {
		t.Fatalf("a settle due in %v while the child runs", due)
	}
	w.feed(oc2Status("ses_kid", oc2Root, "Look", "completed"))
	if due, held := w.tr.oc2SettleDue(w.s.clock()); !held || due != oc2SettleQuiet {
		t.Fatalf("after the child's end: due %v, held %v", due, held)
	}
}

// The follower's settle timer (followOutput): with no frame after it, a
// held idle ends its turn once its quiet passed; while a child runs no
// timer is armed, so no empty write transaction a second.
func TestTheFollowersSettleTimerEndsAHeldOpenCode2Turn(t *testing.T) {
	fake, id := fakeOpenCode2(t)
	w := newHarnessWorld(t)
	srv := httptest.NewServer(fake.Handler())
	t.Cleanup(srv.Close)
	w.s.Lux = lux.New(srv.URL, "k")
	var mu sync.Mutex
	offset := time.Duration(0)
	w.s.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return time.Now().Add(offset) }
	advance := func(d time.Duration) { mu.Lock(); offset += d; mu.Unlock() }
	r := w.run
	r.LuxRunID = id
	follow := func() (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = w.s.followOutput(ctx, r) }()
		return func() { cancel(); <-done }
	}
	ctx := context.Background()
	state := func(q string) (out string) {
		t.Helper()
		if err := w.owner.QueryRow(ctx, `SELECT COALESCE(`+q+`, '') FROM runs WHERE id = $1`, w.run.ID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	until := func(what, q, want string, within time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(within); state(q) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s is %q", what, q, state(q))
			}
		}
	}
	drive(t, fake, id, fakelux.ChildStep{Op: "start", CallID: "call_1", ChildID: "ses_kid", Title: "Look", AgentType: "general"})
	fake.EndTurn(id)
	stop := follow()
	until("the idle is held", `harness_state->>'oc2Idle'`, "true", 5*time.Second)
	drive(t, fake, id, fakelux.ChildStep{Op: "tool", CallID: "call_1", ChildID: "ses_kid", Title: "Look", ToolCallID: "t1", Tool: "bash",
		Input: map[string]any{"command": "sleep 9"}})
	until("the child's update is read", `children->'ses_kid'->>'lastEvent'`, "bash sleep 9", 5*time.Second)
	// The child runs long past the quiet, with nothing said: the follower
	// (restarted, so its timer is computed afresh) arms no timer.
	stop()
	advance(3 * oc2SettleQuiet)
	stop = follow()
	time.Sleep(500 * time.Millisecond)
	xmin := state(`xmin::text`)
	time.Sleep(2500 * time.Millisecond)
	if now := state(`xmin::text`); now != xmin {
		t.Errorf("the Run's row was written while its child ran (xmin %s → %s): a settle timer is armed", xmin, now)
	}
	// The child ends; the follower is restarted and the clock moved past
	// the quiet: with no frame after, its timer ends the turn.
	drive(t, fake, id, fakelux.ChildStep{Op: "end", CallID: "call_1", ChildID: "ses_kid", Title: "Look"})
	until("the child's end is read", `harness_state->'children'->'ses_kid'->>'ended'`, "true", 5*time.Second)
	if state(`turn_done_at::text`) != "" {
		t.Fatal("done before the quiet")
	}
	stop()
	advance(oc2SettleQuiet + time.Second)
	stop = follow()
	defer stop()
	until("the timer settles the turn", `(turn_done_at IS NOT NULL)::text`, "true", 3*time.Second)
}

// A child woken by its own background subagent once that ended
// (subagent-completion.ts): OpenCode says it runs again, with no subagent
// call naming it; it carries on under the call that started it, and what
// it does then is recorded there, not held and dropped.
func TestAnOpenCode2ChildWokenByItsOwnSubagentCarriesOnUnderItsCall(t *testing.T) {
	w := newHarnessWorld(t)
	const kid, grand = "ses_kid", "ses_grand"
	sub := kid + ":inner"
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", kid, "Outer", "general", nil),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call", "toolCallId": sub, "name": "subagent",
			"title": "Outer: subagent", "kind": "think", "status": "pending", "rawInput": map[string]any{}})),
		oneRec(oc2Status(grand, kid, "Inner", "created")),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": sub, "status": "completed",
			"rawOutput": map[string]any{"metadata": map[string]any{"sessionID": grand, "status": "running"}}})),
		oneRec(oc2Status(grand, kid, "Inner", "running")),
		oneRec(oc2Say(kid, oc2Root, "Outer", "k1", "waiting on inner")),
		oneRec(oc2Status(kid, oc2Root, "Outer", "completed")),
		oneRec(activity("idle")),
		oneRec(oc2Status(grand, kid, "Inner", "completed")),
		oneRec(oc2Status(kid, oc2Root, "Outer", "running")),
		oc2Shell(kid, oc2Root, "Outer", "s2", "echo woken", "woken\n"),
		oneRec(oc2Status(kid, oc2Root, "Outer", "completed")))...)
	var got []string
	for _, e := range w.events() {
		if e.Payload["childId"] == kid+"~2" {
			call := e.Payload["callId"]
			if p, ok := e.Payload["parentCallId"]; ok {
				call = p
			}
			got = append(got, e.Type+" "+call.(string))
		}
	}
	want := []string{evChildStarted + " call_1", evChildToolCalled + " call_1", evChildToolCompleted + " call_1", evChildEnded + " call_1"}
	if !slices.Equal(got, want) {
		t.Errorf("the woken round\n%v\nwant\n%v", got, want)
	}
	if len(w.openCalls()) != 0 {
		t.Errorf("open %v", w.openCalls())
	}
}

// A child woken by its own subagent while another subagent call is open
// (the Run's, for a new child B): that call names no session in its
// input, so it is not the one taking the child up; the woken round
// carries on under its own call and is recorded, not held and dropped.
// Cut 1 is B's call announced only (no input yet), 2 with its input,
// naming no session.
func TestAWokenChildCarriesOnWhileAnotherSubagentCallIsOpen(t *testing.T) {
	for _, cut := range []int{1, 2} {
		t.Run(fmt.Sprint(cut), func(t *testing.T) { wokenBesideAnOpenCall(t, cut) })
	}
}

func wokenBesideAnOpenCall(t *testing.T, cut int) {
	w := newHarnessWorld(t)
	const kid, grand = "ses_kid", "ses_grand"
	sub := kid + ":inner"
	b := oc2Subagent("call_b", "ses_b", "B", "general", nil)
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", kid, "Outer", "general", nil),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call", "toolCallId": sub, "name": "subagent",
			"title": "Outer: subagent", "kind": "think", "status": "pending", "rawInput": map[string]any{}})),
		oneRec(oc2Status(grand, kid, "Inner", "created")),
		oneRec(oc2Update(kid, oc2Root, "Outer", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": sub, "status": "completed",
			"rawOutput": map[string]any{"metadata": map[string]any{"sessionID": grand, "status": "running"}}})),
		oneRec(oc2Status(grand, kid, "Inner", "running")),
		oneRec(oc2Status(kid, oc2Root, "Outer", "completed")),
		b[:cut],
		oneRec(oc2Status(grand, kid, "Inner", "completed")),
		oneRec(oc2Status(kid, oc2Root, "Outer", "running")),
		oc2Shell(kid, oc2Root, "Outer", "s2", "echo woken", "woken\n"),
		oneRec(oc2Say(kid, oc2Root, "Outer", "k2", "woken")),
		oneRec(oc2Status(kid, oc2Root, "Outer", "completed")),
		b[cut:])...)
	var got []string
	for _, e := range w.events() {
		if e.Payload["childId"] == kid+"~2" {
			call := e.Payload["callId"]
			if p, ok := e.Payload["parentCallId"]; ok {
				call = p
			}
			got = append(got, e.Type+" "+call.(string))
		}
	}
	want := []string{evChildStarted + " call_1", evChildToolCalled + " call_1", evChildToolCompleted + " call_1",
		evChildMessage + " call_1", evChildEnded + " call_1"}
	if !slices.Equal(got, want) {
		t.Errorf("the woken round\n%v\nwant\n%v", got, want)
	}
	if c := w.tr.child("ses_b"); c == nil || c.CallID != "call_b" || !c.Started {
		t.Errorf("B %+v", c)
	}
	if !w.tr.OC2Owed {
		t.Error("the woken round's end owes no woken loop")
	}
}

// A child never bound to a call keeps none of its held updates once it
// ended (its own end, or a resume's); held updates are capped by bytes.
func TestHeldUpdatesOfAnOpenCode2ChildAreBounded(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}}),
		oneRec(oc2Status("ses_a", oc2Root, "A", "created")), oneRec(oc2Say("ses_a", oc2Root, "A", "m", "x")),
		oneRec(oc2Status("ses_a", oc2Root, "A", "failed")),
		oneRec(oc2Status("ses_b", oc2Root, "B", "created")), oneRec(oc2Say("ses_b", oc2Root, "B", "m", "y")))...)
	w.feedAt(2, map[string]any{"type": "lux.session", "data": map[string]any{"sessionId": oc2Root}})
	for _, id := range []string{"ses_a", "ses_b"} {
		if c := w.tr.child(id); c == nil || !c.Ended || len(c.Held) != 0 {
			t.Errorf("%s: %+v", id, c)
		}
	}
	big := strings.Repeat("z", 100<<10)
	var recs []map[string]any
	for i := range 5 {
		recs = append(recs, oc2Say("ses_c", oc2Root, "C", fmt.Sprint("m", i), big))
	}
	w.feedAt(2, recs...)
	c := w.tr.child("ses_c")
	n := 0
	for _, h := range c.Held {
		n += len(h)
	}
	if n > oc2HeldBytes || len(c.Held) == 0 || c.HeldDropped == 0 {
		t.Errorf("held %d updates, %d bytes, %d dropped", len(c.Held), n, c.HeldDropped)
	}
}

// A busy or idle keeps a running child's line as it was: its last
// activity, and when it was, for the stall report.
func TestABusyOrIdleKeepsAnOpenCode2ChildsLine(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil),
		oc2Shell("ses_kid", oc2Root, "Look", "s1", "make test", ""))...)
	mustExecH(t, w, `UPDATE runs SET children = jsonb_set(children, '{ses_kid,lastEventAt}', to_jsonb(now() - interval '1 hour')) WHERE id = $1`)
	at := func() (last, when string) {
		t.Helper()
		if err := w.owner.QueryRow(context.Background(), `SELECT children->'ses_kid'->>'lastEvent', children->'ses_kid'->>'lastEventAt'
			FROM runs WHERE id = $1`, w.run.ID).Scan(&last, &when); err != nil {
			t.Fatal(err)
		}
		return last, when
	}
	last, when := at()
	w.feed(activity("idle"))
	w.feed(activity("busy"))
	w.feed(ownChunk("m1", "still waiting"), activity("idle"))
	if l, wh := at(); l != last || wh != when || !strings.HasPrefix(l, "bash") {
		t.Errorf("the child's line %q at %s, was %q at %s", l, wh, last, when)
	}
	// Its activity in the batch of a busy is kept too.
	w.feed(oc2Say("ses_kid", oc2Root, "Look", "k1", "half"), oc2Shell("ses_kid", oc2Root, "Look", "s2", "go vet", "")[1], activity("busy"))
	if l, _ := at(); !strings.Contains(l, "go vet") {
		t.Errorf("the batch's activity lost: %q", l)
	}
}

// batch is records in one follower batch (applyBatch): settled after.
func (w *harnessWorld) batch(records ...map[string]any) {
	w.t.Helper()
	var frames []lux.Frame
	for _, r := range records {
		data, _ := json.Marshal(r["data"])
		frames = append(frames, lux.Frame{Kind: "record", Epoch: 1, Event: &lux.RecordEvent{Type: r["type"].(string), Data: data}})
	}
	if err := w.s.applyBatch(context.Background(), w.tr, frames); err != nil {
		w.t.Fatal(err)
	}
}

// A child's update heard before its call's completion is held, and played
// under that call once it names the child, beside a parallel one.
func TestAnOpenCode2ChildsUpdateBeforeItsCallIsPlayedUnderIt(t *testing.T) {
	w := newHarnessWorld(t)
	a, b := oc2Subagent("call_a", "ses_a", "A", "general", nil), oc2Subagent("call_b", "ses_b", "B", "general", nil)
	w.feed(oc2Records(oneRec(activity("busy")), a[:2], b[:3], a[2:3],
		oc2Shell("ses_a", oc2Root, "A", "x", "ls a", "a\n"), b[3:], a[3:])...)
	got := map[string]string{}
	for _, e := range ofType(w.events(), evChildToolCalled) {
		got[e.Payload["childId"].(string)] = e.Payload["parentCallId"].(string)
	}
	if !reflect.DeepEqual(got, map[string]string{"ses_a": "call_a"}) {
		t.Errorf("child calls %v", got)
	}
}

// A child that ended mid-turn still holds the turn's idle: the loop its
// end wakes may come after it.
func TestAnOpenCode2ChildEndedMidTurnHoldsTheIdle(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil),
		oneRec(oc2Status("ses_kid", oc2Root, "Look", "completed")), oneRec(activity("idle")))...)
	if w.turnDone() {
		t.Fatal("done at an idle after a child ended mid-turn")
	}
	advance(oc2SettleQuiet + time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatal("not done after the quiet")
	}
}

// A child's end, in a batch of its own more than the quiet after the held
// idle, starts the quiet again: the loop it wakes is still to come.
func TestAnOpenCode2ChildsLateEndDoesNotSettleAtOnce(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil), oneRec(activity("idle")))...)
	advance(2 * oc2SettleQuiet)
	w.batch(oc2Status("ses_kid", oc2Root, "Look", "completed"))
	if w.turnDone() {
		t.Fatal("a child's late end settled the turn at once")
	}
}

// A busy while the idle is held is a new turn: what was held for is past,
// and that turn's idle, with no child running, ends it at once.
func TestABusyDuringAnOpenCode2HoldClearsIt(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil), oneRec(activity("idle")),
		oneRec(oc2Status("ses_kid", oc2Root, "Look", "completed")), oneRec(activity("busy")),
		oneRec(ownChunk("m1", "ok")), oneRec(activity("idle")))...)
	if !w.turnDone() {
		t.Fatal("the new turn's idle is held for a child of the turn before")
	}
}

// The fake's nested children as OpenCode's child.ts meta() says them: a
// child's depth is its own (a grandchild's grandchild is 3), and its
// parent child's subagent call comes in that child's update, its _meta
// carrying the parent's own title, depth and parent.
func TestTheFakeLuxsOpenCode2NestedMetaIsOpenCodes(t *testing.T) {
	fake, id := fakeOpenCode2(t)
	drive(t, fake, id,
		fakelux.ChildStep{Op: "start", CallID: "c1", ChildID: "ses_a", Title: "A", AgentType: "general"},
		fakelux.ChildStep{Op: "start", CallID: "c2", ChildID: "ses_g", Title: "G", AgentType: "general", ParentChildID: "ses_a"},
		fakelux.ChildStep{Op: "start", CallID: "c3", ChildID: "ses_gg", Title: "GG", AgentType: "general", ParentChildID: "ses_g"})
	depth := map[string]any{}
	var parentCalls []string
	for _, r := range fake.Records(id) {
		d, _ := r["data"].(map[string]any)
		if r["type"] != "acp.opencode/session/child_update" {
			continue
		}
		if d["type"] == "status" {
			depth[d["childSessionId"].(string)] = d["depth"]
			continue
		}
		u := d["update"].(map[string]any)
		m := u["_meta"].(map[string]any)["opencode/child-session"].(map[string]any)
		if title, ok := u["title"].(string); ok && !strings.HasPrefix(title, m["title"].(string)+": ") {
			t.Errorf("a parent child's call's title %q", title)
		}
		parentCalls = append(parentCalls, fmt.Sprint(d["childSessionId"], " ", d["depth"], " ", m["depth"], " ", m["title"], " ", m["parentID"]))
	}
	if !reflect.DeepEqual(depth, map[string]any{"ses_a": float64(1), "ses_g": float64(2), "ses_gg": float64(3)}) &&
		!reflect.DeepEqual(depth, map[string]any{"ses_a": 1, "ses_g": 2, "ses_gg": 3}) {
		t.Errorf("depths %v", depth)
	}
	for _, p := range parentCalls {
		if !strings.HasPrefix(p, "ses_a 1 1 A ses_lrun_") && p != "ses_g 2 2 G ses_a" {
			t.Errorf("a parent child's call %q", p)
		}
	}
	if len(parentCalls) != 6 {
		t.Errorf("parent calls %v", parentCalls)
	}
}

// A reused child whose call's completion comes before its running: the
// round is bound by the call (oc2Bind's round), and runs once said to.
func TestAReusedOpenCode2ChildBoundBeforeItRuns(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oc2Subagent("call_1", "ses_kid", "Check", "general", nil),
		oneRec(oc2Status("ses_kid", oc2Root, "Check", "completed")))...)
	again := oc2Subagent("call_2", "ses_kid", "Check", "general", map[string]any{"sessionID": "ses_kid"})
	again = append(again[:2], again[3:]...) // completion, then running
	w.feed(oc2Records(again, oc2Shell("ses_kid", oc2Root, "Check", "s2", "echo two", "two\n"))...)
	if open := w.openCalls(); !slices.Equal(open, []string{"ses_kid~2"}) {
		t.Errorf("open %v", open)
	}
	// The call made the round itself: the first round is still call_1's.
	if c := w.tr.child("ses_kid"); c.CallID != "call_1" || w.tr.child("ses_kid~2").CallID != "call_2" {
		t.Errorf("rounds' calls %q, %+v", c.CallID, w.tr.child("ses_kid~2"))
	}
	w.feed(oc2Status("ses_kid", oc2Root, "Check", "completed"))
	var got []string
	for _, e := range w.events() {
		if e.Payload["childId"] == "ses_kid~2" {
			got = append(got, e.Type+" "+fmt.Sprint(e.Payload["callId"], e.Payload["parentCallId"]))
		}
	}
	want := []string{evChildStarted + " call_2<nil>", evChildToolCalled + " s2call_2", evChildToolCompleted + " s2call_2", evChildEnded + " call_2<nil>"}
	if !slices.Equal(got, want) {
		t.Errorf("round\n%v\nwant\n%v", got, want)
	}
}

// A cancel during the hold (a nudge's turn end, then lux's idle) is no
// failure, and holds as any idle does while the child runs. A woken loop
// slower than the quiet: the turn settles first, and the late loop's
// reply is recorded after it, as a message of no turn.
func TestAnOpenCode2CancelDuringTheHoldAndASlowWokenLoop(t *testing.T) {
	w := newHarnessWorld(t)
	advance := w.fakeClock()
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil), oneRec(activity("idle")),
		oneRec(map[string]any{"type": "acp.turn_end", "data": map[string]any{"stopReason": "cancelled"}}), oneRec(activity("idle")))...)
	if w.turnDone() || !w.tr.OC2Idle {
		t.Fatalf("a cancel during the hold: done %v, held %v", w.turnDone(), w.tr.OC2Idle)
	}
	w.feed(oc2Status("ses_kid", oc2Root, "Look", "completed"))
	advance(oc2SettleQuiet + time.Second)
	w.quiet()
	if !w.turnDone() {
		t.Fatal("not done after the quiet")
	}
	w.feed(ownChunk("late", "The child said done."), activity("idle"))
	if m := ofType(w.events(), evAgentMessage); len(m) == 0 || m[len(m)-1].Payload["text"] != "The child said done." {
		t.Errorf("the late loop's reply %v", m)
	}
	if !w.turnDone() {
		t.Error("the late loop undid the settled turn")
	}
}

// A v2 child open under its own id reads as a task in the stall report.
func TestAnOpenCode2ChildIsATaskInTheStallReport(t *testing.T) {
	w := newHarnessWorld(t)
	w.feed(oc2Records(oneRec(activity("busy")), oc2Subagent("call_1", "ses_kid", "Look", "general", nil))...)
	ctx := context.Background()
	r := stallRow{ID: w.run.ID, Now: time.Now(), OpenCalls: map[string]time.Time{"ses_kid": time.Now()},
		Children: map[string]childEntry{"ses_kid": {ChildID: "ses_kid", Kind: "task", Title: "Look", LastEvent: "running"}}}
	var st delivery.Stall
	if err := w.s.DB.InOrg(ctx, w.run.Org, func(tx pgx.Tx) error { return openCalls(ctx, tx, r, &st) }); err != nil {
		t.Fatal(err)
	}
	if len(st.Calls) != 1 || st.Calls[0].Tool != "task" || len(st.Children) != 1 || st.Children[0].Tool != "task" {
		t.Errorf("calls %+v children %+v", st.Calls, st.Children)
	}
}
