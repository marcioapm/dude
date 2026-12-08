package delivery

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/capabilities"
)

// The instruction file names the tools the Run's capabilities grant: the
// role's defaults name what they always did, and a Run whose capabilities
// lack one is not told of it.
func TestQuestionSectionChoiceFollowsGrants(t *testing.T) {
	for _, role := range []string{"implementer", "fixer", "investigator"} {
		full := capabilities.Default(toolRoleOf(role))
		for _, g := range []capabilities.Grants{full, full.Without(capabilities.AskConductor), {}} {
			for _, child := range []bool{false, true} {
				d := (InstructionsInput{Tools: true, Grants: &g, Child: child}).data(role)
				if d.AskConductor != (g.Tool("ask_conductor") && !child) {
					t.Errorf("%s child=%v: wrong question section choice", role, child)
				}
			}
		}
	}
}

func TestGoldenQuestionReducedGrants(t *testing.T) {
	for _, role := range []string{"implementer", "conductor"} {
		full := capabilities.Default(role)
		for name, g := range map[string]capabilities.Grants{"without-question": full.Without(capabilities.AskConductor, capabilities.Ask, capabilities.Conduct), "empty": {}} {
			golden(t, "instructions-"+role+"-"+name, Instructions(role, "correctness", InstructionsInput{Tools: true, CLI: true, Grants: &g}))
		}
	}
}

func TestTheInstructionFileFollowsTheRunsCapabilities(t *testing.T) {
	for _, role := range []string{"implementer", "fixer", RoleConductor, "investigator"} {
		in := InstructionsInput{Tools: true, CLI: true}
		builtin := Instructions(role, "correctness", in)
		defaults := capabilities.Default(toolRoleOf(role))
		in.Grants = &defaults
		if got := Instructions(role, "correctness", in); got != builtin {
			t.Errorf("%s: its default capabilities, named, change its instruction file", role)
		}
	}
}

// The sections of the instruction file that exist for one tool, as they
// render for role: each is in the file while the tool is granted, and gone
// with its capability.
func sectionsFor(tool, role string) []string {
	switch tool {
	case "ask_person":
		out := []string{"- **Ask a person**: `ask_person`, when you cannot go on without a decision only a person can make. " +
			"Several questions go in one call. The answer comes back as your next message, even hours later; your work is kept meanwhile."}
		if role == "implementer" || role == "fixer" {
			out = append(out, "## Asking a person\n"+render(mustTemplate("contracts/ask"), nil))
		}
		return out
	case "search_memory":
		return []string{"- **Memory**: what people and agents here learned before you. Before you act on something this project's code, " +
			"task and briefing do not explain (an unfamiliar failure, a convention, how a service is run), search it first (`search_memory`)."}
	case "remember":
		out := []string{"Save (`remember`) only what you had to learn the hard way: you searched, found nothing, then established it. " +
			"Search again before you save: if it is already there, do not add a second"}
		if role != RoleBrainstorm {
			out = append(out, "What the next task in this project would need goes in project memory (`remember`). "+
				"Never put task-only detail in project memory.")
		}
		return out
	case "emit_event":
		return []string{"- **Progress**: `emit_event` / `dude event progress` so people can follow long work."}
	case "create_task":
		return []string{"- **Other work you find**: record it as a task (`create_task`); a person decides on it. Do not do it inside yours."}
	case "request_repository":
		return []string{"- **Another repository you need**: `request_repository`."}
	case "run_diff":
		return []string{"- **What a Run changed**: `run_diff`."}
	case "request_machine":
		return []string{"- **A bigger machine**: `dude machine request SIZE --reason \"…\"` when something is killed for memory or far too slow."}
	case "sync_base":
		switch role {
		case "implementer", "fixer", "simplifier":
			return []string{baseIntegrationNote}
		case RoleConductor:
			return []string{"## Merging the base\n" + conductorBaseNote}
		}
	case "request_limit":
		if role == RoleConductor {
			return []string{"When a fix round or a rerun is refused at its bound and the work needs more, ask a person to raise it " +
				"for this task with `request_limit`"}
		}
	}
	return nil
}

// Each tool section of the instruction file is there exactly when the
// Run's capabilities grant its tool: for every role, taking away the
// capability that unlocks it takes away that section.
func TestEachToolSectionIsInTheFileExactlyWhenItsToolIsGranted(t *testing.T) {
	checked := map[string]bool{}
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		for _, tool := range InstructionTools {
			key := capabilityUnlocking(tool)
			if !defaults.Has(key) {
				continue
			}
			full := InstructionsInput{Tools: true, CLI: true, Checkouts: true, Grants: &defaults}
			less := defaults.Without(key)
			without := full
			without.Grants = &less
			with, got := Instructions(role, "correctness", full), Instructions(role, "correctness", without)
			for _, section := range sectionsFor(tool, role) {
				checked[tool] = true
				if !strings.Contains(with, section) {
					t.Errorf("%s granted %s: no section %q", role, tool, section)
				}
				if strings.Contains(got, section) {
					t.Errorf("%s without %s: section %q", role, key, section)
				}
			}
		}
	}
	for _, tool := range InstructionTools {
		if !checked[tool] {
			t.Errorf("%s: no role's file was checked for its section", tool)
		}
	}
}

