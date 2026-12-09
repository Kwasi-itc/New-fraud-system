-- Anomaly model plumbing (STATISTICAL_INTELLIGENCE_PLAN.md section 3.7, Phase 4).
-- Decision-engine owned. Feature sets, the feature log, the model registry,
-- aliases with history, promotion approvals, training requests and operator
-- signals. The trainer (Phase 5) reads only the versioned views
-- core.anomaly_feature_set_versions_v1 and core.anomaly_feature_log_v1 and
-- writes only through the decision-engine API.
--
-- Every table is new and empty, so indexes are built inside this transaction;
-- CONCURRENTLY is needed only for indexes on existing, populated tables. The
-- only change to an existing table is a nullable column without a default on
-- core.decisions, a catalog-only change; lock_timeout bounds the brief ACCESS
-- EXCLUSIVE lock it needs.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

-- Registry generation per tenant. Every registry mutation transaction bumps
-- it FIRST (INSERT .. ON CONFLICT DO UPDATE), which (a) gives one consistent
-- first lock per tenant, so registry mutations of a tenant serialize and can
-- never deadlock on each other, and (b) lets every engine process detect
-- registry changes with one indexed poll and reload its in-memory snapshot.
-- Decisions never touch this row.
CREATE TABLE core.anomaly_registry_state (
  tenant_id UUID PRIMARY KEY,
  generation BIGINT NOT NULL CHECK (generation >= 1),
  updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE core.anomaly_feature_sets (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  name TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9_]{0,62}$'),
  object_type TEXT NOT NULL CHECK (octet_length(object_type) BETWEEN 1 AND 128),
  description TEXT NULL CHECK (description IS NULL OR octet_length(description) BETWEEN 1 AND 2000),
  latest_version INTEGER NOT NULL CHECK (latest_version >= 0),
  created_at TIMESTAMPTZ NOT NULL,
  created_by TEXT NOT NULL CHECK (octet_length(created_by) BETWEEN 1 AND 256),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_feature_sets_name_key UNIQUE (tenant_id, name)
);

-- Immutable versions. Only status, status_reason and status_changed_* change
-- (guard trigger). content_hash covers object_type and the ordered features
-- (internal/domain/anomaly ContentHash); model_revision is the tenant-model
-- revision the version was validated against when authored.
CREATE TABLE core.anomaly_feature_set_versions (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  feature_set_id UUID NOT NULL,
  version INTEGER NOT NULL CHECK (version >= 1),
  object_type TEXT NOT NULL CHECK (octet_length(object_type) BETWEEN 1 AND 128),
  model_revision TEXT NOT NULL CHECK (octet_length(model_revision) BETWEEN 1 AND 200),
  features JSONB NOT NULL CHECK (jsonb_typeof(features) = 'array' AND jsonb_array_length(features) BETWEEN 1 AND 64),
  input_names TEXT[] NOT NULL CHECK (cardinality(input_names) BETWEEN 1 AND 128),
  content_hash TEXT NOT NULL CHECK (content_hash ~ '^sha256:[0-9a-f]{64}$'),
  status TEXT NOT NULL CHECK (status IN ('collecting', 'serving', 'disabled')),
  status_reason TEXT NULL CHECK (status_reason IS NULL OR octet_length(status_reason) BETWEEN 1 AND 2000),
  status_changed_at TIMESTAMPTZ NOT NULL,
  status_changed_by TEXT NOT NULL CHECK (octet_length(status_changed_by) BETWEEN 1 AND 256),
  created_at TIMESTAMPTZ NOT NULL,
  created_by TEXT NOT NULL CHECK (octet_length(created_by) BETWEEN 1 AND 256),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_feature_set_versions_version_key UNIQUE (tenant_id, feature_set_id, version),
  CONSTRAINT anomaly_feature_set_versions_set_fkey FOREIGN KEY (tenant_id, feature_set_id)
    REFERENCES core.anomaly_feature_sets (tenant_id, id)
);

-- Registry snapshot load: the versions the engine evaluates for a tenant.
CREATE INDEX anomaly_feature_set_versions_active_idx
  ON core.anomaly_feature_set_versions (tenant_id, object_type)
  WHERE status IN ('collecting', 'serving');

