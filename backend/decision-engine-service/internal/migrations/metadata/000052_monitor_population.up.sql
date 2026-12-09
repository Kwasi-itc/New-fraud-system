-- Monitor populations (README "Monitors", "Populations"). Decision-engine
-- owned; additive. Reads no other service's objects.
--
-- A rollup monitor's spec gains source.population:
--   * all_activity: every record, including records under training exclusion
--     (core_ingestion.rollup_buckets_v1.all_*, ingestion 000016);
--   * baseline_eligible: rows/value_* as before (exclusion-adjusted for
--     profile rollups).
-- New monitors default to all_activity. Every monitor saved before this
-- migration read the baseline_eligible columns, so this migration writes
-- population = baseline_eligible into each stored rollup spec that lacks the
-- key, keeping exactly what each monitor measures:
--   * core.monitors: every status, archived included (the API returns
--     archived specs, and an archived spec is the history of what was
--     measured). version and updated_at are not changed: the value only
--     makes the existing meaning explicit, and a client holding the previous
--     version that saves without the key keeps the stored population.
--   * core.monitor_replay_jobs: queued or running jobs are re-run from their
--     stored spec, and finished ones are returned by the API until they
--     expire (MONITOR_REPLAY_RETENTION). request_hash is not recomputed: a
--     retry with the same Idempotency-Key of a request submitted before the
--     upgrade, within the job retention, hashes the now explicit spec and is
--     answered 409 idempotency_conflict (submit with a new key).
--   No other table stores a spec (signals, observations and deliveries keep
--   evidence, not definitions).
--
-- core.monitor_evaluations.outcome gains skipped_population_unavailable: an
-- all_activity window starting before the definition's all_activity_from,
-- recorded instead of being evaluated as zero.
--
-- Lock profile:
--   1. The outcome CHECK is replaced NOT VALID in a short transaction
--      (ACCESS EXCLUSIVE on monitor_evaluations for the catalog change only;
--      lock_timeout bounds the wait) and validated in a second transaction
--      (SHARE UPDATE EXCLUSIVE: reads and writes continue). The new list is a
--      superset of the old one, so validation cannot fail.
--   2. Each spec UPDATE is one statement in its own transaction. It changes
--      no key column, so it takes FOR NO KEY UPDATE row locks, which do not
--      conflict with the engine's foreign-key checks (KEY SHARE); it waits
--      only for authoring transactions on the same monitor (GetForUpdate)
--      and replay-job checkpoints. Size: at most 500 live monitors per
--      tenant (MaxMonitorsPerTenant) plus archived ones, and replay jobs are
--      bounded by their retention. Measured on 62,500 monitors (50,000
--      rollup, about 1 KB specs) on a laptop Docker PostgreSQL 16: 1.1 s, and
--      48 ms when re-run (README "Migrations"). The statement is
--      re-runnable: rows that already carry the key are skipped.
--      A spec within 30 bytes of the 64 KiB spec CHECK would fail the
--      statement (and the migration) instead of being truncated.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
ALTER TABLE core.monitor_evaluations
  DROP CONSTRAINT IF EXISTS monitor_evaluations_outcome_check,
  ADD CONSTRAINT monitor_evaluations_outcome_check
    CHECK (outcome IN ('evaluated', 'suppressed', 'skipped_gap', 'skipped_retention', 'skipped_population_unavailable')) NOT VALID;
COMMIT;

BEGIN;
SET LOCAL statement_timeout = '600s';
ALTER TABLE core.monitor_evaluations VALIDATE CONSTRAINT monitor_evaluations_outcome_check;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '600s';
UPDATE core.monitors
SET spec = jsonb_set(spec, '{source,population}', '"baseline_eligible"')
WHERE source_type = 'rollup'
  AND jsonb_typeof(spec -> 'source') = 'object'
  AND NOT (spec -> 'source' ? 'population');
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '600s';
UPDATE core.monitor_replay_jobs
SET spec = jsonb_set(spec, '{source,population}', '"baseline_eligible"')
WHERE spec -> 'source' ->> 'type' = 'rollup'
  AND jsonb_typeof(spec -> 'source') = 'object'
  AND NOT (spec -> 'source' ? 'population');
COMMIT;
