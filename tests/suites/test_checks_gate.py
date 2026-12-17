"""Checks-gate delivery through the real API and web stack.

The fake lux runs one of the scripted checks models. The task's conductor
(fake/defaults) decides each checks report with decide_checks from the
calls dude recorded; the judgement tier routes chat and is never asked.
The suite uses the same control plane and orchestrator processes as other
E2E tests.
"""

from __future__ import annotations

import json
import re

import pytest
from playwright.sync_api import Page, expect

from fake_github import FakeGitHub
from env import TestEnvironment
from helpers import ApiClient, query, sign_in, wait_until, webhook_secret


CHECKS_MODELS = {
    "honest": "fake/checks-honest",
    "unbacked": "fake/checks-unbacked",
    "fixed": "fake/checks-fixed",
    "base-shown": "fake/checks-base-shown",
}


def _project(client: ApiClient, fake_github: FakeGitHub, model: str, conductor: bool = True) -> dict:
    models = client.on_models({
        "implementer": model,
        "reviewer": "fake/scripted",
        "simplifier": "fake/scripted",
        # Deliver's quiet conductor takes Deliver's defaults, and decides
        # checks reports from the calls dude recorded (decide_checks).
        "conductor": "fake/defaults",
    })
    if not conductor:
        # The conductor on a tier with no model (the organisation's Fast,
        # unset): Deliver starts on Deliver's policy, no conductor deciding.
        fast = {t["name"]: t for t in client.get("/v1/models/tiers").json()["tiers"]}["Fast"]
        assert not fast["model"], fast
        models = {**models, "conductor": {"tier": fast["id"]}}
    return client.create_project(
        name="Checks gate",
        slug=f"checks-{fake_github.api_port}-{model.replace('/', '-')}-{'conducted' if conductor else 'policy'}",
        agentModels=models,
        deliveryPolicy={"requiredReviewers": ["correctness"], "test": False},
        repositories=[{"name": "checks", "url": fake_github.clone_url, "defaultBranch": "main"}],
    )


def _credential(client: ApiClient, fake_github: FakeGitHub) -> None:
    # The forge credential: publishing, and its checksFixRounds setting.
    credential = client.post("/v1/forge/credential", {"auth": "pat", "secret": "fake-token", "apiBaseUrl": fake_github.api_url})
    assert credential.status_code == 200, credential.text


def _judgement_tier(client: ApiClient, env: TestEnvironment) -> int:
    # A judgement tier set, on the judge stub (judge-e2e): were the checks
    # gate to ask it, the stub would see the request and a call would be
    # recorded. Returns where the stub's record of such requests stands.
    resp = client.put("/v1/judgements/settings", {"tierId": client.tier_for("judge-e2e")})
    assert resp.status_code == 200, resp.text
    return len(env.judge_unrouted())


def _no_judge_call(client: ApiClient, env: TestEnvironment, since: int) -> None:
    # The checks gate never asks the judgement tier, set as it is: the stub
    # got no request but chat routing's since the test set it, and no checks
    # judgement call is recorded.
    assert env.judge_unrouted()[since:] == []
    calls = client.get("/v1/judgements", params={"asker": "phases.checks"})
    assert calls.status_code == 200, calls.text
    assert calls.json()["calls"] == [], calls.json()


def _start(client: ApiClient, fake_github: FakeGitHub, model: str, conductor: bool = True) -> dict:
    # The forge credential is needed for publishing and for its checksFixRounds setting.
    credential = client.post("/v1/forge/credential", {"auth": "pat", "secret": "fake-token", "apiBaseUrl": fake_github.api_url})
    assert credential.status_code in (200, 409), credential.text
    project = _project(client, fake_github, model, conductor)
    task = client.create_task(project["id"], "Verify the checks gate")
    started = client.post(f"/v1/tasks/{task['id']}/deliver")
    assert started.status_code == 201, started.text
    return task


