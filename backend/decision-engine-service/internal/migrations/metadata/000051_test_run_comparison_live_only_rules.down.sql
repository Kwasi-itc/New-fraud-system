-- Reverts 000051. Drops the live-only rule changes recorded on test-run
-- comparisons (derived test-run evidence, not audit data); their CHECK
-- constraints are dropped with the columns. Catalog-only under a short lock.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
ALTER TABLE core.test_run_comparisons
  DROP COLUMN IF EXISTS live_only_rules,
  DROP COLUMN IF EXISTS live_only_rule_count;
COMMIT;
