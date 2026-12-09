-- Restores the 000015 state (views as defined by 000010). Consumers that read
-- the appended columns (rollup_buckets_v1.all_*, rollup_definitions_v1.
-- all_activity_from) must stop doing so first, and every ingestion replica
-- must run a binary without all-activity support first: an older binary
-- drops the deltas of covered records again instead of flagging them.
--
-- Pending excluded deltas are deleted before their flag is dropped: an older
-- applier would otherwise fold them into the exclusion-adjusted columns.
-- Profiles stay correct, because excluded deltas never touched rows/value_*
-- or histograms; only the all-activity totals are lost with the columns.
-- The DELETE is one sequential scan of the pending-delta queue (normally
-- small: the applier drains it every few seconds).
--
-- The views are dropped and re-created because CREATE OR REPLACE VIEW cannot
-- remove columns. DROP VIEW without CASCADE fails if another object depends
-- on a view, instead of silently dropping it.
SET LOCAL lock_timeout = '5s';

DELETE FROM core_ingestion.rollup_deltas WHERE excluded;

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
  b.value_sum_sq,
  b.last_changed_at
FROM core_ingestion.rollup_buckets b;

DROP VIEW IF EXISTS core_ingestion.rollup_definitions_v1;
CREATE VIEW core_ingestion.rollup_definitions_v1 AS
SELECT
  d.tenant_id,
  d.id AS definition_id,
  d.status AS definition_status,
  d.purpose,
  d.table_name,
  d.group_field,
  d.partition_field,
  d.time_field,
  d.value_field,
  d.value_type,
  d.model_version,
  COALESCE(p.name, '') AS profile_name,
  COALESCE(p.scope, '') AS profile_scope,
  d.created_at,
  d.updated_at
FROM core_ingestion.rollup_definitions d
LEFT JOIN core_ingestion.profile_definitions p
  ON p.tenant_id = d.tenant_id AND p.definition_id = d.id;

ALTER TABLE core_ingestion.rollup_definitions DROP COLUMN IF EXISTS all_activity_from;

ALTER TABLE core_ingestion.rollup_buckets
  DROP COLUMN IF EXISTS excluded_rows,
  DROP COLUMN IF EXISTS excluded_value_count,
  DROP COLUMN IF EXISTS excluded_value_sum,
  DROP COLUMN IF EXISTS excluded_value_sum_sq;

ALTER TABLE core_ingestion.rollup_deltas DROP COLUMN IF EXISTS excluded;