// The conductor's contract names the tools of its capabilities that act:
// request_limit only with limits.request.
func TestTheConductorsContractNamesOnlyGrantedActions(t *testing.T) {
	for _, c := range []struct {
		key  capabilities.Key
		tool string
	}{{capabilities.LimitsRequest, "`request_limit`"}, {capabilities.Verify, "`verify`"}} {
		with := capabilities.Default(RoleConductor)
		without := with.Without(c.key)
		in := InstructionsInput{Tools: true, CLI: true, Grants: &with}
		if got := Instructions(RoleConductor, "", in); !strings.Contains(got, c.tool) {
			t.Errorf("with %s the contract does not name %s", c.key, c.tool)
		}
		in.Grants = &without
		if got := Instructions(RoleConductor, "", in); strings.Contains(got, c.tool) {
			t.Errorf("without %s the contract names %s", c.key, c.tool)
		}
	}
}

// The settings paragraph is rendered from the Run's grant of settings.read
// and of nothing else: granted alone it renders, and every other
// capability of the conductor's and the brainstorm's without it renders
// nothing.
func TestTheSettingsParagraphIsKeyedOnSettingsRead(t *testing.T) {
	tmpl := mustTemplate("contracts/settings")
	alone := capabilities.Of(capabilities.SettingsRead)
	for _, role := range []string{RoleConductor, RoleBrainstorm} {
		less := capabilities.Default(role).Without(capabilities.SettingsRead)
		with := InstructionsInput{Tools: true, CLI: true, Grants: &alone}.data(role)
		without := InstructionsInput{Tools: true, CLI: true, Grants: &less}.data(role)
		if render(tmpl, with) == "" || render(tmpl, without) != "" {
			t.Errorf("%s: with settings.read alone %d bytes, with all else %d bytes", role, len(render(tmpl, with)), len(render(tmpl, without)))
		}
	}
}

// The conductor's and the brainstorm's instruction files without
// settings.read, as a golden: the wording a reduced grant reads.
func TestGoldenInstructionsWithoutSettingsRead(t *testing.T) {
	for _, role := range []string{RoleConductor, RoleBrainstorm} {
		less := capabilities.Default(role).Without(capabilities.SettingsRead)
		in := goldenTask()
		in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
		in.Repositories, in.Anywhere = readOnlyRepos(), role == RoleBrainstorm
		ii := in.InstructionsInput()
		ii.Grants = &less
		golden(t, "instructions-"+role+"-without-settings", Instructions(role, "correctness", ii))
	}
}

// The conductor's instruction file without conduct.stop, as a golden: the
// Runs in progress and tools wording a conductor reads that cannot stop
// its children.
func TestGoldenInstructionsConductorWithoutStop(t *testing.T) {
	less := capabilities.Default(RoleConductor).Without(capabilities.RunStop)
	in := goldenTask()
	in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
	in.Repositories = readOnlyRepos()
	ii := in.InstructionsInput()
	ii.Grants = &less
	golden(t, "instructions-conductor-without-stop", Instructions(RoleConductor, "correctness", ii))
}

// The conductor's instruction file without conduct.wait, as a golden:
// the wording a conductor that cannot wait_for reads.
func TestGoldenInstructionsWithoutWait(t *testing.T) {
	less := capabilities.Default(RoleConductor).Without(capabilities.Wait)
	in := goldenTask()
	in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
	in.Repositories = readOnlyRepos()
	ii := in.InstructionsInput()
	ii.Grants = &less
	golden(t, "instructions-conductor-without-wait", Instructions(RoleConductor, "correctness", ii))
}

// The conductor's instruction file without conduct.recover, as a golden:
// the wording a conductor that cannot recover_run reads.
func TestGoldenInstructionsWithoutRecover(t *testing.T) {
	less := capabilities.Default(RoleConductor).Without(capabilities.RunRecover)
	in := goldenTask()
	in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
	in.Repositories = readOnlyRepos()
	ii := in.InstructionsInput()
	ii.Grants = &less
	golden(t, "instructions-conductor-without-recover", Instructions(RoleConductor, "correctness", ii))
}

