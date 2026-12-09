-- Restores the 000009 state. Consumers that read the appended columns
-- (rollup_buckets_v1.last_changed_at, rollup_pending_deltas_v1.captured_at)
-- must stop doing so first. Ingestion binaries that write urgent deltas or the
-- backfill fence must be rolled back first as well.
--
-- The views are dropped and re-created because CREATE OR REPLACE VIEW cannot
-- remove columns.

DROP VIEW IF EXISTS core_ingestion.rollup_pending_deltas_v1;
CREATE VIEW core_ingestion.rollup_pending_deltas_v1 AS
SELECT
  d.tenant_id,
  d.definition_id,
  d.event_time
FROM core_ingestion.rollup_deltas d;

DROP VIEW IF EXISTS core_ingestion.rollup_buckets_v1;
CREATE VIEW core_ingestion.rollup_buckets_v1 AS
SELECT
  b.tenant_id,
  b.definition_id,
  b.resolution,
  b.group_value,
  b.bucket_start,
  b.partition_value,
  b.rows,
  b.value_count,
  b.value_sum,
  b.value_sum_sq
FROM core_ingestion.rollup_buckets b;

ALTER TABLE core_ingestion.rollup_definitions DROP COLUMN IF EXISTS backfill_run_id;

DROP INDEX IF EXISTS core_ingestion.rollup_buckets_changed_idx;
ALTER TABLE core_ingestion.rollup_buckets DROP COLUMN IF EXISTS last_changed_at;

DROP INDEX IF EXISTS core_ingestion.profile_dirty_entities_urgent_idx;
ALTER TABLE core_ingestion.profile_dirty_entities DROP COLUMN IF EXISTS urgent;

DROP INDEX IF EXISTS core_ingestion.rollup_deltas_urgent_idx;
ALTER TABLE core_ingestion.rollup_deltas DROP COLUMN IF EXISTS urgent;
ALTER TABLE core_ingestion.rollup_deltas DROP COLUMN IF EXISTS captured_at;
