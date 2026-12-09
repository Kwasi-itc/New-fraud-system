-- Restores the 000006 state: drops the definition views, restores the
-- 46-column entity_profiles_v1 of migration 000005 (CREATE OR REPLACE VIEW
-- cannot remove columns, so the view is dropped and re-created) and drops the
-- added anchor columns. Consumers that read the dropped views or columns must
-- be rolled back first.
DROP VIEW IF EXISTS core_ingestion.seen_value_definitions_v1;
DROP VIEW IF EXISTS core_ingestion.profile_definitions_v1;

DROP VIEW IF EXISTS core_ingestion.entity_profiles_v1;
CREATE VIEW core_ingestion.entity_profiles_v1 AS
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
  p.computed_at
FROM core_ingestion.entity_profiles p
JOIN core_ingestion.profile_definitions pd
  ON pd.tenant_id = p.tenant_id AND pd.definition_id = p.definition_id
JOIN core_ingestion.rollup_definitions rd
  ON rd.tenant_id = p.tenant_id AND rd.id = p.definition_id;

ALTER TABLE core_ingestion.entity_profiles
  DROP COLUMN IF EXISTS value_max,
  DROP COLUMN IF EXISTS value_min,
  DROP COLUMN IF EXISTS value_p90,
  DROP COLUMN IF EXISTS value_p75,
  DROP COLUMN IF EXISTS value_p25,
  DROP COLUMN IF EXISTS value_p10,
  DROP COLUMN IF EXISTS value_p05,
  DROP COLUMN IF EXISTS value_p01;
