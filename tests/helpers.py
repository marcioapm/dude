"""Test helpers: an API client and direct-database assertions.

The client speaks only the public HTTP API. Database access exists for
*assertions* about state the API does not expose (and for seeding
organizations, which is an operator action rather than an API one).
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import secrets
import time
from dataclasses import dataclass
from typing import Any, Mapping

import psycopg
import requests

KEY_PREFIX = "dude_sk_"

# ---------------------------------------------------------------------------
# Direct database seeding
# ---------------------------------------------------------------------------


def new_id(kind: str) -> str:
    """Mirror the control plane's prefixed-id convention."""
    return f"{kind}_{secrets.token_hex(12)}"


def create_organization(dsn: str, name: str, default_agent_models: dict | None = None) -> str:
    """Create an organization. Not an API operation — orgs are provisioned."""
    org_id = new_id("org")
    with psycopg.connect(dsn, autocommit=True) as conn:
        conn.execute(
            "INSERT INTO organizations (id, name, slug, default_agent_models) "
            "VALUES (%s, %s, %s, %s::jsonb)",
            (org_id, name, name, psycopg.types.json.Json(default_agent_models or {})),
        )
    return org_id


def webhook_secret(dsn: str, organization_id: str) -> str:
    """The secret dude signs-checks webhooks with. GitHub is given it at hook
    creation; the suite's fake GitHub reads it here."""
    with psycopg.connect(dsn) as conn:
        row = conn.execute(
            "SELECT webhook_secret FROM forge_credentials WHERE organization_id = %s", (organization_id,)
        ).fetchone()
    return row[0]


def create_api_key(dsn: str, organization_id: str, kind: str = "user", name: str | None = None) -> str:
    """Create an API key and return the plaintext.

    Inserted directly because key creation is an administrative bootstrap, and
    the suite needs a key before it can call anything.
    """
    raw = KEY_PREFIX + secrets.token_urlsafe(24)
    key_hash = hashlib.sha256(raw.encode()).hexdigest()

    with psycopg.connect(dsn, autocommit=True) as conn:
        # RLS applies to api_keys, but this connects as the owner, which is
        # how a deployment would provision the first key.
        conn.execute(
            "INSERT INTO api_keys (id, organization_id, name, key_hash, key_prefix, kind) "
            "VALUES (%s, %s, %s, %s, %s, %s)",
            (new_id("key"), organization_id, name or f"e2e {kind}", key_hash, raw[:16], kind),
        )
    return raw


def provision_person(admin: ApiClient, env, name: str, email: str, role: str = "member") -> tuple[dict, ApiClient]:
    """Operator-side key-mode fixture; production members join through Access invitations."""
    org = admin.get("/v1/me").json()["organization"]["id"]
    pid, aid = new_id("per"), new_id("acc")
    with psycopg.connect(env.owner_dsn) as conn:
        account = conn.execute("INSERT INTO accounts (id,email,name) VALUES (%s,%s,%s) "
            "ON CONFLICT(email) DO UPDATE SET email=EXCLUDED.email RETURNING id", (aid,email.lower(),name)).fetchone()[0]
        conn.execute("INSERT INTO people (id,organization_id,account_id,name,email,role) VALUES (%s,%s,%s,%s,%s,%s)",
            (pid,org,account,name,email.lower(),role))
        raw = KEY_PREFIX + secrets.token_urlsafe(24)
        conn.execute("INSERT INTO api_keys (id,organization_id,person_id,name,key_hash,key_prefix,kind) VALUES (%s,%s,%s,%s,%s,%s,'user')",
            (new_id("key"),org,pid,name,hashlib.sha256(raw.encode()).hexdigest(),raw[:16]))
    who = ApiClient(env.control_plane_url,raw)
    return who.get("/v1/me").json()["person"], who


