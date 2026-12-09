-- Statistical intelligence Phase 2A-2C (STATISTICAL_INTELLIGENCE_PLAN.md §3.3, §3.4).
--
-- Additive: new columns carry defaults that reproduce the pre-000005 meaning
-- (unpartitioned, aggregate-purpose, zero sum of squares), and every new
-- object is ingestion-owned in core_ingestion. Statements are written to be
-- re-runnable because the store integration tests apply migration files
-- directly against a shared disposable database.
--
-- Lock note: the ALTERs take brief ACCESS EXCLUSIVE locks (constant-default
-- columns do not rewrite). The rollup_buckets key change builds a unique index
-- without CONCURRENTLY (golang-migrate runs each file in one implicit
-- transaction); its duration is proportional to rollup_buckets size, which is
-- small while the rollup workers were unregistered (before this change).

-- 2A: rollup extension ------------------------------------------------------

ALTER TABLE core_ingestion.rollup_definitions
  ADD COLUMN IF NOT EXISTS purpose TEXT NOT NULL DEFAULT 'aggregate',
  ADD COLUMN IF NOT EXISTS partition_field TEXT NOT NULL DEFAULT '';

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conrelid = 'core_ingestion.rollup_definitions'::regclass
      AND conname = 'rollup_definitions_purpose_check'
  ) THEN
    ALTER TABLE core_ingestion.rollup_definitions
      ADD CONSTRAINT rollup_definitions_purpose_check CHECK (purpose IN ('aggregate', 'profile'));
  END IF;
END $$;

-- A profile definition may share (table, group, time, value) with an
-- aggregate definition, and partitioned variants may coexist, so the identity
-- widens to include purpose and partition_field ('' = unpartitioned).
CREATE UNIQUE INDEX IF NOT EXISTS rollup_definitions_identity_v2_key
  ON core_ingestion.rollup_definitions
  (tenant_id, table_name, group_field, time_field, value_field, purpose, partition_field);

DO $$
DECLARE
  c RECORD;
BEGIN
  FOR c IN
    SELECT conname FROM pg_constraint
    WHERE conrelid = 'core_ingestion.rollup_definitions'::regclass AND contype = 'u'
  LOOP
    EXECUTE format('ALTER TABLE core_ingestion.rollup_definitions DROP CONSTRAINT %I', c.conname);
  END LOOP;
END $$;

ALTER TABLE core_ingestion.rollup_deltas
  ADD COLUMN IF NOT EXISTS partition_value TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS d_value_sum_sq NUMERIC NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS value_bin INTEGER NULL;

ALTER TABLE core_ingestion.rollup_buckets
  ADD COLUMN IF NOT EXISTS partition_value TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS value_sum_sq NUMERIC NOT NULL DEFAULT 0;

-- partition_value is the trailing key column so the existing
-- (group_value, bucket_start) range scans used by exact aggregate reads keep
-- their index range condition. Unpartitioned definitions always store ''.
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1
    FROM pg_index i
    JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
    WHERE i.indrelid = 'core_ingestion.rollup_buckets'::regclass
      AND i.indisprimary
      AND a.attname = 'partition_value'
  ) THEN
    CREATE UNIQUE INDEX IF NOT EXISTS rollup_buckets_key_v2
      ON core_ingestion.rollup_buckets
      (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value);
    ALTER TABLE core_ingestion.rollup_buckets DROP CONSTRAINT IF EXISTS rollup_buckets_pkey;
    ALTER TABLE core_ingestion.rollup_buckets
      ADD CONSTRAINT rollup_buckets_pkey PRIMARY KEY USING INDEX rollup_buckets_key_v2;
  END IF;
END $$;

-- Log-scale histogram bin, scheme v1. Relative accuracy alpha = 0.02:
-- gamma = (1 + alpha) / (1 - alpha); bin i covers (gamma^(i-1), gamma^i] and is
-- stored as key = i + 600 for positive values, -(i + 600) for negative values,
-- 0 for |v| < 1e-9. Keys are clamped to [-30000, 30000] (covers +/-1.8e308,
-- infinities and NaN without raising). Must stay byte-for-byte consistent with
-- ingestion.HistogramBin / HistogramRelativeAccuracy in Go; changing it
-- requires a new function version and a rebuild of every profile definition.
CREATE OR REPLACE FUNCTION core_ingestion.rollup_histogram_bin_v1(v double precision)
RETURNS integer
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$
  SELECT CASE
    WHEN abs(v) < 1e-9 THEN 0
    WHEN v > 0 THEN LEAST(ceil(ln(v) / ln(1.02::double precision / 0.98::double precision)) + 600, 30000)::integer
    ELSE -LEAST(ceil(ln(-v) / ln(1.02::double precision / 0.98::double precision)) + 600, 30000)::integer
  END
