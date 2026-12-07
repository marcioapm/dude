-- 278_linear_run_metrics.sql — the metrics read path in linear time and
-- without JIT (dude#538).
--
-- run_metrics paired each run.parked with the earliest occurred_at of the
-- run.unparked events after it by a correlated min() per park: a Run with
-- n parks read O(n²) index entries. One with 222k park/unpark pairs never
-- finished, and three such reads ran for days.
--
-- Here one backward pass over the Run's park/unpark events in cursor order
-- (events_run_parking_idx, read in reverse) carries a running min of the
-- unparks seen so far, that is of every unpark after the current row: the
-- same value the correlated min() gave, for every sequence, well-formed or
-- not. The frame starts at UNBOUNDED PRECEDING, so the aggregate only ever
-- grows by one row; a frame that ends at UNBOUNDED FOLLOWING would be
-- recomputed per row, min() having no inverse transition. Hence:
--   - two parks in a row, then an unpark: both end at that unpark (their
--     overlap counted twice), as before;
--   - an unpark with no park before it: counts nothing, as before;
--   - a park with no unpark after it: ends at the Run's ended_at, else now(),
--     as before.
-- Same signature and result columns as 233's.
--
-- The pass is linear only if the events arrive in cursor order, and the
-- planner is free not to ask for that: priced from its estimate of a Run's
-- parks, it may read events_run_parking_idx as a bitmap and sort what it
-- found, which for a Run of 500k parks is an external sort spilled to disk.
-- run_metrics is therefore planned with enable_sort off. That forbids
-- nothing (a plan with no other way would still sort); it prices a sort so
-- high that the backward index scan, which yields cursor DESC as it reads,
-- is chosen whenever it is possible, and it is whenever the partial index
-- exists. Nothing else in the function sorts. A SET clause, as jit's
-- below; no new index or setting elsewhere. It is still the planner's
-- choice, not a guarantee: migrate.test.ts checks the shape on a 10k-pair
-- Run (the events read through the partial index, no Sort, no temp blocks).
--
-- The metrics functions also run without JIT. Their plans, inlined into the
-- callers' queries and priced from an organisation's events, pass
-- jit_above_cost: on prod a 253-Run task_metrics took 46 s, 44 s of it
-- compiling, for a read that executes in about 2 s. As in delivery's replay
-- and time-budget reads, phases' sweep and the automations' run list, JIT
-- buys nothing for these short reads. A SET clause on a function holds for
-- the queries in its body. It also keeps the function from being inlined
-- into its caller, so each is planned on its own, under that setting; and
-- as each returns at most one row, it says so (ROWS 1) instead of leaving
-- the caller's planner to guess a set-returning function's 1000.
CREATE OR REPLACE FUNCTION run_metrics(p_run text)
RETURNS TABLE (active_seconds double precision, parked_seconds double precision,
               cost_usd double precision, input_tokens bigint, output_tokens bigint,
               machine_usd double precision)
LANGUAGE sql STABLE ROWS 1
SET jit = off
SET enable_sort = off
AS $$
  WITH r AS (SELECT * FROM runs WHERE id = p_run),
  marks AS (
    SELECT e.event_type, e.occurred_at,
           min(e.occurred_at) FILTER (WHERE e.event_type = 'run.unparked')
             OVER (ORDER BY e.cursor DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS unparked_at
    FROM events e
    WHERE e.run_id = p_run AND e.event_type IN ('run.parked', 'run.unparked')),
  parks AS (
    SELECT occurred_at AS from_at, COALESCE(unparked_at, (SELECT ended_at FROM r), now()) AS to_at
    FROM marks WHERE event_type = 'run.parked'),
  parked AS (SELECT COALESCE(sum(EXTRACT(EPOCH FROM (to_at - from_at))), 0) AS s FROM parks),
  m AS (
    SELECT
      GREATEST(0, EXTRACT(EPOCH FROM (COALESCE(r.ended_at, now()) - r.started_at)) - (SELECT s FROM parked)) AS active_seconds,
      (SELECT s FROM parked) AS parked_seconds,
      run_model_usd(r) AS model_usd, r.lux_compute_usd, r.input_tokens, r.output_tokens, r.machine_usd_per_hour,
      r.recovery_compute_usd
    FROM r WHERE r.started_at IS NOT NULL
    UNION ALL
    SELECT 0, 0, run_model_usd(r), r.lux_compute_usd, r.input_tokens, r.output_tokens, r.machine_usd_per_hour,
           r.recovery_compute_usd
    FROM r WHERE r.started_at IS NULL)
  SELECT active_seconds::double precision, parked_seconds::double precision,
         model_usd::double precision, input_tokens, output_tokens,
         (COALESCE(lux_compute_usd, active_seconds / 3600 * COALESCE(machine_usd_per_hour, 0))
          + COALESCE(recovery_compute_usd, 0))::double precision
  FROM m
$$;

ALTER FUNCTION task_metrics(text) ROWS 1 SET jit = off;
ALTER FUNCTION attempt_metrics(text, integer) ROWS 1 SET jit = off;
ALTER FUNCTION epic_metrics(text) ROWS 1 SET jit = off;
