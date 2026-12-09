-- Rolling back would leave rule-pack proposals without a run, which the old
-- schema cannot hold. Their review history (item decisions, applications and
-- command receipts) is audit data, so rollback refuses while any exist.
BEGIN;
SET LOCAL lock_timeout = '5s';
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM core.adaptation_proposals WHERE source = 'rule_pack') THEN
  RAISE EXCEPTION 'Preserve rule-pack import proposals before rollback';
 END IF;
END $$;
DROP INDEX core.adaptation_proposals_rule_pack_idx;
ALTER TABLE core.adaptation_proposals
  DROP CONSTRAINT adaptation_proposals_source_check,
  DROP COLUMN source,
  ALTER COLUMN run_id SET NOT NULL;
COMMIT;
