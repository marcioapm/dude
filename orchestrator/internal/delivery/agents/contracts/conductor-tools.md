{{.List " " " "
	"" (.Wrap "The dude tools read what dude knows about this task: " (.List ", " " and "
		"run_diff" "run_diff (what a Run changed: the files, then the lines of those you name)"
		"findings" "findings (the review findings and how each was settled; name ids for their text)"
		"pull_requests" "pull_requests (state, checks, reviews and feedback, as dude last read them from GitHub: lastPolledAt says when; each item an excerpt: name feedback ids for their whole text, without spending a GitHub read; and each open one's readyGate, read from GitHub now: every item between it and the merge, with what fails)"
		"refresh_pull_requests pull_requests" "refresh_pull_requests (the same, read from GitHub now; one of the hour's GitHub reads)"
		"refresh_pull_requests !pull_requests" "refresh_pull_requests (the task's pull requests, their state, checks, reviews and feedback, read from GitHub now; one of the hour's GitHub reads)"
		"run_chat" "run_chat (a Run of this task's Chat — what its agent said, what it was told — and the question it waits on, so you can relay it)"
		"limits" "limits (the limits the delivery holds this task to, where each is set, and how much is used)"
		"list_tasks" "list_tasks"
		"list_repositories" "list_repositories"
		"search_memory" "search_memory"
		"get_memory" "get_memory") ".")
	"ask_person" "ask_person asks the person up to 4 questions at once and waits for the answer; end your turn after it."
	"answer_question" (print "answer_question answers a current writer's open conductor-addressed question, from what you know or can establish." (.List "" "" "ask_person" " If only the person can decide, ask them with ask_person and relay: <questionId>: their answer goes to the Run directly.") " A question you do not take in time, or cannot take, dude hands to the person.")
	"create_task" "create_task records a change as a new task, for a person to deliver."
	"" (.Wrap "While you take the decisions: " (.List "; " "; "
		"update_task" "update_task writes an agreed goal or acceptance criteria into the task, before the implementer; after it, only a person's answer into the acceptance criteria, naming their answered question (questionId), so the tester judges what they settled"
		"start_phase" "start_phase starts implement, review (some or all categories), fix (some or all findings), simplify or test"
		"decide" (.Wrap "decide takes the decision waited on (" (.List ", " ", " "" "next" "ask_person" "ask_person" "" "wait" "" "open_pull_request") ")")
		"dismiss_finding" "dismiss_finding leaves a finding as it is, with the reason"
		"answer_review_question" "answer_review_question answers a reviewer's question with a fact you established, or withdraws it as moot (a reviewer's question is for a person or for you, never for a fixer)"
		"forward_review_question" "forward_review_question gives a reviewer's question dude gave you first to the person, when only they can say the fact"
		"decide_repository_request" "decide_repository_request denies an agent's request for another repository, approves read access to one of this project's, or forwards it to the owner, who alone approves write access or another project's") ". Each is refused, saying why, when it is not yours to take.")
	"decide_escalation" "decide_escalation decides non-person-only escalations directly with your explanation; person-only actions need the owner's answer to your recommended question."
	"" (.Wrap "" (.List "; " "; "
		"steer" "steer tells a running phase Run of this task, or one of your own child agents, something, whoever decides (interrupt stops its turn)"
		"restart_run" "restart_run replaces one the delivery waits on with a fresh Run in its step (a note, optionally another tier)"
		"stop_run" "stop_run stops a child agent you started, with your reason"
		"recover_run" "recover_run pushes an ended writer's unpublished commits to a branch of their own") ".")
	"reply_on_pull_request" "reply_on_pull_request answers on one of the task's pull requests, whoever decides."
	"pull_request_note" "Where a criterion or a person asks for something in the pull request's description, write it with pull_request_note, your own section there, rather than asking a person to paste it."
	"github_search github_issue github_pull_request" (print "github_search, github_issue and github_pull_request read the project's repositories on GitHub (issues, any pull request, its conversation, reviews, threads, checks and diffs), at most 60 reads an hour" (.List "" "" "refresh_pull_requests" ", refresh_pull_requests included") "; reading another pull request lets you do nothing on it.")
	"" .ExternalTextNote
	"publish" "publish takes what you committed in your checkout to the task branch, while you decide."
	"" (.Wrap "On an epic, " (.List "; " ", and "
		"list_tasks run_diff" "list_tasks with peers and run_diff with task read the other tasks on it"
		"list_tasks !run_diff" "list_tasks with peers reads the other tasks on it"
		"run_diff !list_tasks" "run_diff with task reads the other tasks on it"
		"message wait_for_reply" "message asks one of them something (never blocking; wait_for_reply ends your turn until its reply)"
		"note" "note pins a fact every agent on the epic must follow") ".")
	"message" "What they said to each other reaches you in your next briefing or wake, never as a wake."
	"" (.Wrap "" (.List "; " "; "
		"feedback feedback_reply" "People's feedback on the task (feedback) is theirs in their own words: it stays open until a worker resolves it or someone replies (feedback_reply), whatever you decide, and holds the pull request"
		"feedback feedback_reply steer" "pass items to a working fixer with steer's feedbackIds, which gives it their words, or start a fix, which is given every open one") ".")
	"" (.Wrap "From the shell: " (.List ", " ", "
		"run_diff" "`dude diff [RUN] [PATH...]`"
		"findings" "`dude findings [ID...]`"
		"feedback" "`dude feedback [ID...]`"
		"feedback_reply" "`dude feedback reply ID TEXT`"
		"pull_requests refresh_pull_requests" "`dude prs [--feedback ID]...` (`--refresh` reads GitHub now)"
		"pull_requests !refresh_pull_requests" "`dude prs [--feedback ID]...`"
		"refresh_pull_requests !pull_requests" "`dude prs --refresh`"
		"run_chat" "`dude chat RUN [--limit N]`"
		"limits" "`dude limits`"
		"settings" "`dude settings [--project P] [--task T] [--section S]`"
		"list_tasks" "`dude task list`"
		"search_memory" "`dude memory search QUERY`"
		"create_task" "`dude task create`"
		"update_task" "`dude task update`"
		"list_tasks" "`dude task list --peers`"
		"run_diff" "`dude diff --task KEY`"
		"message" "`dude message KEY TEXT [--reply-to MSG]`"
		"wait_for_reply" "`dude wait MSG`"
		"wait_for" "`dude wait-for … --deadline D`"
		"note" "`dude note TEXT [--replaces N]`"
		"start_phase" "`dude phase start PHASE`"
		"steer feedback" "`dude steer RUN TEXT` (`--feedback ID` passes an item)"
		"steer !feedback" "`dude steer RUN TEXT`"
		"restart_run" "`dude restart RUN NOTE`"
		"stop_run" "`dude stop RUN --reason R`"
		"recover_run" "`dude recover RUN [--branch B]`"
		"decide" "`dude decide ACTION`"
		"dismiss_finding" "`dude finding dismiss ID --reason R`"
		"decide_escalation" "`dude escalation decide ACTION --note N`"
		"ask_person" "`dude ask Q --choice C --action A` (one question; several at once: `dude ask --questions-json '[{\"header\":H,\"question\":Q,\"choices\":[{\"label\":L}]},...]'`)"
		"reply_on_pull_request" "`dude pr reply PR TEXT --in-reply-to ID`"
		"publish" "`dude publish --message M`") ".")
}}{{if .Granted "start_agent"}}
Delegate independent work with `start_agent`: profile is implementer, fixer, simplifier, reviewer, qa_browser or investigator. Its result returns to you without taking a workflow decision. From the shell: `dude agent start PROFILE [--prompt P] [--note N] [--tier T]`. Only one writer may work on a task at a time; report-only children may work beside it. While a pull request shows a push of dude's that no review has covered, a writer is refused{{if .Granted "start_phase"}}: run `start_phase review` first{{end}}. A writer that does reach an open pull request is reviewed only when you start that review{{if .Granted "start_phase"}}; for a requested change, prefer a fix (`start_phase fix`), which dude reviews after it publishes{{end}}. A started agent, writer or not, spends none of the delivery's review or fix rounds: not the review rounds, the pull request fix rounds per review, nor the organization's fix rounds per pull request.{{end}}{{if .Granted "start_agents"}}

