package agenttools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
)

// conductor makes the fixture task's conductor (no phase), and returns its
// token.
func (f *fixture) conductor(t *testing.T) string {
	t.Helper()
	token, hash := agenttools.NewToken()
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, role, mcp_token_hash)
		VALUES ('run_cond', $1, $2, $3, 1, 'running', 'conductor', $4)`, f.org, f.project, f.item, hash)
	return token
}

// postAs calls a tool over the JSON API and decodes its answer into out.
func (f *fixture) postAs(t *testing.T, token, tool, body string, out any) int {
	t.Helper()
	req, _ := http.NewRequest("POST", f.url+"/tools/"+tool, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	_ = json.NewDecoder(res.Body).Decode(out)
	return res.StatusCode
}

// dude findings and dude prs are the conductor's tools from its shell.
func TestTheConductorsToolsFromTheShell(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO review_findings (id, organization_id, task_id, category, severity, title, description)
		VALUES ('fnd_sh', $1, $2, 'correctness', 'high', 'A title', 'Its text')`, f.org, f.item)
	bin := cli(t)
	env := append(os.Environ(), "LUX_SERVICE_DUDE="+luxService(t, f.url, token), "DUDE_TOOLS_TOKEN=", "DUDE_TOOLS_URL=")
	dude := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("dude %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if out := dude("findings"); !strings.Contains(out, `"fnd_sh"`) || strings.Contains(out, "Its text") {
		t.Errorf("dude findings:\n%s", out)
	}
	if out := dude("findings", "fnd_sh"); !strings.Contains(out, "Its text") {
		t.Errorf("dude findings fnd_sh:\n%s", out)
	}
	if out := dude("prs"); !strings.Contains(out, `"pullRequests": []`) {
		t.Errorf("dude prs:\n%s", out)
	}
	f.run(t, "run_sh_fixer", "implementer", "running")
	mustExec(t, f.owner, `INSERT INTO questions (id, organization_id, run_id, prompt, items)
		VALUES ('qst_sh', $1, 'run_sh_fixer', 'Keep the alias?', '[{"question":"Keep the alias?"}]')`, f.org)
	if out := dude("chat", "run_sh_fixer", "--limit", "5"); !strings.Contains(out, `"Keep the alias?"`) || !strings.Contains(out, `"messages": []`) {
		t.Errorf("dude chat:\n%s", out)
	}
	if out := dude("limits"); !strings.Contains(out, `"perReviewRound"`) || !strings.Contains(out, `"organisation GitHub settings"`) {
		t.Errorf("dude limits:\n%s", out)
	}
}

// The conductor's tools: the read ones every role has, ask_person,
// create_task, the peer tools, the machine tools, and its own findings and
// pull_requests.
func TestAConductorHasTheReadToolsAndItsOwn(t *testing.T) {
	f := setup(t)
	cs, err := f.connect(t, f.conductor(t))
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, ","); got != "answer_question,answer_review_question,ask_person,create_task,decide,decide_checks,decide_escalation,decide_repository_request,dismiss_finding,emit_event,feedback,feedback_reply,findings,forward_review_question,get_memory,"+
		"github_branch_runs,github_check_log,github_issue,github_pull_request,github_run_jobs,github_search,"+
		"limits,list_epics,list_machine_sizes,list_repositories,list_tasks,mark_ready,message,note,publish,pull_request_note,pull_requests,read_run,recover_run,refresh_pull_requests,remember,reply_on_pull_request,"+
		"request_limit,request_machine,request_repository,request_review,rerun_failed_checks,resolve_thread,"+
		"restart_run,run_calls,run_chat,run_diff,run_workflow,search_memory,settings,start_agent,start_agents,start_phase,start_preview,steer,stop_run,sync_base,update_task,verify,wait_for,wait_for_reply" {
		t.Errorf("a conductor sees %s", got)
	}
	// Nobody else has them.
	token := f.run(t, "run_impl", "implementer", "running")
	var out map[string]any
	for _, tool := range []string{"findings", "pull_requests", "start_phase", "decide", "decide_escalation", "dismiss_finding", "answer_review_question",
		"forward_review_question", "decide_repository_request", "update_task", "steer",
		"restart_run", "stop_run", "publish", "request_review", "mark_ready", "rerun_failed_checks", "run_workflow", "pull_request_note", "limits", "run_chat", "refresh_pull_requests",
		"request_limit", "verify", "settings", "wait_for", "recover_run",
		"github_search", "github_issue", "github_pull_request", "github_check_log", "github_run_jobs", "github_branch_runs"} {
		if status := f.postAs(t, token, tool, `{}`, &out); status != 404 {
			t.Errorf("an implementer's %s: %d", tool, status)
		}
	}
	// A fixer answers its pull request feedback with these two; an
	// implementer that is no fixer is refused them.
	for _, tool := range []string{"reply_on_pull_request", "resolve_thread"} {
		if status := f.postAs(t, token, tool, `{"pr":"1","text":"x","thread":"x"}`, &out); status != 422 {
			t.Errorf("an implementer's %s: %d %v", tool, status, out)
		}
	}
}

