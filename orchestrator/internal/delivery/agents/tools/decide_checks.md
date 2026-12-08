Decide a writer's checks report the checks gate asks you about (a checks wake names the Run and turn). Give one verdict per reported check, in the report's order and by its exact command, each with its reason: backed or unbacked for a pass, from the evidence the wake shows (the Run's latest commit, whether its tree was clean, and the shell calls it and its subagents started after that commit, each with its recorded exit): backed only when a call there ran the check and succeeded, however its command is written; "no exit recorded" is not a success by itself, so read its output; run_calls lists more of them, or those at another commit; for a fail, preexisting when the Run's own calls, or your verify at the task's base commit, show it failing the same there (refused when the report has no base), same_as_waived with the waiver's waiverCursor when it is the failure a person waived for the attempt, else reject; for a not-run check, deferred when a later phase of this delivery runs it, else reject. A deferred check is a promise: once the pull request is open and its CI has reported, a second checks wake asks about it again, naming its ask, where only backed (citing the evidence at the ask's heads: a dispatch id and its outcome, a verify result, or the CI at the head) or reject is a verdict, or, when you may dispatch workflows (run_workflow), pending with the dispatchId of the workflow you dispatched for it on those heads, right after dispatching it, while it is still running: dude asks again when it ends, or a person settles it 24 h after the dispatch, and pending is taken once per dispatch; answer with that ask, and an answer to an ask a newer wake superseded is refused. The pull request is not ready until you answer: you have {{.ChecksWait}} from the wake, and unanswered by then a person is asked to settle it; a later answer still counts if it is backed at the ask's heads while the pull requests are at them. Then missing: none, or missing when a check obviously covering the change is absent. Establish a pre-existing failure with verify at the base commit, not by reading. Only the turn a checks wake names while it waits on you is accepted (the Run's latest; a second checks wake names the turn that deferred); nothing is pushed until you decide, and an undecided report is rejected or passes unverified after the wait.

{{- define "tools/decide_checks/runId" -}}
the writer Run whose report the checks wake names
{{- end}}

{{- define "tools/decide_checks/turn" -}}
the turn the checks wake names: the Run's latest
{{- end}}

{{- define "tools/decide_checks/checks" -}}
one verdict per reported check, in the report's order
{{- end}}

{{- define "tools/decide_checks/checks.command" -}}
the check's command exactly as reported
{{- end}}

{{- define "tools/decide_checks/checks.verdict" -}}
backed, unbacked, same_as_waived, preexisting, deferred, pending or reject
{{- end}}

{{- define "tools/decide_checks/checks.reason" -}}
the evidence the verdict rests on
{{- end}}

{{- define "tools/decide_checks/checks.waiverCursor" -}}
for same_as_waived: the waiver's cursor the checks wake names
{{- end}}

{{- define "tools/decide_checks/checks.dispatchId" -}}
for pending, at a second checks wake: your run_workflow dispatch for the check, still running on the ask's heads
{{- end}}

{{- define "tools/decide_checks/ask" -}}
the ask a second checks wake names, for a deferred check; leave it out for a first checks wake
{{- end}}

{{- define "tools/decide_checks/missing" -}}
whether a check is obviously missing from the report
{{- end}}

{{- define "tools/decide_checks/missing.verdict" -}}
none or missing
{{- end}}

{{- define "tools/decide_checks/missing.reason" -}}
why
{{- end}}