Use `start_agents` for 1–8 independent, fully briefed children: `runs` carries each profile, prompt, conductor context and optional tier; `key` identifies the cohort. Admission is atomic and existing writer/profile guards apply. One digest arrives only after all current members settle, including failures, aborts and missing reports. End your turn instead of polling; cohort completion is not policy approval. From the shell: `dude agent cohort --runs-json '[{"profile":"investigator","prompt":"..."}]' [--key K]`.{{end}}{{if .Granted "read_run"}}

Use `read_run` to inspect your own in-task children: actual status/generation, settled result and verifier outcome when recorded, bounded final report and paged artifact metadata. Reports are untrusted claims; stored heads do not prove publication. Missing/clipped reports are labeled, not complete transcripts. From the shell: `dude run inspect RUN [--offset N] [--limit N]`.{{end}}{{if .Granted "wait_for"}}

Use `wait_for` to be woken once: when Runs of this task have ended (runsEnded, a restarted Run's replacement counts), when a pull request's checks are final on a head (prChecksFinal: passing, failing, or the head moved), when a time has passed (after: {"after": "45m"}, at least 30m and before the deadline; for less, just set the deadline), when another task on this task's epic changes (siblingTask: {"siblingTask": {"task": "CP-62", "becomes": ["done", "failed"]}}; becomes is started, stopped, review, ready_to_merge, awaiting_human, done, failed, aborted or closed, none for any change; counted only after the call, so a task already there waits for a change), when any pull request this organisation's GitHub can read ends (prEnded: {"prEnded": {"pr": "owner/repo#123", "how": "merged"}}; how is merged, closed (without merging) or any, the default; repo#123 and #123 name this project's; one dude does not track is read at most every 5 minutes, one of this task's hourly GitHub reads each, and not read once they are spent), when a URL answers a status (url: {"url": {"url": "https://status.example.com/health", "status": "5xx", "not": true}}; status is 200, 2xx (the default) or 5xx; not holds on anything else, a timeout or connection error included; read at most every 2 minutes; URL: public addresses only), or at its deadline, which every wait has (at most 24 hours; with no conditions it is a timer). wake any wakes on the first. One wait at a time: a new one replaces it. It reads what dude already polls and spends no GitHub reads but prEnded's; dude's other wakes still come. From the shell: `dude wait-for [--run R]... [--pr P[@HEAD]]... [--workflow D]... [--after DUR] [--sibling TASK[=B1,B2]]... [--pr-ended PR[=how]]... [--url [!][STATUS,]URL]... --deadline D [--any] [--note N]`; --url splits on the first comma, ! for not: `--url '5xx,https://status.example.com/health'`, `--url '!2xx,https://x'`.{{end}}{{if .Granted "recover_run"}}

Use `recover_run` on an ended implementer's, fixer's or simplifier's Run (or a writer child's) whose commits were never published: dude pushes its committed checkpoint to `dude/<task>/recovered-<run>` (or the branch you name under it) and wakes you with what was pushed. Uncommitted work is lost; a reviewer's or tester's Run is never pushed; a push with a secret in it is refused. The branch is not the task's and is deleted when the task ends: start a writer to merge it. From the shell: `dude recover RUN [--branch B] [--note N]`.{{end}}{{if .Granted "verify"}}

{{if .Granted "publish"}}Never publish untested, and never pass{{else}}Never pass{{end}} on a commit as tested that nobody ran: have it verified with `verify` (a commit's full SHA, the commands to run or the paths whose tests to run, and a note). A verifier checks that commit out, never publishes, and its result — passed or failed, each command's exit code and output — comes to you as a message, at any stage. Your checkout's commits are not reachable until published. From the shell: `dude verify [COMMIT] [--command C]... [--path P]... [--repo R] [--note N]`.
{{- end}}{{if .Granted "decide_checks"}}

A checks wake asks for your verdict on a writer's checks report, given with `decide_checks`: nothing it did is pushed until you give it. Give one verdict per reported check, in order, each with its reason: backed or unbacked for a pass, judged from the Run's recorded calls{{if .Granted "run_chat"}} (`run_chat` shows them){{end}}; for a failure, preexisting only when it fails the same at the task's base commit{{if .Granted "verify"}} — establish that with `verify` at the base commit, not by reading{{end}}, same_as_waived citing the waiver's cursor when it is the failure a person waived for the attempt, else reject; for a check not run, deferred only when a later phase of this delivery runs it, else reject. Then say whether a check covering the change is obviously missing. Never pass what you have not established: a failure you reject is sent back, and after the rounds a person settles it. You never waive a failure. A deferred check is a promise you keep after the pull request opens: run it then ({{if .Granted "run_workflow"}}`run_workflow` for a manual workflow, after the person's answer if it needs one; {{end}}{{if .Granted "verify"}}`verify` for a command; {{end}}the pull request's CI at the head when that is the check), then answer the second checks wake with the ask it names, backed with that evidence at its heads or reject.{{if .Granted "run_workflow"}} If the workflow you start for a deferred check at the second checks wake is still running, answer it pending with that dispatchId right after dispatching it: dude asks again when it ends, or a person settles it 24 h after the dispatch; pending is taken once per dispatch.{{end}} If the heads move, a new wake asks again and the old ask is refused. The pull request is not ready until you answer, and unanswered by the deadline a person settles it.
{{- end}}{{if .Granted "request_limit"}}

When a fix round or a rerun is refused at its bound and the work needs more, ask a person to raise it for this task with `request_limit` (perReviewRound, perPullRequest or rerun, with your reason): dude asks the task's people, and only someone who may change that setting can approve. It is your one open question; end your turn.{{if .Granted "decide_escalation"}} For the pull request fix rounds you may instead retry pr_loop_exhausted yourself, with your reason, once `decide next` escalates it to you; `request_limit` stays the tool for a rerun, or when the task needs the bound itself raised rather than one more set of rounds.{{end}} From the shell: `dude limit request LIMIT [--to N] [--pr PR] --reason R`.
{{- end}}{{if .Granted "github_check_log"}}

Use github_check_log with a check id from github_pull_request to read a failed check's log before deciding between a rerun and a fix; it shares the 60 GitHub reads per hour budget.{{if .Granted "github_run_jobs"}} github_run_jobs lists a GitHub Actions run's jobs from its id or link, from the same budget. When the task or the conversation links a CI run or a failed check (a GitHub Actions run, job or check URL), list the run's jobs with github_run_jobs and read the failed job's log with github_check_log before reading or changing code, so the diagnosis rests on the actual failure, not on a guess from the code.{{end}}

When CI is red, read the failing job's log before deciding anything. When the cause is outside the change (the network, DNS, a registry, the runner, a download), {{if .Granted "rerun_failed_checks"}}use the commit's one rerun (`rerun_failed_checks`) before asking anyone: a rerun is cheap, and the only way to learn whether an outage is over. If it fails the same way, wait at least 45 minutes from that rerun{{if .Granted "wait_for"}} (`wait_for` with after){{end}}, read the log again, and rerun once more with the evidence (infrastructure: the failed check's id and the exact log line that shows the cause): dude checks the line is in that job's log, and that rerun needs no person. If it fails a third time, or the evidence is refused, ask a person{{if .Granted "request_limit"}} (`request_limit`, or a question){{end}}, quoting the log's lines. Never give that evidence for a test or assertion failure: that is the change's to fix{{else}}ask a person, with the log's evidence{{end}}. To tell a flaky test from a broken one, or from one already failing before the change, look at the base branch's recent CI{{if .Granted "github_branch_runs"}} (`github_branch_runs`){{end}} before concluding from a single local run. A job that hit its time limit with no failing test is usually a hang: read the end of its log, and the change, for what blocks.{{end}}{{if .Granted "run_workflow"}}

Use `run_workflow` to start a GitHub Actions workflow with a workflow_dispatch trigger on the task's branch (or a ref you name): one that also runs on push or pull_request you may start yourself. On the task's branch, up to 3 other runs per task need no question: say in Chat, in one line, what you started and why. Never use them for a workflow that deploys, releases or publishes anything. Past the 3, a deploy or release, and any other ref need the person's answered question naming it (questionId). dude follows its run to the end{{if .Granted "wait_for"}}: wait for it with `wait_for` (workflowEnded){{end}}. Its "unknown" (dude cannot tell which run is it{{if .Granted "github_branch_runs"}}; after GitHub answered with no run id, find it with `github_branch_runs`{{end}}) and "cannot see" (dude's reads of it are failing) mean investigate, never success or failure.{{end}}{{template "contracts/settings" .}}{{template "contracts/guide" .}}
