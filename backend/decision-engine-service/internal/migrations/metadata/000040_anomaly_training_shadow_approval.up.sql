-- Anomaly training, shadow scoring and approval (STATISTICAL_INTELLIGENCE_PLAN.md
-- section 3.8, Phase 5). Decision-engine owned; builds on 000039.
--
--   * training settings (tenant default and per feature set overrides);
--   * aliases name the feature set their candidates are trained from;
--   * training requests gain a lease (token, heartbeat), the resolved
--     parameters the trainer needs, and a structured outcome;
--   * candidate evaluations record each candidate's shadow period and gate
--     outcome with the full comparison;
--   * shadow scores: daily-partitioned, one row per (candidate, decision);
--   * approximate backfill of the feature log for replayable feature sets;
--   * approvals gain first_model / replaces_approximate reasons and a
--     structured rejection reason.
--
-- Changes to existing tables are nullable or constant-default columns
-- (catalog-only), constraint swaps on small registry tables, and new
-- indexes on registry tables that hold at most a few thousand rows per
-- tenant, so they are built inside this transaction; lock_timeout bounds the
-- brief locks. The feature log column uses a constant default (no rewrite).
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

-- Training settings. One tenant row (feature_set_id IS NULL) and optional
-- per feature set rows. settings holds only the overridden keys (the
-- service validates the shape); resolution is feature set -> tenant ->
-- process defaults.
CREATE TABLE core.anomaly_training_settings (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  feature_set_id UUID NULL,
  settings JSONB NOT NULL CHECK (jsonb_typeof(settings) = 'object'),
  revision BIGINT NOT NULL CHECK (revision >= 1),
  updated_at TIMESTAMPTZ NOT NULL,
  updated_by TEXT NOT NULL CHECK (octet_length(updated_by) BETWEEN 1 AND 256),
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_training_settings_set_fkey FOREIGN KEY (tenant_id, feature_set_id)
    REFERENCES core.anomaly_feature_sets (tenant_id, id)
);

CREATE UNIQUE INDEX anomaly_training_settings_scope_key
  ON core.anomaly_training_settings (tenant_id, (coalesce(feature_set_id, '00000000-0000-0000-0000-000000000000'::uuid)));

-- An alias's candidates are trained from one feature set (any of its
-- active versions). At most one alias per feature set, so a submitted model
-- has exactly one alias to shadow.
ALTER TABLE core.anomaly_aliases ADD COLUMN feature_set_id UUID NULL;
ALTER TABLE core.anomaly_aliases
  ADD CONSTRAINT anomaly_aliases_feature_set_fkey FOREIGN KEY (tenant_id, feature_set_id)
    REFERENCES core.anomaly_feature_sets (tenant_id, id);
-- Also the scheduler's keyset over aliases that have a training source.
CREATE UNIQUE INDEX anomaly_aliases_feature_set_key
  ON core.anomaly_aliases (tenant_id, feature_set_id)
  WHERE feature_set_id IS NOT NULL;

-- Models: approximate marks a model trained on backfilled feature vectors.
ALTER TABLE core.anomaly_models ADD COLUMN approximate BOOLEAN NOT NULL DEFAULT false;

-- Shadow models of an alias (snapshot load and the newer-candidate rule).
CREATE INDEX anomaly_models_shadow_idx
  ON core.anomaly_models (tenant_id, shadow_alias_id, submitted_at)
  WHERE status = 'shadow';

CREATE OR REPLACE FUNCTION core.guard_anomaly_model() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Models are never deleted; retire or reject them';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_version_id, NEW.family, NEW.format, NEW.artifact, NEW.artifact_bytes,
      NEW.checksum, NEW.submission_id, NEW.training_request_id, NEW.training_metadata, NEW.num_trees, NEW.num_inputs,
      NEW.num_nodes, NEW.parity_vectors, NEW.parity_result, NEW.submitted_at, NEW.submitted_by, NEW.approximate)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.feature_set_version_id, OLD.family, OLD.format, OLD.artifact, OLD.artifact_bytes,
      OLD.checksum, OLD.submission_id, OLD.training_request_id, OLD.training_metadata, OLD.num_trees, OLD.num_inputs,
      OLD.num_nodes, OLD.parity_vectors, OLD.parity_result, OLD.submitted_at, OLD.submitted_by, OLD.approximate) THEN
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

