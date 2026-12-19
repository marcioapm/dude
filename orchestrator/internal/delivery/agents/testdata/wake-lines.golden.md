## decision-waiting-start

Decision waiting: start: nothing has run yet.

## decision-waiting-implemented

Decision waiting: after implement. Run run_impl finished: 2 files changed.

## decision-waiting-reviewed

Decision waiting: after a review round.

## decision-waiting-fixed

Decision waiting: after a fix.

## decision-waiting-before-pr

Decision waiting: before the pull request.

## decision-waiting-pr-feedback

Decision waiting: pull request feedback.

## decision-waiting-unknown

Decision waiting: .

## fixer-answers-posted

Fixer run_fix's fix target@abc1234 is on the pull request, so dude posted its answers there: replied to line-comment-1, issue-comment-2; resolved line-comment-1; failed: line-comment-3: github 404: Not Found. Add to or correct them with reply_on_pull_request if they say more than the fix did.

## fixer-answers-withheld

Fixer run_fix's answers on the pull request were not posted: target#1's head 9999999 does not contain the published fix abc1234 (a force-push dropped it). Its fix target@abc1234 is not there; nothing it said was posted or resolved. Read its report (run_chat run_fix) and answer the comments yourself once a fix is on the pull request.

## fixer-answers-withheld-merged

Fixer run_fix's delivery ended with its answers held: the pull request was merged. Nothing it said was posted or resolved. Read its report (run_chat run_fix) if the comments still need an answer.

## fixer-answers-withheld-in-flight

Fixer run_fix's answers on the pull request were not posted: target#1's branch fix-1 is gone. Its fix target@abc1234 is not there; line-comment-1 may have been posted earlier, so it is not withheld (dude tells you what each ends as); nothing else it said was posted or resolved. Read its report (run_chat run_fix) and answer the comments yourself once a fix is on the pull request.

## fixer-answers-ended-in-flight

Fixer run_fix's delivery ended with its answers held: the delivery was stopped. Withheld, never posted or resolved: issue-comment-2, resolving line-comment-1. Being posted as it ended, so not withheld: line-comment-1; dude tells you what each ends as. Read its report (run_chat run_fix) if the comments still need an answer.

## fixer-answer-reconciled-posted

Fixer run_fix's answer line-comment-1, being posted when its delivery ended (the delivery was stopped), was posted: it is on the pull request.

## fixer-answer-reconciled-failed

Fixer run_fix's answer line-comment-1, being posted when its delivery ended (the pull request was merged), failed: GitHub did not take it; it is not on the pull request.

## fixer-answer-reconciled-withheld

Fixer run_fix's answer resolving line-comment-1, being posted when its delivery ended (the pull request was closed), was not posted: the delivery ended before it was posted.

## fixer-answer-reconciled-uncertain

Fixer run_fix's answer issue-comment-2, being posted when its delivery ended (the delivery was stopped), is uncertain: it may have been posted; check the pull request. dude could not tell whether GitHub took it (the search for its comment was cut at its bound).

## fixer-answers-withheld-unverified

Fixer run_fix's answers on the pull request were not posted: dude could not verify the fix is on the pull request: target#1's comparison with the fix could not be read: github 403: Forbidden. Its fix target@abc1234 may be there; nothing it said was posted or resolved. Read its report (run_chat run_fix) and answer the comments yourself if the fix is on the pull request.

## run-failed

Your review · security Run run_rev failed: lux: the host went away xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx…

## escalated-stuck

Escalation: stuck. Actions: retry, accept, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. Retry needs your direction for the next fix in its note.

## escalated-integration-failed

Escalation: integration failed. Actions: retry, wait, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. The base merge Run run_int failed: provider 429: rate limited retried then failed. It is no conflict dude could not resolve: the Run integrating main into web#4 stopped before it finished. Retry the integration once its cause is gone (a provider refusing, a crash, a timeout), or wait.

## escalated-test-failed