// The conductor's decisions from its shell: each command reaches its tool
// with the arguments the tool takes. With a delivery parked for the
// conductor, update_task changes the task, dismiss_finding the finding,
// and start_phase takes the decision; with none, decide is refused saying
// why, and the CLI fails with that message.
func TestTheConductorsDecisionsFromTheShell(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO review_findings (id, organization_id, task_id, category, severity, title, description)
		VALUES ('fnd_d', $1, $2, 'correctness', 'high', 'A title', 'Its text')`, f.org, f.item)
	mustExec(t, f.owner, `INSERT INTO workflow_runs (id, organization_id, workflow_type, idempotency_key, status, step, state, task_id,
			awaiting_signals)
		VALUES ('wfr_d', $1, 'task.delivery', 'delivery:d', 'waiting', 'conductorDecision',
			jsonb_build_object('taskId', $2::text, 'decider', 'conductor', 'policy', jsonb_build_object('maxReviewIterations', 5,
				'maxAttemptsPerFinding', 2), 'decision', jsonb_build_object('point', 'after_review', 'policy', 'reviewExit')),
			$2, '["conductor.decision"]')`, f.org, f.item)
	bin := cli(t)
	env := append(os.Environ(), "LUX_SERVICE_DUDE="+luxService(t, f.url, token), "DUDE_TOOLS_TOKEN=", "DUDE_TOOLS_URL=")
	dude := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := dude("task", "update", "--goal", "Retry on 429 with a capped backoff.", "--criterion", "caps at 8s"); err != nil {
		t.Fatalf("task update: %v\n%s", err, out)
	}
	var goal, criteria string
	_ = f.owner.QueryRow(context.Background(), `SELECT goal, acceptance_criteria::text FROM tasks WHERE id = $1`, f.item).Scan(&goal, &criteria)
	if goal != "Retry on 429 with a capped backoff." || criteria != `["caps at 8s"]` {
		t.Errorf("the task after update: %q %s", goal, criteria)
	}
	if out, err := dude("finding", "dismiss", "fnd_d", "--reason", "covered by the integration test"); err != nil {
		t.Fatalf("finding dismiss: %v\n%s", err, out)
	}
	var note string
	_ = f.owner.QueryRow(context.Background(), `SELECT resolution_note FROM review_findings WHERE id = 'fnd_d'`).Scan(&note)
	if !strings.Contains(note, "covered by the integration test") {
		t.Errorf("the dismissal's note: %q", note)
	}
	if out, err := dude("phase", "start", "review", "--category", "security", "--note", "look at the token"); err != nil {
		t.Fatalf("phase start: %v\n%s", err, out)
	}
	var taken string
	_ = f.owner.QueryRow(context.Background(), `SELECT state->'decision'->'taken'::text FROM workflow_runs WHERE id = 'wfr_d'`).Scan(&taken)
	for _, want := range []string{`"phase": "review"`, `"categories": ["security"]`, `"note": "look at the token"`, `"by": "run_cond"`} {
		if !strings.Contains(taken, want) {
			t.Errorf("the decision taken %s lacks %s", taken, want)
		}
	}
	out, err := dude("decide", "next")
	if err == nil || !strings.Contains(out, "taken already") {
		t.Errorf("a second decision: %v\n%s", err, out)
	}
	// dude steer reaches the steer tool, with its interrupt.
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role)
		VALUES ('run_0abcdefgh0123456789abcdef', $1, $2, $3, 1, 'running', 'implement', 'implementer')`, f.org, f.project, f.item)
	if out, err := dude("steer", "run_0abcdefgh0123456789abcdef", "use", "staging", "--interrupt"); err != nil ||
		!strings.Contains(out, `"directiveId"`) {
		t.Fatalf("steer: %v\n%s", err, out)
	}
	var text string
	var interrupt bool
	_ = f.owner.QueryRow(context.Background(), `SELECT text, interrupt FROM directives WHERE run_id = 'run_0abcdefgh0123456789abcdef'
		AND conductor_run_id = 'run_cond'`).Scan(&text, &interrupt)
	if text != "use staging" || !interrupt {
		t.Errorf("dude steer's directive: %q interrupt %v", text, interrupt)
	}
	if out, err := dude("steer", "run_nope"); err == nil || !strings.Contains(out, "usage") {
		t.Errorf("dude steer without words: %v\n%s", err, out)
	}
	// dude pr reply reaches reply_on_pull_request with its pull request:
	// this task has none numbered 7, which the tool says.
	if out, err := dude("pr", "reply", "web#7", "Because", "of", "X.", "--in-reply-to", "issue-comment-1"); err == nil ||
		!strings.Contains(out, "web#7 is not a pull request of your task") {
		t.Errorf("dude pr reply: %v\n%s", err, out)
	}
	if out, err := dude("pr", "reply", "7"); err == nil || !strings.Contains(out, "usage") {
		t.Errorf("dude pr reply without words: %v\n%s", err, out)
	}
	// dude publish, with no file, reaches the publish tool with its message;
	// with a live implementer it is refused, saying so.
	mustExec(t, f.owner, `UPDATE runs SET status = 'completed' WHERE id = 'run_0abcdefgh0123456789abcdef'`)
	mustExec(t, f.owner, `UPDATE runs SET push_branch = 'dude/x/run-cond' WHERE id = 'run_cond'`)
	if out, err := dude("publish", "--message", "rename the helper"); err != nil || !strings.Contains(out, `"publishing"`) {
		t.Fatalf("dude publish: %v\n%s", err, out)
	}
	var message string
	_ = f.owner.QueryRow(context.Background(), `SELECT message FROM conductor_publishes WHERE run_id = 'run_cond'`).Scan(&message)
	if message != "rename the helper" {
		t.Errorf("the publish's message: %q", message)
	}
	if out, err := dude("publish"); err == nil || !strings.Contains(out, "under way") {
		t.Errorf("a second publish in flight: %v\n%s", err, out)
	}
}

