-- Statistical pipeline hardening: rollup apply lag visibility, bucket change
-- tracking for monitors, prompt profile refresh after training exclusions,
-- and a fence for concurrent rollup backfills.
--
-- Additive and ingestion-owned; nothing here references another service's
-- objects. Statements are re-runnable because the store integration tests
-- apply migration files directly against a shared disposable database.
--
-- Lock and rewrite notes (PostgreSQL 11+):
--   * ADD COLUMN ... DEFAULT now() / DEFAULT false stores the default in the
--     catalog (now() is STABLE, evaluated once): no table rewrite. Each ALTER
--     takes a brief ACCESS EXCLUSIVE lock on its table. rollup_deltas is on
--     the ingest path, so ingest transactions wait for that lock only for the
--     length of the catalog update (after any in-flight ingest commits).
--   * The indexes are built without CONCURRENTLY (golang-migrate runs each
--     file in one transaction). rollup_buckets_changed_idx blocks writes to
--     rollup_buckets (the applier and backfill only; never ingest) for a time
--     proportional to rollup_buckets size. The two partial indexes start empty
--     (no row has urgent = true yet) and build in one scan of their tables.

-- 1. Delta capture time: lag visibility -------------------------------------
--
-- captured_at is the start time of the transaction that captured the delta
-- (ingest, or the training exclusion consumer). Rows that existed before this
-- migration read the migration time. The oldest pending delta's age is the
-- rollup apply lag.
ALTER TABLE core_ingestion.rollup_deltas
  ADD COLUMN IF NOT EXISTS captured_at TIMESTAMPTZ NOT NULL DEFAULT now();

-- 2. Urgent deltas: prompt profile refresh after training exclusions -------
--
-- The training exclusion consumer writes its retraction and re-add deltas
-- with urgent = true. The applier marks the entities they touch urgent in
-- profile_dirty_entities, and the urgent profile refresh job recomputes only
-- those entities within seconds instead of at the next hourly refresh.
ALTER TABLE core_ingestion.rollup_deltas
  ADD COLUMN IF NOT EXISTS urgent BOOLEAN NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS rollup_deltas_urgent_idx
  ON core_ingestion.rollup_deltas (tenant_id, definition_id, id)
  WHERE urgent;

ALTER TABLE core_ingestion.profile_dirty_entities
  ADD COLUMN IF NOT EXISTS urgent BOOLEAN NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS profile_dirty_entities_urgent_idx
  ON core_ingestion.profile_dirty_entities (tenant_id, definition_id, group_value, partition_value)
  WHERE urgent;

-- 3. Bucket change tracking for monitors -------------------------------------
--
-- last_changed_at is the start time of the transaction that last changed the
-- bucket (applier upsert or backfill write). Rows that existed before this
-- migration read the migration time. The index serves "buckets of definition
-- Y at resolution R changed since X".
ALTER TABLE core_ingestion.rollup_buckets
  ADD COLUMN IF NOT EXISTS last_changed_at TIMESTAMPTZ NOT NULL DEFAULT now();

CREATE INDEX IF NOT EXISTS rollup_buckets_changed_idx
  ON core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, last_changed_at);

-- 4. Backfill fence ------------------------------------------------------------
--
-- Each backfill run stamps the definition with its own run id when it resets
-- the definition to 'capturing', and every later write of the run checks that
-- the stamp is still its own. A second run (for example after River rescued
-- the job, or after the run's advisory-lock connection was lost) therefore
-- supersedes the first, whose remaining writes fail instead of double
-- counting buckets.
ALTER TABLE core_ingestion.rollup_definitions
  ADD COLUMN IF NOT EXISTS backfill_run_id UUID NULL;

-- 5. Monitor read views: appended columns (compatible v1 changes) ------------
--
-- CREATE OR REPLACE VIEW only allows appending columns; the published columns
-- keep their names, types, positions and meaning. Pinned by
-- TestMonitorReadViewsV1Contract.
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
  b.value_sum_sq,
  b.last_changed_at
FROM core_ingestion.rollup_buckets b;

CREATE OR REPLACE VIEW core_ingestion.rollup_pending_deltas_v1 AS
SELECT
  d.tenant_id,
  d.definition_id,
  d.event_time,
  d.captured_at
FROM core_ingestion.rollup_deltas d;
