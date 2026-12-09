-- Drops shadow_skip_reason and restores the 000040 guard. The reasons are
-- informational (the API then reports legacy trained models as
-- not_shadowing with reason not_recorded); no registry state depends on them.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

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

ALTER TABLE core.anomaly_models DROP COLUMN IF EXISTS shadow_skip_reason;

COMMIT;