// A brainstorm whose session a member named, as a golden: Resolve gives it
// no session.name, so its file has no naming paragraph.
func TestGoldenInstructionsBrainstormMemberNamed(t *testing.T) {
	less := capabilities.Default(RoleBrainstorm).Without(capabilities.SessionName)
	in := goldenTask()
	in.Tools, in.CLI = true, true
	in.Repositories, in.Anywhere = readOnlyRepos(), true
	ii := in.InstructionsInput()
	ii.Grants = &less
	golden(t, "instructions-brainstorm-member-named", Instructions(RoleBrainstorm, "", ii))
}

// A brainstorm whose session a chat thread started, as a golden: Resolve
// gives it chat.reply, so its file has the thread's contract; a session
// without it (from the web, or any default grant) has none of it.
func TestGoldenInstructionsBrainstormFromChat(t *testing.T) {
	fromChat := capabilities.Of(slices.Concat(capabilities.Defaults[RoleBrainstorm], capabilities.FromChat[RoleBrainstorm])...)
	if !fromChat.Tool("reply_in_thread") {
		t.Fatal("the brainstorm's chat grant has no chat.reply")
	}
	in := goldenTask()
	in.Tools, in.CLI = true, true
	in.Repositories, in.Anywhere = readOnlyRepos(), true
	ii := in.InstructionsInput()
	ii.Grants = &fromChat
	got := Instructions(RoleBrainstorm, "", ii)
	golden(t, "instructions-brainstorm-from-chat", got)
	contract := render(mustTemplate("contracts/chat-thread"), nil)
	if !strings.Contains(got, "## The chat thread\n"+contract) {
		t.Error("a chat-born session's file has no thread contract")
	}
	web := capabilities.Default(RoleBrainstorm)
	ii.Grants = &web
	if got := Instructions(RoleBrainstorm, "", ii); strings.Contains(got, "reply_in_thread") || strings.Contains(got, "## The chat thread") {
		t.Error("a web session's file names the thread contract")
	}
}

// The shell form of each dude tool the instruction files show, as
// cmd/dude parses it.
var toolCommands = map[string][]string{
	"list_tasks": {"dude task list"}, "list_epics": {"dude epic list"}, "list_repositories": {"dude repo list"},
	"create_task": {"dude task create"}, "search_memory": {"dude memory search"}, "get_memory": {"dude memory show"},
	"remember": {"dude memory add"}, "emit_event": {"dude event"}, "run_diff": {"dude diff"},
	"request_repository": {"dude repo request"}, "ask_person": {"dude ask"}, "list_machine_sizes": {"dude machine sizes"},
	"request_machine": {"dude machine request"}, "message": {"dude message"}, "wait_for_reply": {"dude wait"},
	"note": {"dude note"}, "feedback": {"dude feedback"}, "feedback_reply": {"dude feedback reply"},
	"feedback_resolve": {"dude feedback resolve"}, "reply_on_pull_request": {"dude pr reply"}, "findings": {"dude findings"},
	"pull_requests": {"dude prs"}, "start_phase": {"dude phase start"}, "start_agent": {"dude agent start"}, "start_agents": {"dude agent cohort"}, "read_run": {"dude run inspect"},
	"steer": {"dude steer"}, "restart_run": {"dude restart"}, "stop_run": {"dude stop"}, "decide": {"dude decide"},
	"dismiss_finding": {"dude finding dismiss"}, "decide_escalation": {"dude escalation decide"},
	"update_task": {"dude task update"}, "publish": {"dude publish --message"}, "relate": {"dude relate"},
	"refresh_pull_requests": {"dude prs --refresh", "--refresh"}, "run_chat": {"dude chat"}, "limits": {"dude limits"},
	"request_limit": {"dude limit request"}, "verify": {"dude verify"}, "settings": {"dude settings"}, "wait_for": {"dude wait-for"},
	"recover_run": {"dude recover"},
}

// Prose in which a tool's name is an ordinary word, or a flag of another
// command, pinned as the exact phrase it occurs in. A tool name anywhere
// else in the file names the tool.
var notTheTool = map[string][]string{
	"decide": {"**People decide**", "and what you decide", "read what you need with your tools, then decide.",
		"start nothing and decide nothing", "whatever you decide", "only a person may decide", "the states that decide it"},
	"feedback": {"reviews and feedback, as dude last read them", "reviews and feedback, read from GitHub now",
		"come back as feedback.", "findings and feedback you are given",
		// pull_requests' feedback-id parameter, not the feedback tool.
		"name feedback ids for their whole text", "`dude prs [--feedback ID]...`"},
	// refresh_pull_requests' shell form is a flag of dude prs.
	"pull_requests": {"`dude prs --refresh`"},
	"findings": {"triages findings", "(some or all findings)", "report findings with a severity",
		"structured findings and tester verdicts", "Your findings go", "risks new findings", "after any findings",
		"are findings.", "role's findings or verdict", "on earlier findings", "Your output is findings", "resolve the findings", "report and findings"},
	"message": {"first message lists them", "default merge message", "a Chat message", "your next message", "--message M",
		"Each message reaches you", "comes to you as a message"},
	"note": {"not a note to leave", "a short note at each decision", "--note N", "(a note, optionally another tier)",
		"`note` is for an observation", "| low | note", "a design note", "and a note)",
		"in the note of the `decide next`"},
	"propose":  {"before you propose anything"},
	"publish":  {"`dude publish", "the files you publish", "publish the report", "publish the video", "Never publish code", "goes to the pull request when you publish"},
	"verify":   {"could not verify", "`--no-verify`", "a reason a person could verify"},
	"settings": {"and its own settings (which reviewers run"},
	// wait_for's shell form, not wait_for_reply's.
	"wait_for_reply": {"`dude wait-for"},
}