Escalation: test failed criteria. Actions: retry, accept, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. The test's verdict per criterion and its evidence are on the task; accept or waive ships past a criterion nobody saw work, and needs a reason: the note you propose, or the person's own. Criteria: 2 (fail): Paying sends a receipt.

## escalated-test-blocked

Escalation: test blocked. Actions: retry, waive, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. The test's verdict per criterion and its evidence are on the task; accept or waive ships past a criterion nobody saw work, and needs a reason: the note you propose, or the person's own. Criteria: 1 (blocked): The export downloads.

## escalated-checks

Escalation: checks unverified. Actions: retry, waive, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. The checks not verified: npm run test:legacy: not-run — not passed by the conductor: no later phase runs the legacy Vue jest suite (verdict: reject); missing checks: the legacy Vue jest run covers the changed component (verdict: missing).

## escalated-checks-many

Escalation: checks unverified. Actions: retry, waive, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. The checks not verified: make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; make check: exit 1; and 3 more.

## escalated-checks-discharge

Escalation: checks unverified. Actions: waive, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. A backed decide_checks answer to the open second checks ask (runId run_impl, turn 42, ask checks:run_impl:42:d1:0a1b2c3d4e5f) at the current heads settles this escalation by itself, with no person's waiver: keep the checks, then answer it; so does pending on the run_workflow dispatch you started for a check, still running (dude asks again when it ends). Waive is for a check that was not kept; a reject still goes to the person. The checks not verified: gh workflow run bench.yml: the conductor did not answer the ask to keep it by its deadline.

## escalated-checks-discharge-held

Escalation: checks unverified. Actions: waive, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. Re-check: wait_for Runs, escalation: true: held while they run (to its deadline, 24h after escalation), 15m after the last; an unlinked wait while they run ends it. A backed decide_checks answer to the open second checks ask (runId run_impl, turn 42, ask checks:run_impl:42:d1:0a1b2c3d4e5f) at the current heads settles this escalation by itself, with no person's waiver: keep the checks, then answer it; so does pending on the run_workflow dispatch you started for a check, still running (dude asks again when it ends). Waive is for a check that was not kept; a reject still goes to the person. The checks not verified: gh workflow run bench.yml: the conductor did not answer the ask to keep it by its deadline.

## escalated-checks-discharge-person

Escalation: checks unverified. Actions: waive, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. A backed decide_checks answer to the open second checks ask (runId run_impl, turn 42, ask checks:run_impl:42:d1:0a1b2c3d4e5f) at the current heads settles this escalation by itself, with no person's waiver: keep the checks, then answer it; so does pending on the run_workflow dispatch you started for a check, still running (dude asks again when it ends). Waive is for a check that was not kept; a reject still goes to the person. The checks not verified: gh workflow run bench.yml: the conductor did not answer the ask to keep it by its deadline.

## escalated-stuck-held

Escalation: stuck. Actions: retry, accept, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. Re-check: wait_for Runs, escalation: true: held while they run (to its deadline, 24h after escalation), 15m after the last; an unlinked wait while they run ends it. Retry needs your direction for the next fix in its note.

## escalation-answered

The owner's answer to your question qst_1 decided the escalation: retry. The delivery goes on.

## escalation-on-banner

The person decided the escalation on the banner: accept. Your question qst_2 about it is closed. The delivery goes on.

## escalation-on-banner-said

The person decided the escalation on the banner: retry. The task's owner, Ola Nordmann, said:

Sync to main. Your question qst_2 about it is closed. The delivery goes on.

## escalation-checks-finished

The checks finished, so dude decided to wait on the pull request again. Your question qst_2 about it is closed. The delivery goes on.

## steer-read

Your implement Run run_impl read your steer dir_1.

## steer-failed

Your steer dir_1 to your fix Run run_fix was not delivered: the Run ended yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy…

## pr-merged

Pull request api#12 was merged. Close out: say so in Chat if it helps the people on the task. Start nothing.

## pr-closed

Pull request api#12 was closed without merging. Close out: say so in Chat if it helps the people on the task. Start nothing.

## pr-approved