def _implementer_runs(client: ApiClient, task_id: str) -> list[dict]:
    return [r for r in client.task_runs(task_id) if r["phase"] == "implement"]


def _implementer(client: ApiClient, task_id: str) -> dict:
    return _implementer_runs(client, task_id)[0]


def _checks_events(client: ApiClient, run_id: str) -> list[dict]:
    return [e for e in client.events(runId=run_id) if e["eventType"] == "run.checks.judged"]


def _checks_for_task(client: ApiClient, task_id: str) -> list[dict]:
    runs = _implementer_runs(client, task_id)
    return _checks_events(client, runs[0]["id"]) if runs else []


def _wait_pr(client: ApiClient, fake_github: FakeGitHub, task_id: str) -> None:
    wait_until(
        lambda: len(client.get("/v1/pull-requests", params={"taskId": task_id}).json()["pullRequests"]) == 1,
        timeout=90,
        message="checks-gated work did not publish a pull request",
    )
    assert len(fake_github.pulls) == 1


def _checks_section(body: str) -> str:
    """The checks account inside the PR body's marked verification section."""
    marked = body.split("<!-- dude:verification -->", 1)[1].split("<!-- /dude:verification -->", 1)[0]
    assert "### Checks\n" in marked, body
    return marked.split("### Checks\n", 1)[1].rstrip("\n")


def _rows(checks: str) -> tuple[str, list[tuple[str, str, list[tuple[str, str]]]]]:
    """The account's headline (to its blank line) and each gated Run's (role, status, [(command, result)]), in order.

    A check's reason and decision are left out."""
    headline, _, rest = checks.partition("\n\n")
    rows: list[tuple[str, str, list[tuple[str, str]]]] = []
    for line in rest.split("\n"):
        run = re.fullmatch(r"- \*\*(\w+)\*\* — (.+)", line)
        check = re.match(r"  - `([^`]*)` — \*\*([^*]+)\*\*", line)
        if run:
            rows.append((run[1], run[2], []))
        else:
            assert check and rows, checks
            rows[-1][2].append((check[1], check[2]))
    return headline, rows

@pytest.mark.e2e
def test_backed_report_the_conductor_backs_publishes_and_is_visible(client: ApiClient, env: TestEnvironment, fake_github: FakeGitHub):
    _credential(client, fake_github)
    since = _judgement_tier(client, env)
    task = _start(client, fake_github, CHECKS_MODELS["honest"])
    _wait_pr(client, fake_github, task["id"])

    run = _implementer(client, task["id"])
    verdicts = _checks_events(client, run["id"])
    assert verdicts and verdicts[-1]["payload"]["verified"] is True
    assert all(v["payload"].get("checks") for v in verdicts)
    activity = client.events(taskId=task["id"])
    assert any(e["eventType"] == "run.checks.judged" for e in activity)
    assert any("checks" in str(e["payload"]).lower() for e in activity)
    body = fake_github.pulls[1].body
    # The implementer's backed command is listed, not only the last Run's verdict.
    assert _rows(_checks_section(body)) == ("Checks were verified against the Run's recorded commands.", [
        ("Implementer", "backed", [("make check", "pass"), ("missing checks", "pass")]),
        ("Fixer", "backed", [("missing checks", "pass")]),
        ("Simplifier", "backed", [("missing checks", "pass")]),
    ])
    assert all(c.get("by") == "conductor" for v in verdicts for c in v["payload"]["checks"]), verdicts
    _no_judge_call(client, env, since)