// Mentions of a tool the role's defaults never grant, which the goldens
// pin: the simplifier's checks line names ask_person, which no simplifier
// has. Known defects, not prose; each is its exact phrase.
var ungrantedInGoldens = map[string][]string{
	"simplifier/ask_person": {"If you cannot, ask with `ask_person`"},
}

// toolMentions are the places role's text names tool, by its name as a
// whole word or by its shell command, outside the excused phrases.
func toolMentions(text, role, tool string) []string {
	var excused [][2]int
	for _, phrase := range append(slices.Clone(notTheTool[tool]), ungrantedInGoldens[role+"/"+tool]...) {
		for at := 0; ; {
			i := strings.Index(text[at:], phrase)
			if i < 0 {
				break
			}
			excused = append(excused, [2]int{at + i, at + i + len(phrase)})
			at += i + len(phrase)
		}
	}
	var out []string
	for _, word := range append([]string{tool}, toolCommands[tool]...) {
		re := regexp.MustCompile(`(^|[^A-Za-z0-9_])(` + regexp.QuoteMeta(word) + `)($|[^A-Za-z0-9_])`)
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			if slices.ContainsFunc(excused, func(e [2]int) bool { return e[0] <= m[4] && m[5] <= e[1] }) {
				continue
			}
			out = append(out, fmt.Sprintf("%q in …%s…", word, text[max(0, m[4]-60):min(len(text), m[5]+40)]))
		}
	}
	return out
}

// instructionRuns are the instruction files a role's Run can have with
// dude's tools: its own, and an independent child's.
func instructionRuns(role string, grants *capabilities.Grants) map[string]InstructionsInput {
	in := InstructionsInput{Tools: true, CLI: true, Checkouts: true, Anywhere: role == RoleBrainstorm, Grants: grants,
		BlockingSeverities: []string{"blocking", "high"}}
	out := map[string]InstructionsInput{role: in}
	if role != RoleConductor && role != RoleBrainstorm {
		in.Child = true
		out[role+" child"] = in
	}
	return out
}

// For every role and every capability it has, a Run without that
// capability is never told of its tools: not by name, not by command,
// anywhere in its instruction file.
func TestAnInstructionFileNamesNoToolOfACapabilityItLacks(t *testing.T) {
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		for _, c := range capabilities.All {
			if !defaults.Has(c.Key) || len(c.Tools) == 0 {
				continue
			}
			less := defaults.Without(c.Key)
			for name, in := range instructionRuns(role, &less) {
				got := Instructions(role, "correctness", in)
				for _, tool := range c.Tools {
					for _, m := range toolMentions(got, role, tool) {
						t.Errorf("%s without %s names %s: %s", name, c.Key, tool, m)
					}
				}
			}
		}
	}
}

// A Run given dude's tools but no capability that grants one reads what a
// Run without dude's tools reads, and is told of no tool.
func TestARunWithToolsButNoGrantsIsToldItHasNone(t *testing.T) {
	var none capabilities.Grants
	for _, role := range PromptRoles {
		for name, in := range instructionRuns(role, &none) {
			got := Instructions(role, "correctness", in)
			bare := in
			bare.Tools, bare.CLI = false, false
			if want := Instructions(role, "correctness", bare); got != want {
				t.Errorf("%s with no grants differs from its file without dude's tools", name)
			}
			if !strings.Contains(got, "This Run has none of dude's tools:") && !in.Child {
				t.Errorf("%s with no grants is not told it has no tools", name)
			}
			for _, c := range capabilities.All {
				for _, tool := range c.Tools {
					for _, m := range toolMentions(got, role, tool) {
						t.Errorf("%s with no grants names %s: %s", name, tool, m)
					}
				}
			}
		}
	}
}

func capabilityUnlocking(tool string) capabilities.Key {
	for _, c := range capabilities.All {
		if slices.Contains(c.Tools, tool) {
			return c.Key
		}
	}
	return ""
}

