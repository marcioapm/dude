/**
 * Servers through the public API: a project's recipes and preview
 * settings (kept here — who may change them, what is refused), and a
 * task's or Run's servers (forwarded to the orchestrator as the person,
 * with its answer passed back as it came).
 *
 * Against a database of its own, migrated as a release is, and a stand-in
 * for the orchestrator that records what it was asked.
 *
 * Requires DATABASE_URL: a role that can create databases (the owner).
 */

import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { SQL } from "bun";
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { closePool, getPool, setPool } from "../src/db/client.ts";
import { buildRouter, startServer } from "../src/index.ts";
import { Config, useConfig } from "../src/config.ts";
import type { Router } from "../src/api/router.ts";
import { createApiKey } from "../src/api/auth.ts";

const OWNER_URL = process.env.DATABASE_URL ?? "postgres://dude:dude@localhost:5433/dude";
const ROOT = join(import.meta.dir, "../../..");
const NAME = `dude_servers_test_${Bun.randomUUIDv7("hex").slice(-12)}`;
const ORG = "org_srv";
const OTHER = "org_srv_other";
const PROJECT = "prj_srv";

function databaseUrl(user: string, name: string): string {
  const url = new URL(OWNER_URL);
  if (user === "app") {
    url.username = "dude_app";
    url.password = "dude_app";
  }
  url.pathname = `/${name}`;
  return url.toString();
}

let admin: SQL;
let owner: SQL;
let app: SQL;
let router: Router;
let adminKey: string;
let memberKey: string;
let otherKey: string;
let orchestratorServer: ReturnType<typeof Bun.serve>;
const asked: Array<{ method: string; path: string; org: string | null; actor: string | null; body: string }> = [];

/** A response body, as the tests read it: whatever the API said. */
type Json = any; // eslint-disable-line @typescript-eslint/no-explicit-any
const body = async (res: Response): Promise<Json> => res.json();

function call(key: string, method: string, path: string, body?: unknown) {
  return router.handle(
    new Request(`http://dude.test${path}`, {
      method,
      headers: { authorization: `Bearer ${key}`, "content-type": "application/json" },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    }),
  );
}

beforeAll(async () => {
  admin = new SQL(OWNER_URL);
  await admin.unsafe(`CREATE DATABASE "${NAME}"`);
  const migrate = Bun.spawnSync(["bun", "run", "apps/control-plane/src/db/migrate.ts"], {
    cwd: ROOT,
    env: { ...process.env, DATABASE_URL: databaseUrl("owner", NAME) },
  });
  if (migrate.exitCode !== 0) throw new Error(`migrate: ${migrate.stderr.toString()}`);
  owner = new SQL(databaseUrl("owner", NAME));
  for (const id of [ORG, OTHER]) await owner`INSERT INTO organizations (id, name, slug) VALUES (${id}, ${id}, ${id})`;
  await owner`INSERT INTO projects (id, organization_id, name, slug, key_prefix, runtime_image)
              VALUES (${PROJECT}, ${ORG}, 'Web', 'web', 'WEB', 'node:22')`;

  app = new SQL(databaseUrl("app", NAME));
  setPool(app);
  // The organization's first person is its admin; the next a member.
  adminKey = (await createApiKey({ organizationId: ORG, name: "Ana" })).key;
  memberKey = (await createApiKey({ organizationId: ORG, name: "Bo" })).key;
  otherKey = (await createApiKey({ organizationId: OTHER, name: "Cy" })).key;

  orchestratorServer = Bun.serve({
    port: 0,
    async fetch(req) {
      const url = new URL(req.url);
      asked.push({
        method: req.method,
        path: url.pathname + url.search,
        org: req.headers.get("x-dude-organization"),
        actor: req.headers.get("x-dude-actor"),
        body: await req.text(),
      });
      if (req.method === "DELETE" && url.pathname.includes("/servers/")) return new Response(null, { status: 204 });
      if (url.pathname.endsWith("/start")) {
        return Response.json({ error: { code: "not_running", message: "run is stopped" } }, { status: 409 });
      }
      const preview = url.pathname.startsWith("/internal/tasks/") ? { id: "run_p", luxRunId: "lux_p", state: "paused" } : null;
      return Response.json({ run: null, servers: [], moved: null, recipes: [], preview }, { status: req.method === "POST" ? 201 : 200 });
    },
  });
  useConfig(Config.load({ env: { ...process.env,
    DUDE_ORCHESTRATOR_URL: `http://localhost:${orchestratorServer.port}`, DUDE_ORCHESTRATOR_TOKEN: "svc" } }));
  router = buildRouter("");
});