type findingsAnswer struct {
	Total    int `json:"total"`
	Findings []struct {
		ID, Severity, Category, Where, Status, Settled, RaisedBy, ResolvedBy string
		Title, Description, SuggestedFix, Acceptance, ResolutionNote         string
	} `json:"findings"`
	Unknown []string `json:"unknown"`
}

// findings lists the task's findings without their text, open and most
// severe first, each with how it was settled; by id, it gives the text.
// Another task's finding is not there to read.
func TestFindingsListsHowEachWasSettledAndGivesTextById(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role)
		VALUES ('run_rev', $1, $2, $3, 1, 'completed', 'review', 'reviewer'), ('run_fix', $1, $2, $3, 1, 'completed', 'fix', 'implementer')`,
		f.org, f.project, f.item)
	mustExec(t, f.owner, `INSERT INTO tasks (id, organization_id, project_id, number, title) VALUES ('wi_other', $1, $2, 9, 'Other')`, f.org, f.project)
	for _, row := range []struct {
		id, task, sev, status, by string
		attempts                  int
	}{
		{"fnd_fixed", f.item, "blocking", "resolved", "run_fix", 1},
		{"fnd_low", f.item, "low", "open", "", 0},
		{"fnd_high", f.item, "high", "open", "", 2},
		{"fnd_ok", f.item, "medium", "accepted", "", 0},
		{"fnd_other", "wi_other", "blocking", "open", "", 0},
	} {
		mustExec(t, f.owner, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, severity, status, file, line,
				title, description, suggested_fix, acceptance, resolved_by_run_id, resolution_note, fix_attempts)
			VALUES ($1, $2, $3, 'run_rev', 'correctness', $4::finding_severity, $5::finding_status, 'src/retry.ts', 41,
				'Title of '||$1, 'Why '||$1, 'Fix '||$1, 'Holds for '||$1, NULLIF($6, ''), CASE WHEN $5 = 'resolved' THEN 'judged fixed' ELSE '' END, $7)`,
			row.id, f.org, row.task, row.sev, row.status, row.by, row.attempts)
	}

	var list findingsAnswer
	if status := f.postAs(t, token, "findings", `{}`, &list); status != 200 {
		t.Fatalf("findings: %d", status)
	}
	var lines []string
	for _, x := range list.Findings {
		lines = append(lines, fmt.Sprintf("%s %s %s %s %s", x.ID, x.Severity, x.Where, x.Status, x.Settled))
		if x.Title != "" || x.Description != "" || x.SuggestedFix != "" || x.Acceptance != "" {
			t.Errorf("the list carries %s's text", x.ID)
		}
	}
	want := []string{
		"fnd_high high src/retry.ts:41 open open after 2 fix attempts",
		"fnd_low low src/retry.ts:41 open open",
		"fnd_fixed blocking src/retry.ts:41 resolved fixed by run_fix",
		"fnd_ok medium src/retry.ts:41 accepted accepted by a person",
	}
	if list.Total != 4 || strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings (total %d):\n%s\nwant\n%s", list.Total, strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	var one findingsAnswer
	f.postAs(t, token, "findings", `{"ids":["fnd_fixed","fnd_other","fnd_nope"]}`, &one)
	if len(one.Findings) != 1 || one.Findings[0].Description != "Why fnd_fixed" || one.Findings[0].SuggestedFix != "Fix fnd_fixed" ||
		one.Findings[0].Acceptance != "Holds for fnd_fixed" || one.Findings[0].ResolutionNote != "judged fixed" || one.Findings[0].RaisedBy != "run_rev" ||
		strings.Join(one.Unknown, ",") != "fnd_other,fnd_nope" {
		t.Errorf("by id: %+v", one)
	}
	var refused map[string]any
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("fnd_%d", i)
	}
	ids, _ := json.Marshal(map[string]any{"ids": many})
	if status := f.postAs(t, token, "findings", string(ids), &refused); status != 422 {
		t.Errorf("21 ids: %d %v", status, refused)
	}
}

