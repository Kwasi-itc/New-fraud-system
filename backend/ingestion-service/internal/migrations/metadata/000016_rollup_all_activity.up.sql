-- All-activity rollup totals for decision-engine monitors.
--
-- Profile-purpose rollups leave out records under training exclusion (open
-- cases, confirmed fraud, account periods): they are the baseline that
-- profiles and histograms are computed from. A monitor watching a profile
-- rollup also needs the unadjusted "all activity" totals, or a declined
-- attack whose decisions open cases disappears from the monitor. Instead of
-- dropping the contribution of a covered record, ingest and the training
-- exclusion consumer now maintain it in separate per-bucket columns:
--
--   all-activity total = rows (exclusion-adjusted) + excluded_rows, etc.
--
-- Additive and ingestion-owned; nothing here references another service's
-- objects. Statements are re-runnable because the store integration tests
-- apply migration files directly against a shared disposable database.
--
-- Lock and rewrite notes (PostgreSQL 11+):
--   * ADD COLUMN ... NOT NULL DEFAULT <constant> stores the default in the
--     catalog: no table rewrite and no scan. Each ALTER takes a brief ACCESS
--     EXCLUSIVE lock on its table. rollup_deltas is on the ingest path, so
--     ingest waits for that lock only for the length of the catalog update
--     (after any in-flight ingest commits). rollup_buckets is written by the
--     applier and the backfill only.
--   * The rollup_definitions UPDATE touches only profile-purpose definitions
--     of tables that have training exclusion covers (one primary-key-prefix
--     probe of training_excluded_records per profile definition); it does not
--     change key columns, so it takes FOR NO KEY UPDATE row locks that do not
--     conflict with ingest's foreign-key checks (KEY SHARE).
--   * CREATE OR REPLACE VIEW takes a brief ACCESS EXCLUSIVE lock on the view.
--   * lock_timeout makes the migration fail fast instead of queueing ingest
--     behind a long-running reader; re-run it.
SET LOCAL lock_timeout = '5s';

-- 1. Excluded deltas ----------------------------------------------------------
--
-- A delta with excluded = true adds to its bucket's excluded_* columns only
-- (never to rows/value_*, never to histograms, and it does not mark profile
-- entities dirty). Written only for profile-purpose definitions: by ingest
-- for a record covered by a training exclusion, and by the training exclusion
-- consumer as the mirror of each retraction (+1 excluded) and re-add (-1
-- excluded).
ALTER TABLE core_ingestion.rollup_deltas
  ADD COLUMN IF NOT EXISTS excluded BOOLEAN NOT NULL DEFAULT false;

-- 2. Excluded contribution per bucket ----------------------------------------
ALTER TABLE core_ingestion.rollup_buckets
  ADD COLUMN IF NOT EXISTS excluded_rows BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS excluded_value_count BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS excluded_value_sum NUMERIC NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS excluded_value_sum_sq NUMERIC NOT NULL DEFAULT 0;

-- 3. Completeness marker ---------------------------------------------------------
--
-- all_activity_from: the all-activity totals (rollup_buckets_v1.all_*) are
-- complete for buckets whose bucket_start >= all_activity_from; NULL means
-- complete for every bucket. Existing buckets of a profile-purpose
-- definition whose table already has covers lack the contribution of the
-- records covered before this migration, so those definitions are marked
-- from the migration time. Every other definition never dropped anything and
-- stays NULL. A new backfill run clears the marker (the rebuilt buckets are
-- complete); the reconciler advances it when it finds an all-activity
-- mismatch.
--
-- The column is added and initialised in one step, only when it is missing,
-- so a re-run never moves an existing marker.
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = 'core_ingestion' AND table_name = 'rollup_definitions' AND column_name = 'all_activity_from'
  ) THEN
    ALTER TABLE core_ingestion.rollup_definitions ADD COLUMN all_activity_from TIMESTAMPTZ NULL;
    UPDATE core_ingestion.rollup_definitions d
    SET all_activity_from = now()
    WHERE d.purpose = 'profile'
      AND EXISTS (
        SELECT 1 FROM core_ingestion.training_excluded_records e
        WHERE e.tenant_id = d.tenant_id AND e.object_type = d.table_name
      );
  END IF;
END $$;

-- 4. Monitor read views: appended columns (compatible v1 changes) ------------
--
-- CREATE OR REPLACE VIEW only allows appending columns; the published columns
-- keep their names, types, positions and meaning (rows/value_* stay
-- exclusion-adjusted for profile-purpose definitions). Pinned by
-- TestMonitorReadViewsV1Contract.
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
  d.updated_at,
  d.all_activity_from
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
  b.value_sum_sq,
  b.last_changed_at,
  b.rows + b.excluded_rows AS all_rows,
  b.value_count + b.excluded_value_count AS all_value_count,
  b.value_sum + b.excluded_value_sum AS all_value_sum,
  b.value_sum_sq + b.excluded_value_sum_sq AS all_value_sum_sq
FROM core_ingestion.rollup_buckets b;