// The conductor's instruction file without checks.decide, and with it but
// without verify and runs.read, as goldens: decide_checks' paragraph names
// only what the Run was given.
func TestGoldenInstructionsChecksDecide(t *testing.T) {
	for name, less := range map[string]capabilities.Grants{
		"instructions-conductor-without-checks":        capabilities.Default(RoleConductor).Without(capabilities.ChecksDecide),
		"instructions-conductor-checks-without-verify": capabilities.Default(RoleConductor).Without(capabilities.Verify, capabilities.RunsRead),
	} {
		in := goldenTask()
		in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
		in.Repositories = readOnlyRepos()
		ii := in.InstructionsInput()
		ii.Grants = &less
		golden(t, name, Instructions(RoleConductor, "correctness", ii))
	}
}

// The conductor's instruction file without conduct.asks, as a golden: the
// wording a conductor that can neither forward a reviewer's question nor
// decide a repository request reads.
func TestGoldenInstructionsWithoutHeldAsks(t *testing.T) {
	less := capabilities.Default(RoleConductor).Without(capabilities.AsksHeld)
	in := goldenTask()
	in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
	in.Repositories = readOnlyRepos()
	ii := in.InstructionsInput()
	ii.Grants = &less
	golden(t, "instructions-conductor-without-held-asks", Instructions(RoleConductor, "correctness", ii))
}

// The conductor's "when CI is red" paragraph is read only with
// github_check_log granted (github.read), as a golden without it; with it,
// the paragraph names the rerun and github_branch_runs it was given.
func TestGoldenInstructionsWithoutGitHubRead(t *testing.T) {
	const red = "When CI is red, read the failing job's log before deciding anything."
	in := goldenTask()
	in.Tools, in.CLI, in.BlockingSeverities = true, true, []string{"blocking", "high"}
	in.Repositories = readOnlyRepos()
	full := in.InstructionsInput()
	if got := Instructions(RoleConductor, "correctness", full); !strings.Contains(got, red) ||
		!strings.Contains(got, "use the commit's one rerun (`rerun_failed_checks`) before asking anyone") ||
		!strings.Contains(got, "look at the base branch's recent CI (`github_branch_runs`)") {
		t.Errorf("a conductor granted github.read does not read the red CI paragraph:\n%s", got)
	}
	// A second failure the same way: the head's infrastructure rerun after
	// InfraRerunWait, with the log's line; a third, or refused, a person.
	for _, anchor := range []string{
		fmt.Sprintf("If it fails the same way, wait at least %d minutes from that rerun (`wait_for` with after), read the log again, and rerun once more with the evidence (infrastructure: the failed check's id and the exact log line that shows the cause)", int(InfraRerunWait.Minutes())),
		"dude checks the line is in that job's log, and that rerun needs no person.",
		"If it fails a third time, or the evidence is refused, ask a person (`request_limit`, or a question), quoting the log's lines.",
		"Never give that evidence for a test or assertion failure",
	} {
		if !strings.Contains(Instructions(RoleConductor, "correctness", full), anchor) {
			t.Errorf("the red CI paragraph does not say %q", anchor)
		}
	}
	less := capabilities.Default(RoleConductor).Without(capabilities.GitHubRead)
	ii := in.InstructionsInput()
	ii.Grants = &less
	got := Instructions(RoleConductor, "correctness", ii)
	if strings.Contains(got, red) || strings.Contains(got, "github_branch_runs") {
		t.Errorf("a conductor without github.read reads the red CI paragraph")
	}
	golden(t, "instructions-conductor-without-github-read", got)
}

// The epic-peers line is in the file of a writer that can both read its
// peers and message them, and of no other: reviewers, the simplifier and the
// tester read peers but never message, and a child has no epic of its own.
// The smallest-process line is the conductor's while it drives the delivery.
func TestThePeersAndSmallestProcessLinesFollowTheirTools(t *testing.T) {
	const peers, smallest = "- **Peers on an epic**: before you change", "- Choose the smallest process that proves"
	for _, c := range []struct {
		role        string
		without     capabilities.Key
		child       bool
		peers, size bool
	}{
		{role: RoleConductor, peers: true, size: true},
		{role: RoleConductor, without: capabilities.Coordination, size: true},
		{role: RoleConductor, without: capabilities.Conduct, peers: true},
		{role: "implementer", peers: true},
		{role: "implementer", without: capabilities.Coordination},
		{role: "implementer", child: true},
		{role: "fixer", peers: true},
		{role: "reviewer"},
		{role: "simplifier"},
		{role: "qa_browser"},
		{role: "investigator"},
	} {
		g := capabilities.Default(toolRoleOf(c.role))
		if c.without != "" {
			g = g.Without(c.without)
		}
		got := Instructions(c.role, "correctness", InstructionsInput{Tools: true, CLI: true, Checkouts: true, Grants: &g, Child: c.child})
		if strings.Contains(got, peers) != c.peers {
			t.Errorf("%s without %q child=%v: peers line %v, want %v", c.role, c.without, c.child, !c.peers, c.peers)
		}
		if strings.Contains(got, smallest) != c.size {
			t.Errorf("%s without %q child=%v: smallest-process line %v, want %v", c.role, c.without, c.child, !c.size, c.size)
		}
	}
}