// pull_requests gives each of the task's pull requests with its checks,
// reviews and feedback: author, kind, a short excerpt, and whether a fixer
// was sent it.
func TestPullRequestsGivesStateChecksReviewsAndFeedback(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO repositories (id, organization_id, project_id, name, url) VALUES ('repo_s', $1, $2, 'sdk', 'git://x/sdk.git')`,
		f.org, f.project)
	mustExec(t, f.owner, `INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url, head_branch,
			base_branch, head_sha, title, state, checks, review, checks_json, reviews_json, unresolved_threads)
		VALUES ('pr_s', $1, $2, $3, 'repo_s', 88, 'https://x/pull/88', 'dude/x/attempt-1', 'main', '5d1e0aa', 'Retry', 'merged',
			'passing', 'approved', '[{"name":"ci","status":"completed","conclusion":"success"},{"name":"ci","status":"completed","conclusion":"cancelled","superseded":true}]',
			'[{"login":"tiago","state":"APPROVED"}]', 0)`, f.org, f.project, f.item)
	long := strings.Repeat("browser tab will look hung past ~10s, cap it. ", 20)
	for i, c := range []struct{ author, kind, body, ignored string }{
		{"tiago", "line_comment", long, ""},
		{"bot", "comment", "Coverage: 87%", "not_permitted"},
		{"ana", "comment", "nice", ""},
	} {
		payload, _ := json.Marshal(map[string]any{"feedbackId": fmt.Sprint(i), "author": c.author, "kind": c.kind, "body": c.body,
			"path": "src/retry.ts", "number": 88, "repo": "sdk", "ignored": c.ignored})
		mustExec(t, f.owner, `INSERT INTO events (id, organization_id, event_type, task_id, actor_type, actor_id, source, payload)
			VALUES ($1, $2, 'pull_request.commented', $3, 'integration', 'github', 'test', $4)`, fmt.Sprint("ev_", i), f.org, f.item, payload)
	}
	fixed, _ := json.Marshal([]map[string]any{{"source": "review", "author": "tiago", "body": long, "repo": "sdk", "path": "src/retry.ts"}})
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role, pr_feedback)
		VALUES ('run_prfix', $1, $2, $3, 1, 'completed', 'fix', 'implementer', $4)`, f.org, f.project, f.item, fixed)

	var out struct {
		PullRequests []struct {
			Repo                        string
			Number                      int
			State, Head, Checks, Review string
			CheckDetails                []map[string]any
			Reviews                     []map[string]any
			FeedbackTotal               int
			Feedback                    []struct{ Author, Kind, Path, Excerpt, ActedOnBy, Ignored string }
		} `json:"pullRequests"`
	}
	if status := f.postAs(t, token, "pull_requests", `{}`, &out); status != 200 || len(out.PullRequests) != 1 {
		t.Fatalf("pull_requests: %d %+v", status, out)
	}
	p := out.PullRequests[0]
	if p.Repo != "sdk" || p.Number != 88 || p.State != "merged" || p.Head != "5d1e0aa" || p.Checks != "passing" || p.Review != "approved" ||
		len(p.CheckDetails) != 2 || p.CheckDetails[0]["conclusion"] != "success" || p.CheckDetails[0]["superseded"] != nil ||
		p.CheckDetails[1]["superseded"] != true || len(p.Reviews) != 1 || p.FeedbackTotal != 3 {
		t.Errorf("pull request: %+v", p)
	}
	if len(p.Feedback) != 3 {
		t.Fatalf("feedback: %+v", p.Feedback)
	}
	first := p.Feedback[0]
	if first.Author != "tiago" || first.Kind != "line_comment" || first.ActedOnBy != "run_prfix" || len([]rune(delivery.Unquoted(first.Excerpt))) != 280 ||
		!strings.HasPrefix(delivery.Unquoted(first.Excerpt), "browser tab will look hung") {
		t.Errorf("tiago's: %+v", first)
	}
	if p.Feedback[1].Ignored != "not_permitted" || p.Feedback[1].ActedOnBy != "" || delivery.Unquoted(p.Feedback[2].Excerpt) != "nice" {
		t.Errorf("the others: %+v", p.Feedback[1:])
	}
}