afterAll(async () => {
  useConfig(null);
  await orchestratorServer?.stop(true);
  await closePool(app);
  await owner?.end();
  await admin?.unsafe(`DROP DATABASE IF EXISTS "${NAME}" WITH (FORCE)`);
  await admin?.end();
});

const web = {
  name: "web",
  port: 3000,
  command: "npm run dev -- --host 0.0.0.0 --port 3000",
  workdir: "apps/web",
  setup: "npm ci",
  env: [{ name: "VITE_API_URL", value: "http://localhost:8080" }],
  autostartInPreviews: true,
};

describe("a project's servers", () => {
  test("start empty, with the default preview settings", async () => {
    const res = await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`);
    expect(res.status).toBe(200);
    expect(await body(res)).toEqual({ servers: [], previews: { image: null, imageId: null, egress: [], idleTimeoutMinutes: 15, firstWakeTimeoutMinutes: 15, wakeTimeoutMinutes: 5, machineSize: null, autoTaskPreview: false, disposableEngineStore: false } });
  });

  test("a maintainer saves one, and everyone reads it with who changed it", async () => {
    const res = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/servers/web`, web);
    expect(res.status).toBe(200);
    const saved = await body(res);
    expect(saved).toMatchObject({ ...web, updatedBy: { name: "Ana" } });
    expect(Date.parse(saved.updatedAt)).toBeGreaterThan(0);

    const list = await body(await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`));
    expect(list.servers).toEqual([saved]);
    const [event] = await owner`SELECT payload FROM events WHERE project_id = ${PROJECT} AND event_type = 'settings.updated'
                                ORDER BY cursor DESC LIMIT 1`;
    expect(event.payload.changed).toEqual({ servers: { web: "saved" } });
  });

  test("a member may not change them", async () => {
    for (const [method, path, body] of [
      ["PUT", `/v1/projects/${PROJECT}/servers/api`, { ...web, name: "api" }],
      ["DELETE", `/v1/projects/${PROJECT}/servers/web`, undefined],
      ["PUT", `/v1/projects/${PROJECT}/preview-settings`, { egress: [] }],
    ] as const) {
      const res = await call(memberKey, method, path, body);
      expect(res.status).toBe(403);
    }
  });

  test("what lux would refuse is refused here", async () => {
    for (const bad of [
      { ...web, name: "Web" },
      { ...web, name: "web-" },
      { ...web, name: "9web" },
      { ...web, name: "a".repeat(31) },
      { ...web, port: 0 },
      { ...web, port: 65536 },
      { ...web, port: 30.5 },
      { ...web, command: " " },
      { ...web, workdir: "/etc" },
      { ...web, workdir: "../other" },
      { ...web, env: [{ name: "1BAD", value: "x" }] },
      { ...web, env: [{ name: "A", value: "1" }, { name: "A", value: "2" }] },
      { ...web, env: [{ name: "LUX_TOKEN", value: "x" }] },
    ]) {
      const res = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/servers/${bad.name}`, bad);
      expect(res.status).toBe(400);
    }
    // The longest name lux takes.
    const longest = "a".repeat(30);
    expect((await call(adminKey, "PUT", `/v1/projects/${PROJECT}/servers/${longest}`, { ...web, name: longest })).status).toBe(200);
    expect((await call(adminKey, "DELETE", `/v1/projects/${PROJECT}/servers/${longest}`)).status).toBe(204);
  });

  test("a body naming another name renames it, onto a free name only", async () => {
    await call(adminKey, "PUT", `/v1/projects/${PROJECT}/servers/api`, { ...web, name: "api", port: 8080, setup: null });
    const taken = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/servers/api`, { ...web, name: "web" });
    expect(taken.status).toBe(409);

    const res = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/servers/api`, { ...web, name: "backend", port: 8080 });
    expect(res.status).toBe(200);
    const names = (await body(await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`))).servers.map(
      (s: { name: string }) => s.name,
    );
    expect(names).toEqual(["backend", "web"]);
    expect((await call(adminKey, "DELETE", `/v1/projects/${PROJECT}/servers/backend`)).status).toBe(204);
    expect((await call(adminKey, "DELETE", `/v1/projects/${PROJECT}/servers/backend`)).status).toBe(404);
  });

  test("preview settings are replaced whole, unset ones taking their defaults", async () => {
    // A typed image from before the image library: kept as it is, never set anew.
    await owner`UPDATE projects SET preview_settings = '{"image": "ghcr.io/acme/runner:node22"}' WHERE id = ${PROJECT}`;
    const res = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/preview-settings`, {
      image: "ghcr.io/acme/runner:node22",
      egress: ["registry.npmjs.org", "registry.npmjs.org", "proxy.golang.org"],
      idleTimeoutMinutes: 15,
    });
    expect(res.status).toBe(200);
    expect(await body(res)).toEqual({
      image: "ghcr.io/acme/runner:node22",
      imageId: null,
      egress: ["registry.npmjs.org", "proxy.golang.org"],
      idleTimeoutMinutes: 15,
      firstWakeTimeoutMinutes: 15,
      wakeTimeoutMinutes: 5,
      machineSize: null,
      autoTaskPreview: false,
      disposableEngineStore: false,
    });
    const reset = await body(await call(adminKey, "PUT", `/v1/projects/${PROJECT}/preview-settings`, {}));
    expect(reset).toEqual({ image: null, imageId: null, egress: [], idleTimeoutMinutes: 15, firstWakeTimeoutMinutes: 15, wakeTimeoutMinutes: 5, machineSize: null, autoTaskPreview: false, disposableEngineStore: false });
    expect((await call(adminKey, "PUT", `/v1/projects/${PROJECT}/preview-settings`, { idleTimeoutMinutes: 0 })).status).toBe(400);
    expect((await call(adminKey, "PUT", `/v1/projects/${PROJECT}/preview-settings`, { image: "ghcr.io/acme/new:1" })).status).toBe(400);
  });

  test("disposable engine storage is opt-in and an older PUT preserves the choice", async () => {
    const path = `/v1/projects/${PROJECT}/preview-settings`;
    const read = async () => (await body(await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`))).previews;
    const put = async (input: unknown) => {
      const res = await call(adminKey, "PUT", path, input);
      expect(res.status).toBe(200);
      const saved = await body(res);
      expect(await read()).toEqual(saved);
      return saved;
    };
    expect((await read()).disposableEngineStore).toBe(false);
    expect((await call(memberKey, "PUT", path, { disposableEngineStore: true })).status).toBe(403);
    expect((await put({ disposableEngineStore: true })).disposableEngineStore).toBe(true);
    expect(await put({ idleTimeoutMinutes: 21 })).toMatchObject({ disposableEngineStore: true, idleTimeoutMinutes: 21 });
    for (const value of ["true", null]) {
      expect((await call(adminKey, "PUT", path, { disposableEngineStore: value })).status).toBe(400);
    }
    expect((await put({ disposableEngineStore: false })).disposableEngineStore).toBe(false);
    expect((await put({})).disposableEngineStore).toBe(false);
  });

  test("wake timeouts survive PUT and GET, with integer bounds", async () => {
    const path = `/v1/projects/${PROJECT}/preview-settings`;
    const saved = await body(await call(adminKey, "PUT", path, { firstWakeTimeoutMinutes: 120, wakeTimeoutMinutes: 1 }));
    expect(saved.firstWakeTimeoutMinutes).toBe(120);
    expect(saved.wakeTimeoutMinutes).toBe(1);
    const got = await body(await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`));
    expect(got.previews).toEqual(saved);
    for (const field of ["firstWakeTimeoutMinutes", "wakeTimeoutMinutes"]) {
      for (const value of [0, 121, 1.5, "15", null]) {
        expect((await call(adminKey, "PUT", path, { [field]: value })).status).toBe(400);
      }
    }
    const reset = await body(await call(adminKey, "PUT", path, {}));
    expect(reset.firstWakeTimeoutMinutes).toBe(15);
    expect(reset.wakeTimeoutMinutes).toBe(5);
  });

  test("automatic task previews: off by default, saved by a maintainer, read by everyone, a boolean only", async () => {
    const path = `/v1/projects/${PROJECT}/preview-settings`;
    const [stored] = await owner`SELECT auto_task_preview FROM projects WHERE id = ${PROJECT}`;
    expect(stored.auto_task_preview).toBe(false);
    expect((await call(memberKey, "PUT", path, { autoTaskPreview: true })).status).toBe(403);
    expect((await call(otherKey, "PUT", path, { autoTaskPreview: true })).status).toBe(404);
    const on = await call(adminKey, "PUT", path, { autoTaskPreview: true, idleTimeoutMinutes: 20 });
    expect(on.status).toBe(200);
    expect(await body(on)).toMatchObject({ autoTaskPreview: true, idleTimeoutMinutes: 20 });
    expect((await body(await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`))).previews.autoTaskPreview).toBe(true);
    const [event] = await owner`SELECT payload FROM events WHERE project_id = ${PROJECT} AND event_type = 'settings.updated'
                                ORDER BY cursor DESC LIMIT 1`;
    expect(event.payload.changed.previews.autoTaskPreview).toBe(true);
    for (const junk of ["true", 1, null, "on", {}]) {
      expect((await call(adminKey, "PUT", path, { autoTaskPreview: junk })).status).toBe(400);
    }
    expect((await body(await call(memberKey, "GET", `/v1/projects/${PROJECT}/servers`))).previews.autoTaskPreview).toBe(true);
    // Replaced whole, as every preview setting: left out, it is off again.
    expect((await body(await call(adminKey, "PUT", path, {}))).autoTaskPreview).toBe(false);
  });

  test("a task's own choice on automatic task previews: null follows the project, any member edits it", async () => {
    await owner`INSERT INTO tasks (id, organization_id, project_id, number, title, goal)
                VALUES ('wi_auto', ${ORG}, ${PROJECT}, 901, 'Greet', 'Say hello to each person who comes in')`;
    expect(await body(await call(memberKey, "GET", "/v1/tasks/wi_auto"))).toMatchObject({ autoTaskPreview: null, projectAutoTaskPreview: false });
    await owner`UPDATE projects SET auto_task_preview = true WHERE id = ${PROJECT}`;
    expect((await body(await call(memberKey, "GET", "/v1/tasks/wi_auto"))).projectAutoTaskPreview).toBe(true);
    await owner`UPDATE projects SET auto_task_preview = false WHERE id = ${PROJECT}`;
    for (const value of [false, true, null] as const) {
      const res = await call(memberKey, "PATCH", "/v1/tasks/wi_auto", { autoTaskPreview: value });
      expect(res.status).toBe(200);
      expect((await body(res)).autoTaskPreview).toBe(value);
      expect((await body(await call(memberKey, "GET", "/v1/tasks/wi_auto"))).autoTaskPreview).toBe(value);
      const [row] = await owner`SELECT auto_task_preview FROM tasks WHERE id = 'wi_auto'`;
      expect(row.auto_task_preview).toBe(value);
    }
    // Each change is recorded as a task edit; saying what it already says records nothing.
    const edits = async () => (await owner`SELECT count(*)::int AS n FROM events WHERE task_id = 'wi_auto' AND event_type = 'task.updated'
                                           AND payload ? 'autoTaskPreview'`)[0].n;
    expect(await edits()).toBe(3);
    expect((await call(memberKey, "PATCH", "/v1/tasks/wi_auto", { autoTaskPreview: null })).status).toBe(200);
    expect(await edits()).toBe(3);
    for (const junk of ["true", 1, "inherit", {}]) {
      expect((await call(memberKey, "PATCH", "/v1/tasks/wi_auto", { autoTaskPreview: junk })).status).toBe(400);
    }
    expect((await call(otherKey, "PATCH", "/v1/tasks/wi_auto", { autoTaskPreview: true })).status).toBe(404);
    // Not fixed by a delivery: the task's ask is, this is not.
    await owner`INSERT INTO workflow_runs (id, organization_id, workflow_type, idempotency_key, task_id, status, step)
                VALUES ('wf_auto', ${ORG}, 'task.delivery', 'delivery:wi_auto', 'wi_auto', 'running', 'start')`;
    expect((await call(memberKey, "PATCH", "/v1/tasks/wi_auto", { autoTaskPreview: false })).status).toBe(200);
  });

  test("egress lux would refuse is refused, saying why", async () => {
    for (const entry of ["*.com", "a.*.github.com", "10.0.0.0/33", "10.0.0/8", "not a host", "::1/129"]) {
      const res = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/preview-settings`, { egress: ["github.com", entry] });
      expect(res.status).toBe(400);
      expect(JSON.stringify(await body(res))).toContain(entry);
    }
    const ok = ["*", "github.com", "*.github.com", "10.0.0.5", "10.0.0.0/8", "2001:db8::/32", "2001:db8::1", "host_1.internal"];
    const res = await call(adminKey, "PUT", `/v1/projects/${PROJECT}/preview-settings`, { egress: ok });
    expect(res.status).toBe(200);
    expect((await body(res)).egress).toEqual(ok);
  });

  test("another organization sees no such project", async () => {
    expect((await call(otherKey, "GET", `/v1/projects/${PROJECT}/servers`)).status).toBe(404);
  });

  test("the database refuses a name lux would, whoever writes it", async () => {
    await expect((async () => owner`INSERT INTO project_servers (project_id, organization_id, name, port, command)
                       VALUES (${PROJECT}, ${ORG}, 'bad-', 1, 'x')`)()).rejects.toThrow();
    await expect((async () => owner`INSERT INTO project_servers (project_id, organization_id, name, port, command)
                       VALUES (${PROJECT}, ${ORG}, 'ok', 70000, 'x')`)()).rejects.toThrow();
  });
});