alice approved pull request api#12 at aaaaaaa. Checks: pending; mergeable: clean. Still short of ready to merge: checks are pending. Nothing merges by itself: what comes next is yours, by your rules.

## pr-approved-nothing-lacking

alice approved pull request api#12 at aaaaaaa. Checks: passing; mergeable: clean. Nothing GitHub shows holds it back. Nothing merges by itself: what comes next is yours, by your rules.

## ready-to-merge

api#12 is ready to merge: the ready gate passes at api#12@aaaaaaa. Nothing merges by itself: what comes next is yours, by your rules.

## ready-to-merge-two

api#12, web#3 are ready to merge: the ready gate passes at api#12@aaaaaaa, web#3@aaaaaaa. Nothing merges by itself: what comes next is yours, by your rules.

## pr-feedback-unheard

Pull request api#12 has new feedback while the task's delivery is not running: 3 actionable items (1 bot, 2 review): read them with pull_requests. dude starts no fixer for it: tell the people on the task in Chat, and act on it with your tools where you can.

## published

Your publish pub_1 is on the task branch: api@1111111 web@2222222, 40 lines in 3 files. Run a review before the pull request.

## published-in-part

Your publish pub_1 is on the task branch in part: published api@1111111; web: the branch moved. Run a review before the pull request.

## publish-refused

Your publish pub_2 was refused, nothing moved: the checkout is behind zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz…

## publish-stalled

Your publish pub_3 could not be confirmed on the task branch (api to 1111111, web to 2222222): check the branch before you publish again.

## unblocked

GLD-8 merged: GLD-7 can start now, nothing open in front of it. Tell the person; start nothing until they agree.

## unblocked-auto

GLD-8 merged: GLD-7 can start now. Its owner set it to start when unblocked, so it starts on its own: say so if it helps.

## owner-github

The pull request can't open until Christophe connects GitHub in their dude settings (dude opens PRs as the task's owner). The branch dude/gld-8-1 is pushed; nothing is redone when they connect. Tell them so if they ask what's next.

## owner-github-reconnect

The pull request can't open until Christophe reconnects GitHub in their dude settings (dude opens PRs as the task's owner). The branch dude/gld-8-1 is pushed; nothing is redone when they connect. Tell them so if they ask what's next.

## run-asks

Your implement Run run_impl asks the person a question (qst_3): read it in its chat.

## review-question

Reviewer correctness (run_rev) asks rvq_1, needed from product: Do invoices close in UTC or in the organisation's zone? wwwwwwwwwwwww… Answer it with answer_review_question only if you established the fact, else forward it to the person with forward_review_question.

## review-question-no-needed-from

Reviewer security (run_rev) asks rvq_2: Who may export? Answer it with answer_review_question only if you established the fact, else forward it to the person with forward_review_question.

## review-question-answered

The person answered reviewer question rvq_1: In UTC. Always. Decide whether a review should weigh it (start_phase review).

## review-question-withdrawn

The person withdrew reviewer question rvq_1. Decide whether a review should weigh it (start_phase review).

## base-moved

`main` moved: GLD-8 merged (#14). Call sync_base if your work depends on it; while a pull request is open on the task branch, publish is refused, so use start_phase fix to bring it in instead.

## epic-merge-overlap

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). Your branch also changes `api/auth.go`, `api/routes.go`: bring `main` in (sync_base, or start_phase fix while a pull request is open) before you go on.

## epic-merge-overlap-many

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). Your branch also changes `a.go`, `b.go`, `c.go`, `d.go` and 2 more: bring `main` in (sync_base, or start_phase fix while a pull request is open) before you go on.

## epic-merge-overlap-long

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). Your branch also changes `services/billing/internal/invoices/reconcile_test.go`, `services/billing/internal/invoices/reconcile.go` and 2 more: bring `main` in (sync_base, or start_phase fix while a pull request is open) before you go on.

## epic-merge-overlap-one-long

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). Your branch also changes 1 of its files: bring `main` in (sync_base, or start_phase fix while a pull request is open) before you go on.