$$;

-- Daily-resolution value histograms for profile-purpose definitions. count is
-- a signed accumulation of +1/-1 deltas (inserts, updates, retractions); a
-- consistent ledger keeps every bin total >= 0.
CREATE TABLE IF NOT EXISTS core_ingestion.rollup_histograms (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  group_value TEXT NOT NULL,
  partition_value TEXT NOT NULL DEFAULT '',
  bucket_start TIMESTAMPTZ NOT NULL,
  bin INTEGER NOT NULL,
  count BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, definition_id, group_value, partition_value, bucket_start, bin),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.rollup_definitions (tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS rollup_histograms_retention_idx
  ON core_ingestion.rollup_histograms (tenant_id, definition_id, bucket_start);

-- 2B: profiles --------------------------------------------------------------

CREATE TABLE IF NOT EXISTS core_ingestion.profile_definitions (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  name TEXT NOT NULL,
  scope TEXT NOT NULL CHECK (scope IN ('entity', 'peer_group')),
  entity_definition_id UUID NULL,
  segment_field TEXT NOT NULL DEFAULT '',
  value_window_days INTEGER NOT NULL CHECK (value_window_days BETWEEN 1 AND 90),
  hourly_window_days INTEGER NOT NULL CHECK (hourly_window_days BETWEEN 1 AND 90),
  cap_quantile DOUBLE PRECISION NOT NULL CHECK (cap_quantile > 0.5 AND cap_quantile <= 1),
  min_samples INTEGER NOT NULL CHECK (min_samples >= 1),
  last_refreshed_at TIMESTAMPTZ NULL,
  last_full_sweep_at TIMESTAMPTZ NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (tenant_id, definition_id),
  UNIQUE (tenant_id, name, scope),
  CHECK ((scope = 'peer_group') = (entity_definition_id IS NOT NULL)),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.rollup_definitions (tenant_id, id) ON DELETE CASCADE,
  FOREIGN KEY (tenant_id, entity_definition_id)
    REFERENCES core_ingestion.rollup_definitions (tenant_id, id) ON DELETE CASCADE
);

CREATE SEQUENCE IF NOT EXISTS core_ingestion.profile_dirty_mark_seq;

-- Entities touched by applied deltas since their last profile refresh. The
-- applier upserts a fresh mark; the refresh deletes a row only if the mark it
-- observed is still current, so concurrent re-dirtying is never lost.
CREATE TABLE IF NOT EXISTS core_ingestion.profile_dirty_entities (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  group_value TEXT NOT NULL,
  partition_value TEXT NOT NULL DEFAULT '',
  mark BIGINT NOT NULL DEFAULT nextval('core_ingestion.profile_dirty_mark_seq'),
  PRIMARY KEY (tenant_id, definition_id, group_value, partition_value),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.rollup_definitions (tenant_id, id) ON DELETE CASCADE
) WITH (
  autovacuum_vacuum_scale_factor = 0.0,
  autovacuum_vacuum_threshold = 2000,
  autovacuum_analyze_scale_factor = 0.0,
  autovacuum_analyze_threshold = 2000
);

CREATE TABLE IF NOT EXISTS core_ingestion.entity_profiles (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  entity_value TEXT NOT NULL,
  partition_value TEXT NOT NULL DEFAULT '',
  row_count BIGINT NOT NULL,
  sample_count BIGINT NOT NULL,
  value_mean DOUBLE PRECISION NULL,
  value_variance DOUBLE PRECISION NULL,
  value_cap DOUBLE PRECISION NULL,
  value_p50 DOUBLE PRECISION NULL,
  value_p95 DOUBLE PRECISION NULL,
  value_p99 DOUBLE PRECISION NULL,
  raw_value_mean DOUBLE PRECISION NULL,
  raw_value_variance DOUBLE PRECISION NULL,
  hour_of_week_counts BIGINT[] NOT NULL CHECK (cardinality(hour_of_week_counts) = 168),
  hourly_window_hours INTEGER NOT NULL,
  hourly_count_p50 DOUBLE PRECISION NULL,
  hourly_count_p95 DOUBLE PRECISION NULL,
  hourly_count_p99 DOUBLE PRECISION NULL,
  hourly_sum_p50 DOUBLE PRECISION NULL,
  hourly_sum_p95 DOUBLE PRECISION NULL,
  hourly_sum_p99 DOUBLE PRECISION NULL,
  first_activity_at TIMESTAMPTZ NULL,
  last_activity_at TIMESTAMPTZ NULL,
  value_window_start TIMESTAMPTZ NOT NULL,
  value_window_end TIMESTAMPTZ NOT NULL,
  histogram_relative_error DOUBLE PRECISION NOT NULL,
  model_version TEXT NOT NULL,
  computed_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, definition_id, entity_value, partition_value),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.rollup_definitions (tenant_id, id) ON DELETE CASCADE
);