def query(dsn: str, sql: str, params: tuple = ()) -> list[dict[str, Any]]:
    """Run a read query as the owner, for assertions about stored state."""
    with psycopg.connect(dsn, autocommit=True) as conn:
        cur = conn.execute(sql, params)
        columns = [d.name for d in cur.description or []]
        return [dict(zip(columns, row)) for row in cur.fetchall()]


def execute(dsn: str, sql: str, params: tuple = ()) -> None:
    """Run a write as the owner, for seeding what no API creates yet."""
    with psycopg.connect(dsn, autocommit=True) as conn:
        conn.execute(sql, params)


# ---------------------------------------------------------------------------
# API client
# ---------------------------------------------------------------------------


@dataclass
class ApiClient:
    """Thin wrapper over the public HTTP API."""

    base_url: str
    api_key: str

    @property
    def _headers(self) -> dict[str, str]:
        return {
            "authorization": f"Bearer {self.api_key}",
            "content-type": "application/json",
        }

    def request(self, method: str, path: str, **kwargs) -> requests.Response:
        return requests.request(
            method, f"{self.base_url}{path}", headers=self._headers, timeout=30, **kwargs
        )

    def get(self, path: str, **kwargs) -> requests.Response:
        return self.request("GET", path, **kwargs)

    def post(self, path: str, json: dict | None = None) -> requests.Response:
        return self.request("POST", path, json=json or {})

    def patch(self, path: str, json: dict | None = None) -> requests.Response:
        return self.request("PATCH", path, json=json or {})

    def put(self, path: str, json: dict | None = None) -> requests.Response:
        return self.request("PUT", path, json=json or {})

    def delete(self, path: str) -> requests.Response:
        return self.request("DELETE", path)

    # -- convenience wrappers, raising on unexpected failures ---------------

    def create_project(self, **body) -> dict:
        resp = self.post("/v1/projects", body)
        assert resp.status_code == 201, f"create project failed: {resp.status_code} {resp.text}"
        return resp.json()

    # A task needs a goal of at least 16 characters; tests that are not about
    # the goal get one that reads like a person's.
    DEFAULT_GOAL = "Exercise this path end to end, as a person would ask for it."

    def create_task(self, project_id: str, title: str, **body) -> dict:
        body.setdefault("goal", self.DEFAULT_GOAL)
        resp = self.post("/v1/tasks", {"projectId": project_id, "title": title, **body})
        assert resp.status_code == 201, f"create task failed: {resp.status_code} {resp.text}"
        return resp.json()

    def create_run(self, task_id: str) -> dict:
        resp = self.post(f"/v1/tasks/{task_id}/runs")
        assert resp.status_code == 201, f"create run failed: {resp.status_code} {resp.text}"
        return resp.json()

    def create_session(self, run_id: str, role: str, **body) -> requests.Response:
        # Returns the raw response: several tests assert on rejection.
        return self.post(f"/v1/runs/{run_id}/sessions", {"role": role, **body})

    def events(self, **params) -> list[dict]:
        """Events, oldest first: a page of 1000 unless asked for fewer. A
        delivery's quiet conductor adds its own to a task's."""
        params.setdefault("limit", 1000)
        resp = self.get("/v1/events", params=params)
        assert resp.status_code == 200, f"events failed: {resp.status_code} {resp.text}"
        return resp.json()["events"]

    def task_runs(self, task_id: str) -> list[dict]:
        """A task's Runs, oldest first."""
        runs = self.get(f"/v1/tasks/{task_id}").json().get("runs", [])
        return sorted(runs, key=lambda r: r["createdAt"])

    def get_run(self, run_id: str) -> dict:
        resp = self.get(f"/v1/runs/{run_id}")
        assert resp.status_code == 200, f"get run failed: {resp.status_code} {resp.text}"
        return resp.json()

    def tier_for(self, model: str) -> str:
        """The id of a tier of the organization's that requests `model`, made
        for it when none does, named `T <model>` (cut to a tier name's 24
        characters) so that its name is never its model. Needs an admin's key."""
        tiers = self.get("/v1/models/tiers").json()["tiers"]
        for tier in tiers:
            if tier["model"] == model:
                return tier["id"]
        resp = self.post("/v1/models/tiers", {"name": f"T {model}"[:24], "model": model})
        assert resp.status_code == 201, f"add tier failed: {resp.status_code} {resp.text}"
        return next(t["id"] for t in resp.json()["tiers"] if t["model"] == model)

    def on_models(self, models: Mapping[str, str | dict]) -> dict:
        """Agent models with each role on a tier requesting the model named:
        `{"implementer": "fake/scripted"}`, or `{"implementer": {"model":
        "fake/hang", "timeLimitMinutes": 45}}` to keep other fields. A role names a
        tier, never a model; this is how a test still says which model.

        Every delivery has a conductor, and Deliver's decides quietly: agents
        on fake models that name no conductor get one on fake/defaults, the
        scripted conductor that takes Deliver's defaults at each decision, so
        a delivery they run never waits out a quiet decision's wait."""
        if "conductor" not in models and any(
                str(spec if isinstance(spec, str) else spec.get("model", "")).startswith("fake/") for spec in models.values()):
            models = {**models, "conductor": "fake/defaults"}
        out = {}
        for role, spec in models.items():
            fields = dict(spec) if isinstance(spec, dict) else {"model": spec}
            out[role] = {**{k: v for k, v in fields.items() if k != "model"}, "tier": self.tier_for(fields["model"])}
        return out

    def set_models(self, project_id: str, models: Mapping[str, str | dict]) -> dict:
        """A project's agents put on the models named, as `on_models` says. A
        rejected change fails here, not later on the old models it left."""
        resp = self.patch(f"/v1/projects/{project_id}", {"agentModels": self.on_models(models)})
        assert resp.status_code == 200, f"set models failed: {resp.status_code} {resp.text}"
        return resp.json()


