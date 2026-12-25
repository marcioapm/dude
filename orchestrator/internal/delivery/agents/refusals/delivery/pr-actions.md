{{define "refusals/delivery/pr-actions/not-yours-do-task-conductor-acts"}}%s is not yours to do: a task's conductor acts on its pull requests{{end}}

{{- define "refusals/delivery/pr-actions/you-are-no-longer-this-task-4"}}you are no longer this task's conductor: another took over from you. Do nothing on GitHub{{end}}

{{- define "refusals/delivery/pr-actions/your-run-acts-on-nothing"}}your Run is %s: it acts on nothing{{end}}

{{- define "refusals/delivery/pr-actions/you-resolve-only-review-threads-in"}}you resolve only the review threads in your feedback, and it has none{{end}}

{{- define "refusals/delivery/pr-actions/not-pull-request-your-task-you"}}%s is not a pull request of your task: you act only on your task's (pull_requests lists them){{end}}

{{- define "refusals/delivery/pr-actions/there-nothing-do-on"}}%s#%d is %s: there is nothing to do on it{{end}}

{{- define "refusals/delivery/pr-actions/not-on-github-dude-connected"}}%s#%d is not on a GitHub dude is connected to{{end}}

{{- define "refusals/delivery/pr-actions/name-whom-ask-logins"}}name whom to ask: logins{{end}}

{{- define "refusals/delivery/pr-actions/ask-at-most-people-at-once"}}ask at most %d people at once{{end}}

{{- define "refusals/delivery/pr-actions/name-thread-its-id-prrt-or"}}name the thread: its id (PRRT_…), or a line comment in it (line-comment-…){{end}}

{{- define "refusals/delivery/pr-actions/not-draft"}}%s#%d is not a draft{{end}}

{{- define "refusals/delivery/pr-actions/dude-has-no-graphql-id-for"}}dude has no GraphQL id for %s#%d yet; try again after its next sync{{end}}

{{- define "refusals/delivery/pr-actions/no-failed-check-on-head-that"}}no failed check on %s#%d's head that GitHub can run again{{end}}

{{- define "refusals/delivery/pr-actions/failed-checks-on-were-run-again"}}the failed checks on %s#%d were run again on this head already: a fix answers them now. If the cause is outside the change, this head has one infrastructure rerun left: give the log line that shows it as evidence (infrastructure), or ask a person for one more (request_limit){{end}}

{{- define "refusals/delivery/pr-actions/infra-rerun-used"}}the failed checks on %s#%d were run again on this head already, its infrastructure rerun included: a fix answers them now, or a person allows one more (request_limit), told the log's lines{{end}}

{{- define "refusals/delivery/pr-actions/infra-rerun-too-soon"}}the failed checks on %s#%d may be run again for infrastructure from %s UTC, %d minutes after this head's last rerun: nothing was re-run. Wait until then (wait_for with after wakes you), read the log again, and ask again{{end}}

{{- define "refusals/delivery/pr-actions/infra-check-not-failed"}}check %d is not a failed check of %s#%d's head: name the failed job whose log you quote, by the check id you read it with. Nothing was re-run{{end}}

{{- define "refusals/delivery/pr-actions/infra-line-length"}}the evidence's line is %d to %d characters once trimmed, not %d: quote one line of the failed job's log as the log has it. Nothing was re-run{{end}}

{{- define "refusals/delivery/pr-actions/infra-log-unread"}}dude could not read the log of check %d (%s): the line was not found and nothing was re-run. Ask again later, or ask a person for one more rerun (request_limit), quoting the log's lines{{end}}

{{- define "refusals/delivery/pr-actions/infra-log-capped"}}dude read the first %d lines of check %d's log, as far as it reads, and the line was not in them: nothing was re-run. Quote a line from earlier in the log, or ask a person for one more rerun (request_limit){{end}}

{{- define "refusals/delivery/pr-actions/infra-line-not-in-log"}}the line is not in check %d's log (%d lines read; matched literally, case-sensitive): nothing was re-run. Quote a line exactly as the log has it, or ask a person for one more rerun (request_limit){{end}}

