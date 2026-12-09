-- Statistical intelligence Phase 2D (STATISTICAL_INTELLIGENCE_PLAN.md section 3.6):
-- ingestion's consumer of the decision-engine read contract
-- core.training_exclusions_v1. Profile-purpose rollups (and therefore entity
-- profiles) leave out every record that an active exclusion covers.
--
-- Additive and ingestion-owned. Nothing here references decision-engine
-- objects: the consumer reads core.training_exclusions_v1 at run time, so this
-- migration may be applied before or after decision-engine migration 000036.
-- Statements are re-runnable because the store integration tests apply
-- migration files directly against a shared disposable database.

-- Feed cursor. The feed (change_seq) is one sequence across all tenants, so
-- the cursor is keyed by consumer name, not by tenant. One row per consumer.
CREATE TABLE IF NOT EXISTS core_ingestion.training_exclusion_cursors (
  consumer TEXT PRIMARY KEY CHECK (consumer ~ '^[a-z][a-z0-9_]{0,62}$'),
  last_change_seq BIGINT NOT NULL DEFAULT 0 CHECK (last_change_seq >= 0),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Ingestion's applied state per exclusion row (level-triggered processing:
-- active and absent -> apply; reversed and applied/expanding -> reverse;
-- otherwise no-op). Rows are kept after reversal so a feed replay is a no-op.
--
-- state:
--   applied    record row applied, or entity_period row fully expanded
--   expanding  entity_period row active; matching existing records are being
--              covered in keyset batches (cursor_*); new records are covered
--              at ingest time
--   reversing  entity_period row reversed; its covers are being removed in
--              keyset batches (cursor_object_id)
--   reversed   reversal complete
--   invalid    entity_period row that cannot be evaluated against the tenant
--              table (invalid_reason); it covers nothing
CREATE TABLE IF NOT EXISTS core_ingestion.training_exclusion_state (
  tenant_id UUID NOT NULL,
  exclusion_id UUID NOT NULL,
  scope TEXT NOT NULL CHECK (scope IN ('record', 'entity_period')),
  object_type TEXT NOT NULL,
  object_id TEXT NULL,
  entity_field TEXT NULL,
  entity_value TEXT NULL,
  time_field TEXT NULL,
  period_start TIMESTAMPTZ NULL,
  period_end TIMESTAMPTZ NULL,
  state TEXT NOT NULL CHECK (state IN ('applied', 'expanding', 'reversing', 'reversed', 'invalid')),
  invalid_reason TEXT NULL,
  -- indexed: keyset over (time_field, lookup) through an index leading with
  -- entity_field; chunked: bounded chunks of the lookup-field unique index.
  expansion_mode TEXT NULL CHECK (expansion_mode IS NULL OR expansion_mode IN ('indexed', 'chunked')),
  cursor_time TIMESTAMPTZ NULL,
  cursor_object_id TEXT NULL,
  applied_change_seq BIGINT NOT NULL,
  last_change_seq BIGINT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (tenant_id, exclusion_id),
  CHECK ((scope = 'record') = (object_id IS NOT NULL)),
  CHECK (scope = 'record' OR (entity_field IS NOT NULL AND entity_value IS NOT NULL AND time_field IS NOT NULL
    AND period_start IS NOT NULL AND period_end IS NOT NULL)),
  -- invalid_reason is kept when an invalid row is later reversed.
  CHECK (state <> 'invalid' OR invalid_reason IS NOT NULL)
);

-- Ingest-time lookup of active period exclusions for one tenant table.
CREATE INDEX IF NOT EXISTS training_exclusion_state_capture_idx
  ON core_ingestion.training_exclusion_state (tenant_id, object_type)
  WHERE scope = 'entity_period' AND state IN ('expanding', 'applied');

-- Background work queue (expansion and reversal batches) across tenants. Tiny:
-- only exclusions with outstanding work are indexed.
CREATE INDEX IF NOT EXISTS training_exclusion_state_work_idx
  ON core_ingestion.training_exclusion_state (tenant_id, exclusion_id)
  WHERE state IN ('expanding', 'reversing');

-- Which active exclusions cover which record. A record is excluded from
-- profile-purpose rollups while it has at least one row here. The primary key
-- serves the per-delta anti-join on the ingest path and the backfill and
-- reconcile anti-joins; the second index serves reversal of one exclusion.
CREATE TABLE IF NOT EXISTS core_ingestion.training_excluded_records (
  tenant_id UUID NOT NULL,
  object_type TEXT NOT NULL,
  object_id TEXT NOT NULL,
  exclusion_id UUID NOT NULL,
  covered_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (tenant_id, object_type, object_id, exclusion_id),
  FOREIGN KEY (tenant_id, exclusion_id)
    REFERENCES core_ingestion.training_exclusion_state (tenant_id, exclusion_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS training_excluded_records_exclusion_idx
  ON core_ingestion.training_excluded_records (tenant_id, exclusion_id, object_id);

-- Advisory lock key serializing "new record in tenant table" against the
-- consumer's decisions that depend on a record not existing yet (record
-- exclusion of an absent record, and the start or reversal of a period
-- exclusion). Ingest takes it shared, the consumer exclusive. A hash
-- collision only adds serialization, never a missed exclusion.
CREATE OR REPLACE FUNCTION core_ingestion.training_exclusion_table_lock_key(p_tenant_id uuid, p_object_type text)
RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$
  SELECT hashtextextended('core_ingestion.training_exclusion:' || p_tenant_id::text || ':' || p_object_type, 0)
$$;

-- Called by the ingest path once per (tenant, table) per transaction that
-- created records in a table with profile-purpose rollups, after the tenant
-- writes and before the rollup deltas are written. VOLATILE: the RETURN QUERY
-- takes a fresh snapshot after the lock is granted, so it sees every period
-- exclusion whose start committed before this transaction could proceed.
CREATE OR REPLACE FUNCTION core_ingestion.training_exclusion_capture_periods(p_tenant_id uuid, p_object_type text)
RETURNS TABLE (
  exclusion_id uuid,
  entity_field text,
  entity_value text,
  time_field text,
  period_start timestamptz,
  period_end timestamptz
)
LANGUAGE plpgsql VOLATILE
AS $$
BEGIN
  PERFORM pg_advisory_xact_lock_shared(core_ingestion.training_exclusion_table_lock_key(p_tenant_id, p_object_type));
  RETURN QUERY
    SELECT s.exclusion_id, s.entity_field, s.entity_value, s.time_field, s.period_start, s.period_end
    FROM core_ingestion.training_exclusion_state s
    WHERE s.tenant_id = p_tenant_id
      AND s.object_type = p_object_type
      AND s.scope = 'entity_period'
      AND s.state IN ('expanding', 'applied')
    ORDER BY s.entity_field, s.time_field, s.exclusion_id;
END $$;
