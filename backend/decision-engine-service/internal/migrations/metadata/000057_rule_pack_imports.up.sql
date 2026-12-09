-- Starter rule-pack imports (README "Starter rule packs"), decision-engine owned.
--
-- An import is stored as a tenant_setup proposal that no model produced, so it
-- is reviewed and applied item by item through the existing setup machinery.
-- Such a proposal has no AI Assist run: run_id becomes optional and the new
-- source column says where a proposal came from ('model' for every existing
-- row, 'rule_pack' for imports). AI Assist lists and counts read only
-- source = 'model'.
--
-- Lock profile: dropping NOT NULL and adding a column with a constant default
-- are catalog-only changes. The CHECK is added NOT VALID (no scan under the
-- ACCESS EXCLUSIVE lock) and validated afterwards under SHARE UPDATE EXCLUSIVE.
-- The partial index serves the rule-pack import list; it is built
-- non-concurrently because it indexes only rule-pack rows, which do not exist
-- yet (the build still scans core.adaptation_proposals once under a SHARE
-- lock; VALIDATE CONSTRAINT scans it once more under SHARE UPDATE EXCLUSIVE).
-- Measured locally on 200,000 existing proposals: VALIDATE 72 ms, index 29 ms,
-- each ALTER under 3 ms.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '5min';
ALTER TABLE core.adaptation_proposals
  ALTER COLUMN run_id DROP NOT NULL,
  ADD COLUMN source text NOT NULL DEFAULT 'model';
ALTER TABLE core.adaptation_proposals
  ADD CONSTRAINT adaptation_proposals_source_check
  CHECK ((source = 'model' AND run_id IS NOT NULL) OR (source = 'rule_pack' AND run_id IS NULL)) NOT VALID;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '5min';
ALTER TABLE core.adaptation_proposals VALIDATE CONSTRAINT adaptation_proposals_source_check;
CREATE INDEX adaptation_proposals_rule_pack_idx
  ON core.adaptation_proposals (tenant_id, created_at DESC, id DESC) WHERE source = 'rule_pack';
COMMIT;
