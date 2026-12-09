-- Restores the 000013 state. Ingestion binaries that run chunked backfills or
-- write rollup_deltas.source_object_id must be rolled back first. A
-- definition left 'backfilling' by a chunked run is restarted from scratch by
-- the older binary (its backfill_run_id fence is kept).
DROP TABLE IF EXISTS core_ingestion.rollup_backfill_chunks;

ALTER TABLE core_ingestion.rollup_definitions
  DROP COLUMN IF EXISTS backfill_completed_at,
  DROP COLUMN IF EXISTS backfill_updated_at,
  DROP COLUMN IF EXISTS backfill_chunks,
  DROP COLUMN IF EXISTS backfill_rows_estimate,
  DROP COLUMN IF EXISTS backfill_rows_scanned,
  DROP COLUMN IF EXISTS backfill_cursor,
  DROP COLUMN IF EXISTS backfill_started_at,
  DROP COLUMN IF EXISTS backfill_as_of;

ALTER TABLE core_ingestion.rollup_deltas
  DROP COLUMN IF EXISTS source_object_id;