-- Versioned cross-service read contract (decision engine Phase 3).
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
  p.computed_at
FROM core_ingestion.entity_profiles p
JOIN core_ingestion.profile_definitions pd
  ON pd.tenant_id = p.tenant_id AND pd.definition_id = p.definition_id
JOIN core_ingestion.rollup_definitions rd
  ON rd.tenant_id = p.tenant_id AND rd.id = p.definition_id;

-- 2C: seen-value sets -------------------------------------------------------

CREATE TABLE IF NOT EXISTS core_ingestion.seen_value_definitions (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  name TEXT NOT NULL,
  table_name TEXT NOT NULL,
  entity_field TEXT NOT NULL,
  value_field TEXT NOT NULL,
  cardinality_cap INTEGER NOT NULL CHECK (cardinality_cap BETWEEN 1 AND 100000),
  retention_days INTEGER NOT NULL CHECK (retention_days BETWEEN 1 AND 1095),
  model_version TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('active', 'disabled')),
  -- Earliest ingestion time from which every sighting is guaranteed recorded
  -- (created_at plus twice the writers' definition-cache TTL).
  coverage_start_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, name)
);

CREATE INDEX IF NOT EXISTS seen_value_definitions_table_idx
  ON core_ingestion.seen_value_definitions (tenant_id, table_name, status);

-- Times are ingestion times (the `now` of the ingest transaction, also sent
-- as ingested_at on the record.ingested outbox event and stored in the tenant
-- row's updated_at). last_seen_at is throttled: it only moves when a new
-- sighting is at least 1 day later; previous_last_seen_at keeps the value it
-- replaced so a consumer can exclude the triggering ingestion.
CREATE TABLE IF NOT EXISTS core_ingestion.entity_seen_values (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  entity_value TEXT NOT NULL,
  seen_value TEXT NOT NULL,
  first_seen_at TIMESTAMPTZ NOT NULL,
  last_seen_at TIMESTAMPTZ NOT NULL,
  previous_last_seen_at TIMESTAMPTZ NULL,
  PRIMARY KEY (tenant_id, definition_id, entity_value, seen_value),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.seen_value_definitions (tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS entity_seen_values_retention_idx
  ON core_ingestion.entity_seen_values (tenant_id, definition_id, last_seen_at);

-- Per-entity distinct-value counter and overflow marker. Once overflowed_at is
-- set the entity's set is incomplete and stays marked (no new values are
-- recorded); consumers must answer null for that entity.
CREATE TABLE IF NOT EXISTS core_ingestion.entity_seen_value_entities (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  entity_value TEXT NOT NULL,
  value_count BIGINT NOT NULL,
  cardinality_cap INTEGER NOT NULL,
  overflowed_at TIMESTAMPTZ NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, definition_id, entity_value),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.seen_value_definitions (tenant_id, id) ON DELETE CASCADE
);

CREATE OR REPLACE VIEW core_ingestion.entity_seen_values_v1 AS
SELECT
  v.tenant_id,
  d.name AS set_name,
  v.definition_id,
  d.status AS definition_status,
  d.table_name,
  d.entity_field,
  d.value_field,
  d.coverage_start_at,
  d.retention_days,
  v.entity_value,
  v.seen_value,
  v.first_seen_at,
  v.last_seen_at,
  v.previous_last_seen_at,
  86400 AS last_seen_throttle_seconds
FROM core_ingestion.entity_seen_values v
JOIN core_ingestion.seen_value_definitions d
  ON d.tenant_id = v.tenant_id AND d.id = v.definition_id;

CREATE OR REPLACE VIEW core_ingestion.entity_seen_value_entities_v1 AS
SELECT
  e.tenant_id,
  d.name AS set_name,
  e.definition_id,
  d.status AS definition_status,
  d.coverage_start_at,
  d.retention_days,
  e.entity_value,
  e.value_count,
  e.cardinality_cap,
  e.overflowed_at,
  (e.overflowed_at IS NOT NULL) AS overflowed
FROM core_ingestion.entity_seen_value_entities e
JOIN core_ingestion.seen_value_definitions d
  ON d.tenant_id = e.tenant_id AND d.id = e.definition_id;