# ---------------------------------------------------------------------------
# Resume timing (run_resumes and run.resume.timed)
# ---------------------------------------------------------------------------

# Each phase of run.resume.timed, in order, and the row's stamps it spans.
RESUME_PHASE_PAIRS = (
    ("react", "woken_at", "requested_at"),
    ("schedule", "requested_at", "assigned_at"),
    ("image", "assigned_at", "image_ready_at"),
    ("restore", "image_ready_at", "volumes_restored_at"),
    ("start", "volumes_restored_at", "workload_started_at"),
    ("reload", "workload_started_at", "running_at"),
    ("take", "running_at", "busy_at"),
    ("firstOutput", "busy_at", "first_output_at"),
)

# The columns of a run_resumes row lux fills, by placement, as lux names
# each field: the new placement's start and host, the stopped one's end.
RESUME_STARTED = (("assigned_at", "assignedAt"), ("image_ready_at", "imageReadyAt"),
                  ("volumes_restored_at", "volumesRestoredAt"), ("container_started_at", "containerStartedAt"),
                  ("workload_started_at", "workloadStartedAt"), ("host_name", "hostName"))
RESUME_STOPPED = (("stop_requested_at", "stopRequestedAt"), ("exited_at", "exitedAt"),
                  ("snapshot_done_at", "snapshotDoneAt"), ("uploaded_at", "uploadedAt"),
                  ("snapshot_bytes", "snapshotBytes"), ("stopped_host_name", "hostName"))


def whole_ms(start, end) -> int:
    """end − start in whole milliseconds as the orchestrator rounds it
    (Go's math.Round: half away from zero), from integer microseconds."""
    delta = end - start
    us = (delta.days * 86_400 + delta.seconds) * 1_000_000 + delta.microseconds
    ms = (abs(us) + 500) // 1000
    return -ms if us < 0 else ms