-- Training requests: lease, resolved parameters and outcome.
ALTER TABLE core.anomaly_training_requests
  ADD COLUMN alias_id UUID NULL,
  ADD COLUMN parameters JSONB NOT NULL DEFAULT '{}'::jsonb,
  ADD COLUMN first_model BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN approximate BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN max_attempts INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts BETWEEN 1 AND 10),
  ADD COLUMN requested_by TEXT NOT NULL DEFAULT 'system:anomaly-training-scheduler' CHECK (octet_length(requested_by) BETWEEN 1 AND 256),
  ADD COLUMN claim_token UUID NULL,
  ADD COLUMN heartbeat_at TIMESTAMPTZ NULL,
  ADD COLUMN outcome_code TEXT NULL CHECK (outcome_code IS NULL OR outcome_code ~ '^[a-z][a-z0-9_]{0,63}$'),
  ADD COLUMN rows_used BIGINT NULL CHECK (rows_used IS NULL OR rows_used >= 0),
  ADD COLUMN rows_excluded BIGINT NULL CHECK (rows_excluded IS NULL OR rows_excluded >= 0),
  ADD CONSTRAINT anomaly_training_requests_alias_fkey FOREIGN KEY (tenant_id, alias_id)
    REFERENCES core.anomaly_aliases (tenant_id, id),
  ADD CONSTRAINT anomaly_training_requests_token_check CHECK (status <> 'claimed' OR claim_token IS NOT NULL);

-- Latest request of a (tenant, version) pair: the scheduler's interval check
-- and the per-version request history.
CREATE INDEX anomaly_training_requests_pair_idx
  ON core.anomaly_training_requests (tenant_id, feature_set_version_id, requested_at DESC, id DESC);
-- Per-tenant claim queue (the trainer claims per tenant).
CREATE INDEX anomaly_training_requests_tenant_pending_idx
  ON core.anomaly_training_requests (tenant_id, requested_at, id)
  WHERE status = 'pending';
-- Expired leases (reclaim sweep, global and per tenant).
CREATE INDEX anomaly_training_requests_lease_idx
  ON core.anomaly_training_requests (claim_expires_at, tenant_id, id)
  WHERE status = 'claimed';

CREATE OR REPLACE FUNCTION core.guard_anomaly_training_request() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Training requests are audit records and are never deleted';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_version_id, NEW.window_start, NEW.window_end, NEW.requested_at,
      NEW.alias_id, NEW.parameters, NEW.first_model, NEW.approximate, NEW.max_attempts, NEW.requested_by)
     IS DISTINCT FROM (OLD.tenant_id, OLD.id, OLD.feature_set_version_id, OLD.window_start, OLD.window_end, OLD.requested_at,
      OLD.alias_id, OLD.parameters, OLD.first_model, OLD.approximate, OLD.max_attempts, OLD.requested_by) THEN
    RAISE EXCEPTION 'Training request identity is immutable';
  END IF;
  IF OLD.status IN ('completed', 'skipped', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
    RAISE EXCEPTION 'A finished training request is final';
  END IF;
  IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
       (OLD.status = 'pending' AND NEW.status IN ('claimed', 'cancelled'))
    OR (OLD.status = 'claimed' AND NEW.status IN ('completed', 'skipped', 'failed', 'pending'))) THEN
    RAISE EXCEPTION 'Training request status cannot move from % to %', OLD.status, NEW.status;
  END IF;
  RETURN NEW;
END $$;

-- Trainer discovery contract v1: requests a trainer may claim now (pending,
-- or claimed with an expired lease; the claim API reclaims those). The
-- trainer claims through the API; this view only says where to look.
CREATE VIEW core.anomaly_training_queue_v1 AS
SELECT r.tenant_id,
       r.id AS training_request_id,
       r.feature_set_version_id,
       r.status,
       r.requested_at,
       r.claim_expires_at
FROM core.anomaly_training_requests r
WHERE r.status = 'pending'
   OR (r.status = 'claimed' AND r.claim_expires_at < now());

COMMENT ON VIEW core.anomaly_training_queue_v1 IS
  'Anomaly training queue contract v1 (read-only, for the anomaly trainer): requests claimable now. Claim through '
  'POST /internal/anomaly/tenants/{tenantId}/training-requests/claim. Additive changes only. See decision-engine README.';

-- Promotion approvals: reasons for a first model and for replacing an
-- approximate model; structured rejection reason.
ALTER TABLE core.anomaly_promotion_approvals DROP CONSTRAINT anomaly_promotion_approvals_reason_check;
ALTER TABLE core.anomaly_promotion_approvals ADD CONSTRAINT anomaly_promotion_approvals_reason_check
  CHECK (reason IN ('material_difference', 'stale_active', 'manual', 'first_model', 'replaces_approximate'));
ALTER TABLE core.anomaly_promotion_approvals ADD COLUMN decision_reason TEXT NULL
  CHECK (decision_reason IS NULL OR decision_reason IN ('scores_implausible', 'alert_rate_unacceptable', 'insufficient_evidence',
    'data_quality', 'superseded', 'other'));