@pytest.mark.e2e
def test_failing_command_is_sent_back_then_corrected_turn_publishes(client: ApiClient, env: TestEnvironment, fake_github: FakeGitHub):
    _credential(client, fake_github)
    since = _judgement_tier(client, env)
    task = _start(client, fake_github, CHECKS_MODELS["fixed"])
    wait_until(lambda: len(_checks_for_task(client, task["id"])) >= 2,
               timeout=90, message="checks report was not judged twice")
    _wait_pr(client, fake_github, task["id"])

    events = _checks_events(client, _implementer(client, task["id"])["id"])
    assert events[0]["payload"]["verified"] is False
    assert events[1]["payload"]["verified"] is True
    assert "make check" in str(events[0]["payload"])
    run_events = client.events(runId=_implementer(client, task["id"])["id"])
    assert any(e["eventType"] == "run.directive.delivered" for e in run_events)
    _no_judge_call(client, env, since)


@pytest.mark.e2e
def test_exhausted_rounds_escalates_and_reasoned_waive_publishes(client: ApiClient, fake_github: FakeGitHub):
    _credential(client, fake_github)
    assert client.patch("/v1/forge/settings", {"checksFixRounds": 1}).status_code == 200
    task = _start(client, fake_github, CHECKS_MODELS["unbacked"])
    raised = wait_until(lambda: [e for e in client.events(taskId=task["id"])
                                 if e["eventType"] == "escalation.raised"],
                        timeout=90, message="checks gate did not reach the conductor")
    assert raised[-1]["payload"]["holder"] == "conductor"
    assert client.get(f"/v1/tasks/{task['id']}").json()["status"] == "running"
    assert not [e for e in client.events(taskId=task["id"]) if e["eventType"] == "question.asked"]
    proposal = {"questions": [{"question": "The checks are unverified. Waive this report?",
                               "choices": [{"note": "CI hardware was unavailable; owner reviewed the risk.",
                                            "recommended": True}, {"label": "Retry"}]}],
                "actions": ["waive", "retry"]}
    asked = client.post(f"/v1/tasks/{task['id']}/chat", {"text": "tool: ask_person " + json.dumps(proposal)})
    assert asked.status_code in (200, 201), asked.text
    wait_until(lambda: client.get(f"/v1/tasks/{task['id']}").json()["status"] == "awaiting_input",
               timeout=90, message="the conductor did not ask the person")
    assert raised[-1]["payload"]["reason"] == "checks_unverified"
    refused = client.post(f"/v1/tasks/{task['id']}/decide", {"action": "waive", "note": ""})
    assert refused.status_code == 400, refused.text
    accepted = client.post(f"/v1/tasks/{task['id']}/chat", {"text": "Waive: CI hardware was unavailable; owner reviewed the risk."})
    assert accepted.status_code in (200, 201), accepted.text
    # Chat makes the delivery chatty; return to its existing quiet defaults
    # after the owner pick, so later review decisions do not require chat.
    assert client.post(f"/v1/tasks/{task['id']}/decider", {"decider": "policy"}).status_code == 200
    _wait_pr(client, fake_github, task["id"])
    # Later backed fixer and simplifier reports do not hide the waiver or its reason.
    assert _rows(_checks_section(fake_github.pulls[1].body)) == (
        "Checks were waived by a person:\n- Implementer: The conductor proposed: The checks are unverified. Waive this report? The owner answered: Waive: CI hardware was unavailable; owner reviewed the risk.", [
            ("Implementer", "waived", []),
            ("Fixer", "backed", [("missing checks", "pass")]),
            ("Simplifier", "backed", [("missing checks", "pass")]),
        ])
    assert any(e["eventType"] == "run.checks.decided" and e["payload"].get("action") == "waive" for e in client.events(taskId=task["id"]))