-- Revisions a version has been validated against (append-only). The engine
-- evaluates, logs and scores a version only under a revision listed here,
-- because a feature means what it means only for a validated tenant model.
CREATE TABLE core.anomaly_feature_set_bindings (
  tenant_id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  model_revision TEXT NOT NULL CHECK (octet_length(model_revision) BETWEEN 1 AND 200),
  source TEXT NOT NULL CHECK (source IN ('authored', 'revalidated')),
  validated_at TIMESTAMPTZ NOT NULL,
  validated_by TEXT NOT NULL CHECK (octet_length(validated_by) BETWEEN 1 AND 256),
  PRIMARY KEY (tenant_id, feature_set_version_id, model_revision),
  CONSTRAINT anomaly_feature_set_bindings_version_fkey FOREIGN KEY (tenant_id, feature_set_version_id)
    REFERENCES core.anomaly_feature_set_versions (tenant_id, id)
);

CREATE TABLE core.anomaly_training_requests (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('pending', 'claimed', 'completed', 'skipped', 'failed', 'cancelled')),
  window_start TIMESTAMPTZ NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  requested_at TIMESTAMPTZ NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  claimed_at TIMESTAMPTZ NULL,
  claimed_by TEXT NULL,
  claim_expires_at TIMESTAMPTZ NULL,
  finished_at TIMESTAMPTZ NULL,
  result_model_id UUID NULL,
  outcome_detail TEXT NULL CHECK (outcome_detail IS NULL OR octet_length(outcome_detail) <= 4000),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_training_requests_window_check CHECK (window_end > window_start),
  CONSTRAINT anomaly_training_requests_claim_check CHECK (
    (status = 'claimed') = (claimed_at IS NOT NULL AND claimed_by IS NOT NULL AND claim_expires_at IS NOT NULL)
    OR status IN ('completed', 'skipped', 'failed')),
  CONSTRAINT anomaly_training_requests_finished_check CHECK ((status IN ('completed', 'skipped', 'failed', 'cancelled')) = (finished_at IS NOT NULL)),
  CONSTRAINT anomaly_training_requests_result_check CHECK (result_model_id IS NULL OR status = 'completed'),
  CONSTRAINT anomaly_training_requests_version_fkey FOREIGN KEY (tenant_id, feature_set_version_id)
    REFERENCES core.anomaly_feature_set_versions (tenant_id, id)
);

-- Plan section 3.8.1: one active request per tenant and feature set version.
CREATE UNIQUE INDEX anomaly_training_requests_active_key
  ON core.anomaly_training_requests (tenant_id, feature_set_version_id)
  WHERE status IN ('pending', 'claimed');

-- Trainer claim queue (oldest pending first, across tenants); tiny.
CREATE INDEX anomaly_training_requests_pending_idx
  ON core.anomaly_training_requests (requested_at, tenant_id, id)
  WHERE status = 'pending';

-- Model registry. The artifact bytes are stored exactly as submitted so the
-- checksum can be re-verified on every load.
CREATE TABLE core.anomaly_models (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  family TEXT NOT NULL CHECK (family IN ('isolation_forest')),
  format TEXT NOT NULL CHECK (format IN ('tree_ensemble.v1')),
  artifact BYTEA NOT NULL,
  artifact_bytes INTEGER NOT NULL CHECK (artifact_bytes BETWEEN 1 AND 16777216),
  checksum TEXT NOT NULL CHECK (checksum ~ '^sha256:[0-9a-f]{64}$'),
  submission_id UUID NOT NULL,
  training_request_id UUID NULL,
  training_metadata JSONB NOT NULL,
  num_trees INTEGER NOT NULL CHECK (num_trees >= 0),
  num_inputs INTEGER NOT NULL CHECK (num_inputs >= 0),
  num_nodes INTEGER NOT NULL CHECK (num_nodes >= 0),
  parity_vectors INTEGER NOT NULL CHECK (parity_vectors >= 0),
  -- Result of the parity check run on submission: passed, or the first
  -- failing vector. A failed check stores the model as rejected.
  parity_result JSONB NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('trained', 'shadow', 'active', 'retired', 'rejected')),
  status_reason TEXT NULL CHECK (status_reason IS NULL OR octet_length(status_reason) BETWEEN 1 AND 2000),
  -- Phase 5: the alias a shadow model is evaluated against.
  shadow_alias_id UUID NULL,
  submitted_at TIMESTAMPTZ NOT NULL,
  submitted_by TEXT NOT NULL CHECK (octet_length(submitted_by) BETWEEN 1 AND 256),
  status_changed_at TIMESTAMPTZ NOT NULL,
  status_changed_by TEXT NOT NULL CHECK (octet_length(status_changed_by) BETWEEN 1 AND 256),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_models_artifact_size_check CHECK (artifact_bytes = octet_length(artifact)),
  CONSTRAINT anomaly_models_submission_key UNIQUE (tenant_id, submission_id),
  CONSTRAINT anomaly_models_shadow_check CHECK (shadow_alias_id IS NULL OR status = 'shadow'),
  CONSTRAINT anomaly_models_version_fkey FOREIGN KEY (tenant_id, feature_set_version_id)
    REFERENCES core.anomaly_feature_set_versions (tenant_id, id),
  CONSTRAINT anomaly_models_training_request_fkey FOREIGN KEY (tenant_id, training_request_id)
    REFERENCES core.anomaly_training_requests (tenant_id, id)
);