-- Open approvals of a tenant (the reviewer inbox) are served by
-- anomaly_promotion_approvals_open_key (tenant_id, alias_id) WHERE requested.

-- Candidate evaluations: one row per candidate (a model that entered
-- shadow for an alias). comparison holds the gate's full metric record;
-- disagreements the bounded sample of decisions where the two models
-- disagree most (served only to readers who may read decisions).
CREATE TABLE core.anomaly_candidate_evaluations (
  tenant_id UUID NOT NULL,
  model_id UUID NOT NULL,
  alias_id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('shadowing', 'approval_requested', 'not_material', 'inconclusive', 'superseded',
    'approved', 'rejected', 'withdrawn')),
  shadow_started_at TIMESTAMPTZ NOT NULL,
  evaluated_at TIMESTAMPTZ NULL,
  outcome_reason TEXT NULL CHECK (outcome_reason IS NULL OR octet_length(outcome_reason) BETWEEN 1 AND 2000),
  approval_id UUID NULL,
  compared_model_id UUID NULL,
  sample_size INTEGER NULL CHECK (sample_size IS NULL OR sample_size >= 0),
  comparison JSONB NULL,
  disagreements JSONB NULL CHECK (disagreements IS NULL OR jsonb_typeof(disagreements) = 'array'),
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, model_id),
  CONSTRAINT anomaly_candidate_evaluations_evaluated_check CHECK ((status = 'shadowing') = (evaluated_at IS NULL)
    OR status IN ('superseded', 'withdrawn')),
  CONSTRAINT anomaly_candidate_evaluations_model_fkey FOREIGN KEY (tenant_id, model_id) REFERENCES core.anomaly_models (tenant_id, id),
  CONSTRAINT anomaly_candidate_evaluations_alias_fkey FOREIGN KEY (tenant_id, alias_id) REFERENCES core.anomaly_aliases (tenant_id, id),
  CONSTRAINT anomaly_candidate_evaluations_version_fkey FOREIGN KEY (tenant_id, feature_set_version_id)
    REFERENCES core.anomaly_feature_set_versions (tenant_id, id),
  CONSTRAINT anomaly_candidate_evaluations_approval_fkey FOREIGN KEY (tenant_id, approval_id)
    REFERENCES core.anomaly_promotion_approvals (tenant_id, id),
  CONSTRAINT anomaly_candidate_evaluations_compared_fkey FOREIGN KEY (tenant_id, compared_model_id)
    REFERENCES core.anomaly_models (tenant_id, id)
);

-- Gate queue across tenants (oldest shadow first); tiny. Also serves the
-- scheduler's "a candidate of this alias is still shadowing" check.
CREATE INDEX anomaly_candidate_evaluations_shadowing_idx
  ON core.anomaly_candidate_evaluations (shadow_started_at, tenant_id, model_id)
  WHERE status = 'shadowing';
-- Candidates of an alias, newest first (UI list).
CREATE INDEX anomaly_candidate_evaluations_alias_idx
  ON core.anomaly_candidate_evaluations (tenant_id, alias_id, shadow_started_at DESC, model_id DESC);

-- Shadow scores: one row per (candidate model, decision), written after the
-- decision commits by the engine's asynchronous shadow writer. decision_id
-- is the decision whose feature-log row holds the vector (the request's
-- carrier), so (tenant_id, feature_set_version_id, evaluated_at,
-- decision_id) is the feature-log key. active_* is the alias's active model
-- scored on the same request (NULL when the alias had none). Daily
-- partitions like the feature log; no foreign keys (hot-path inserts).
CREATE TABLE core.anomaly_shadow_scores (
  tenant_id UUID NOT NULL,
  model_id UUID NOT NULL,
  evaluated_at TIMESTAMPTZ NOT NULL,
  decision_id UUID NOT NULL,
  alias_id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  object_id TEXT NOT NULL,
  score DOUBLE PRECISION NULL,
  raw_score DOUBLE PRECISION NULL,
  null_reason TEXT NULL,
  active_model_id UUID NULL,
  active_feature_set_version_id UUID NULL,
  active_score DOUBLE PRECISION NULL,
  active_null_reason TEXT NULL,
  PRIMARY KEY (tenant_id, model_id, evaluated_at, decision_id)
) PARTITION BY RANGE (evaluated_at);

CREATE FUNCTION core.anomaly_shadow_scores_partition_name(p_day date) RETURNS text
LANGUAGE sql IMMUTABLE STRICT AS $$ SELECT 'anomaly_shadow_scores_p' || to_char(p_day, 'YYYYMMDD') $$;

