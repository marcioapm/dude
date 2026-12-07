/**
 * Time and cost, per Run, per task, per epic (migration 028's functions):
 * how long agents worked, how long they waited on people, how long the
 * change sat in review, what it cost. Read from what the ledger and the
 * Runs already record; seconds in the database, milliseconds here. A
 * task's `?attempt=N` limits every figure to that attempt's Runs (073).
 */

import { SQL } from "bun";
import { costSplit, type CostProvenance } from "@dude/domain";
import { type OrgScope, withOrg } from "../../db/client.ts";
import { HttpError, intParam, json, notFound } from "../http.ts";
import type { RequestContext, Router } from "../router.ts";

/**
 * How long one metrics query may run (dude#538). dude_app has no
 * statement_timeout of its own, and a task with a pathological ledger once
 * kept three of these reads going for six days after their callers had
 * given up. Set for each request's transaction only, as the automations'
 * run list sets jit; the role's default stays the sweepers' and the
 * migrations'.
 */
const METRICS_TIMEOUT = "15s";

/** A metrics read in the organisation's transaction, cut off at METRICS_TIMEOUT. */
async function withDeadline<T>(organizationId: string, fn: (scope: OrgScope) => Promise<T>): Promise<T> {
  try {
    return await withOrg(organizationId, async (scope) => {
      await scope.sql.unsafe(`SET LOCAL statement_timeout = '${METRICS_TIMEOUT}'`);
      return fn(scope);
    });
  } catch (err) {
    // SQLSTATE 57014, query_canceled (Bun puts it in errno), is also an
    // operator's pg_cancel_backend or a client's cancel request: only the
    // deadline is a temporary refusal. PostgreSQL tells them apart by the
    // message alone ("canceling statement due to statement timeout" against
    // "... due to user request"), as migrate.test.ts reads it; and within
    // this transaction the only statement_timeout is the one set above.
    if (err instanceof SQL.PostgresError && err.errno === "57014" && err.message.includes("statement timeout")) {
      throw new HttpError(503, `the metrics took longer than ${METRICS_TIMEOUT} to read; try again later`, "metrics_timeout");
    }
    throw err;
  }
}

const ms = (s: unknown) => (s === null || s === undefined ? null : Math.round(Number(s) * 1000));

const tokens = (row: Record<string, unknown>) => ({ input: Number(row.input_tokens), output: Number(row.output_tokens) });

/**
 * What it cost, both ways: `costUsd` stays the model's tokens, as it always
 * was, and `cost` is the whole, split into tokens and machine time, with
 * who priced each half when known.
 */
const costs = (row: Record<string, unknown>, from?: CostProvenance) => ({
  costUsd: Number(row.cost_usd),
  cost: costSplit(Number(row.cost_usd), Number(row.machine_usd), from),
});

/**
 * Who priced a set of agents' Runs, from run_cost_origin's columns (061):
 * lux for a half only where lux priced it on every Run; none is not lux.
 */
function origin(rows: ReadonlyArray<Record<string, unknown>>): CostProvenance {
  const all = (column: string) => rows.length > 0 && rows.every((r) => r[column] === true);
  return {
    tokens: all("lux_ai") ? "lux" : "agent",
    machine: all("lux_compute") ? "lux" : "estimate",
    settled: all("lux_final"),
  };
}

/** `?attempt=N`, or absent for the whole task; bounded by runs.attempt's int4. */
const attemptParam = (ctx: RequestContext): number | null =>
  intParam(ctx.url, "attempt", { min: 1, max: 2_147_483_647 }) ?? null;

async function taskMetrics(ctx: RequestContext): Promise<Response> {
  const id = ctx.params.id!;
  const attempt = attemptParam(ctx);
  const out = await withDeadline(ctx.principal.organizationId, async ({ sql }) => {
    const [task] = (attempt === null
      ? await sql`SELECT * FROM task_metrics(${id})`
      : await sql`SELECT * FROM attempt_metrics(${id}, ${attempt})`) as Array<Record<string, unknown>>;
    if (!task) return null;
    const runs = (await sql`
      SELECT r.id, r.phase, r.role, r.category, r.status, m.*, o.*
      FROM runs r CROSS JOIN LATERAL run_metrics(r.id) m CROSS JOIN LATERAL run_cost_origin(r) o
      WHERE r.task_id = ${id} AND r.kind = 'agent' AND (${attempt}::int IS NULL OR r.attempt = ${attempt}::int)
      ORDER BY r.created_at`) as Array<Record<string, unknown>>;
    return {
      leadMs: ms(task.lead_seconds),
      activeMs: ms(task.active_seconds),
      humanWaitMs: ms(task.human_wait_seconds),
      reviewMs: ms(task.review_seconds),
      ...costs(task, origin(runs)),
      tokens: tokens(task),
      runs: runs.map((r) => ({
        id: r.id, phase: r.phase, role: r.role, category: r.category, status: r.status,
        activeMs: ms(r.active_seconds), parkedMs: ms(r.parked_seconds), ...costs(r, origin([r])),
        tokens: tokens(r),
      })),
    };
  });
  if (!out) throw notFound(`task ${id} not found`);
  return json(out);
}

async function epicMetrics(ctx: RequestContext): Promise<Response> {
  const id = ctx.params.id!;
  const out = await withDeadline(ctx.principal.organizationId, async ({ sql }) => {
    const found = (await sql`SELECT 1 FROM epics WHERE id = ${id}`) as unknown[];
    if (found.length === 0) return null;
    const [m] = (await sql`SELECT * FROM epic_metrics(${id})`) as Array<Record<string, unknown>>;
    const runs = (await sql`
      SELECT o.* FROM runs r JOIN tasks t ON t.id = r.task_id CROSS JOIN LATERAL run_cost_origin(r) o
      WHERE t.epic_id = ${id} AND r.kind = 'agent'`) as Array<Record<string, unknown>>;
    return {
      tasks: Number(m!.tasks),
      done: Number(m!.done),
      leadMsMedian: ms(m!.lead_seconds_median),
      activeMs: ms(m!.active_seconds),
      humanWaitMs: ms(m!.human_wait_seconds),
      reviewMs: ms(m!.review_seconds),
      ...costs(m!, origin(runs)),
      tokens: tokens(m!),
    };
  });
  if (!out) throw notFound(`epic ${id} not found`);
  return json(out);
}

export function registerMetricsRoutes(router: Router): void {
  router.get("/v1/tasks/:id/metrics", taskMetrics);
  router.get("/v1/epics/:id/metrics", epicMetrics);
}