-- Registry list per feature set version, newest first.
CREATE INDEX anomaly_models_version_idx
  ON core.anomaly_models (tenant_id, feature_set_version_id, submitted_at DESC, id DESC);

ALTER TABLE core.anomaly_training_requests
  ADD CONSTRAINT anomaly_training_requests_result_fkey FOREIGN KEY (tenant_id, result_model_id)
    REFERENCES core.anomaly_models (tenant_id, id);

CREATE TABLE core.anomaly_aliases (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  name TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9_]{0,62}$'),
  object_type TEXT NOT NULL CHECK (octet_length(object_type) BETWEEN 1 AND 128),
  description TEXT NULL CHECK (description IS NULL OR octet_length(description) BETWEEN 1 AND 2000),
  active_model_id UUID NULL,
  -- Increments with every pointer change; equals the latest history revision.
  revision BIGINT NOT NULL CHECK (revision >= 1),
  created_at TIMESTAMPTZ NOT NULL,
  created_by TEXT NOT NULL CHECK (octet_length(created_by) BETWEEN 1 AND 256),
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_aliases_name_key UNIQUE (tenant_id, name),
  CONSTRAINT anomaly_aliases_model_fkey FOREIGN KEY (tenant_id, active_model_id)
    REFERENCES core.anomaly_models (tenant_id, id)
);

ALTER TABLE core.anomaly_models
  ADD CONSTRAINT anomaly_models_shadow_alias_fkey FOREIGN KEY (tenant_id, shadow_alias_id)
    REFERENCES core.anomaly_aliases (tenant_id, id);

CREATE TABLE core.anomaly_promotion_approvals (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  alias_id UUID NOT NULL,
  model_id UUID NOT NULL,
  previous_model_id UUID NULL,
  reason TEXT NOT NULL CHECK (reason IN ('material_difference', 'stale_active', 'manual')),
  status TEXT NOT NULL CHECK (status IN ('requested', 'approved', 'rejected', 'superseded')),
  -- Phase 5 gate metrics (rank correlation, top-fraction overlap, alert-rate change).
  comparison JSONB NULL,
  requested_at TIMESTAMPTZ NOT NULL,
  requested_by TEXT NOT NULL CHECK (octet_length(requested_by) BETWEEN 1 AND 256),
  decided_at TIMESTAMPTZ NULL,
  -- Trusted actor identity: the verified token subject of the reviewer.
  decided_by TEXT NULL CHECK (decided_by IS NULL OR octet_length(decided_by) BETWEEN 1 AND 256),
  decision_note TEXT NULL CHECK (decision_note IS NULL OR octet_length(decision_note) BETWEEN 1 AND 2000),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_promotion_approvals_decision_check CHECK (
    (status = 'requested' AND decided_at IS NULL AND decided_by IS NULL)
    OR (status IN ('approved', 'rejected') AND decided_at IS NOT NULL AND decided_by IS NOT NULL AND decision_note IS NOT NULL)
    OR (status = 'superseded' AND decided_at IS NOT NULL)),
  CONSTRAINT anomaly_promotion_approvals_alias_fkey FOREIGN KEY (tenant_id, alias_id) REFERENCES core.anomaly_aliases (tenant_id, id),
  CONSTRAINT anomaly_promotion_approvals_model_fkey FOREIGN KEY (tenant_id, model_id) REFERENCES core.anomaly_models (tenant_id, id),
  CONSTRAINT anomaly_promotion_approvals_previous_fkey FOREIGN KEY (tenant_id, previous_model_id) REFERENCES core.anomaly_models (tenant_id, id)
);