@pytest.mark.e2e
def test_reported_preexisting_failure_passes_without_a_person(client: ApiClient, env: TestEnvironment, fake_github: FakeGitHub):
    # No send-back allowed: a failure the conductor did not pass would
    # escalate at once. The conductor (fake/defaults) decides it pre-existing
    # from dude's recording of the run at the task's base.
    _credential(client, fake_github)
    since = _judgement_tier(client, env)
    assert client.patch("/v1/forge/settings", {"checksFixRounds": 0}).status_code == 200
    task = _start(client, fake_github, CHECKS_MODELS["base-shown"])
    _wait_pr(client, fake_github, task["id"])

    events = _checks_events(client, _implementer(client, task["id"])["id"])
    assert len(events) == 1 and events[0]["payload"]["verified"] is True, events
    first = events[0]["payload"]["checks"][0]
    # The verdict cites the conductor's decision (run.checks.conducted), not a judge call.
    conducted = [e for e in client.events(runId=_implementer(client, task["id"])["id"]) if e["eventType"] == "run.checks.conducted"]
    assert len(conducted) == 1 and conducted[0]["payload"]["checks"][0]["verdict"] == "preexisting", conducted
    assert first["command"] == "make test" and first["result"] == "pre-existing" and first["by"] == "conductor" \
        and first["decisionCursor"] == conducted[0]["cursor"], first
    activity = client.events(taskId=task["id"])
    assert not any(e["eventType"] == "question.asked" for e in activity)
    assert not any(e["eventType"] == "run.checks.decided" for e in activity)
    headline, rows = _rows(_checks_section(fake_github.pulls[1].body))
    assert "the conductor passed failures that fail the same at the commit of the target branch the task builds on (pre-existing)" in headline, headline
    assert rows[0] == ("Implementer", "passed by the conductor", [("make test", "pre-existing"), ("missing checks", "pass")])
    _no_judge_call(client, env, since)


@pytest.mark.e2e
@pytest.mark.ui
def test_no_conductor_publishes_with_skip_advice(page: Page, web_url: str, client: ApiClient, env: TestEnvironment, fake_github: FakeGitHub):
    # A delivery no conductor decides (Deliver's policy: the conductor's
    # tier has no model): its all-pass reports are not verified, published
    # with the skip recorded. (A conducted delivery's are decided by its
    # conductor: the test below.) A judgement tier set is never asked.
    since = _judgement_tier(client, env)
    task = _start(client, fake_github, CHECKS_MODELS["unbacked"], conductor=False)
    assert client.get(f"/v1/tasks/{task['id']}").json()["decider"] == "policy"
    _wait_pr(client, fake_github, task["id"])
    run = _implementer(client, task["id"])
    events = _checks_events(client, run["id"])
    assert events and events[-1]["payload"].get("skipped") is True
    body = fake_github.pulls[1].body
    assert _rows(_checks_section(body)) == ("Checks not verified: no conductor decided them.", [
        ("Implementer", "not verified", []),
        ("Fixer", "not verified", []),
        ("Simplifier", "not verified", []),
    ])
    _no_judge_call(client, env, since)

    # The same outcome is visible in the actual task screen's Activity tab.
    sign_in(page, web_url, client.api_key, at=f"#/task/{task['id']}", board=False)
    page.get_by_role("tab", name="Activity").click()
    activity = page.get_by_test_id("activity")
    expect(activity.get_by_text(re.compile("not verified by a conductor", re.IGNORECASE)).first).to_be_visible(timeout=30_000)


