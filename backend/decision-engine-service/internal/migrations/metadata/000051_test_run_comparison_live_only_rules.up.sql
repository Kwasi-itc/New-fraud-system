-- Test-run comparisons: live-only rule changes (README "Test runs").
-- Decision-engine owned; additive.
--
-- changed_rule_count counts draft rules whose outcome differs from live
-- (stored as phantom_rule_executions with live_outcome) and live rules
-- without a draft counterpart. The latter have no phantom rule execution, so
-- the stored executions could not account for the count. They are now kept
-- on the comparison row:
--   * live_only_rule_count: exact count (NULL on rows written before this
--     migration: unknown, not zero).
--   * live_only_rules: at most 64 entries (decision.MaxStoredLiveOnlyRuleChanges)
--     of {rule_name, live_rule_id, stable_rule_id, live_outcome}, NULL when
--     there are none. Read only by phantom decision id through the existing
--     partial index test_run_comparisons_phantom_decision_idx.
--
-- Lock profile: ADD COLUMN without a default is a catalog-only change under a
-- short ACCESS EXCLUSIVE lock (lock_timeout bounds the wait). The CHECK
-- constraints are added NOT VALID in the same short transaction and
-- validated in a second transaction, which scans the table under SHARE UPDATE
-- EXCLUSIVE and does not block reads or writes.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

ALTER TABLE core.test_run_comparisons
  ADD COLUMN IF NOT EXISTS live_only_rule_count INTEGER,
  ADD COLUMN IF NOT EXISTS live_only_rules JSONB;

ALTER TABLE core.test_run_comparisons
  DROP CONSTRAINT IF EXISTS test_run_comparisons_live_only_count_check,
  ADD CONSTRAINT test_run_comparisons_live_only_count_check
    CHECK (live_only_rule_count IS NULL OR (live_only_rule_count >= 0 AND live_only_rule_count <= changed_rule_count)) NOT VALID,
  DROP CONSTRAINT IF EXISTS test_run_comparisons_live_only_rules_check,
  ADD CONSTRAINT test_run_comparisons_live_only_rules_check
    CHECK (live_only_rules IS NULL OR (jsonb_typeof(live_only_rules) = 'array'
      AND jsonb_array_length(live_only_rules) BETWEEN 1 AND 64
      AND jsonb_array_length(live_only_rules) <= coalesce(live_only_rule_count, 0))) NOT VALID;

COMMIT;

BEGIN;
SET LOCAL statement_timeout = '600s';
ALTER TABLE core.test_run_comparisons VALIDATE CONSTRAINT test_run_comparisons_live_only_count_check;
ALTER TABLE core.test_run_comparisons VALIDATE CONSTRAINT test_run_comparisons_live_only_rules_check;
COMMIT;