-- At most one open request per alias (Phase 5 gate).
CREATE UNIQUE INDEX anomaly_promotion_approvals_open_key
  ON core.anomaly_promotion_approvals (tenant_id, alias_id)
  WHERE status = 'requested';

CREATE INDEX anomaly_promotion_approvals_alias_idx
  ON core.anomaly_promotion_approvals (tenant_id, alias_id, requested_at DESC, id DESC);

-- Alias pointer history (append-only audit).
CREATE TABLE core.anomaly_alias_events (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  alias_id UUID NOT NULL,
  revision BIGINT NOT NULL CHECK (revision >= 1),
  action TEXT NOT NULL CHECK (action IN ('create', 'activate', 'rollback', 'deactivate')),
  from_model_id UUID NULL,
  to_model_id UUID NULL,
  approval_id UUID NULL,
  actor_type TEXT NOT NULL CHECK (actor_type IN ('user', 'service', 'system')),
  actor_id TEXT NOT NULL CHECK (octet_length(actor_id) BETWEEN 1 AND 256),
  reason TEXT NULL CHECK (reason IS NULL OR octet_length(reason) BETWEEN 1 AND 2000),
  created_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_alias_events_revision_key UNIQUE (tenant_id, alias_id, revision),
  -- A person's pointer move must carry the approval that authorized it.
  CONSTRAINT anomaly_alias_events_approval_check CHECK (action NOT IN ('activate', 'rollback') OR approval_id IS NOT NULL),
  CONSTRAINT anomaly_alias_events_alias_fkey FOREIGN KEY (tenant_id, alias_id) REFERENCES core.anomaly_aliases (tenant_id, id),
  CONSTRAINT anomaly_alias_events_from_fkey FOREIGN KEY (tenant_id, from_model_id) REFERENCES core.anomaly_models (tenant_id, id),
  CONSTRAINT anomaly_alias_events_to_fkey FOREIGN KEY (tenant_id, to_model_id) REFERENCES core.anomaly_models (tenant_id, id),
  CONSTRAINT anomaly_alias_events_approval_fkey FOREIGN KEY (tenant_id, approval_id) REFERENCES core.anomaly_promotion_approvals (tenant_id, id)
);

-- Operator-visible signals raised by the engine (fail-safe, parity refusal,
-- missing partitions). One open row per (tenant, kind, subject, revision);
-- repeats update last_seen_at and occurrences.
CREATE TABLE core.anomaly_signals (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  kind TEXT NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_]{0,63}$'),
  subject_type TEXT NOT NULL CHECK (subject_type IN ('feature_set_version', 'model', 'alias', 'feature_log')),
  subject_id TEXT NOT NULL CHECK (octet_length(subject_id) BETWEEN 1 AND 256),
  model_revision TEXT NOT NULL DEFAULT '' CHECK (octet_length(model_revision) <= 200),
  detail JSONB NOT NULL DEFAULT '{}'::jsonb,
  first_seen_at TIMESTAMPTZ NOT NULL,
  last_seen_at TIMESTAMPTZ NOT NULL,
  occurrences BIGINT NOT NULL CHECK (occurrences >= 1),
  resolved_at TIMESTAMPTZ NULL,
  resolved_by TEXT NULL,
  PRIMARY KEY (tenant_id, id)
);

CREATE UNIQUE INDEX anomaly_signals_open_key
  ON core.anomaly_signals (tenant_id, kind, subject_id, model_revision)
  WHERE resolved_at IS NULL;

CREATE INDEX anomaly_signals_recent_idx
  ON core.anomaly_signals (tenant_id, last_seen_at DESC, id DESC);