def assert_timed_is_its_row(payload: dict, row: dict) -> None:
    """A run.resume.timed says what its run_resumes row says: its epoch,
    cause, move and host, and every phase and total exactly the difference
    of the two stamps it spans, rounded as the orchestrator rounds it. A
    phase across two clocks (schedule, reload) may be negative; one whose
    stamps are not both known is absent."""
    assert (payload["epoch"], payload["cause"], payload["moved"], payload["hostName"]) == (
        row["epoch"], row["cause"], row["moved"], row["host_name"]), (payload, row)
    phases = payload["phases"]
    for name, start, end in RESUME_PHASE_PAIRS:
        if row[start] is None or row[end] is None:
            assert name not in phases, (name, phases, row)
            continue
        assert phases[name] == whole_ms(row[start], row[end]), (name, phases[name], row[start], row[end])
    for key, end in (("totalMs", "first_output_at"), ("untilBusyMs", "busy_at")):
        assert payload[key] == whole_ms(row["woken_at"], row[end]), (key, payload[key], row)


def lux_stamp(value: str | None):
    """A lux timestamp as Postgres stores it: to the microsecond, below
    which it is dropped."""
    from datetime import datetime

    return None if value is None else datetime.fromisoformat(value.replace("Z", "+00:00"))


# ---------------------------------------------------------------------------
# Browser
# ---------------------------------------------------------------------------


def browser_channel() -> dict[str, str]:
    """The `channel` Playwright launches the browser with, as launch kwargs.

    System Chrome by default, as CI runs. DUDE_TEST_BROWSER_CHANNEL names
    another channel; set but empty, Playwright's bundled Chromium (no
    channel), for a host Google ships no Chrome for, such as Linux arm64.
    """
    channel = os.environ.get("DUDE_TEST_BROWSER_CHANNEL", "chrome")
    return {"channel": channel} if channel else {}


# ---------------------------------------------------------------------------
# Waiting
# ---------------------------------------------------------------------------


def sign_in(page, web_url: str, api_key: str, at: str | None = None, board: bool = True) -> None:
    """Sign the web app in with a key, from a clean slate.

    The key is stored before the app's first script runs, once per tab: the
    app first asks /v1/me with no key (for a Cloudflare Access session), and
    that expected 401 would count as a console error in every test. The key
    prompt's own path is covered by the sign-in tests.

    `at` (a "#/..." place) opens the first document there; "#/" is the
    welcome, which is what the app opens with nothing in the URL. With
    nothing named and `board`, it then opens the first project's board from
    the tree, as an operator would, since most tests start from a board; the
    organisation must have a project, or this fails here rather than steps
    later. `board=False` (an organisation with no project) stays on the
    welcome. Setting the hash adds a history entry, so Back from the board
    returns to the welcome.
    """
    import json
    import uuid

    from playwright.sync_api import expect

    # Init scripts accumulate on a page; each sign-in stores its key once,
    # on the next document only, and later documents keep what the app did.
    page.add_init_script(
        """((key, token) => {
          if (sessionStorage.getItem("dude.test.signedIn:" + token)) return;
          sessionStorage.setItem("dude.test.signedIn:" + token, "1");
          localStorage.clear();
          localStorage.setItem("dude.apiKey", key);
        })(%s, %s)""" % (json.dumps(api_key), json.dumps(uuid.uuid4().hex)),
    )
    page.goto(web_url + (at or ""))
    expect(page.get_by_test_id("shell")).to_be_visible()
    if at is None and board:
        # The tree has loaded once its skeleton is gone. Its first project is
        # opened by its URL: on a phone the tree is in the closed drawer.
        expect(page.get_by_label("Loading projects")).to_have_count(0)
        first = page.locator("[role=treeitem][data-nav-key^='project:']").first
        assert first.count(), "sign_in expected a board, but the organisation has no project (pass board=False)"
        project = first.get_attribute("data-nav-key").removeprefix("project:")
        page.evaluate("id => { window.location.hash = '#/project/' + encodeURIComponent(id) }", project)
        expect(page).to_have_url(re.compile(r"#/project/"))


