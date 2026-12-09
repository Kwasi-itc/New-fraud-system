-- Seen-value record marker provenance:
--   * approximate markers for records whose pair was set before migration
--     000008 (created by the seen_value_marker_backfill job), with the
--     bounds of the unknown true sighting time;
--   * marker backfill progress on each set definition;
--   * training exclusion status of each marker's record in the read view.
--
-- Additive and ingestion-owned; nothing here references another service's
-- objects. Statements are re-runnable because the store integration tests
-- apply migration files directly against a shared disposable database. The
-- (entity, value) lookup index on markers is built CONCURRENTLY by 000012.
--
-- Lock notes: ADD COLUMN with a constant default or NULL does not rewrite;
-- each ALTER takes a brief ACCESS EXCLUSIVE lock. The CHECK constraint is
-- added NOT VALID (new and updated rows are checked; no scan under the lock):
-- every existing row satisfies it, because the new column is NULL.

-- 1. Approximate markers -------------------------------------------------------
--
-- sighted_at_approximate = false (every marker written by ingest): sighted_at
-- is the exact ingestion time of the write that gave the record its pair.
-- sighted_at_approximate = true (backfilled): that write's time is not
-- recoverable. The true sighting time T satisfies
--   sighted_not_before <= T <= sighted_at
-- where sighted_at is the record's updated_at (the time of its last write,
-- which is at or after the write that set the pair) and sighted_not_before
-- is the record's valid_from (database time at the record's creation),
-- capped at sighted_at; NULL when the table has no valid_from column.
ALTER TABLE core_ingestion.entity_seen_value_records
  ADD COLUMN IF NOT EXISTS sighted_at_approximate BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS sighted_not_before TIMESTAMPTZ NULL;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conrelid = 'core_ingestion.entity_seen_value_records'::regclass
      AND conname = 'entity_seen_value_records_bounds_check'
  ) THEN
    ALTER TABLE core_ingestion.entity_seen_value_records
      ADD CONSTRAINT entity_seen_value_records_bounds_check
      CHECK (sighted_not_before IS NULL OR (sighted_at_approximate AND sighted_not_before <= sighted_at)) NOT VALID;
  END IF;
END $$;

-- 2. Marker backfill progress per set -------------------------------------------
--
-- marker_backfill_state:
--   pending     sets that existed when this migration ran; not started
--   running     a keyset pass over the tenant table is in progress
--               (marker_backfill_cursor is the last record lookup key done)
--   complete    every record of the table was visited once
--   not_needed  sets created after this migration: every sighting since
--               coverage_start_at has an exact marker
--   skipped     the set was disabled before the backfill completed
-- Existing rows take 'pending'; the column default then becomes 'not_needed'
-- for sets created later.
ALTER TABLE core_ingestion.seen_value_definitions
  ADD COLUMN IF NOT EXISTS marker_backfill_state TEXT NOT NULL DEFAULT 'pending',
  ADD COLUMN IF NOT EXISTS marker_backfill_cursor TEXT NULL,
  ADD COLUMN IF NOT EXISTS marker_backfill_scanned BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS marker_backfill_created BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS marker_backfill_updated_at TIMESTAMPTZ NULL,
  ADD COLUMN IF NOT EXISTS marker_backfill_completed_at TIMESTAMPTZ NULL;

ALTER TABLE core_ingestion.seen_value_definitions
  ALTER COLUMN marker_backfill_state SET DEFAULT 'not_needed';

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conrelid = 'core_ingestion.seen_value_definitions'::regclass
      AND conname = 'seen_value_definitions_marker_backfill_state_check'
  ) THEN
    ALTER TABLE core_ingestion.seen_value_definitions
      ADD CONSTRAINT seen_value_definitions_marker_backfill_state_check
      CHECK (marker_backfill_state IN ('pending', 'running', 'complete', 'not_needed', 'skipped'));
  END IF;
END $$;

-- The backfill job's work list: only sets with outstanding work are indexed.
CREATE INDEX IF NOT EXISTS seen_value_definitions_marker_backfill_idx
  ON core_ingestion.seen_value_definitions (tenant_id, id)
  WHERE marker_backfill_state IN ('pending', 'running');

-- 3. Read views: appended columns (compatible v1 changes) ----------------------
--
-- entity_seen_value_records_v1 appends:
--   sighted_at_approximate, sighted_not_before (see 1);
--   training_excluded: whether ingestion currently holds an active training
--   exclusion cover for the marker's record (the same covers that keep the
--   record out of profiles). Computed at read time by one primary-key probe
--   of training_excluded_records; a query that does not select it does not
--   pay for it.
-- Pinned by TestEntitySeenValueRecordsV1ViewContract.
CREATE OR REPLACE VIEW core_ingestion.entity_seen_value_records_v1 AS
SELECT
  r.tenant_id,
  d.name AS set_name,
  r.definition_id,
  d.status AS definition_status,
  r.object_id,
  r.entity_value,
  r.seen_value,
  r.sighted_at,
  r.sighted_at_approximate,
  r.sighted_not_before,
  EXISTS (
    SELECT 1 FROM core_ingestion.training_excluded_records e
    WHERE e.tenant_id = r.tenant_id AND e.object_type = d.table_name AND e.object_id = r.object_id
  ) AS training_excluded
FROM core_ingestion.entity_seen_value_records r
JOIN core_ingestion.seen_value_definitions d
  ON d.tenant_id = r.tenant_id AND d.id = r.definition_id;

-- seen_value_definitions_v1 appends the marker backfill state and its
-- completion time. Pinned by TestSeenValueDefinitionsV1ViewContract.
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
  d.model_version,
  d.marker_backfill_state,
  d.marker_backfill_completed_at
FROM core_ingestion.seen_value_definitions d;
