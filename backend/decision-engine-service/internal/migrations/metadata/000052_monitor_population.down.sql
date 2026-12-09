-- Reverts 000052 (README "Monitors", "Migrations").
--
--   * Stored specs: source.population = baseline_eligible is removed from
--     rollup specs in core.monitors and core.monitor_replay_jobs. Which keys
--     the up migration added cannot be known afterwards; removing every
--     baseline_eligible value is behaviour-preserving, because a spec without
--     the key is exactly what a binary before 000052 evaluates (the
--     adjusted columns), and a re-applied up writes the same value back.
--     all_activity values are kept: binaries before 000052 decode stored
--     specs without rejecting unknown keys (only the HTTP decoder does), so
--     the key is ignored by them, and a re-applied up keeps the authored
--     choice. Such monitors are evaluated over the adjusted columns while the
--     older binary runs, as it cannot read all-activity totals.
--   * Evaluations recorded as skipped_population_unavailable are deleted
--     before the previous outcome CHECK is restored (the old list does not
--     allow them). They carry no breach, signal or observation; the watermark
--     in monitor_states is unaffected, so no window is re-evaluated. The
--     DELETE has no index on outcome and scans monitor_evaluations once
--     (bounded by MONITOR_EVALUATION_RETENTION) while the transaction holds
--     the ACCESS EXCLUSIVE lock of the CHECK change: evaluation reads and
--     commits wait for that scan. Stop the engine (roll back the worker)
--     before reverting.
--   * Replay windows with that outcome are left as stored (the column has no
--     CHECK) and expire with their job.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '600s';
-- The CHECK first: its ACCESS EXCLUSIVE lock keeps a still-running newer
-- engine from recording another skipped window before the DELETE (rows
-- written after this commit are checked against the restored list).
ALTER TABLE core.monitor_evaluations
  DROP CONSTRAINT IF EXISTS monitor_evaluations_outcome_check,
  ADD CONSTRAINT monitor_evaluations_outcome_check
    CHECK (outcome IN ('evaluated', 'suppressed', 'skipped_gap', 'skipped_retention')) NOT VALID;
DELETE FROM core.monitor_evaluations WHERE outcome = 'skipped_population_unavailable';
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '600s';
UPDATE core.monitors
SET spec = spec #- '{source,population}'
WHERE source_type = 'rollup' AND spec -> 'source' ->> 'population' = 'baseline_eligible';
UPDATE core.monitor_replay_jobs
SET spec = spec #- '{source,population}'
WHERE spec -> 'source' ->> 'type' = 'rollup' AND spec -> 'source' ->> 'population' = 'baseline_eligible';
COMMIT;

BEGIN;
SET LOCAL statement_timeout = '600s';
ALTER TABLE core.monitor_evaluations VALIDATE CONSTRAINT monitor_evaluations_outcome_check;
COMMIT;
