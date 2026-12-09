-- Training exclusions (STATISTICAL_INTELLIGENCE_PLAN.md section 3.6).
-- Decision-engine owned. Read by ingestion (profile retraction) and by the
-- anomaly trainer only through the versioned view core.training_exclusions_v1.
--
-- Change feed design. Consumers cursor on change_seq ("change_seq > cursor").
-- A sequence value drawn inside the writing transaction would be unsafe under
-- READ COMMITTED: a transaction holding a smaller value can commit after a
-- consumer has already read a larger one, and that row would be skipped for
-- ever. change_seq is therefore NOT assigned by writers. Writers insert rows
-- with change_seq NULL ("pending"); core.assign_training_exclusion_sequence
-- assigns numbers to committed pending rows while holding a transaction-level
-- advisory lock, so sequencer transactions are strictly serialized and commit
-- in the order of the numbers they draw. Any change_seq a consumer can see was
-- committed after every smaller change_seq that will ever exist. A reversal
-- sets change_seq back to NULL (enforced by the guard trigger), so the row
-- re-enters the feed with a new, larger number.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

-- CACHE 1: only the serialized sequencer draws values, in increasing order.
CREATE SEQUENCE core.training_exclusion_change_seq AS bigint MINVALUE 1 START 1 INCREMENT 1 CACHE 1 NO CYCLE;

CREATE TABLE core.training_exclusions (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  -- record: one tenant record (object_type, object_id).
  -- entity_period: every record of object_type whose entity_field equals
  -- entity_value and whose time_field lies in [period_start, period_end).
  scope TEXT NOT NULL,
  object_type TEXT NOT NULL,
  object_id TEXT NULL,
  entity_field TEXT NULL,
  entity_value TEXT NULL,
  time_field TEXT NULL,
  period_start TIMESTAMPTZ NULL,
  period_end TIMESTAMPTZ NULL,
  source TEXT NOT NULL,
  -- Idempotency key within (tenant, source): decision id, investigator review
  -- operation id, screening id, or the analyst's operation id.
  source_ref TEXT NOT NULL,
  reason_code TEXT NOT NULL,
  note TEXT NULL,
  decision_id UUID NULL,
  case_id UUID NULL,
  actor_id TEXT NULL,
  request_hash TEXT NULL,
  excluded_at TIMESTAMPTZ NOT NULL,
  reversed_at TIMESTAMPTZ NULL,
  reversed_by TEXT NULL,
  reversal_note TEXT NULL,
  reversal_operation_id UUID NULL,
  change_seq BIGINT NULL,
  changed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT training_exclusions_source_ref_key UNIQUE (tenant_id, source, source_ref),
  CONSTRAINT training_exclusions_scope_check CHECK (scope IN ('record', 'entity_period')),
  CONSTRAINT training_exclusions_source_check CHECK (source IN ('decision_outcome', 'investigator_review', 'screening', 'manual', 'account_period')),
  CONSTRAINT training_exclusions_source_scope_check CHECK ((source = 'account_period') = (scope = 'entity_period')),
  CONSTRAINT training_exclusions_shape_check CHECK (
    (scope = 'record'
      AND object_id IS NOT NULL AND octet_length(object_id) BETWEEN 1 AND 1024
      AND entity_field IS NULL AND entity_value IS NULL AND time_field IS NULL
      AND period_start IS NULL AND period_end IS NULL)
    OR
    (scope = 'entity_period'
      AND object_id IS NULL
      AND entity_field IS NOT NULL AND octet_length(entity_field) BETWEEN 1 AND 128
      AND entity_value IS NOT NULL AND octet_length(entity_value) BETWEEN 1 AND 512
      AND time_field IS NOT NULL AND octet_length(time_field) BETWEEN 1 AND 128
      AND period_start IS NOT NULL AND period_end IS NOT NULL AND period_end > period_start)
  ),
  CONSTRAINT training_exclusions_object_type_check CHECK (octet_length(object_type) BETWEEN 1 AND 128),
  CONSTRAINT training_exclusions_source_ref_check CHECK (octet_length(source_ref) BETWEEN 1 AND 128),
  CONSTRAINT training_exclusions_reason_code_check CHECK (reason_code ~ '^[a-z][a-z0-9_]{0,63}$'),
  CONSTRAINT training_exclusions_note_check CHECK (note IS NULL OR octet_length(note) BETWEEN 1 AND 2000),
  CONSTRAINT training_exclusions_reversal_note_check CHECK (reversal_note IS NULL OR octet_length(reversal_note) BETWEEN 1 AND 2000),
  -- Analyst-created rows always carry who, why and the request digest.
  CONSTRAINT training_exclusions_analyst_audit_check CHECK (
    source NOT IN ('manual', 'account_period')
    OR (actor_id IS NOT NULL AND note IS NOT NULL AND request_hash IS NOT NULL)
  ),
  -- Only analyst-created rows can be reversed (plan section 3.6).
  CONSTRAINT training_exclusions_reversible_check CHECK (reversed_at IS NULL OR source IN ('manual', 'account_period')),
  CONSTRAINT training_exclusions_reversal_audit_check CHECK (
    (reversed_at IS NULL AND reversed_by IS NULL AND reversal_note IS NULL AND reversal_operation_id IS NULL)
    OR (reversed_at IS NOT NULL AND reversed_by IS NOT NULL AND reversal_note IS NOT NULL AND reversal_operation_id IS NOT NULL)
  )
);