-- Feature log: one row per logged evaluation (decision) and feature set
-- version. Storage format: feature_values is one float8[] with one element
-- per feature (not per expanded input), NULL for a missing value, categorical
-- and boolean values already encoded. One row per vector keeps the decision
-- path at a single multi-row INSERT per decision; float8[] is compact (8 bytes
-- per value plus a small header and null bitmap), typed, and decodes directly
-- into Python lists/numpy without parsing JSON.
--
-- Time-partitioned by day on evaluated_at (UTC). Retention drops whole
-- partitions (no DELETE, no vacuum debt); the decision-engine worker's
-- anomaly_feature_log_partitions job creates partitions ahead and detaches
-- and drops expired ones (DETACH ... CONCURRENTLY). There is deliberately no
-- default partition: a row outside every partition would land there and
-- block later partition creation; the engine instead skips logging (and
-- raises a signal) past the partition horizon it caches.
--
-- No foreign keys: an FK check from every decision to a shared version row
-- would take FOR KEY SHARE on that hot row for every insert (multixact churn
-- under concurrency). The writer only logs versions it read from the registry,
-- versions are never deleted, and the trainer view joins the version.
CREATE TABLE core.anomaly_feature_log (
  tenant_id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  evaluated_at TIMESTAMPTZ NOT NULL,
  decision_id UUID NOT NULL,
  object_type TEXT NOT NULL,
  object_id TEXT NOT NULL,
  model_revision TEXT NOT NULL,
  feature_values DOUBLE PRECISION[] NOT NULL,
  -- The primary key is also the trainer's keyset order within a version and
  -- time window, and the trace lookup from a decision (the decision records
  -- its version ids and evaluation time).
  PRIMARY KEY (tenant_id, feature_set_version_id, evaluated_at, decision_id)
) PARTITION BY RANGE (evaluated_at);

-- Partition maintenance helpers. Names are core.anomaly_feature_log_pYYYYMMDD
-- for [day 00:00 UTC, next day 00:00 UTC).
CREATE FUNCTION core.anomaly_feature_log_partition_name(p_day date) RETURNS text
LANGUAGE sql IMMUTABLE STRICT AS $$ SELECT 'anomaly_feature_log_p' || to_char(p_day, 'YYYYMMDD') $$;

-- Partitions of the feature log and their day, from the catalog.
CREATE VIEW core.anomaly_feature_log_partitions AS
SELECT c.relname AS partition_name,
       to_date(substring(c.relname FROM 'anomaly_feature_log_p([0-9]{8})$'), 'YYYYMMDD') AS day
FROM pg_catalog.pg_inherits i
JOIN pg_catalog.pg_class c ON c.oid = i.inhrelid
JOIN pg_catalog.pg_class p ON p.oid = i.inhparent
JOIN pg_catalog.pg_namespace n ON n.oid = p.relnamespace
WHERE n.nspname = 'core' AND p.relname = 'anomaly_feature_log'
  AND c.relname ~ '^anomaly_feature_log_p[0-9]{8}$';

-- Initial partitions: yesterday through 30 days ahead. Created with PARTITION
-- OF while the parent is new and unused; the maintenance job attaches later
-- partitions with ATTACH PARTITION, which needs only SHARE UPDATE EXCLUSIVE
-- on the parent and so does not block decision inserts.
DO $$
DECLARE
  d date;
BEGIN
  FOR d IN SELECT generate_series((now() AT TIME ZONE 'UTC')::date - 1, (now() AT TIME ZONE 'UTC')::date + 30, interval '1 day')::date LOOP
    EXECUTE format('CREATE TABLE core.%I PARTITION OF core.anomaly_feature_log FOR VALUES FROM (%L) TO (%L)',
      core.anomaly_feature_log_partition_name(d), (d::timestamp AT TIME ZONE 'UTC'), ((d + 1)::timestamp AT TIME ZONE 'UTC'));
  END LOOP;
END $$;

-- Each decision records the feature set and model versions it used.
ALTER TABLE core.decisions ADD COLUMN anomaly_lineage JSONB NULL;

-- Fail-closed time check for entity-period exclusions: a record whose time
-- field is absent or unparsable is treated as inside the period.
CREATE FUNCTION core.anomaly_period_covers(p_value text, p_start timestamptz, p_end timestamptz) RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
DECLARE
  t timestamptz;
BEGIN
  IF p_value IS NULL OR p_value = '' THEN
    RETURN true;
  END IF;
  BEGIN
    t := p_value::timestamptz;
  EXCEPTION WHEN others THEN
    RETURN true;
  END;
  RETURN t >= p_start AND t < p_end;
END $$;