def open_my_settings(page) -> None:
    """Your settings, from the profile band's menu (the switcher), as a person opens them."""
    page.get_by_test_id("switcher").click()
    page.get_by_test_id("rowmenu-settings").click()


def open_profile_item(page, item: str) -> None:
    """An item of the profile band's menu: the switcher with accounts, the
    profile menu (`my-settings-button`) when signed in by key."""
    page.locator('[data-testid="switcher"], [data-testid="my-settings-button"]').first.click()
    page.get_by_test_id(f"rowmenu-{item}").click()


def open_org_settings(page) -> None:
    """Organisation settings, from the profile band's menu."""
    open_profile_item(page, "org-settings")


def open_help(page) -> None:
    """Help, from the profile band's menu."""
    open_profile_item(page, "help")


def open_overview_section(page, name: str) -> None:
    """Opens one of a task Overview's folded sections (`pipeline`, `goal-criteria`, `relations`,
    `servers`, `time-cost`), whatever it was: setting `open` is idempotent, a click would toggle."""
    section = page.get_by_test_id(f"overview-{name}")
    section.wait_for(state="attached")
    section.evaluate("d => { d.open = true; }")


def toast(page, text: str):
    """A toast, by its text: the design system marks each one (data-toast),
    since Radix also renders a hidden copy of the text for a second."""
    return page.locator("[data-toast]").filter(has_text=text)


def two_frames(page, timeout: float = 10_000) -> None:
    """Wait until the page has painted two more frames, or fail after timeout ms.

    An evaluate awaiting requestAnimationFrame has no timeout of its own: a
    renderer that stops painting would hold the test until the job is killed.
    """
    page.evaluate("() => { window.__twoFrames = false;"
                  " requestAnimationFrame(() => requestAnimationFrame(() => { window.__twoFrames = true; })); }")
    page.wait_for_function("() => window.__twoFrames === true", polling=50, timeout=timeout)


def wait_until(predicate, timeout: float = 30.0, interval: float = 0.25, message: str = ""):
    """Poll until `predicate` returns a truthy value, or fail the test.

    Returns the truthy value so callers can use what they waited for.
    """
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        last = predicate()
        if last:
            return last
        time.sleep(interval)
    raise AssertionError(message or f"condition not met within {timeout}s (last value: {last!r})")


def wait_for_run_status(client: ApiClient, run_id: str, status: str, timeout: float = 60.0) -> dict:
    """Wait for a Run to reach a status, failing with the actual one."""

    def check():
        run = client.get_run(run_id)
        return run if run["status"] == status else None

    try:
        return wait_until(check, timeout=timeout)
    except AssertionError:
        actual = client.get_run(run_id)
        raise AssertionError(
            f"run {run_id} did not reach {status!r} within {timeout}s; "
            f"status={actual['status']!r} error={actual.get('error')!r}"
        ) from None


def close_grace_over(dsn: str, task_id: str) -> None:
    """Have the grace of the task's closed pull request over, as minutes
    passing would (closeGraceOver in orchestrator/pr_reopen_test.go).

    dude ends a delivery whose pull requests are all closed only once
    closeGrace has passed since the close it recorded, so the close must be
    recorded before it is moved back. The delivery looks again within
    closeGraceRecheck (10 s).
    """
    wait_until(lambda: query(dsn, "SELECT 1 FROM pull_requests WHERE task_id = %s AND state = 'closed'", (task_id,)),
               timeout=30, message=f"the close of task {task_id}'s pull request was never recorded")
    execute(dsn, "UPDATE pull_requests SET closed_at = now() - interval '1 hour' WHERE task_id = %s AND state = 'closed'",
            (task_id,))


def wait_for_escalation(client: ApiClient, task_id: str, timeout: float = 30.0, message: str = "") -> dict:
    """Wait for a task's escalation, and return the task with it.

    Wait for the actual escalation object (conductor-held or person-held),
    rather than inferring its presence or holder from the task's status.
    This does not hand it over or decide it.
    """

    def check():
        task = client.get(f"/v1/tasks/{task_id}").json()
        return task if (task.get("escalation") or {}).get("reason") else None

    return wait_until(check, timeout=timeout, message=message or f"task {task_id} never escalated")