-- Consumer cursor: change_seq > cursor ORDER BY change_seq LIMIT n. B-tree
-- indexes NULLs too, so the sequencer's "change_seq IS NULL" scan uses this
-- index as well; no separate pending index is maintained on the write path.
CREATE UNIQUE INDEX training_exclusions_change_seq_key
  ON core.training_exclusions (change_seq);

-- Trainer anti-join and API filter for record exclusions.
CREATE INDEX training_exclusions_record_idx
  ON core.training_exclusions (tenant_id, object_type, object_id)
  WHERE scope = 'record';

-- Trainer and consumer lookup for account-period exclusions.
CREATE INDEX training_exclusions_entity_period_idx
  ON core.training_exclusions (tenant_id, object_type, entity_field, entity_value, period_start)
  WHERE scope = 'entity_period';

-- Analyst list, newest first, keyset paginated.
CREATE INDEX training_exclusions_tenant_excluded_idx
  ON core.training_exclusions (tenant_id, excluded_at DESC, id DESC);

-- Guard: rows are append-only audit records. Only the one-way reversal and
-- the sequencer's change_seq assignment may change a row.
CREATE FUNCTION core.guard_training_exclusion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Training exclusions are append-only; reverse an exclusion instead of deleting it';
  END IF;
  IF TG_OP = 'INSERT' THEN
    IF NEW.change_seq IS NOT NULL THEN
      RAISE EXCEPTION 'change_seq is assigned only by core.assign_training_exclusion_sequence';
    END IF;
    IF NEW.reversed_at IS NOT NULL THEN
      RAISE EXCEPTION 'A training exclusion cannot be inserted already reversed';
    END IF;
    NEW.changed_at := clock_timestamp();
    RETURN NEW;
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.scope, NEW.object_type, NEW.object_id, NEW.entity_field, NEW.entity_value,
      NEW.time_field, NEW.period_start, NEW.period_end, NEW.source, NEW.source_ref, NEW.reason_code, NEW.note,
      NEW.decision_id, NEW.case_id, NEW.actor_id, NEW.request_hash, NEW.excluded_at)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.scope, OLD.object_type, OLD.object_id, OLD.entity_field, OLD.entity_value,
      OLD.time_field, OLD.period_start, OLD.period_end, OLD.source, OLD.source_ref, OLD.reason_code, OLD.note,
      OLD.decision_id, OLD.case_id, OLD.actor_id, OLD.request_hash, OLD.excluded_at) THEN
    RAISE EXCEPTION 'Training exclusion identity and audit fields are immutable';
  END IF;
  IF OLD.reversed_at IS NOT NULL
     AND (NEW.reversed_at, NEW.reversed_by, NEW.reversal_note, NEW.reversal_operation_id)
         IS DISTINCT FROM (OLD.reversed_at, OLD.reversed_by, OLD.reversal_note, OLD.reversal_operation_id) THEN
    RAISE EXCEPTION 'A training exclusion reversal is final';
  END IF;
  IF OLD.reversed_at IS NULL AND NEW.reversed_at IS NOT NULL THEN
    -- State change: the row must re-enter the change feed with a new number.
    NEW.change_seq := NULL;
    NEW.changed_at := clock_timestamp();
    RETURN NEW;
  END IF;
  IF NEW.change_seq IS DISTINCT FROM OLD.change_seq THEN
    IF OLD.change_seq IS NOT NULL OR NEW.change_seq IS NULL
       OR coalesce(current_setting('core.training_exclusion_sequencer', true), '') <> 'on' THEN
      RAISE EXCEPTION 'change_seq is assigned only by core.assign_training_exclusion_sequence';
    END IF;
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER guard_training_exclusion
  BEFORE INSERT OR UPDATE OR DELETE ON core.training_exclusions
  FOR EACH ROW EXECUTE FUNCTION core.guard_training_exclusion();