-- Trainer read contract v1: feature set versions (definitions needed to
-- expand logged values into model inputs). Additive changes only.
CREATE VIEW core.anomaly_feature_set_versions_v1 AS
SELECT v.tenant_id,
       v.id AS feature_set_version_id,
       v.feature_set_id,
       s.name AS feature_set_name,
       v.version,
       v.object_type,
       v.model_revision,
       v.features,
       v.input_names,
       v.content_hash,
       v.status,
       v.created_at
FROM core.anomaly_feature_set_versions v
JOIN core.anomaly_feature_sets s ON s.tenant_id = v.tenant_id AND s.id = v.feature_set_id;

COMMENT ON VIEW core.anomaly_feature_set_versions_v1 IS
  'Anomaly feature set versions contract v1 (read-only, for the anomaly trainer). features is the ordered feature list '
  '(name, kind, expression, categories, null_policy); input_names is the expanded model input order. See decision-engine README.';

-- Trainer read contract v1: logged vectors with their training-exclusion
-- status evaluated at read time against core.training_exclusions (active
-- rows only, so a reversal makes a row usable again).
--   excluded_record: an active record-scope exclusion of (object_type, object_id)
--     (decision outcome, investigator review, screening, open case, manual).
--   excluded_period: an active entity-period exclusion of the object type whose
--     entity_field value in the decision's stored request fields equals
--     entity_value (also with the /32 or /128 suffix that inet text carries) and
--     whose time_field value lies in the period; fail closed when the time is
--     absent or unparsable.
-- The decision's stored request fields are read once per row (one primary-key
-- probe of core.decisions); each active entity-period exclusion of the object
-- type is then matched in memory. A vector whose decision row is absent
-- cannot match an entity-period exclusion.
-- Read in keyset order (tenant_id, feature_set_version_id, evaluated_at,
-- decision_id) within a bounded evaluated_at window so partition pruning and
-- the primary key bound every batch.
CREATE VIEW core.anomaly_feature_log_v1 AS
SELECT l.tenant_id,
       l.feature_set_version_id,
       l.evaluated_at,
       l.decision_id,
       l.object_type,
       l.object_id,
       l.model_revision,
       l.feature_values,
       x.excluded_record,
       x.excluded_period,
       (x.excluded_record OR x.excluded_period) AS excluded
FROM core.anomaly_feature_log l
LEFT JOIN LATERAL (
  SELECT d.request_body -> 'fields' AS fields
  FROM core.decisions d
  WHERE d.id = l.decision_id AND d.tenant_id = l.tenant_id
) d ON true
CROSS JOIN LATERAL (
  SELECT
    EXISTS (
      SELECT 1 FROM core.training_exclusions e
      WHERE e.tenant_id = l.tenant_id AND e.scope = 'record'
        AND e.object_type = l.object_type AND e.object_id = l.object_id
        AND e.reversed_at IS NULL
    ) AS excluded_record,
    EXISTS (
      SELECT 1
      FROM core.training_exclusions e
      WHERE e.tenant_id = l.tenant_id AND e.scope = 'entity_period'
        AND e.object_type = l.object_type AND e.reversed_at IS NULL
        AND (d.fields ->> e.entity_field) IN (e.entity_value, e.entity_value || '/32', e.entity_value || '/128')
        AND core.anomaly_period_covers(d.fields ->> e.time_field, e.period_start, e.period_end)
    ) AS excluded_period
) x;

COMMENT ON VIEW core.anomaly_feature_log_v1 IS
  'Anomaly feature log contract v1 (read-only, for the anomaly trainer). One row per logged vector; feature_values has one '
  'element per feature of the version (NULL = missing, categorical/boolean encoded). Train on rows WHERE NOT excluded. '
  'Expand to model inputs with the version''s null policies (impute value, optional missing indicator). See decision-engine README.';

