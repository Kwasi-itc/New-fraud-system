-- Resumable, chunked single-definition rollup backfill.
--
-- A backfill run now reads the tenant table in keyset chunks of the record
-- lookup key, each chunk in its own short REPEATABLE READ transaction that
-- also writes the chunk's buckets and histograms and advances the cursor, so
-- an interrupted run resumes from its last committed chunk instead of
-- restarting (README "Backfill").
--
-- Delta reconciliation: every chunk records its snapshot. A pending delta is
-- already counted by the backfill exactly when its transaction is visible in
-- the snapshot of the chunk that read its record, so the run's final step
-- deletes those deltas (and only those) before the definition becomes
-- 'ready'. That needs the source record of each delta:
-- rollup_deltas.source_object_id (the record lookup key as text, written by
-- ingest capture and the training exclusion consumer).
--
-- Additive and ingestion-owned; re-runnable.
--
-- Lock and rewrite notes: ADD COLUMN without a default (or with a constant
-- default) is a catalog-only change; each ALTER takes a brief ACCESS
-- EXCLUSIVE lock on its table. rollup_deltas is on the ingest path, so ingest
-- waits for that lock only for the catalog update. lock_timeout makes the
-- migration fail fast instead of queueing ingest behind a long-running
-- reader; re-run it.
SET LOCAL lock_timeout = '5s';

ALTER TABLE core_ingestion.rollup_deltas
  ADD COLUMN IF NOT EXISTS source_object_id TEXT NULL;

-- Progress of the current (or last) backfill run of a definition.
--   backfill_as_of        the run's reference time (bucket retention cutoffs)
--   backfill_started_at   when the run started reading
--   backfill_cursor       last record lookup key read (never exposed by the API)
--   backfill_rows_scanned records read so far
--   backfill_rows_estimate planner estimate of the table's rows at start
--   backfill_chunks       chunks committed
--   backfill_updated_at   last committed chunk
--   backfill_completed_at when the run made the definition 'ready'
ALTER TABLE core_ingestion.rollup_definitions
  ADD COLUMN IF NOT EXISTS backfill_as_of TIMESTAMPTZ NULL,
  ADD COLUMN IF NOT EXISTS backfill_started_at TIMESTAMPTZ NULL,
  ADD COLUMN IF NOT EXISTS backfill_cursor TEXT NULL,
  ADD COLUMN IF NOT EXISTS backfill_rows_scanned BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS backfill_rows_estimate BIGINT NULL,
  ADD COLUMN IF NOT EXISTS backfill_chunks INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS backfill_updated_at TIMESTAMPTZ NULL,
  ADD COLUMN IF NOT EXISTS backfill_completed_at TIMESTAMPTZ NULL;

-- One row per committed chunk of a run: the chunk covers lookup keys in
-- (previous chunk's hi_key, hi_key] and was read in snapshot. Rows are
-- deleted when the run completes, and with the definition.
CREATE TABLE IF NOT EXISTS core_ingestion.rollup_backfill_chunks (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  run_id UUID NOT NULL,
  hi_key TEXT NOT NULL,
  snapshot pg_snapshot NOT NULL,
  rows_read BIGINT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, definition_id, run_id, hi_key),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.rollup_definitions (tenant_id, id) ON DELETE CASCADE
);