## epic-merge-overlap-other-base

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). Your branch also changes `api/auth.go`. It merged into `release/1.2`, not your base: check whether your work needs it before you go on.

## epic-merge-none

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). No overlapping files with your branch.

## epic-merge-unknown

GLD-8 on your epic merged api#14 (aaaaaaaaaaaa). Overlap unknown: check `dude diff --task GLD-8` against your branch before you go on.

## epic-merge-no-sha

GLD-8 on your epic merged api#14. No overlapping files with your branch.

## voice-quiet

This delivery is quiet now: decide by your defaults, post in Chat only when something needs a person, and leave the pull request to dude, which opens it by the task's choice.

## voice-chatty

This delivery is chatty now: talk the work through with the person; anything they must answer, ask with ask_person. Ask the pull-request question when dude wakes you before the pull request.

## idle-turn

You ended your turn with nothing that will wake you: no Run at work, no wait, no open question, no pull request. Your last message: «I'd like one more run with `extra_pytest_args: "--show-logs"`. May I start it? wwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwww…». If it asks the person something, ask it with ask_person; if you wait on something, say so with wait_for; else take the decision waiting.

## idle-turn-notice

The conductor ended its turn without asking you anything or waiting on anything: read its last message.

## wait-held

Your wait cwt_1 held (2 of 2): review run_rev failed: lux: the host went away xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx…; api#12 checks failing at aaaaaaa (lint, unit); implement run_impl2 (restarted from run_impl) completed; web#3 checks passing at aaaaaaa.

## wait-deadline

Your wait cwt_2 ended at its deadline (1 of 2 held): api#12's head moved to bbbbbbb: its checks will never finish on aaaaaaa; investigator run_inv not ended (running); web#3 checks not final at aaaaaaa (unknown, last read 2026-10-30T12:00:00Z). Your note: "then decide"

## wait-any-meanwhile

Your wait cwt_3 held (1 of 2, any one was enough): api#12 was merged; web#3 was closed. Meanwhile: 2 pull request comments, 1 pull request review, 1 feedback submission, 3 messages from people in Chat.

## wait-timer

Your wait cwt_4 reached its deadline: it was a timer. Meanwhile: 1 message from people in Chat. Your note: "check the deploy"

## wait-holds-now

It holds already (1 of 1): verifier run_ver completed.

## recovered

Your recovery rcv_1 of run_impl pushed its commits to dude/GLD-8/recovered-run_impl: api at aaaaaaaaaaaa; web rejected: the branch moved. Uncommitted work in api was lost. Have a writer merge it, then review it.

## recovered-nothing

Could not recover run_impl (rcv_2), nothing pushed: nothing committed beyond its start

## recovered-secret

Your recovery rcv_3 of run_impl was refused, nothing pushed: its work contains the project secret IMPL_TOKEN in config/app.toml; a person must remove it

## recovered-secrets-expired

Your recovery rcv_4 of run_impl was refused, nothing pushed: dude no longer holds every secret value the Run was given (its copy is deleted at the latest 30 days after it ended), so its work cannot be checked for one rotated since; not recovered. Tell the person: its commits may hold a secret value dude can no longer check for; anything taken from lux's checkpoint must be checked for secrets by hand before it is pushed anywhere.

## stalled

Your security implement Run run_impl (round 2, fast, running 90 min) has made no progress for 15 min. Its agent has done nothing for 14 min: no output, no tool call. It has 3 tool calls open: `bash` "go test ./...", for 15 min, `task` "explore", for 10 min, `bash` "sleep 999", for 30 s; `bash`'s command is running; `task` runs inside the agent: no separate process is expected; no process runs `bash`'s command. Its `task` call "explore" has a child (subagent · ses_child_01) whose last event was 5 min ago: asked to run make — waiting on a permission nothing can answer: bash for make *, rm *. Processes: go test ./... (99.5 % CPU, up 15:00); sh (0.0 % CPU, up 1:00). CPU over 15 min: 12 s; network: 3.0 MiB. Its files last changed at 10:15 UTC. Its tool calls in the window: 3 bash, 1 read, 0 edit. Its plan: write the export; test it. Its last message: "Running the tests.". Leave it, steer it (interrupt to stop its turn), or restart_run(run, note, tier).