describe("a task's and a Run's servers", () => {
  test("are the orchestrator's, asked as the person, answered as it answered", async () => {
    asked.length = 0;
    const cases: Array<[string, string, unknown, number, string]> = [
      ["GET", "/v1/tasks/wi_1/servers", undefined, 200, "GET /internal/tasks/wi_1/servers"],
      ["GET", "/v1/runs/run_1/servers", undefined, 200, "GET /internal/runs/run_1/servers"],
      ["POST", "/v1/runs/run_1/servers", { recipe: "web" }, 201, "POST /internal/runs/run_1/servers"],
      ["POST", "/v1/runs/run_1/servers", { name: "vite", port: 5173 }, 201, "POST /internal/runs/run_1/servers"],
      ["POST", "/v1/runs/run_1/servers/web/stop", undefined, 201, "POST /internal/runs/run_1/servers/web/stop"],
      ["POST", "/v1/runs/run_1/servers/web/restart", undefined, 201, "POST /internal/runs/run_1/servers/web/restart"],
      ["POST", "/v1/runs/run_1/servers/web/start", undefined, 409, "POST /internal/runs/run_1/servers/web/start"],
      ["POST", "/v1/runs/run_1/servers/start-all", undefined, 201, "POST /internal/runs/run_1/servers/start-all"],
      ["POST", "/v1/runs/run_1/servers/stop-all", undefined, 201, "POST /internal/runs/run_1/servers/stop-all"],
      ["DELETE", "/v1/runs/run_1/servers/web", undefined, 204, "DELETE /internal/runs/run_1/servers/web"],
      ["GET", "/v1/runs/run_1/servers/web/log", undefined, 200, "GET /internal/runs/run_1/servers/web/log?tail=200"],
      ["GET", "/v1/runs/run_1/servers/web/log?tail=5", undefined, 200, "GET /internal/runs/run_1/servers/web/log?tail=5"],
      ["POST", "/v1/tasks/wi_1/preview", undefined, 201, "POST /internal/tasks/wi_1/preview"],
      ["DELETE", "/v1/tasks/wi_1/preview", undefined, 200, "DELETE /internal/tasks/wi_1/preview"],
    ];
    for (const [method, path, body, status, forwarded] of cases) {
      const res = await call(memberKey, method, path, body);
      expect(`${method} ${path} ${res.status}`).toBe(`${method} ${path} ${status}`);
      const last = asked.at(-1)!;
      expect(`${last.method} ${last.path}`).toBe(forwarded);
      expect(last.org).toBe(ORG);
      expect(last.actor).toStartWith("key_");
    }
    // The orchestrator's answer, as it came: a preview hidden behind an agent's run too.
    expect((await body(await call(memberKey, "GET", "/v1/tasks/wi_1/servers"))).preview).toEqual({ id: "run_p", luxRunId: "lux_p", state: "paused" });
    // lux's refusal, as it came.
    const refused = await call(memberKey, "POST", "/v1/runs/run_1/servers/web/start");
    expect((await body(refused)).error.code).toBe("not_running");
  });

  test("what cannot be a server is refused before the orchestrator is asked", async () => {
    asked.length = 0;
    for (const [method, path, body] of [
      ["POST", "/v1/runs/run_1/servers", { name: "Bad", port: 1 }],
      ["POST", "/v1/runs/run_1/servers", { name: "ok", port: 99999 }],
      ["POST", "/v1/runs/run_1/servers", { recipe: "web", port: 1 }],
      ["POST", "/v1/runs/run_1/servers", { name: "ok", port: 1, workdir: "../x" }],
      ["POST", "/v1/runs/run_1/servers", { name: "ok", port: 1, env: { LUX_TOKEN: "x" } }],
      ["POST", "/v1/runs/run_1/servers", { name: "ok", port: 1, env: { "1BAD": "x" } }],
      ["GET", "/v1/runs/run_1/servers/web/log?tail=0", undefined],
      ["POST", "/v1/tasks/wi_1/preview", { image: "x" }],
    ] as const) {
      expect((await call(memberKey, method, path, body)).status).toBe(400);
    }
    expect((await call(memberKey, "POST", "/v1/runs/run_1/servers/Not%20A%20Name/start")).status).toBe(404);
    expect(asked).toEqual([]);
  });

  test("need a key", async () => {
    expect((await call("dude_sk_nope", "GET", "/v1/tasks/wi_1/servers")).status).toBe(401);
  });
});