// The lines a Run without GitHub reads, as they render.
const (
	noGitHubLine     = "This Run has no GitHub access:"
	workflowCheck    = "A check the task asks for that only a GitHub workflow can run"
	workflowExempt   = "or is the tester's or a GitHub workflow's, as above."
	failedCheck      = "- A failed check or one that will not run is a problem to solve before you finish"
	readerWorkflow   = "When the task asks for a workflow only GitHub can run"
	conductorRunsIt  = "the conductor, or a person when none decides the task, runs it"
	brainstormRule   = "The agents that write a task's code have no GitHub:"
	brainstormNoCrit = "write no acceptance criterion that only an agent with GitHub could meet"
)

var writerRoles = []string{"implementer", "fixer", "simplifier"}

// A Run without GitHub is told so, and how to report what only a workflow
// can run; a Run with GitHub (the conductor, the brainstorm) is not.
func TestOnlyARunWithoutGitHubIsToldItHasNone(t *testing.T) {
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		hasGitHub := defaults.Tool("run_workflow") || defaults.Tool("github_check_log")
		writer := slices.Contains(writerRoles, role)
		for name, in := range instructionRuns(role, &defaults) {
			got := Instructions(role, "correctness", in)
			if strings.Contains(got, noGitHubLine) == hasGitHub {
				t.Errorf("%s (GitHub %v): told it has no GitHub %v", name, hasGitHub, !hasGitHub)
			}
			if strings.Contains(got, workflowCheck) != (writer && !defaults.Tool("run_workflow")) {
				t.Errorf("%s: workflow-only check line %v", name, !(writer && !hasGitHub))
			}
		}
		if role == RoleConductor || role == RoleBrainstorm {
			if !hasGitHub {
				t.Errorf("%s: its defaults grant no GitHub", role)
			}
		}
	}
}

// The GitHub capabilities, each found by a tool the lines are gated on.
func gitHubCapabilities(t *testing.T) []capabilities.Capability {
	t.Helper()
	var out []capabilities.Capability
	for _, c := range capabilities.All {
		if slices.Contains(c.Tools, "run_workflow") || slices.Contains(c.Tools, "github_check_log") {
			out = append(out, c)
		}
	}
	for _, tool := range []string{"run_workflow", "github_check_log"} {
		if !slices.ContainsFunc(out, func(c capabilities.Capability) bool { return c.Key == capabilityUnlocking(tool) }) {
			t.Fatalf("no capability unlocks %s", tool)
		}
	}
	return out
}

// Either half of the no-GitHub gate lifts the no-GitHub line: any
// capability unlocking run_workflow or github_check_log, added alone to a
// Run's defaults. The workflow-only check line and the failed-check
// exemption are gated on run_workflow alone: a writer that can read CI but
// not dispatch a workflow still needs them.
func TestEachGitHubToolAloneLiftsItsLines(t *testing.T) {
	for _, c := range gitHubCapabilities(t) {
		dispatches := slices.Contains(c.Tools, "run_workflow")
		for _, role := range []string{"implementer", "fixer", "simplifier", "reviewer", "investigator", "qa_browser"} {
			g := capabilities.Of(append(slices.Clone(capabilities.Defaults[toolRoleOf(role)]), c.Key)...)
			writer := slices.Contains(writerRoles, role)
			for name, in := range instructionRuns(role, &g) {
				got := Instructions(role, "correctness", in)
				if strings.Contains(got, noGitHubLine) {
					t.Errorf("%s granted %s: told it has no GitHub", name, c.Key)
				}
				if strings.Contains(got, readerWorkflow) {
					t.Errorf("%s granted %s: told to say a workflow was not run", name, c.Key)
				}
				if want := writer && !dispatches; strings.Contains(got, workflowCheck) != want {
					t.Errorf("%s granted %s: workflow-only check line %v, want %v", name, c.Key, !want, want)
				}
				if want := writer && !dispatches; strings.Contains(got, workflowExempt) != want {
					t.Errorf("%s granted %s: failed-check exemption %v, want %v", name, c.Key, !want, want)
				}
			}
		}
	}
}

