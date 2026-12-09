-- Read contracts for decision-engine monitors (STATISTICAL_INTELLIGENCE_PLAN.md
-- section 3.9). Monitors evaluate thresholds and change points over rollup
-- buckets; until now the decision engine read core_ingestion.rollup_* tables
-- directly (exact Aggregator pushdown). These views are the documented,
-- versioned surface for monitors:
--
--   * rollup_definitions_v1: one row per rollup definition (any purpose and
--     partition), with the backing profile name when the definition belongs
--     to a profile, so a monitor can name its source and check its status;
--   * rollup_buckets_v1: bucket rows (15m, 1h, 1d resolutions). Lookups lead
--     with the primary key prefix (tenant_id, definition_id, resolution,
--     group_value[, bucket_start]);
--   * rollup_pending_deltas_v1: deltas captured but not yet folded into
--     buckets. A window is complete for monitors only when no pending delta
--     of the definition has an event_time before the window end.
--
-- Views only: no table, index or write-path change. Column lists are pinned by
-- TestMonitorReadViewsV1Contract; an incompatible change needs a _v2 view.
-- Re-runnable because the store integration tests apply migration files
-- directly against a shared disposable database.

CREATE OR REPLACE VIEW core_ingestion.rollup_definitions_v1 AS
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

CREATE OR REPLACE VIEW core_ingestion.rollup_buckets_v1 AS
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

CREATE OR REPLACE VIEW core_ingestion.rollup_pending_deltas_v1 AS
SELECT
  d.tenant_id,
  d.definition_id,
  d.event_time
FROM core_ingestion.rollup_deltas d;