describe("a project's branch previews", () => {
  test("are the orchestrator's, asked as any member, by project or by the preview's id", async () => {
    asked.length = 0;
    const cases: Array<[string, string, unknown, number, string, string]> = [
      ["POST", `/v1/projects/${PROJECT}/branch-previews`, { branch: " feature/login " }, 201,
        `POST /internal/projects/${PROJECT}/branch-previews`, `{"branch":"feature/login"}`],
      ["GET", `/v1/projects/${PROJECT}/branch-previews`, undefined, 200, `GET /internal/projects/${PROJECT}/branch-previews`, ""],
      ["GET", "/v1/branch-previews/run_b", undefined, 200, "GET /internal/branch-previews/run_b", ""],
      ["DELETE", "/v1/branch-previews/run_b", undefined, 200, "DELETE /internal/branch-previews/run_b", ""],
    ];
    for (const [method, path, sent, status, forwarded, forwardedBody] of cases) {
      const res = await call(memberKey, method, path, sent);
      expect(`${method} ${path} ${res.status}`).toBe(`${method} ${path} ${status}`);
      const last = asked.at(-1)!;
      expect(`${last.method} ${last.path}`).toBe(forwarded);
      if (forwardedBody) expect(last.body).toBe(forwardedBody);
      expect(last.org).toBe(ORG);
      expect(last.actor).toStartWith("key_");
    }
  });

  test("a start names one branch and nothing else, refused before the orchestrator is asked", async () => {
    asked.length = 0;
    for (const sent of [{}, { branch: "" }, { branch: "   " }, { branch: "x".repeat(256) }, { branch: "main", image: "x" }]) {
      const res = await call(memberKey, "POST", `/v1/projects/${PROJECT}/branch-previews`, sent);
      expect(`${JSON.stringify(sent)} ${res.status}`).toBe(`${JSON.stringify(sent)} 400`);
    }
    expect(asked).toEqual([]);
  });
});

