## wake

The pull request is open at api at fedcba9, web at 0123456, with CI reported there: keep the checks you deferred to this later phase, then answer with decide_checks (runId run_impl, turn 42, ask checks:run_impl:42:d1:0a1b2c3d4e5f), one verdict per check in this order. Deferred is no verdict now: backed, with a reason citing the evidence at these heads (a dispatch id and its outcome, a verify result, or the pull request's CI at this head), or reject. If the workflow you dispatched for it on these heads is still running, answer pending with that run_workflow dispatchId right after dispatching it: dude asks again when it ends, or a person settles it 24 h after the dispatch; pending is taken once per dispatch. Missing is not asked again (give none). The ask names these heads: if they move, a new wake asks again, and an answer to this one is refused. The pull request is not ready until you answer. You have 10 min: unanswered by then, a person is asked to settle it; a later answer still counts if it is backed at these heads while the pull requests are at them. If a reject raises an escalation you hold and you start Runs to re-check it, wait_for them with escalation: true: it stays yours while they run (to the wait's deadline, 24h from the escalation at most), then 15m after the last ends; an unlinked wait while they run ends that. "gh workflow run bench.yml" deferred (Criterion 4 needs the bench workflow run on GitHub on the PR branch; the conductor dispatches it (run_workflow) once the branch is published): kept (backed) or reject? "ci workflow on the pull request" deferred (the PR's CI runs it): kept (backed) or reject?

## wake-without-run-workflow

The pull request is open at api at fedcba9, web at 0123456, with CI reported there: keep the checks you deferred to this later phase, then answer with decide_checks (runId run_impl, turn 42, ask checks:run_impl:42:d1:0a1b2c3d4e5f), one verdict per check in this order. Deferred is no verdict now: backed, with a reason citing the evidence at these heads (a dispatch id and its outcome, a verify result, or the pull request's CI at this head), or reject. Missing is not asked again (give none). The ask names these heads: if they move, a new wake asks again, and an answer to this one is refused. The pull request is not ready until you answer. You have 10 min: unanswered by then, a person is asked to settle it; a later answer still counts if it is backed at these heads while the pull requests are at them. If a reject raises an escalation you hold and you start Runs to re-check it, wait_for them with escalation: true: it stays yours while they run (to the wait's deadline, 24h from the escalation at most), then 15m after the last ends; an unlinked wait while they run ends that. "gh workflow run bench.yml" deferred (Criterion 4 needs the bench workflow run on GitHub on the PR branch; the conductor dispatches it (run_workflow) once the branch is published): kept (backed) or reject? "ci workflow on the pull request" deferred (the PR's CI runs it): kept (backed) or reject?

## wake-asked-again

Dispatch wfd_1, which you answered a deferred check pending on, has ended: read its outcome and answer the same ask again, every check it lists. The pull request is open at api at fedcba9, web at 0123456, with CI reported there: keep the checks you deferred to this later phase, then answer with decide_checks (runId run_impl, turn 42, ask checks:run_impl:42:d1:0a1b2c3d4e5f), one verdict per check in this order. Deferred is no verdict now: backed, with a reason citing the evidence at these heads (a dispatch id and its outcome, a verify result, or the pull request's CI at this head), or reject. If the workflow you dispatched for it on these heads is still running, answer pending with that run_workflow dispatchId right after dispatching it (not wfd_1 again): dude asks again when it ends, or a person settles it 24 h after the dispatch; pending is taken once per dispatch. Missing is not asked again (give none). The ask names these heads: if they move, a new wake asks again, and an answer to this one is refused. The pull request is not ready until you answer. You have 10 min: unanswered by then, a person is asked to settle it; a later answer still counts if it is backed at these heads while the pull requests are at them. If a reject raises an escalation you hold and you start Runs to re-check it, wait_for them with escalation: true: it stays yours while they run (to the wait's deadline, 24h from the escalation at most), then 15m after the last ends; an unlinked wait while they run ends that. "gh workflow run bench.yml" deferred (Criterion 4 needs the bench workflow run on GitHub on the PR branch; the conductor dispatches it (run_workflow) once the branch is published): kept (backed) or reject?

## item-conducted

4 deferred check(s) not kept: "gh workflow run bench.yml" (deferred: the conductor dispatches it (run_workflow) once the pull request exists) — the conductor is asked once CI has reported at the head; "ci workflow on the pull request" (deferred: the PR's CI runs it) — the conductor is asked to keep it at this head (ask checks:run_impl:42:d1:0a1b2c3d4e5f); "open the page in a browser" (deferred: the tester runs it) — the conductor rejected it (no tester ran): a person settles it; "make bench" (deferred: the conductor verifies it at the head) — the conductor did not answer by the ask's deadline: a person settles it

## item-no-conductor

1 deferred check(s) not kept: "gh workflow run bench.yml" (deferred: the conductor dispatches it (run_workflow) once the pull request exists) — no conductor decides this delivery: a person settles it

## escalation

Deferred checks not kept:
- open the page in a browser: deferred, then rejected by the conductor once the pull request was open: no tester ran
- make bench: deferred, then the conductor did not answer the ask to keep it by its deadline

## escalation-no-conductor

Deferred checks not kept:
- gh workflow run bench.yml: deferred (the conductor dispatches it (run_workflow) once the pull request exists), and no conductor decides this delivery to keep it

## refusal-ask-missing

that turn's deferred checks are asked about again by a second checks wake: answer it with the ask it names, here ask "checks:run_impl:42:d1:0a1b2c3d4e5f", so the answer counts at the heads it was asked at

