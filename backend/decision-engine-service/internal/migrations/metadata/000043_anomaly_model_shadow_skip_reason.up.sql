-- Why an accepted model did not enter shadow (decision-engine owned; builds
-- on 000039/000040).
--
-- A model submitted for a training request enters shadow only when an alias
-- trains its feature set and its version is active. Otherwise it is stored
-- 'trained' and the gate never judges it; the request still completes
-- succeeded. shadow_skip_reason records the reason at submission so the API
-- can say so (shadow_state not_shadowing). It is set on insert and immutable
-- like the rest of the artifact metadata; NULL for models that entered
-- shadow, were rejected on submission, or predate this migration.
--
-- Adding a nullable column without a default is catalog-only; the guard
-- function is replaced in the same transaction. lock_timeout bounds the
-- ACCESS EXCLUSIVE lock on core.anomaly_models (a registry table).
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

ALTER TABLE core.anomaly_models
  ADD COLUMN shadow_skip_reason TEXT NULL
    CONSTRAINT anomaly_models_shadow_skip_reason_check CHECK (shadow_skip_reason IS NULL OR shadow_skip_reason IN
      ('no_alias_trains_feature_set', 'alias_object_type_mismatch', 'feature_set_version_not_active'));

CREATE OR REPLACE FUNCTION core.guard_anomaly_model() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Models are never deleted; retire or reject them';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_version_id, NEW.family, NEW.format, NEW.artifact, NEW.artifact_bytes,
      NEW.checksum, NEW.submission_id, NEW.training_request_id, NEW.training_metadata, NEW.num_trees, NEW.num_inputs,
      NEW.num_nodes, NEW.parity_vectors, NEW.parity_result, NEW.submitted_at, NEW.submitted_by, NEW.approximate,
      NEW.shadow_skip_reason)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.feature_set_version_id, OLD.family, OLD.format, OLD.artifact, OLD.artifact_bytes,
      OLD.checksum, OLD.submission_id, OLD.training_request_id, OLD.training_metadata, OLD.num_trees, OLD.num_inputs,
      OLD.num_nodes, OLD.parity_vectors, OLD.parity_result, OLD.submitted_at, OLD.submitted_by, OLD.approximate,
      OLD.shadow_skip_reason) THEN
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

COMMENT ON COLUMN core.anomaly_models.shadow_skip_reason IS
  'Why an accepted model was stored trained instead of entering shadow; see decision-engine README, Training, shadow and approval.';

COMMIT;