describe("a preview's task, looked up by its origin", () => {
  const ORIGIN = "https://web-look-1-web.preview.example.test";
  const lookup = (key: string, origin: string) => call(key, "GET", `/v1/preview-servers/lookup?origin=${encodeURIComponent(origin)}`);

  beforeAll(async () => {
    await owner`INSERT INTO tasks (id, organization_id, project_id, number, title) VALUES ('wi_look', ${ORG}, ${PROJECT}, 41, 'look')`;
    await owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind) VALUES ('run_look', ${ORG}, ${PROJECT}, 'wi_look', 1, 'preview')`;
    await owner`INSERT INTO preview_servers (run_id, organization_id, name, lux_server_id, hostname, url)
      VALUES ('run_look', ${ORG}, 'web', 'srv_look_web', 'web-look-1-web.preview.example.test', ${`${ORIGIN}/`}),
             ('run_look', ${ORG}, 'api', 'srv_look_api', 'api-look-1-web.preview.example.test', 'https://api-look-1-web.preview.example.test/'),
             ('run_look', ${ORG}, 'old', 'srv_look_old', 'old-look-1-web.preview.example.test', 'https://old-look-1-web.preview.example.test/')`;
    await owner`UPDATE preview_servers SET deleted_at = now() WHERE lux_server_id = 'srv_look_old'`;
    // Another organisation's preview.
    await owner`INSERT INTO projects (id, organization_id, name, slug, key_prefix, runtime_image) VALUES ('prj_look_other', ${OTHER}, 'O', 'o', 'OTH', 'node:22')`;
    await owner`INSERT INTO tasks (id, organization_id, project_id, number, title) VALUES ('wi_look_other', ${OTHER}, 'prj_look_other', 1, 'o')`;
    await owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind) VALUES ('run_look_other', ${OTHER}, 'prj_look_other', 'wi_look_other', 1, 'preview')`;
    await owner`INSERT INTO preview_servers (run_id, organization_id, name, lux_server_id, hostname, url)
      VALUES ('run_look_other', ${OTHER}, 'web', 'srv_look_other', 'web-oth-1-o.preview.example.test', 'https://web-oth-1-o.preview.example.test/')`;
    // A server on a port of its own.
    await owner`INSERT INTO preview_servers (run_id, organization_id, name, lux_server_id, hostname, url)
      VALUES ('run_look', ${ORG}, 'admin', 'srv_look_admin', 'port-look-1-web.preview.example.test', 'https://port-look-1-web.preview.example.test:8443/')`;
    // A server row under an agent's Run, not a preview's.
    await owner`INSERT INTO tasks (id, organization_id, project_id, number, title) VALUES ('wi_look_agent', ${ORG}, ${PROJECT}, 42, 'agent')`;
    await owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind) VALUES ('run_look_agent', ${ORG}, ${PROJECT}, 'wi_look_agent', 1, 'agent')`;
    await owner`INSERT INTO preview_servers (run_id, organization_id, name, lux_server_id, hostname, url)
      VALUES ('run_look_agent', ${ORG}, 'web', 'srv_look_agent', 'web-agent-1-web.preview.example.test', 'https://web-agent-1-web.preview.example.test/')`;
  });

  test("a server on its own port is found by its origin with that port, and not by the origin without it", async () => {
    expect(await body(await lookup(memberKey, "https://port-look-1-web.preview.example.test:8443"))).toEqual({ organizationSlug: ORG, taskId: "wi_look", taskKey: "WEB-41", server: "admin" });
    expect((await lookup(memberKey, "https://port-look-1-web.preview.example.test")).status).toBe(404);
    // The default port written out is not the origin the browser gives.
    expect((await lookup(memberKey, "https://port-look-1-web.preview.example.test:443")).status).toBe(400);
  });

  test("a server row under a Run that is not a preview is not found", async () => {
    expect((await lookup(memberKey, "https://web-agent-1-web.preview.example.test")).status).toBe(404);
  });

  test("names the organisation, task and server of a live preview served at the origin", async () => {
    const res = await lookup(memberKey, ORIGIN);
    expect(res.status).toBe(200);
    expect(await body(res)).toEqual({ organizationSlug: ORG, taskId: "wi_look", taskKey: "WEB-41", server: "web" });
    expect(await body(await lookup(memberKey, "https://api-look-1-web.preview.example.test"))).toMatchObject({ server: "api" });
  });

  test("another organisation's preview is not found, nor yours from theirs", async () => {
    expect((await lookup(memberKey, "https://web-oth-1-o.preview.example.test")).status).toBe(404);
    expect((await lookup(otherKey, ORIGIN)).status).toBe(404);
    expect(await body(await lookup(otherKey, "https://web-oth-1-o.preview.example.test"))).toMatchObject({ organizationSlug: OTHER, taskKey: "OTH-1" });
  });

  test("a deleted server, or an origin that only begins like a live one's, is not found", async () => {
    expect((await lookup(memberKey, "https://old-look-1-web.preview.example.test")).status).toBe(404);
    expect((await lookup(memberKey, "https://web-look-1-web.preview.example.tes")).status).toBe(404);
    expect((await lookup(memberKey, "https://web-look-1-web.preview.example.test.evil.test")).status).toBe(404);
  });

  test("an origin that is not exactly an https origin is a 400", async () => {
    for (const bad of ["", "web-look-1-web.preview.example.test", "http://web-look-1-web.preview.example.test", `${ORIGIN}/`,
      `${ORIGIN}/cart`, "https://", "javascript:alert(1)", `https://${"a".repeat(300)}.test`, "HTTPS://WEB-LOOK-1-WEB.preview.example.test"]) {
      const res = await lookup(memberKey, bad);
      expect([bad, res.status]).toEqual([bad, 400]);
    }
    expect((await call(memberKey, "GET", "/v1/preview-servers/lookup")).status).toBe(400);
  });

  test("needs a key", async () => {
    expect((await lookup("dude_sk_nope", ORIGIN)).status).toBe(401);
  });
});

