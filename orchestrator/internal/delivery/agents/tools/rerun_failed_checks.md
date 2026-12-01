Run the failed checks on one of your task's pull requests again, on GitHub: once per head, for a failure that is not the code's (a flaky runner, an outage). A real failure is a fix's. Once that rerun is spent and the same job fails again for a cause outside the change, the head has one more, its infrastructure rerun, with no person: give infrastructure, at least {{.InfraWait}} minutes after the head's last rerun (limits says from when). dude checks that the line is in that failed job's log; it does not judge the line, you do. Quote the line that shows the cause is outside the change (a registry or download refused, DNS, the runner shutting down, a network reset), never a test or assertion failure. Past that, a person allows more (request_limit).

{{- define "tools/rerun_failed_checks/pr" -}}
{{template "tools/mark_ready/pr"}}
{{- end}}

{{- define "tools/rerun_failed_checks/infrastructure" -}}
only for the head's infrastructure rerun: the evidence that the failure is outside the change. Given while the head's ordinary rerun is left, that one is used and this one kept
{{- end}}

{{- define "tools/rerun_failed_checks/infrastructure.checkId" -}}
the failed check (job) of the head whose log you quote, by the check id you read its log with (checkId)
{{- end}}

{{- define "tools/rerun_failed_checks/infrastructure.line" -}}
one line of that job's log, quoted exactly (12 to 200 characters): dude searches the whole log for it, literally and case-sensitive
{{- end}}