-- Sequencer. Call as its own statement outside an explicit transaction (or
-- commit immediately after): the advisory lock is held until the enclosing
-- transaction ends, which is what makes commit order equal number order.
-- Returns the number of rows sequenced, or -1 when another sequencer holds the
-- lock (that sequencer will pick the pending rows up).
CREATE FUNCTION core.assign_training_exclusion_sequence(batch_limit integer) RETURNS integer LANGUAGE plpgsql AS $$
DECLARE
  assigned integer;
BEGIN
  IF batch_limit IS NULL OR batch_limit < 1 OR batch_limit > 10000 THEN
    RAISE EXCEPTION 'batch_limit must be between 1 and 10000';
  END IF;
  IF NOT pg_try_advisory_xact_lock(hashtextextended('core.training_exclusions.sequencer', 0)) THEN
    RETURN -1;
  END IF;
  PERFORM set_config('core.training_exclusion_sequencer', 'on', true);
  -- New statement, new snapshot: sees every earlier sequencer commit.
  -- No ORDER BY: correctness does not depend on the order within a batch, and
  -- callers loop until a batch comes back short, so every pending row is
  -- reached. This keeps the scan a bounded range of the change_seq index.
  WITH pending AS (
    SELECT tenant_id, id
    FROM core.training_exclusions
    WHERE change_seq IS NULL
    LIMIT batch_limit
    FOR UPDATE SKIP LOCKED
  ), numbered AS (
    SELECT tenant_id, id, nextval('core.training_exclusion_change_seq') AS seq FROM pending
  )
  UPDATE core.training_exclusions target
  SET change_seq = numbered.seq
  FROM numbered
  WHERE target.tenant_id = numbered.tenant_id AND target.id = numbered.id;
  GET DIAGNOSTICS assigned = ROW_COUNT;
  PERFORM set_config('core.training_exclusion_sequencer', 'off', true);
  RETURN assigned;
END $$;

-- Versioned read contract for ingestion and the anomaly trainer. Additive
-- changes only; a breaking change ships as core.training_exclusions_v2.
-- Free-text notes and actor identities are deliberately not exposed.
CREATE VIEW core.training_exclusions_v1 AS
SELECT
  tenant_id,
  id AS exclusion_id,
  change_seq,
  scope,
  object_type,
  object_id,
  entity_field,
  entity_value,
  time_field,
  period_start,
  period_end,
  source,
  reason_code,
  decision_id,
  excluded_at,
  reversed_at,
  (reversed_at IS NULL) AS active
FROM core.training_exclusions;

COMMENT ON VIEW core.training_exclusions_v1 IS
  'Training exclusions contract v1. Cursor on change_seq (> cursor, ascending); NULL change_seq means not yet sequenced. '
  'scope=record excludes (tenant_id, object_type, object_id); scope=entity_period excludes every record of object_type '
  'whose entity_field = entity_value and period_start <= time_field < period_end. A record is excluded while any active row covers it. '
  'Reversal is one-way and re-enters the feed with a new change_seq. See decision-engine-service README.';
COMMIT;
