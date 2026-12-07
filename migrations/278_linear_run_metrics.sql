-- 278_linear_run_metrics.sql — the metrics read path in linear time and
-- without JIT (dude#538).
--
-- run_metrics paired each run.parked with the earliest run.unparked after it
-- by a correlated min() per park: O(n²) index entries for a Run of n parks.
-- One with 222k park/unpark pairs never finished; three such reads ran for days.
--
-- Here one backward pass over the Run's park/unpark events in cursor order
-- carries a running min of every unpark after the current row: the value
-- the correlated min() gave, for every sequence, well-formed or not (two
-- parks in a row both end at the next unpark; a stray unpark counts nothing;
-- an open park ends at the Run's ended_at, else now()). The frame starts at
-- UNBOUNDED PRECEDING, so the aggregate only grows; one ending at UNBOUNDED
-- FOLLOWING would be recomputed per row, min() having no inverse transition.
-- Same signature and result columns as 233's.
--
-- The pass is linear only if the events arrive in cursor order, and the
-- planner may instead read events_run_parking_idx as a bitmap and sort what
-- it found: for 500k parks, an external sort spilled to disk. enable_sort off
-- prices that sort out, so the partial index's backward scan, which yields
-- cursor DESC as it reads, is chosen. It forbids nothing, so migrate.test.ts
-- checks the shape on a 10k-pair Run (the partial index, no Sort, no temp).
--
-- The metrics functions also run without JIT: inlined into their callers and
-- priced from an organisation's events, they passed jit_above_cost (on prod a
-- 253-Run task_metrics took 46 s, 44 s of it compiling, for a 2 s read). A SET
-- clause also keeps a function from being inlined, so each is planned on its
-- own; each returns at most one row, so it says ROWS 1 rather than leave the
-- caller's planner to guess 1000.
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