def _routed_to_conductor(client: ApiClient, task_id: str, event_type: str, run_id: str | None, message: str) -> dict:
    """The task's first event_type (of run_id, when given): an ask dude gave its conductor first."""
    return wait_until(lambda: next((e for e in client.events(taskId=task_id, limit=1000)
        if e["eventType"] == event_type and (run_id is None or e["runId"] == run_id)), None),
        timeout=60, message=message)


def relay_writer_question(client: ApiClient, task_id: str, writer_id: str | None = None, *, explicit_relay: bool = False) -> tuple[dict, dict]:
    """Explicit PR4a relay: two questions, no automatic PR4b relay implied.

    The writer's routed question remains conductor-held. The scripted conductor
    asks the same items of the real owner through ask_person; callers exercise
    that person's question (including attachments and ownership) in its Chat.
    Only explicit_relay opts into PR4b's linked, automatic human forwarding;
    existing callers retain the separate conductor answer turn.
    """
    routed = _routed_to_conductor(client, task_id, "question.routed", writer_id, "the writer never routed its question")
    writer = {"id": routed["payload"]["questionId"], "runId": routed["runId"]}
    ask = {"questions": routed["payload"]["items"]}
    if explicit_relay:
        ask["relay"] = writer["id"]
    response = client.post(f"/v1/tasks/{task_id}/chat", {"text": "Relay this writer question to the owner.\n"
        + "tool: ask_person " + json.dumps(ask)})
    assert response.status_code in (200, 201), response.text
    conductor = response.json()["runId"]
    human = wait_until(lambda: next((q for q in client.get("/v1/questions", params={"runId": conductor}).json()["questions"]
        if q["status"] == "open"), None), timeout=30, message="the conductor never asked the owner")
    assert human["id"] != writer["id"] and human["runId"] == conductor
    assert human["prompt"] == routed["payload"]["prompt"]
    return writer, human


def forward_repository_request(client: ApiClient, task_id: str, run_id: str | None = None) -> dict:
    """The conductor forwards a repository request it holds (PR4b, A11).

    On a conducted task an agent's repository request is its conductor's
    first (repository.routed, addressee conductor): no card, nothing in
    Waiting on you. The scripted conductor forwards it through
    decide_repository_request, driven over the task's Chat as
    relay_writer_question drives ask_person; the request is then the
    person's (one repository.requested). Returns the routed event's payload
    with the asking runId.
    """
    routed = _routed_to_conductor(client, task_id, "repository.routed", run_id,
        "the agent's repository request never reached its conductor")
    request = {**routed["payload"], "runId": routed["runId"]}
    response = client.post(f"/v1/tasks/{task_id}/chat", {"text": "Forward this repository request to the owner.\n"
        + "tool: decide_repository_request " + json.dumps({"id": request["requestId"], "action": "forward"})})
    assert response.status_code in (200, 201), response.text
    requested = wait_until(lambda: [e for e in client.events(runId=request["runId"])
        if e["eventType"] == "repository.requested" and e["payload"].get("requestId") == request["requestId"]],
        timeout=30, message="the conductor never forwarded the repository request")
    assert len(requested) == 1, requested
    assert requested[0]["payload"].get("handedOverFrom") == "conductor", requested
    return request