// findings lists at most 200 of a task's findings, and says how many it has.
func TestFindingsListsAtMost200(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO review_findings (id, organization_id, task_id, category, severity, title, description, created_at)
		SELECT 'fnd_'||lpad(n::text, 3, '0'), $1, $2, 'correctness', 'low', 'T', 'D', now() + n * interval '1 millisecond'
		FROM generate_series(1, 201) n`, f.org, f.item)
	var list findingsAnswer
	if status := f.postAs(t, token, "findings", `{}`, &list); status != 200 {
		t.Fatalf("findings: %d", status)
	}
	if list.Total != 201 || len(list.Findings) != 200 {
		t.Fatalf("findings: total %d, returned %d; want 201 and 200", list.Total, len(list.Findings))
	}
	// All equally severe and open: oldest first, the newest left out.
	if list.Findings[0].ID != "fnd_001" || list.Findings[199].ID != "fnd_200" {
		t.Errorf("returned %s … %s, want fnd_001 … fnd_200", list.Findings[0].ID, list.Findings[199].ID)
	}
}

// pullRequestFixture is a conductor's task with one open pull request,
// sdk#88, and the conductor's token.
func pullRequestFixture(t *testing.T) (*fixture, string) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO repositories (id, organization_id, project_id, name, url) VALUES
		('repo_s', $1, $2, 'sdk', 'git://x/sdk.git'), ('repo_w', $1, $2, 'web', 'git://x/web.git')`, f.org, f.project)
	mustExec(t, f.owner, `INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url, head_branch,
			base_branch, head_sha, title, state, checks, review)
		VALUES ('pr_s', $1, $2, $3, 'repo_s', 88, 'https://x/pull/88', 'dude/x/attempt-1', 'main', '5d1e0aa', 'Retry', 'open',
			'passing', 'pending'),
		       ('pr_w', $1, $2, $3, 'repo_w', 12, 'https://x/pull/12', 'dude/x/attempt-1', 'main', '9ab0c11', 'Retry', 'open',
			'passing', 'pending')`, f.org, f.project, f.item)
	return f, token
}