// A writer without run_workflow may leave a workflow-only check unsolved,
// in the child form and the other; a writer with it, and no other role,
// reads no such exemption.
func TestTheFailedCheckExemptionIsAWritersWithoutRunWorkflow(t *testing.T) {
	dispatch := capabilityUnlocking("run_workflow")
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		with := capabilities.Of(append(slices.Clone(capabilities.Defaults[toolRoleOf(role)]), dispatch)...)
		without := defaults.Without(dispatch)
		for _, c := range []struct {
			g    capabilities.Grants
			want bool
		}{{without, slices.Contains(writerRoles, role)}, {with, false}} {
			for _, child := range []bool{false, true} {
				if child && (role == RoleConductor || role == RoleBrainstorm) {
					continue
				}
				g := c.g
				in := InstructionsInput{Tools: true, CLI: true, Child: child, Grants: &g, BlockingSeverities: []string{"blocking", "high"}}
				got := Instructions(role, "correctness", in)
				if c.want && !strings.Contains(got, failedCheck) {
					t.Fatalf("%s child %v: no failed-check line", role, child)
				}
				form := "Reporting `fail` or `not-run` here does not pause the Run."
				if child {
					form = "If you cannot solve it, report it here as `fail` or `not-run`"
				}
				if c.want && !strings.Contains(got, form) {
					t.Errorf("%s child %v: not the failed-check line's own form", role, child)
				}
				if strings.Contains(got, workflowExempt) != c.want {
					t.Errorf("%s child %v run_workflow %v: failed-check exemption %v, want %v", role, child, g.Tool("run_workflow"), !c.want, c.want)
				}
			}
		}
	}
}

// The reviewer's and investigator's sentence is theirs alone; a session's
// investigator has no conductor to name, a task's has. The conductor and
// the brainstorm are never told they have no GitHub, even granted none:
// the role exclusion holds apart from the grant gate.
func TestTheNoGitHubLineIsScopedByRole(t *testing.T) {
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		want := role == "reviewer" || role == "investigator"
		for name, in := range instructionRuns(role, &defaults) {
			if got := Instructions(role, "correctness", in); strings.Contains(got, readerWorkflow) != want {
				t.Errorf("%s: the reviewer's and investigator's sentence %v, want %v", name, !want, want)
			}
		}
	}
	inv := capabilities.Default("investigator")
	for _, c := range []struct {
		in   InstructionsInput
		want bool
	}{
		{InstructionsInput{Tools: true, CLI: true, Child: true, SessionChild: true, Grants: &inv}, false},
		{InstructionsInput{Tools: true, CLI: true, Child: true, Grants: &inv}, true},
		{InstructionsInput{Tools: true, CLI: true, Grants: &inv}, true},
	} {
		got := Instructions("investigator", "correctness", c.in)
		if !strings.Contains(got, readerWorkflow) {
			t.Errorf("investigator child %v session %v: no workflow sentence", c.in.Child, c.in.SessionChild)
		}
		if strings.Contains(got, conductorRunsIt) != c.want {
			t.Errorf("investigator child %v session %v: conductor clause %v, want %v", c.in.Child, c.in.SessionChild, !c.want, c.want)
		}
	}
	for _, role := range []string{RoleConductor, RoleBrainstorm} {
		none := capabilities.Default(role).Without(capabilities.GitHubRead, capabilities.Conduct)
		if none.Tool("run_workflow") || none.Tool("github_check_log") {
			t.Fatalf("%s without GitHub still has a GitHub tool", role)
		}
		for name, in := range instructionRuns(role, &none) {
			if got := Instructions(role, "correctness", in); strings.Contains(got, noGitHubLine) {
				t.Errorf("%s granted no GitHub: told it has none", name)
			}
		}
	}
}

// The brainstorm writes the GitHub steps of a task it would have filed as
// the conductor's: with or without its tools, without propose and the
// session tools, and with a project prompt in place of its stance.
func TestTheBrainstormWritesWorkflowWorkAsTheConductors(t *testing.T) {
	bare := capabilities.Default(RoleBrainstorm).Without(capabilities.Session, capabilities.SessionName,
		capabilities.SessionAgents, capabilities.SessionCheckout)
	if bare.Tool("propose") {
		t.Fatal("the brainstorm without its session tools can still propose")
	}
	for name, in := range map[string]InstructionsInput{
		"tools":            {Tools: true, CLI: true, Anywhere: true},
		"no tools":         {},
		"project replaces": {Tools: true, CLI: true, Anywhere: true, ProjectPromptMode: "replace", ProjectPrompt: "x"},
		"no session tools": {Tools: true, CLI: true, Anywhere: true, Grants: &bare},
	} {
		got := Instructions(RoleBrainstorm, "", in)
		for _, want := range []string{brainstormRule, brainstormNoCrit} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: the brainstorm is not told %q", name, want)
			}
		}
	}
	if got := Instructions(RoleConductor, "", InstructionsInput{Tools: true, CLI: true}); strings.Contains(got, brainstormRule) {
		t.Error("the conductor reads the brainstorm's task-writing rule")
	}
}