def finish_question_relay(client: ApiClient, task_id: str, writer: dict, human: dict) -> None:
    """Read the real person's recorded answer and explicitly give it to the writer."""
    answered = wait_until(lambda: next((q for q in client.get("/v1/questions", params={"runId": human["runId"]}).json()["questions"]
        if q["id"] == human["id"] and q["status"] == "answered"), None),
        timeout=30, message="the owner never answered the relayed question")
    response = client.post(f"/v1/tasks/{task_id}/chat", {"text": "Return the owner's answer to the writer.\n"
        + "tool: answer_question " + json.dumps({"id": writer["id"], "answers": answered["answers"]})})
    assert response.status_code in (200, 201), response.text
    events = wait_until(lambda: [e for e in client.events(runId=writer["runId"])
        if e["eventType"] == "question.answered" and e["payload"]["questionId"] == writer["id"]],
        timeout=30, message="the conductor never returned the owner's answer")
    assert len(events) == 1 and events[0]["payload"]["by"] == "conductor"
    directive = events[0]["payload"]["directiveId"]
    receipts = wait_until(lambda: [e for e in client.events(runId=writer["runId"])
        if e["eventType"] == "run.directive.delivered" and e["payload"].get("directiveId") == directive],
        timeout=30, message="the writer never read its conductor's answer")
    assert len(receipts) == 1


def ask_person_about_escalation(
    client: ApiClient, task_id: str, *, question: str, actions: list[str], recommended: str,
) -> dict:
    """Explicitly ask the scripted conductor to hand an escalation to its owner.

    This asks only: it never answers the question or authorizes a decision.
    Callers supply the offered actions and recommendation for their scenario.
    """
    assert recommended in actions
    proposal = {"questions": [{"question": question, "choices": [
        {"label": action, "recommended": action == recommended} for action in actions
    ]}], "actions": actions}
    asked = client.post(f"/v1/tasks/{task_id}/chat", {"text": "tool: ask_person " + json.dumps(proposal)})
    assert asked.status_code in (200, 201), asked.text

    def handed_over():
        task = client.get(f"/v1/tasks/{task_id}").json()
        if task["status"] == "awaiting_input" and (task.get("escalation") or {}).get("holder") == "person":
            return task
        return None

    return wait_until(handed_over, timeout=60, message="the conductor did not hand the escalation to the person")


def finish_simplifier_review(client: ApiClient, owner_dsn: str, task_id: str, reason: str = "fine as it is") -> list[str]:
    """The conductor past the review of the simplifier's diff, which the
    delivery runs whoever decides: once that round completed over the
    simplifier's range at the delivery's heads and parked on after_review,
    its own findings are dismissed with a reason, then next. Returns the
    round's review Run ids."""

    def reviewed():
        point = (client.get(f"/v1/tasks/{task_id}").json()["awaitingDecision"] or {}).get("point")
        runs = query(owner_dsn, """SELECT r.id FROM runs r JOIN workflow_runs wf ON wf.task_id = r.task_id
            WHERE r.task_id = %s AND r.phase = 'review' AND r.status = 'completed'
            AND r.review_range->>'of' = 'simplify' AND r.review_range->'base' <> '{}'::jsonb
            AND r.base_refs = wf.state->'heads'""", (task_id,))
        return point == "after_review" and [r["id"] for r in runs]

    runs = wait_until(reviewed, timeout=120, message="the review of the simplifier's diff never came back to the conductor")
    findings = query(owner_dsn, "SELECT id, run_id FROM review_findings WHERE task_id = %s AND status = 'open'", (task_id,))
    # Only this round's findings are triaged here; any other open finding is the test's to settle.
    assert all(f["run_id"] in runs for f in findings), (runs, findings)

    def say(*lines: str) -> None:
        resp = client.post(f"/v1/tasks/{task_id}/chat", {"text": "\n".join(lines)})
        assert resp.status_code in (200, 201), resp.text

    for f in findings:
        say("Fine as it is.", f"tool: dismiss_finding {json.dumps({'id': f['id'], 'reason': reason})}")
    wait_until(lambda: not query(owner_dsn, "SELECT id FROM review_findings WHERE task_id = %s AND status = 'open'", (task_id,)),
               timeout=60, message="the simplifier review's findings were never dismissed")
    say("On.", f"tool: decide {json.dumps({'action': 'next'})}")
    return runs
