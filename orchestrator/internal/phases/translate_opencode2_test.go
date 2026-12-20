package phases

import (
	"testing"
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
