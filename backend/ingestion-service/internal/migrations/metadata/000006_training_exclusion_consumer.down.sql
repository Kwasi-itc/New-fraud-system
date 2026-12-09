-- Removing the consumer state re-admits every excluded record only after the
-- affected profile definitions are rebuilt (disable and re-create, or reset
-- to 'capturing' so the backfill runs again): retraction deltas already
-- applied to buckets are not undone by this migration.
DROP FUNCTION IF EXISTS core_ingestion.training_exclusion_capture_periods(uuid, text);
DROP FUNCTION IF EXISTS core_ingestion.training_exclusion_table_lock_key(uuid, text);
DROP TABLE IF EXISTS core_ingestion.training_excluded_records;
DROP TABLE IF EXISTS core_ingestion.training_exclusion_state;
DROP TABLE IF EXISTS core_ingestion.training_exclusion_cursors;