CREATE VIEW core.anomaly_shadow_scores_partitions AS
SELECT c.relname AS partition_name,
       to_date(substring(c.relname FROM 'anomaly_shadow_scores_p([0-9]{8})$'), 'YYYYMMDD') AS day
FROM pg_catalog.pg_inherits i
JOIN pg_catalog.pg_class c ON c.oid = i.inhrelid
JOIN pg_catalog.pg_class p ON p.oid = i.inhparent
JOIN pg_catalog.pg_namespace n ON n.oid = p.relnamespace
WHERE n.nspname = 'core' AND p.relname = 'anomaly_shadow_scores'
  AND c.relname ~ '^anomaly_shadow_scores_p[0-9]{8}$';

DO $$
DECLARE
  d date;
BEGIN
  FOR d IN SELECT generate_series((now() AT TIME ZONE 'UTC')::date - 1, (now() AT TIME ZONE 'UTC')::date + 30, interval '1 day')::date LOOP
    EXECUTE format('CREATE TABLE core.%I PARTITION OF core.anomaly_shadow_scores FOR VALUES FROM (%L) TO (%L)',
      core.anomaly_shadow_scores_partition_name(d), (d::timestamp AT TIME ZONE 'UTC'), ((d + 1)::timestamp AT TIME ZONE 'UTC'));
  END LOOP;
END $$;

-- Feature log: backfilled marks vectors computed by the approximate backfill
-- from historical decisions (never by a live decision).
ALTER TABLE core.anomaly_feature_log ADD COLUMN backfilled BOOLEAN NOT NULL DEFAULT false;

-- Trainer read contract v1, additive change: the backfilled column is
-- appended (CREATE OR REPLACE keeps every existing column and its position).
CREATE OR REPLACE VIEW core.anomaly_feature_log_v1 AS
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
       (x.excluded_record OR x.excluded_period) AS excluded,
       l.backfilled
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
  'backfilled = true marks vectors replayed from historical decisions (a model trained on them is approximate). '
  'Expand to model inputs with the version''s null policies (impute value, optional missing indicator). See decision-engine README.';

-- Approximate backfill runs: replay a replayable feature set version over
-- historical decisions (request fields as stored) before the version began
-- collecting. Resumable by the keyset cursor (created_at, id) over
-- core.decisions; one active run per version.
CREATE TABLE core.anomaly_feature_backfills (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  feature_set_version_id UUID NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'completed', 'failed', 'cancelled')),
  window_start TIMESTAMPTZ NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  cursor_created_at TIMESTAMPTZ NULL,
  cursor_decision_id UUID NULL,
  decisions_scanned BIGINT NOT NULL DEFAULT 0 CHECK (decisions_scanned >= 0),
  rows_written BIGINT NOT NULL DEFAULT 0 CHECK (rows_written >= 0),
  rows_skipped JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(rows_skipped) = 'object'),
  requested_at TIMESTAMPTZ NOT NULL,
  requested_by TEXT NOT NULL CHECK (octet_length(requested_by) BETWEEN 1 AND 256),
  started_at TIMESTAMPTZ NULL,
  finished_at TIMESTAMPTZ NULL,
  error TEXT NULL CHECK (error IS NULL OR octet_length(error) <= 4000),
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT anomaly_feature_backfills_window_check CHECK (window_end > window_start),
  CONSTRAINT anomaly_feature_backfills_finished_check CHECK ((status IN ('completed', 'failed', 'cancelled')) = (finished_at IS NOT NULL)),
  CONSTRAINT anomaly_feature_backfills_version_fkey FOREIGN KEY (tenant_id, feature_set_version_id)
    REFERENCES core.anomaly_feature_set_versions (tenant_id, id)
);

CREATE UNIQUE INDEX anomaly_feature_backfills_active_key
  ON core.anomaly_feature_backfills (tenant_id, feature_set_version_id)
  WHERE status IN ('pending', 'running');
-- Runner queue across tenants; tiny.
CREATE INDEX anomaly_feature_backfills_queue_idx
  ON core.anomaly_feature_backfills (requested_at, tenant_id, id)
  WHERE status IN ('pending', 'running');
-- A version's backfill history (a handful of runs; a tenant has a few dozen)
-- is read through the primary key's tenant prefix: no extra index (see
-- documentation/anomaly-query-plans.txt, "version backfills").

CREATE TRIGGER guard_anomaly_candidate_evaluation_delete
  BEFORE DELETE ON core.anomaly_candidate_evaluations
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_append_only();
CREATE TRIGGER guard_anomaly_feature_backfill_delete
  BEFORE DELETE ON core.anomaly_feature_backfills
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_append_only();
COMMIT;