## stalled-quiet

Your review Run run_rev (running 50 s) has made no progress for 2.0 h. Its agent has done nothing for 2.0 h: no output, no tool call. It has 1 tool call open: `bash` "x", for 2.0 h; whether `bash`'s command still runs is unknown. Processes: could not be read (ps: not found). lux reported no CPU or network figures. Leave it, steer it (interrupt to stop its turn), or restart_run(run, note, tier).

## stalled-child

Your security implement Run run_impl (round 2, fast, running 90 min) has made no progress for 15 min. Its agent has done nothing for 14 min: no output, no tool call. It has 3 tool calls open: `bash` "go test ./...", for 15 min, `task` "explore", for 10 min, `bash` "sleep 999", for 30 s; `bash`'s command is running; `task` runs inside the agent: no separate process is expected; no process runs `bash`'s command. Its `task` call "explore" has a child (subagent · ses_child_01) whose last event was 5 min ago: asked to run make — waiting on a permission nothing can answer: bash for make *, rm *. Processes: go test ./... (99.5 % CPU, up 15:00); sh (0.0 % CPU, up 1:00). CPU over 15 min: 12 s; network: 3.0 MiB. Its files last changed at 10:15 UTC. Its tool calls in the window: 3 bash, 1 read, 0 edit. Its plan: write the export; test it. Its last message: "Running the tests.". Leave it, steer it (interrupt to stop its turn), or stop it with stop_run and start another.

## note-one

dude woke you; one thing:
- A decision waits.

Read what you need with your tools; take the decision waiting, or tell the person what you propose.

## note-many

dude woke you; 12 things:
- 1
- 2
- 3
- 4
- 5
- 6
- 7
- 8
- 9
- 10
- … and 2 more

Read what you need with your tools; take the decision waiting, or tell the person what you propose.

## workflow-unknown-no-run-id

Workflow deploy.yml you dispatched (wfd_1) on api at main is unknown: GitHub did not say which run this dispatch started; find it with `github_branch_runs`. It is neither a success nor a failure.

## wait-workflow-unknown-no-run-id

workflow deploy.yml (wfd_1) unknown, neither success nor failure: GitHub did not say which run this dispatch started; find it with `github_branch_runs`

## workflow-unknown-no-run-id-without-branch-runs

Workflow deploy.yml you dispatched (wfd_1) on api at main is unknown: GitHub did not say which run this dispatch started; ask a person to find it on GitHub. It is neither a success nor a failure.

## wait-workflow-unknown-no-run-id-without-branch-runs

workflow deploy.yml (wfd_1) unknown, neither success nor failure: GitHub did not say which run this dispatch started; ask a person to find it on GitHub

## workflow-unknown-maybe

Workflow deploy.yml you dispatched (wfd_1) on api at main is unknown: dude may or may not have dispatched this: it never heard GitHub's answer; find it with `github_branch_runs`. It is neither a success nor a failure.

## wait-workflow-unknown-maybe

workflow deploy.yml (wfd_1) unknown, neither success nor failure: dude may or may not have dispatched this: it never heard GitHub's answer; find it with `github_branch_runs`

## workflow-unknown-maybe-without-branch-runs

Workflow deploy.yml you dispatched (wfd_1) on api at main is unknown: dude may or may not have dispatched this: it never heard GitHub's answer; ask a person to find it on GitHub. It is neither a success nor a failure.

## wait-workflow-unknown-maybe-without-branch-runs

workflow deploy.yml (wfd_1) unknown, neither success nor failure: dude may or may not have dispatched this: it never heard GitHub's answer; ask a person to find it on GitHub

## wait-workflow-refused

workflow deploy.yml (wfd_1): GitHub refused it: github 422: Unexpected inputs provided: ["env"]; nothing ran

