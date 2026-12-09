-- Statistical read-contract extension (decision-engine statistical rule
-- functions): definition-level views and finer value-percentile anchors.
--
-- Additive and ingestion-owned; nothing here references another service's
-- objects. Statements are re-runnable because the store integration tests
-- apply migration files directly against a shared disposable database.
--
-- Lock note: ADD COLUMN of nullable columns without a default does not rewrite
-- entity_profiles; it takes a brief ACCESS EXCLUSIVE lock. CREATE OR REPLACE
-- VIEW takes a brief ACCESS EXCLUSIVE lock on the view only.

-- 1. More percentile anchors -------------------------------------------------
--
-- Computed by the profile refresh from the same merged value histogram as
-- value_p50/p95/p99 (same 2% relative error, see histogram_relative_error).
-- value_p01..value_p90 are winsorized at value_cap like the existing anchors.
-- value_min / value_max are the representatives of the lowest / highest
-- non-empty histogram bin (within 2% of the exact minimum / maximum);
-- value_max is NOT winsorized, so value_max >= value_cap. Existing rows hold
-- NULL until their next refresh (dirty refresh or the daily full sweep).
ALTER TABLE core_ingestion.entity_profiles
  ADD COLUMN IF NOT EXISTS value_p01 DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_p05 DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_p10 DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_p25 DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_p75 DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_p90 DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_min DOUBLE PRECISION NULL,
  ADD COLUMN IF NOT EXISTS value_max DOUBLE PRECISION NULL;

-- Compatible change to the v1 contract: the 46 published columns keep their
-- names, types, positions and meaning; the new columns are appended at the
-- end and are nullable (CREATE OR REPLACE VIEW only allows appending).
CREATE OR REPLACE VIEW core_ingestion.entity_profiles_v1 AS
SELECT
  p.tenant_id,
  pd.name AS profile_name,
  pd.scope AS profile_scope,
  p.definition_id,
  pd.entity_definition_id,
  rd.status AS definition_status,
  rd.model_version AS definition_model_version,
  rd.table_name,
  rd.group_field AS entity_field,
  rd.time_field,
  rd.value_field,
  rd.value_type,
  rd.partition_field,
  pd.segment_field,
  pd.value_window_days,
  pd.hourly_window_days,
  pd.cap_quantile,
  pd.min_samples,
  p.entity_value,
  p.partition_value,
  p.row_count,
  p.sample_count,
  (p.sample_count >= pd.min_samples) AS sufficient_history,
  p.value_mean,
  p.value_variance,
  p.value_cap,
  p.value_p50,
  p.value_p95,
  p.value_p99,
  p.raw_value_mean,
  p.raw_value_variance,
  p.hour_of_week_counts,
  p.hourly_window_hours,
  p.hourly_count_p50,
  p.hourly_count_p95,
  p.hourly_count_p99,
  p.hourly_sum_p50,
  p.hourly_sum_p95,
  p.hourly_sum_p99,
  p.first_activity_at,
  p.last_activity_at,
  p.value_window_start,
  p.value_window_end,
  p.histogram_relative_error,
  p.model_version AS profile_model_version,
  p.computed_at,
  p.value_p01,
  p.value_p05,
  p.value_p10,
  p.value_p25,
  p.value_p75,
  p.value_p90,
  p.value_min,
  p.value_max
FROM core_ingestion.entity_profiles p
JOIN core_ingestion.profile_definitions pd
  ON pd.tenant_id = p.tenant_id AND pd.definition_id = p.definition_id
JOIN core_ingestion.rollup_definitions rd
  ON rd.tenant_id = p.tenant_id AND rd.id = p.definition_id;

-- 2. Definition-level views ---------------------------------------------------
--
-- One row per definition, whether or not it has rows yet, so a consumer can
-- tell "defined but empty" from "not defined" and read definition metadata
-- without probing the row tables.
--
-- profile_definitions_v1: one row per (profile, scope). A profile with a
-- segment field has an 'entity' row and a 'peer_group' row; for the
-- peer_group row entity_field is the segment field the peer definition is
-- grouped by, segment_field is '' and entity_definition_id names the entity
-- definition (same meaning as in entity_profiles_v1). Usable by rules only
-- while definition_status = 'ready'. A lookup by (tenant_id, profile_name
-- [, profile_scope]) is one probe of the unique index
-- profile_definitions (tenant_id, name, scope) plus one primary-key probe of
-- rollup_definitions per row.
CREATE OR REPLACE VIEW core_ingestion.profile_definitions_v1 AS
SELECT
  pd.tenant_id,
  pd.name AS profile_name,
  pd.scope AS profile_scope,
  pd.definition_id,
  pd.entity_definition_id,
  rd.status AS definition_status,
  rd.model_version AS definition_model_version,
  rd.table_name,
  rd.group_field AS entity_field,
  rd.time_field,
  rd.value_field,
  rd.value_type,
  rd.partition_field,
  pd.segment_field,
  pd.value_window_days,
  pd.hourly_window_days,
  pd.cap_quantile,
  pd.min_samples,
  pd.last_refreshed_at
FROM core_ingestion.profile_definitions pd
JOIN core_ingestion.rollup_definitions rd
  ON rd.tenant_id = pd.tenant_id AND rd.id = pd.definition_id;

-- seen_value_definitions_v1: one row per set. Usable by rules only while
-- definition_status = 'active' (disabling is terminal for the name). A lookup
-- by (tenant_id, set_name) is one probe of the unique index
-- seen_value_definitions (tenant_id, name).
CREATE OR REPLACE VIEW core_ingestion.seen_value_definitions_v1 AS
SELECT
  d.tenant_id,
  d.name AS set_name,
  d.id AS definition_id,
  d.status AS definition_status,
  d.table_name,
  d.entity_field,
  d.value_field,
  d.cardinality_cap,
  d.retention_days,
  d.coverage_start_at,
  d.model_version
FROM core_ingestion.seen_value_definitions d;
