-- Rolling back would destroy the feature-set update audit trail and authored
-- version descriptions. Refuse while any update event exists or any version
-- carries a description other than the one the up migration backfilled
-- (version 1's copy of its set's description); an operator must decide
-- explicitly.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM core.anomaly_feature_set_events)
     OR EXISTS (SELECT 1 FROM core.anomaly_feature_set_versions v
                JOIN core.anomaly_feature_sets s ON s.tenant_id = v.tenant_id AND s.id = v.feature_set_id
                WHERE v.description IS NOT NULL AND (v.version <> 1 OR v.description IS DISTINCT FROM s.description)) THEN
    RAISE EXCEPTION 'feature set update events or version descriptions exist; 000047 cannot be rolled back without losing them';
  END IF;
END $$;

DROP TABLE IF EXISTS core.anomaly_feature_set_events;

ALTER TABLE core.anomaly_feature_sets
  DROP CONSTRAINT IF EXISTS anomaly_feature_sets_updated_check,
  DROP CONSTRAINT IF EXISTS anomaly_feature_sets_revision_check,
  DROP COLUMN IF EXISTS updated_by,
  DROP COLUMN IF EXISTS updated_at,
  DROP COLUMN IF EXISTS revision;

-- Restore the guard of migration 000039 before dropping the column it reads.
CREATE OR REPLACE FUNCTION core.guard_anomaly_feature_set_version() RETURNS trigger LANGUAGE plpgsql AS $$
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

ALTER TABLE core.anomaly_feature_set_versions
  DROP CONSTRAINT IF EXISTS anomaly_feature_set_versions_description_check,
  DROP COLUMN IF EXISTS description;

COMMIT;
