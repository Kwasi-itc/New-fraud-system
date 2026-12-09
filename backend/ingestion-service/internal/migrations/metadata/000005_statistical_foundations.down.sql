DROP VIEW IF EXISTS core_ingestion.entity_seen_value_entities_v1;
DROP VIEW IF EXISTS core_ingestion.entity_seen_values_v1;
DROP TABLE IF EXISTS core_ingestion.entity_seen_value_entities;
DROP TABLE IF EXISTS core_ingestion.entity_seen_values;
DROP TABLE IF EXISTS core_ingestion.seen_value_definitions;

DROP VIEW IF EXISTS core_ingestion.entity_profiles_v1;
DROP TABLE IF EXISTS core_ingestion.entity_profiles;
DROP TABLE IF EXISTS core_ingestion.profile_dirty_entities;
DROP SEQUENCE IF EXISTS core_ingestion.profile_dirty_mark_seq;
DROP TABLE IF EXISTS core_ingestion.profile_definitions;
DROP TABLE IF EXISTS core_ingestion.rollup_histograms;
DROP FUNCTION IF EXISTS core_ingestion.rollup_histogram_bin_v1(double precision);

-- Restoring the 000003 identity requires removing rows that only the wider
-- identity allowed: profile-purpose and partitioned definitions (their deltas
-- and buckets cascade).
DELETE FROM core_ingestion.rollup_definitions WHERE purpose <> 'aggregate' OR partition_field <> '';
DELETE FROM core_ingestion.rollup_buckets WHERE partition_value <> '';

ALTER TABLE core_ingestion.rollup_buckets DROP CONSTRAINT IF EXISTS rollup_buckets_pkey;
ALTER TABLE core_ingestion.rollup_buckets
  ADD CONSTRAINT rollup_buckets_pkey PRIMARY KEY (tenant_id, definition_id, resolution, group_value, bucket_start);
ALTER TABLE core_ingestion.rollup_buckets DROP COLUMN IF EXISTS value_sum_sq, DROP COLUMN IF EXISTS partition_value;
ALTER TABLE core_ingestion.rollup_deltas
  DROP COLUMN IF EXISTS value_bin,
  DROP COLUMN IF EXISTS d_value_sum_sq,
  DROP COLUMN IF EXISTS partition_value;

DROP INDEX IF EXISTS core_ingestion.rollup_definitions_identity_v2_key;
ALTER TABLE core_ingestion.rollup_definitions DROP CONSTRAINT IF EXISTS rollup_definitions_purpose_check;
ALTER TABLE core_ingestion.rollup_definitions
  DROP COLUMN IF EXISTS partition_field,
  DROP COLUMN IF EXISTS purpose;
ALTER TABLE core_ingestion.rollup_definitions
  ADD CONSTRAINT rollup_definitions_tenant_id_table_name_group_field_time_field_value_field_key
  UNIQUE (tenant_id, table_name, group_field, time_field, value_field);
