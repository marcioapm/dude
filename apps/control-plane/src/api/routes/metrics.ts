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
 * The deadlines of one metrics read, in milliseconds. One query may run
 * 15 s (dude#538): dude_app has no statement_timeout of its own, and a
 * task with a pathological ledger once kept three of these reads going for
 * six days after their callers had given up. Set for each request's
 * transaction only, as the automations' run list sets jit; the role's
 * default stays the sweepers' and the migrations'. statement_timeout is
 * per statement, and a route runs two or three, so the whole transaction
 * is bounded too (transaction_timeout, PostgreSQL 17+, ABS-38): 16 s, just
 * above one statement's 15 s, so that one slow statement still ends on its
 * own deadline (a cancel, which keeps the connection) and only several
 * slow ones together reach this one, which ends the session: PostgreSQL
 * terminates the connection (FATAL 25P04) and Bun's pool drops it and
 * opens another for the next request. A request holds a connection for at
 * most ~16 s instead of 30-45 s.
 */
type MetricsDeadline = Readonly<{ statementMs: number; transactionMs: number }>;
const METRICS_DEADLINE: MetricsDeadline = Object.freeze({ statementMs: 15_000, transactionMs: 16_000 });
let metricsDeadline = METRICS_DEADLINE;

/** attempt-metrics.test.ts shortens the deadlines; none puts them back. */
export function setMetricsDeadlineForTests(deadline?: MetricsDeadline): void {
  metricsDeadline = deadline ? Object.freeze({ ...deadline }) : METRICS_DEADLINE;
}

/**
 * Bun's codes for a connection that went away under a query. Bun 1.4 does
 * not pass on the FATAL's SQLSTATE (25P04): a transaction_timeout reaches
 * us as one of these (CONNECTION_CLOSED mid-statement, EXPECTED_REQUEST
 * between statements), as attempt-metrics.test.ts pins.
 */
const CONNECTION_LOST = new Set(["ERR_POSTGRES_CONNECTION_CLOSED", "ERR_POSTGRES_EXPECTED_REQUEST"]);

/** A metrics read in the organisation's transaction, cut off at metricsDeadline. */
async function withDeadline<T>(organizationId: string, fn: (scope: OrgScope) => Promise<T>): Promise<T> {
  const { statementMs, transactionMs } = metricsDeadline;
  // From just before the set_config, whose statement starts the server's
  // transaction_timeout clock (not BEGIN, nor the wait for a connection):
  // so elapsed here is never more than the server's, and a connection lost
  // with elapsed >= transactionMs was lost after the server's deadline.
  let started = Infinity;
  try {
    return await withOrg(organizationId, async (scope) => {
      started = performance.now();
      // transaction_timeout is set only where the server knows it
      // (current_setting(..., true) is NULL before PostgreSQL 17, where SET
      // LOCAL of it would be an error); dude's CI and prod run 17 and 18.
      await scope.sql`SELECT set_config('statement_timeout', ${`${statementMs}ms`}, true),
        CASE WHEN current_setting('transaction_timeout', true) IS NOT NULL
          THEN set_config('transaction_timeout', ${`${transactionMs}ms`}, true) END`;
      return fn(scope);
    });
  } catch (err) {
    const fired = err instanceof SQL.PostgresError ? deadlineOf(err, performance.now() - started, transactionMs) : null;
    if (fired) {
      const limit = fired === "statement" ? `one query took longer than ${statementMs / 1000} s` : `the read took longer than ${transactionMs / 1000} s in all`;
      throw new HttpError(503, `the metrics took too long to read (${limit}); try again later`, "metrics_timeout");
    }
    throw err;
  }
}

/**
 * Which deadline a metrics read failed on, if either. SQLSTATE 57014 (Bun's
 * errno) is also an operator's or a client's cancel; PostgreSQL tells the
 * statement deadline apart by its message alone ("... due to statement
 * timeout", not "... due to user request"), as attempt-metrics.test.ts
 * pins. The transaction deadline is 25P04 should Bun pass it on, else a
 * connection lost once the transaction's time was up.
 */
function deadlineOf(err: InstanceType<typeof SQL.PostgresError>, elapsedMs: number, transactionMs: number): "statement" | "transaction" | null {
  if (err.errno === "57014") return err.message.includes("statement timeout") ? "statement" : null;
  if (err.errno === "25P04") return "transaction";
  return CONNECTION_LOST.has(err.code) && elapsedMs >= transactionMs ? "transaction" : null;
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
