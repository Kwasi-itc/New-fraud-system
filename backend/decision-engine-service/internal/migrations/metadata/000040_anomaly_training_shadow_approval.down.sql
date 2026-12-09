-- Rolling back would destroy candidate evaluations, shadow scores, backfilled
-- training vectors, training leases and settings. Refuse while any Phase 5
-- row exists; an operator must decide explicitly.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM core.anomaly_training_settings)
     OR EXISTS (SELECT 1 FROM core.anomaly_candidate_evaluations)
     OR EXISTS (SELECT 1 FROM core.anomaly_shadow_scores)
     OR EXISTS (SELECT 1 FROM core.anomaly_feature_backfills)
     OR EXISTS (SELECT 1 FROM core.anomaly_feature_log WHERE backfilled)
     OR EXISTS (SELECT 1 FROM core.anomaly_aliases WHERE feature_set_id IS NOT NULL)
     OR EXISTS (SELECT 1 FROM core.anomaly_models WHERE approximate)
     OR EXISTS (SELECT 1 FROM core.anomaly_training_requests WHERE alias_id IS NOT NULL OR claim_token IS NOT NULL)
     OR EXISTS (SELECT 1 FROM core.anomaly_promotion_approvals
                WHERE reason IN ('first_model', 'replaces_approximate') OR decision_reason IS NOT NULL) THEN
    RAISE EXCEPTION 'anomaly Phase 5 data exists; 000040 cannot be rolled back without losing it';
  END IF;
END $$;

DROP TABLE core.anomaly_feature_backfills;
-- A view cannot drop a column with CREATE OR REPLACE; recreate it.
DROP VIEW core.anomaly_feature_log_v1;
CREATE VIEW core.anomaly_feature_log_v1 AS
SELECT l.tenant_id, l.feature_set_version_id, l.evaluated_at, l.decision_id, l.object_type, l.object_id, l.model_revision,
       l.feature_values, x.excluded_record, x.excluded_period, (x.excluded_record OR x.excluded_period) AS excluded
FROM core.anomaly_feature_log l
LEFT JOIN LATERAL (
  SELECT d.request_body -> 'fields' AS fields FROM core.decisions d WHERE d.id = l.decision_id AND d.tenant_id = l.tenant_id
) d ON true
CROSS JOIN LATERAL (
  SELECT
    EXISTS (SELECT 1 FROM core.training_exclusions e
      WHERE e.tenant_id = l.tenant_id AND e.scope = 'record' AND e.object_type = l.object_type AND e.object_id = l.object_id
        AND e.reversed_at IS NULL) AS excluded_record,
    EXISTS (SELECT 1 FROM core.training_exclusions e
      WHERE e.tenant_id = l.tenant_id AND e.scope = 'entity_period' AND e.object_type = l.object_type AND e.reversed_at IS NULL
        AND (d.fields ->> e.entity_field) IN (e.entity_value, e.entity_value || '/32', e.entity_value || '/128')
        AND core.anomaly_period_covers(d.fields ->> e.time_field, e.period_start, e.period_end)) AS excluded_period
) x;
COMMENT ON VIEW core.anomaly_feature_log_v1 IS
  'Anomaly feature log contract v1 (read-only, for the anomaly trainer). One row per logged vector; feature_values has one '
  'element per feature of the version (NULL = missing, categorical/boolean encoded). Train on rows WHERE NOT excluded. '
  'Expand to model inputs with the version''s null policies (impute value, optional missing indicator). See decision-engine README.';
ALTER TABLE core.anomaly_feature_log DROP COLUMN backfilled;

DROP VIEW core.anomaly_shadow_scores_partitions;
DROP TABLE core.anomaly_shadow_scores;
DROP FUNCTION core.anomaly_shadow_scores_partition_name(date);
DROP TABLE core.anomaly_candidate_evaluations;

ALTER TABLE core.anomaly_promotion_approvals DROP COLUMN decision_reason;
ALTER TABLE core.anomaly_promotion_approvals DROP CONSTRAINT anomaly_promotion_approvals_reason_check;
ALTER TABLE core.anomaly_promotion_approvals ADD CONSTRAINT anomaly_promotion_approvals_reason_check
  CHECK (reason IN ('material_difference', 'stale_active', 'manual'));

DROP VIEW core.anomaly_training_queue_v1;
DROP INDEX core.anomaly_training_requests_lease_idx;
DROP INDEX core.anomaly_training_requests_tenant_pending_idx;
DROP INDEX core.anomaly_training_requests_pair_idx;
ALTER TABLE core.anomaly_training_requests
  DROP CONSTRAINT anomaly_training_requests_token_check,
  DROP CONSTRAINT anomaly_training_requests_alias_fkey,
  DROP COLUMN rows_excluded,
  DROP COLUMN rows_used,
  DROP COLUMN outcome_code,
  DROP COLUMN heartbeat_at,
  DROP COLUMN claim_token,
  DROP COLUMN requested_by,
  DROP COLUMN max_attempts,
  DROP COLUMN approximate,
  DROP COLUMN first_model,
  DROP COLUMN parameters,
  DROP COLUMN alias_id;

CREATE OR REPLACE FUNCTION core.guard_anomaly_training_request() RETURNS trigger LANGUAGE plpgsql AS $$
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

CREATE OR REPLACE FUNCTION core.guard_anomaly_model() RETURNS trigger LANGUAGE plpgsql AS $$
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
DROP INDEX core.anomaly_models_shadow_idx;
ALTER TABLE core.anomaly_models DROP COLUMN approximate;

DROP INDEX core.anomaly_aliases_feature_set_key;
ALTER TABLE core.anomaly_aliases DROP CONSTRAINT anomaly_aliases_feature_set_fkey;
ALTER TABLE core.anomaly_aliases DROP COLUMN feature_set_id;

DROP TABLE core.anomaly_training_settings;
COMMIT;