-- Guards. Versions are immutable except their status; bindings, alias events
-- and decided approvals are append-only; models are immutable except status.
CREATE FUNCTION core.guard_anomaly_feature_set_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Feature set versions are never deleted; disable the version instead';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_id, NEW.version, NEW.object_type, NEW.model_revision, NEW.features,
      NEW.input_names, NEW.content_hash, NEW.created_at, NEW.created_by)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.feature_set_id, OLD.version, OLD.object_type, OLD.model_revision, OLD.features,
      OLD.input_names, OLD.content_hash, OLD.created_at, OLD.created_by) THEN
    RAISE EXCEPTION 'Feature set versions are immutable; create a new version';
  END IF;
  IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
       (OLD.status = 'collecting' AND NEW.status IN ('serving', 'disabled'))
    OR (OLD.status = 'serving' AND NEW.status IN ('collecting', 'disabled'))
    OR (OLD.status = 'disabled' AND NEW.status = 'collecting')) THEN
    RAISE EXCEPTION 'Feature set version status cannot move from % to %', OLD.status, NEW.status;
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER guard_anomaly_feature_set_version
  BEFORE UPDATE OR DELETE ON core.anomaly_feature_set_versions
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_feature_set_version();

CREATE FUNCTION core.guard_anomaly_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME;
END $$;

CREATE TRIGGER guard_anomaly_feature_set_bindings
  BEFORE UPDATE OR DELETE ON core.anomaly_feature_set_bindings
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_append_only();

CREATE TRIGGER guard_anomaly_alias_events
  BEFORE UPDATE OR DELETE ON core.anomaly_alias_events
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_append_only();

CREATE FUNCTION core.guard_anomaly_model() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Models are never deleted; retire or reject them';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_version_id, NEW.family, NEW.format, NEW.artifact, NEW.artifact_bytes,
      NEW.checksum, NEW.submission_id, NEW.training_request_id, NEW.training_metadata, NEW.num_trees, NEW.num_inputs,
      NEW.num_nodes, NEW.parity_vectors, NEW.parity_result, NEW.submitted_at, NEW.submitted_by)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.feature_set_version_id, OLD.family, OLD.format, OLD.artifact, OLD.artifact_bytes,
      OLD.checksum, OLD.submission_id, OLD.training_request_id, OLD.training_metadata, OLD.num_trees, OLD.num_inputs,
      OLD.num_nodes, OLD.parity_vectors, OLD.parity_result, OLD.submitted_at, OLD.submitted_by) THEN
    RAISE EXCEPTION 'Model artifacts and their metadata are immutable';
  END IF;
  IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
       (OLD.status = 'trained' AND NEW.status IN ('shadow', 'active', 'rejected', 'retired'))
    OR (OLD.status = 'shadow' AND NEW.status IN ('active', 'rejected', 'retired'))
    OR (OLD.status = 'active' AND NEW.status = 'retired')
    OR (OLD.status = 'retired' AND NEW.status = 'active')) THEN
    RAISE EXCEPTION 'Model status cannot move from % to %', OLD.status, NEW.status;
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER guard_anomaly_model
  BEFORE UPDATE OR DELETE ON core.anomaly_models
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_model();

CREATE FUNCTION core.guard_anomaly_promotion_approval() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Promotion approvals are audit records and are never deleted';
  END IF;
  IF OLD.status <> 'requested' THEN
    RAISE EXCEPTION 'A decided promotion approval is final';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.alias_id, NEW.model_id, NEW.previous_model_id, NEW.reason, NEW.comparison, NEW.requested_at, NEW.requested_by)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.alias_id, OLD.model_id, OLD.previous_model_id, OLD.reason, OLD.comparison, OLD.requested_at, OLD.requested_by) THEN
    RAISE EXCEPTION 'Promotion approval requests are immutable';
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER guard_anomaly_promotion_approval
  BEFORE UPDATE OR DELETE ON core.anomaly_promotion_approvals
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_promotion_approval();

CREATE FUNCTION core.guard_anomaly_training_request() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Training requests are audit records and are never deleted';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_version_id, NEW.window_start, NEW.window_end, NEW.requested_at)
     IS DISTINCT FROM (OLD.tenant_id, OLD.id, OLD.feature_set_version_id, OLD.window_start, OLD.window_end, OLD.requested_at) THEN
    RAISE EXCEPTION 'Training request identity is immutable';
  END IF;
  IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
       (OLD.status = 'pending' AND NEW.status IN ('claimed', 'cancelled'))
    OR (OLD.status = 'claimed' AND NEW.status IN ('completed', 'skipped', 'failed', 'pending'))) THEN
    RAISE EXCEPTION 'Training request status cannot move from % to %', OLD.status, NEW.status;
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER guard_anomaly_training_request
  BEFORE UPDATE OR DELETE ON core.anomaly_training_requests
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_training_request();
COMMIT;