// The pull request's own CI runs without the Run: no Run without GitHub is
// told to report it as a check, and each that is told of workflow-only
// checks is told it is not one (a not-run report of it would loop a
// delivery no conductor decides, and ask a conductor each time).
func TestNoRunReportsThePullRequestsCIAsACheck(t *testing.T) {
	const own = "The pull request's own CI runs without you"
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		for name, in := range instructionRuns(role, &defaults) {
			in.SessionChild = false
			got := Instructions(role, "correctness", in)
			for _, line := range strings.Split(got, "\n") {
				if !strings.Contains(line, "only a GitHub workflow") && !strings.Contains(line, "only GitHub can run") {
					continue
				}
				rest := strings.ReplaceAll(line, own, "")
				for _, bad := range []string{"CI on the pull request", "pull request's CI", "CI of the pull request"} {
					if strings.Contains(rest, bad) {
						t.Errorf("%s: a workflow-only check is %q: %s", name, bad, line)
					}
				}
			}
			told := strings.Contains(got, "A check the task asks for that only a GitHub workflow can run") ||
				strings.Contains(got, "When the task asks for a workflow only GitHub can run")
			if told && !strings.Contains(got, own) {
				t.Errorf("%s: told of workflow-only checks, not that the pull request's CI is not one", name)
			}
			if told != slices.Contains([]string{"implementer", "fixer", "simplifier", "reviewer", "investigator"}, role) {
				t.Errorf("%s: told of workflow-only checks %v", name, told)
			}
		}
	}
}

// Who runs a workflow-only check is said so that it holds with or without
// a conductor: a delivery no conductor decides rejects a not-run check, and
// a person runs it.
func TestWhoRunsAWorkflowOnlyCheckHoldsWithoutAConductor(t *testing.T) {
	const who = "the conductor, or a person when none decides the task, runs it"
	for _, role := range []string{"implementer", "fixer", "simplifier", "reviewer", "investigator"} {
		defaults := capabilities.Default(toolRoleOf(role))
		for name, in := range instructionRuns(role, &defaults) {
			got := Instructions(role, "correctness", in)
			if !strings.Contains(got, who) {
				t.Errorf("%s: not told %q", name, who)
			}
			if strings.Contains(got, "the conductor runs it") || strings.Contains(got, "the task's conductor runs it") {
				t.Errorf("%s: promised the conductor runs it", name)
			}
		}
	}
	got := Instructions(RoleBrainstorm, "", InstructionsInput{Tools: true, CLI: true, Anywhere: true})
	if !strings.Contains(got, "are the task's conductor's, or a person's when no conductor decides it.") {
		t.Error("the brainstorm is told a workflow is the conductor's alone")
	}
}

// A reviewer says a workflow it could not run in its reply, not as a
// finding (a finding goes to a fixer, who has no GitHub either); an
// investigator says it in its report.
func TestWhereAWorkflowNotRunIsSaid(t *testing.T) {
	for role, want := range map[string]string{
		"reviewer":     "Then say in your reply, not as a finding, that it was not run",
		"investigator": "Then say in your report that it was not run",
	} {
		defaults := capabilities.Default(role)
		for name, in := range instructionRuns(role, &defaults) {
			if got := Instructions(role, "correctness", in); !strings.Contains(got, want) {
				t.Errorf("%s: not told %q", name, want)
			}
		}
	}
}

// A workflow-only check's command is the workflow's file name, the same on
// every turn: a deferral holds for the exact command text it was given.
func TestAWorkflowOnlyChecksCommandIsTheWorkflowsFile(t *testing.T) {
	const want = "Its `command` is the workflow's file name (for example `nightly.yml`); keep that same command on later turns."
	for _, role := range writerRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		for name, in := range instructionRuns(role, &defaults) {
			if got := Instructions(role, "correctness", in); !strings.Contains(got, want) {
				t.Errorf("%s: not told %q", name, want)
			}
		}
	}
}

// What a workflow-only check is, is said once in a Run's file: in the
// workflow-check line for a writer, in the no-GitHub line for a reviewer
// and an investigator.
func TestAWorkflowOnlyCheckIsDefinedOnce(t *testing.T) {
	for _, role := range PromptRoles {
		defaults := capabilities.Default(toolRoleOf(role))
		for name, in := range instructionRuns(role, &defaults) {
			got := Instructions(role, "correctness", in)
			n := strings.Count(got, "(a manual or nightly workflow)")
			want := 0
			if slices.Contains(writerRoles, role) || role == "reviewer" || role == "investigator" {
				want = 1
			}
			if n != want {
				t.Errorf("%s: a workflow-only check defined %d times, want %d", name, n, want)
			}
		}
	}
}
