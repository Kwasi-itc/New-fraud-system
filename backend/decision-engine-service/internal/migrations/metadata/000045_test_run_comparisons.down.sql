-- Reverts 000045. Comparisons and stored phantom evaluation trees are
-- dropped; phantom decisions and executions are kept.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

DROP TABLE IF EXISTS core.test_run_comparisons;
ALTER TABLE core.phantom_rule_executions
  DROP COLUMN IF EXISTS evaluation,
  DROP COLUMN IF EXISTS live_outcome;
DROP INDEX IF EXISTS core.test_runs_tenant_id_id_key;

COMMIT;
