-- Feature set metadata (README "Anomaly models", feature set metadata).
-- Decision-engine owned; additive.
--
--   * Per-version description. A version's description is metadata recorded
--     when the version is authored. It is not part of the hashed content
--     (internal/domain/anomaly ContentHash covers object_type and the ordered
--     features only), so two versions with the same features but different
--     descriptions have the same content hash and the second is a replay of
--     the first. Like every other authored field it is immutable: the guard
--     trigger now includes it in the immutable tuple.
--   * Feature set name/description updates. core.anomaly_feature_sets gains
--     a revision for optimistic concurrency (expected_revision) and the
--     last updater; every update appends one row to
--     core.anomaly_feature_set_events (append-only audit, previous and new
--     values).
--
-- Existing versions: version 1 of each set was authored in the same
-- transaction that created the set with the set's description (no update
-- path existed before this migration), so it receives that description. The
-- backfill runs before the guard is replaced (the old guard does not cover
-- description). The tables are bounded (at most 1000 versions per set) and
-- touched only by registry authoring and the snapshot poll, so the brief
-- ACCESS EXCLUSIVE locks of ALTER TABLE and the CHECK validation scans are
-- short; lock_timeout bounds the wait.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

ALTER TABLE core.anomaly_feature_set_versions ADD COLUMN description TEXT NULL;

UPDATE core.anomaly_feature_set_versions v SET description = s.description
FROM core.anomaly_feature_sets s
WHERE s.tenant_id = v.tenant_id AND s.id = v.feature_set_id AND v.version = 1 AND s.description IS NOT NULL;

ALTER TABLE core.anomaly_feature_set_versions ADD CONSTRAINT anomaly_feature_set_versions_description_check
  CHECK (description IS NULL OR octet_length(description) BETWEEN 1 AND 2000);

CREATE OR REPLACE FUNCTION core.guard_anomaly_feature_set_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'Feature set versions are never deleted; disable the version instead';
  END IF;
  IF (NEW.tenant_id, NEW.id, NEW.feature_set_id, NEW.version, NEW.object_type, NEW.model_revision, NEW.features,
      NEW.input_names, NEW.content_hash, NEW.created_at, NEW.created_by, NEW.description)
     IS DISTINCT FROM
     (OLD.tenant_id, OLD.id, OLD.feature_set_id, OLD.version, OLD.object_type, OLD.model_revision, OLD.features,
      OLD.input_names, OLD.content_hash, OLD.created_at, OLD.created_by, OLD.description) THEN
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

-- Constant default: catalog-only. Revision 1 is the set as created.
ALTER TABLE core.anomaly_feature_sets
  ADD COLUMN revision BIGINT NOT NULL DEFAULT 1,
  ADD COLUMN updated_at TIMESTAMPTZ NULL,
  ADD COLUMN updated_by TEXT NULL;
ALTER TABLE core.anomaly_feature_sets
  ADD CONSTRAINT anomaly_feature_sets_revision_check CHECK (revision >= 1),
  ADD CONSTRAINT anomaly_feature_sets_updated_check CHECK (
    (updated_at IS NULL) = (updated_by IS NULL) AND (updated_by IS NULL OR octet_length(updated_by) BETWEEN 1 AND 256)
    AND (revision = 1) = (updated_at IS NULL));

-- One row per metadata update (revision 2 onwards); the primary key serves
-- the newest-first history read.
CREATE TABLE core.anomaly_feature_set_events (
  tenant_id UUID NOT NULL,
  feature_set_id UUID NOT NULL,
  revision BIGINT NOT NULL CHECK (revision >= 2),
  action TEXT NOT NULL CHECK (action IN ('metadata_updated')),
  previous_name TEXT NOT NULL CHECK (previous_name ~ '^[a-z][a-z0-9_]{0,62}$'),
  name TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9_]{0,62}$'),
  previous_description TEXT NULL CHECK (previous_description IS NULL OR octet_length(previous_description) BETWEEN 1 AND 2000),
  description TEXT NULL CHECK (description IS NULL OR octet_length(description) BETWEEN 1 AND 2000),
  actor_type TEXT NOT NULL CHECK (actor_type IN ('user')),
  actor_id TEXT NOT NULL CHECK (octet_length(actor_id) BETWEEN 1 AND 256),
  reason TEXT NULL CHECK (reason IS NULL OR octet_length(reason) BETWEEN 1 AND 2000),
  created_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, feature_set_id, revision),
  CONSTRAINT anomaly_feature_set_events_set_fkey FOREIGN KEY (tenant_id, feature_set_id)
    REFERENCES core.anomaly_feature_sets (tenant_id, id)
);

CREATE TRIGGER guard_anomaly_feature_set_events
  BEFORE UPDATE OR DELETE ON core.anomaly_feature_set_events
  FOR EACH ROW EXECUTE FUNCTION core.guard_anomaly_append_only();

COMMIT;