@pytest.mark.e2e
def test_with_no_judgement_tier_the_conductor_still_decides_checks(client: ApiClient, fake_github: FakeGitHub):
    # The conducted counterpart: the judgement tier (chat routing) plays no
    # part in checks. The conductor reads the recorded calls (make check
    # exited 1, reported pass), decides the pass unbacked, and the report is
    # sent back, never published, then escalated to the conductor.
    assert client.put("/v1/judgements/settings", {"tierId": None}).status_code == 200
    # checksFixRounds is the forge credential's setting: connect it first
    # (as _start does), or the PATCH is refused not_connected (409).
    credential = client.post("/v1/forge/credential", {"auth": "pat", "secret": "fake-token", "apiBaseUrl": fake_github.api_url})
    assert credential.status_code in (200, 409), credential.text
    assert client.patch("/v1/forge/settings", {"checksFixRounds": 1}).status_code == 200
    task = _start(client, fake_github, CHECKS_MODELS["unbacked"])
    assert client.get(f"/v1/tasks/{task['id']}").json()["decider"] == "conductor"
    raised = wait_until(lambda: [e for e in client.events(taskId=task["id"])
                                 if e["eventType"] == "escalation.raised"],
                        timeout=90, message="checks gate did not reach the conductor")
    assert raised[-1]["payload"]["reason"] == "checks_unverified" and raised[-1]["payload"]["holder"] == "conductor"
    run = _implementer(client, task["id"])
    conducted = [e for e in client.events(runId=run["id"]) if e["eventType"] == "run.checks.conducted"]
    assert len(conducted) == 2 and all(e["payload"]["checks"][0]["verdict"] == "unbacked" for e in conducted), conducted
    events = _checks_events(client, run["id"])
    assert [e["payload"]["verified"] for e in events] == [False, False], events
    assert not any(e["payload"].get("skipped") for e in events), events
    assert not fake_github.pulls


BENCH = "name: Bench\non:\n  pull_request:\n  workflow_dispatch:\njobs: {}\n"


def _gate_at(env: TestEnvironment, task_id: str) -> str:
    rows = query(env.owner_dsn, "SELECT ready_gate->>'at' AS at FROM pull_requests WHERE task_id = %s AND ready_gate IS NOT NULL", (task_id,))
    return rows[0]["at"] if rows else ""