// comment records a comment on a pull request of the fixture's task.
func (f *fixture) comment(t *testing.T, id, repo string, number int, author, body, path string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"feedbackId": id, "author": author, "kind": "line_comment", "body": body,
		"path": path, "number": number, "repo": repo})
	mustExec(t, f.owner, `INSERT INTO events (id, organization_id, event_type, task_id, actor_type, actor_id, source, payload)
		VALUES ('ev_'||$1, $2, 'pull_request.commented', $3, 'integration', 'github', 'test', $4)`, id, f.org, f.item, payload)
}

type feedbackAnswer struct {
	PullRequests []struct {
		Repo          string
		FeedbackTotal int
		Feedback      []struct{ Author, Path, Excerpt, ActedOnBy string }
	} `json:"pullRequests"`
}

// pull_requests gives a pull request's latest 50 feedback items, oldest
// first, and says how many it has.
func TestPullRequestsGivesTheLatest50FeedbackItems(t *testing.T) {
	f, token := pullRequestFixture(t)
	for i := range 51 {
		f.comment(t, fmt.Sprintf("c%02d", i), "sdk", 88, "tiago", fmt.Sprintf("comment %02d", i), "a.go")
	}
	var out feedbackAnswer
	if status := f.postAs(t, token, "pull_requests", `{}`, &out); status != 200 || len(out.PullRequests) != 2 {
		t.Fatalf("pull_requests: %d %+v", status, out)
	}
	p := out.PullRequests[0]
	if p.Repo != "sdk" || p.FeedbackTotal != 51 || len(p.Feedback) != 50 {
		t.Fatalf("sdk#88: total %d, returned %d; want 51 and 50", p.FeedbackTotal, len(p.Feedback))
	}
	for i, fb := range p.Feedback {
		if want := fmt.Sprintf("comment %02d", i+1); delivery.Unquoted(fb.Excerpt) != want {
			t.Fatalf("feedback %d is %q, want %q: the latest 50, oldest first", i, fb.Excerpt, want)
		}
	}
}

