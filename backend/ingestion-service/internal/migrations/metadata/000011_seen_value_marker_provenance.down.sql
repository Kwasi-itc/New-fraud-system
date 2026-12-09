-- Restores the 000010 state. Consumers of the appended view columns
-- (entity_seen_value_records_v1.sighted_at_approximate, .sighted_not_before,
-- .training_excluded; seen_value_definitions_v1.marker_backfill_state,
-- .marker_backfill_completed_at) and ingestion binaries that run the marker
-- backfill must be rolled back first. Migration 000012 (the pair index) must
-- be rolled back before this one.
--
-- Backfilled (approximate) markers are deleted: without the flag they would
-- read as exact.

DROP VIEW IF EXISTS core_ingestion.seen_value_definitions_v1;
CREATE VIEW core_ingestion.seen_value_definitions_v1 AS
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

DROP VIEW IF EXISTS core_ingestion.entity_seen_value_records_v1;
CREATE VIEW core_ingestion.entity_seen_value_records_v1 AS
SELECT
  r.tenant_id,
  d.name AS set_name,
  r.definition_id,
  d.status AS definition_status,
  r.object_id,
  r.entity_value,
  r.seen_value,
  r.sighted_at
FROM core_ingestion.entity_seen_value_records r
JOIN core_ingestion.seen_value_definitions d
  ON d.tenant_id = r.tenant_id AND d.id = r.definition_id;

DROP INDEX IF EXISTS core_ingestion.seen_value_definitions_marker_backfill_idx;
ALTER TABLE core_ingestion.seen_value_definitions
  DROP CONSTRAINT IF EXISTS seen_value_definitions_marker_backfill_state_check,
  DROP COLUMN IF EXISTS marker_backfill_completed_at,
  DROP COLUMN IF EXISTS marker_backfill_updated_at,
  DROP COLUMN IF EXISTS marker_backfill_created,
  DROP COLUMN IF EXISTS marker_backfill_scanned,
  DROP COLUMN IF EXISTS marker_backfill_cursor,
  DROP COLUMN IF EXISTS marker_backfill_state;

DELETE FROM core_ingestion.entity_seen_value_records WHERE sighted_at_approximate;
ALTER TABLE core_ingestion.entity_seen_value_records
  DROP CONSTRAINT IF EXISTS entity_seen_value_records_bounds_check,
  DROP COLUMN IF EXISTS sighted_not_before,
  DROP COLUMN IF EXISTS sighted_at_approximate;