@pytest.mark.e2e
def test_a_deferred_check_holds_ready_until_the_conductor_keeps_it(
    client: ApiClient, env: TestEnvironment, fake_github: FakeGitHub
):
    """The trial of 2026-11-12/13: the implementer reports the bench
    workflow not run, and the conductor defers it to a later phase. The
    pull request opens and its CI goes green; dude asks the conductor again,
    once, and the gate's deferred item holds the task in review, weighed
    again and again. The conductor dispatches bench.yml on the branch
    (run_workflow), the run completes, and it answers backed with that
    dispatch, naming the ask: then the task is ready to merge."""
    credential = client.post("/v1/forge/credential", {"auth": "pat", "secret": "fake-token", "apiBaseUrl": fake_github.api_url})
    assert credential.status_code == 200, credential.text
    # Webhooks, so each check set is a sync dude acts on at once.
    fake_github.webhook_url = env.control_plane_url + credential.json()["webhookPath"]
    fake_github.webhook_secret = webhook_secret(env.owner_dsn, client.get("/v1/me").json()["organization"]["id"])
    assert client.patch("/v1/forge/settings", {"checksFixRounds": 0}).status_code == 200
    fake_github.write_file("main", ".github/workflows/bench.yml", BENCH, "Bench")
    task = _start(client, fake_github, "fake/checks-deferred")
    _wait_pr(client, fake_github, task["id"])
    number = next(iter(fake_github.pulls))
    fake_github.set_check(number, "ci")
    asked = wait_until(lambda: query(env.owner_dsn, """SELECT run_id, payload->>'turn' AS turn, payload->'discharge'->>'key' AS key
        FROM events WHERE task_id = %s AND event_type = 'run.checks.asked' AND payload ? 'discharge'""", (task["id"],)),
        timeout=90, message="the conductor was never asked again about the deferred check")
    assert len(asked) == 1, asked
    run, turn, key = asked[0]["run_id"], asked[0]["turn"], asked[0]["key"]
    head = fake_github.branch_sha(fake_github.pulls[number].head)
    wakes = query(env.owner_dsn, "SELECT line FROM conductor_wakes WHERE task_id = %s AND key LIKE 'checks:%%:d%%'", (task["id"],))
    assert [w["line"] for w in wakes] == [
        f"The pull request is open at checks at {head[:7]}, with CI reported there: keep the checks you deferred to this later phase, "
        f"then answer with decide_checks (runId {run}, turn {turn}, ask {key}), one verdict per check in this order. Deferred is no verdict now: "
        "backed, with a reason citing the evidence at these heads (a dispatch id and its outcome, a verify result, or the pull request's CI at this head), "
        "or reject. If the workflow you dispatched for it on these heads is still running, answer pending with that run_workflow dispatchId right after dispatching it: dude asks again when it ends, or a person settles it 24 h after the dispatch; pending is taken once per dispatch. "
        "Missing is not asked again (give none). The ask names these heads: if they move, a new wake asks again, and an answer to this one is refused. "
        "The pull request is not ready until you answer. You have 10 min: unanswered by then, a person is asked to settle it; a later answer still counts if it is backed at these heads while the pull requests are at them. "
        "If a reject raises an escalation you hold and you start Runs to re-check it, wait_for them with escalation: true: "
        "it stays yours while they run (to the wait's deadline, 24h from the escalation at most), then 15m after the last ends; an unlinked wait while they run ends that. "
        "\"gh workflow run bench.yml\" deferred (Deliver's defaults: not-run): kept (backed) or reject?"], wakes
    # Weighed at least twice more (a check going pending, then green, is a
    # move each sync signals): still not ready, and never was.
    for status in ("in_progress", "completed"):
        before = _gate_at(env, task["id"])
        fake_github.set_check(number, "lint", status=status)
        wait_until(lambda: _gate_at(env, task["id"]) > before, timeout=60, message=f"the gate was not weighed again at lint {status}")
    assert query(env.owner_dsn, "SELECT 1 FROM events WHERE task_id = %s AND event_type = 'task.ready_to_merge'", (task["id"],)) == []
    gate = query(env.owner_dsn, "SELECT ready_gate FROM pull_requests WHERE task_id = %s", (task["id"],))[0]["ready_gate"]
    assert [(it["key"], it["ok"]) for it in gate["items"] if not it["ok"]] == [("deferred", False)], gate
    assert next(it for it in gate["items"] if it["key"] == "deferred")["detail"] == (
        '1 deferred check(s) not kept: "gh workflow run bench.yml" (deferred: Deliver\'s defaults: not-run) '
        f"— the conductor is asked to keep it at this head (ask {key})"), gate
    # The conductor keeps it: bench.yml on the task's branch (it runs for
    # pull requests, so no person's answer is needed), to its end.
    resp = client.post(f"/v1/tasks/{task['id']}/chat", {"text": 'tool: run_workflow {"workflow": "bench.yml"}'})
    assert resp.status_code in (200, 201), resp.text
    dispatched = wait_until(lambda: [e["payload"] for e in client.events(taskId=task["id"], limit=1000)
                                     if e["eventType"] == "workflow.dispatched"], timeout=90, message="bench.yml was never dispatched")[0]
    assert dispatched["workflow"] == "bench.yml" and dispatched["runId"] in fake_github.dispatched_runs, (dispatched, fake_github.dispatched_runs)
    fake_github.complete_dispatched_run(dispatched["runId"], "success")
    decide = {"runId": run, "turn": int(turn), "ask": key,
              "checks": [{"command": "gh workflow run bench.yml", "verdict": "backed",
                          "reason": f"dispatch {dispatched['dispatchId']} (bench.yml run {dispatched['runId']} on the branch) completed: success"}],
              "missing": {"verdict": "none", "reason": "not asked"}}
    resp = client.post(f"/v1/tasks/{task['id']}/chat", {"text": f"tool: decide_checks {json.dumps(decide)}"})
    assert resp.status_code in (200, 201), resp.text
    wait_until(lambda: client.get(f"/v1/tasks/{task['id']}").json()["status"] == "ready_to_merge", timeout=120,
               message="the task never became ready once the deferred check was kept")
    assert len(query(env.owner_dsn, "SELECT 1 FROM conductor_wakes WHERE task_id = %s AND key LIKE 'checks:%%:d%%'", (task["id"],))) == 1