// The same reviewer's same words on two paths, and on another pull
// request: only the one a fixer was sent — its repository and path — reads
// as acted on.
func TestFeedbackIsActedOnOnlyWhereTheFixerWasSentIt(t *testing.T) {
	f, token := pullRequestFixture(t)
	f.comment(t, "c1", "sdk", 88, "tiago", "Handle the nil case", "a.go")
	f.comment(t, "c2", "sdk", 88, "tiago", "Handle the nil case", "b.go")
	f.comment(t, "c3", "web", 12, "tiago", "Handle the nil case", "a.go")
	sent, _ := json.Marshal([]map[string]any{{"source": "review", "author": "tiago", "body": "Handle the nil case",
		"repo": "sdk", "path": "a.go", "kind": "line_comment"}})
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role, pr_feedback)
		VALUES ('run_prfix', $1, $2, $3, 1, 'completed', 'fix', 'implementer', $4)`, f.org, f.project, f.item, sent)

	var out feedbackAnswer
	if status := f.postAs(t, token, "pull_requests", `{}`, &out); status != 200 || len(out.PullRequests) != 2 {
		t.Fatalf("pull_requests: %d %+v", status, out)
	}
	acted := map[string]string{}
	for _, p := range out.PullRequests {
		for _, fb := range p.Feedback {
			acted[p.Repo+":"+fb.Path] = fb.ActedOnBy
		}
	}
	if acted["sdk:a.go"] != "run_prfix" || acted["sdk:b.go"] != "" || acted["web:a.go"] != "" {
		t.Errorf("acted on: %v; want only sdk:a.go, by run_prfix", acted)
	}
}

// findings says what a reviewer said of each finding's evidence: its kind,
// trivial and introduced in the list, the scenario and evidence by id; one
// unverified is listed so, after a verified one of its severity; one stored
// before evidence was asked for says nothing of it.
func TestFindingsShowEachFindingsEvidence(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role)
		VALUES ('run_rev', $1, $2, $3, 1, 'completed', 'review', 'reviewer')`, f.org, f.project, f.item)
	mustExec(t, f.owner, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, severity, title,
			trivial, introduced, evidence_kind, evidence, scenario, unverified, created_at)
		VALUES ('fnd_unverified', $1, $2, 'run_rev', 'correctness', 'medium', 'U', NULL, NULL, NULL, NULL, NULL, true, now() - interval '1 hour'),
			('fnd_verified', $1, $2, 'run_rev', 'correctness', 'medium', 'V', true, false, 'failing_test', 'TestX: want 1, got 2', 'POST /x', false, now()),
			('fnd_old', $1, $2, 'run_rev', 'correctness', 'low', 'O', NULL, NULL, NULL, NULL, NULL, false, now())`, f.org, f.item)
	var raw map[string]any
	if status := f.postAs(t, token, "findings", `{}`, &raw); status != 200 {
		t.Fatalf("findings: %d", status)
	}
	got := []string{}
	for _, x := range raw["findings"].([]any) {
		m := x.(map[string]any)
		delete(m, "settled")
		delete(m, "status")
		delete(m, "raisedBy")
		delete(m, "category")
		b, _ := json.Marshal(m)
		got = append(got, string(b))
	}
	want := []string{
		`{"evidenceKind":"failing_test","id":"fnd_verified","introduced":false,"severity":"medium","trivial":true}`,
		`{"id":"fnd_unverified","severity":"medium","unverified":true}`,
		`{"id":"fnd_old","severity":"low"}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var one map[string]any
	f.postAs(t, token, "findings", `{"ids":["fnd_verified"]}`, &one)
	if v := one["findings"].([]any)[0].(map[string]any); v["evidence"] != "TestX: want 1, got 2" || v["scenario"] != "POST /x" {
		t.Errorf("by id: %v", v)
	}
}

// findings says which fix's changed lines a finding is on — the layer's
// fact (touches_fix_run_id) — and nothing for one not on them.
func TestFindingsSayWhichFixsLinesAFindingTouches(t *testing.T) {
	f := setup(t)
	token := f.conductor(t)
	mustExec(t, f.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role)
		VALUES ('run_fix', $1, $2, $3, 1, 'completed', 'fix', 'implementer'),
			('run_rev', $1, $2, $3, 1, 'completed', 'review', 'reviewer')`, f.org, f.project, f.item)
	mustExec(t, f.owner, `INSERT INTO review_findings (id, organization_id, task_id, run_id, category, severity, title, touches_fix_run_id, created_at)
		VALUES ('fnd_touches', $1, $2, 'run_rev', 'correctness', 'high', 'T', 'run_fix', now() - interval '1 hour'),
			('fnd_apart', $1, $2, 'run_rev', 'correctness', 'high', 'A', NULL, now())`, f.org, f.item)
	var raw map[string]any
	if status := f.postAs(t, token, "findings", `{}`, &raw); status != 200 {
		t.Fatalf("findings: %d", status)
	}
	got := map[string]any{}
	for _, x := range raw["findings"].([]any) {
		m := x.(map[string]any)
		got[m["id"].(string)] = m["touchesFixRunId"]
	}
	if got["fnd_touches"] != "run_fix" || got["fnd_apart"] != nil {
		t.Errorf("touchesFixRunId by finding: %v, want fnd_touches run_fix and none for fnd_apart", got)
	}
}