{{- define "refusals/delivery/pr-actions/infra-head-moved"}}the head of %s#%d moved since dude read the log: nothing was re-run. Read the log at the new head again{{end}}

{{- define "refusals/delivery/pr-actions/infra-read-again"}}the failed checks on %s#%d were run again while dude read the log: nothing was re-run. Read the head's reruns again (limits), then ask again{{end}}

{{- define "refusals/delivery/pr-actions/no-pull-request-action"}}no pull request action %q{{end}}

{{- define "refusals/delivery/pr-actions/may-not-review-not-collaborators-on"}}%s may not review %s: not collaborators on it{{end}}

{{- define "refusals/delivery/pr-actions/pending-reviewers-unread"}}dude could not read who is already asked to review %s#%d (%v): nobody was asked. Ask again in a moment{{end}}

{{- define "refusals/delivery/pr-actions/review-no-longer-requested"}}%s is no longer requested to review %s#%d: dude took the pending request back, and GitHub failed the new one (%s). Nobody is asked in its place: call request_review for them again{{end}}

{{- define "refusals/delivery/pr-actions/review-request-not-taken"}}%s is no longer requested to review %s#%d: dude took the pending request back, and GitHub will not take a new one (%s). Nobody is asked in its place. Do not call request_review for them again: the answer would be the same{{end}}

{{- define "refusals/delivery/pr-actions/review-request-unknown"}}dude cannot tell whether %s is still requested to review %s#%d: dude was taking the pending request back to make it anew, that failed (%s), and GitHub could not be read after. Call request_review for them in a moment, without again: it says who is still asked, and asks who is not{{end}}

{{- define "refusals/delivery/pr-actions/new-review-request-unknown"}}dude cannot tell whether %s was asked to review %s#%d: the request failed (%s), and GitHub could not be read after. Call request_review for them in a moment, without again: it says who is already asked, and asks who is not{{end}}

{{- define "refusals/delivery/pr-actions/not-review-thread"}}%s is not a review thread of %s#%d{{end}}

{{- define "refusals/delivery/pr-actions/not-thread-in-your-feedback-you"}}%s is not a thread in your feedback: you resolve only those{{end}}

{{- define "refusals/delivery/pr-actions/github-re-run-failed-checks-on"}}GitHub's re-run of the failed checks on %s#%d may or may not have happened (%v); this head is not run again automatically{{end}}

{{- define "refusals/delivery/pr-actions/github-refused-to-run-failed-checks-on"}}GitHub refused to run the failed checks on %s#%d again (%v): nothing was re-run; ask again once CI on this head has finished{{end}}

{{- define "refusals/delivery/pr-actions/github-could-not-be-read-nothing-rerun"}}GitHub could not be read for the failed checks on %s#%d (%v): nothing was re-run; ask again{{end}}

{{- define "refusals/delivery/pr-actions/github-did-not-do"}}GitHub did not do it: %v{{end}}

{{- define "refusals/delivery/pr-actions/note-not-dudes-pull-request"}}%s#%d was not opened by dude: its description is its author's, and dude writes no section into it. Say it on the pull request instead (reply_on_pull_request){{end}}

{{- define "refusals/delivery/pr-actions/note-text-required"}}say what the note holds: text is required{{end}}

{{- define "refusals/delivery/pr-actions/note-at-most-bytes"}}a note is at most %d bytes: keep it to what the description needs, and link the rest{{end}}

{{- define "refusals/delivery/pr-actions/note-no-markers"}}a note holds no HTML comment (<!--): dude's own sections are marked with them. Nothing was written{{end}}

{{- define "refusals/delivery/pr-actions/note-body-keeps-changing"}}the description of %s#%d kept changing while dude wrote your note: nothing was written. Try again in a moment{{end}}

{{- define "refusals/delivery/pr-actions/note-no-room"}}the description of %s#%d would run past GitHub's limit with this note, and leave dude's Verification section no room: nothing was written. Your section has room for %d characters now; keep it to that, and link the rest{{end}}