describe("migration 055", () => {
  test("a Run is an agent's unless it says otherwise, and a task has one live preview", async () => {
    await owner`INSERT INTO tasks (id, organization_id, project_id, number, title) VALUES ('wi_m', ${ORG}, ${PROJECT}, 1, 't')`;
    await owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt) VALUES ('run_a', ${ORG}, ${PROJECT}, 'wi_m', 1)`;
    const [row] = await owner`SELECT kind FROM runs WHERE id = 'run_a'`;
    expect(row.kind).toBe("agent");
    await owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind) VALUES ('run_p1', ${ORG}, ${PROJECT}, 'wi_m', 1, 'preview')`;
    await expect((async () => owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind)
                       VALUES ('run_p2', ${ORG}, ${PROJECT}, 'wi_m', 1, 'preview')`)()).rejects.toThrow(/runs_live_preview_idx/);
    await owner`UPDATE runs SET status = 'completed' WHERE id = 'run_p1'`;
    await owner`INSERT INTO runs (id, organization_id, project_id, task_id, attempt, kind) VALUES ('run_p2', ${ORG}, ${PROJECT}, 'wi_m', 1, 'preview')`;
    await expect((async () => owner`UPDATE runs SET kind = 'shell' WHERE id = 'run_a'`)()).rejects.toThrow();
  });

  test("recipes are the organization's alone", async () => {
    const seen = await app.begin(async (tx) => {
      await tx`SELECT set_config('app.organization_id', ${OTHER}, true)`;
      return tx`SELECT name FROM project_servers`;
    });
    expect(seen).toHaveLength(0);
  });
});

describe("settings from the config file", () => {
  // Resolves settings from a 0600 file and `vars` alone, runs `fn` with the
  // module pool unset so getPool() builds its own, then restores this suite's.
  async function withFile(text: string, vars: Record<string, string>, fn: () => Promise<void>) {
    const dir = mkdtempSync(join(tmpdir(), "dude-servers-"));
    const path = join(dir, "dude.toml");
    writeFileSync(path, text);
    chmodSync(path, 0o600);
    useConfig(Config.load({ env: { DUDE_CONFIG: path, ...vars }, defaultPath: join(dir, "absent.toml") }));
    setPool(null);
    try { await fn(); } finally {
      await closePool();
      setPool(app);
      useConfig(Config.load({ env: { ...process.env,
        DUDE_ORCHESTRATOR_URL: `http://localhost:${orchestratorServer.port}`, DUDE_ORCHESTRATOR_TOKEN: "svc" } }));
      rmSync(dir, { recursive: true, force: true });
    }
  }
  const who = async () => (await getPool()`SELECT current_database() AS db, current_user AS role`)[0];

  test("getPool connects to the file's database.url, and DATABASE_URL overrides it", async () => {
    const file = `[database]\nurl = "${databaseUrl("app", NAME)}"\n`;
    await withFile(file, {}, async () => {
      expect(await who()).toEqual({ db: NAME, role: "dude_app" });
    });
    await withFile(file, { DATABASE_URL: databaseUrl("owner", NAME) }, async () => {
      expect(await who()).toEqual({ db: NAME, role: new URL(OWNER_URL).username });
    });
  });

  test("startServer listens on the file's port 0 and answers health from the file's database", async () => {
    await withFile(`[backend]\nport = 0\n[database]\nurl = "${databaseUrl("app", NAME)}"\n`, {}, async () => {
      const server = startServer();
      try {
        // Port 0 is an ephemeral port, never the 3000 default.
        expect(server.port).toBeGreaterThan(0);
        expect(server.port).not.toBe(3000);
        const res = await fetch(`http://127.0.0.1:${server.port}/health`);
        expect(await res.json()).toEqual({ status: "ok" });
      } finally {
        await server.stop(true);
      }
    });
  });
});
