-- Test-run live-vs-draft comparison (README "Test runs"). Decision-engine
-- owned; additive.
--
--   * test_run_comparisons: one row per test-run evaluation with its
--     outcome-change category (trigger_changed, outcome_changed,
--     score_changed, rule_outcomes_changed, unchanged). Every evaluation is
--     recorded, including those where the draft did not trigger (no phantom
--     decision exists then). Counts by category are one index-only scan of
--     test_run_comparisons_category_idx; the per-category list is a keyset
--     read of the same index.
--   * phantom_rule_executions.evaluation / live_outcome: the bounded
--     evaluation tree (decision.MaxPhantomEvaluationBytes, at most
--     decision.MaxPhantomEvaluationsPerDecision per phantom decision) and the
--     live outcome, stored only for executions whose outcome differs from
--     the live iteration's matching rule. Rows keep the lifetime of their
--     phantom decision (deleted with the test run).
--
-- Tenant consistency: comparisons reference test_runs by (tenant_id, id),
-- backed by a new unique index on the small test_runs table.
-- ADD COLUMN without a default is metadata-only; the new table is empty, so
-- its indexes are built in this transaction.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

CREATE UNIQUE INDEX IF NOT EXISTS test_runs_tenant_id_id_key ON core.test_runs (tenant_id, id);

ALTER TABLE core.phantom_rule_executions
  ADD COLUMN IF NOT EXISTS live_outcome TEXT,
  ADD COLUMN IF NOT EXISTS evaluation JSONB;

CREATE TABLE IF NOT EXISTS core.test_run_comparisons (
  id UUID PRIMARY KEY,
  tenant_id UUID NOT NULL,
  test_run_id UUID NOT NULL,
  phantom_decision_id UUID REFERENCES core.phantom_decisions(id) ON DELETE CASCADE,
  object_id TEXT NOT NULL,
  category TEXT NOT NULL CHECK (category IN ('trigger_changed', 'outcome_changed', 'score_changed', 'rule_outcomes_changed', 'unchanged')),
  live_semantics TEXT NOT NULL,
  draft_semantics TEXT NOT NULL,
  live_triggered BOOLEAN NOT NULL,
  draft_triggered BOOLEAN NOT NULL,
  live_outcome TEXT,
  draft_outcome TEXT,
  live_score INTEGER NOT NULL DEFAULT 0,
  draft_score INTEGER NOT NULL DEFAULT 0,
  changed_rule_count INTEGER NOT NULL DEFAULT 0 CHECK (changed_rule_count >= 0),
  created_at TIMESTAMPTZ NOT NULL,
  CONSTRAINT test_run_comparisons_test_run_fkey FOREIGN KEY (tenant_id, test_run_id)
    REFERENCES core.test_runs (tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS test_run_comparisons_category_idx
  ON core.test_run_comparisons (tenant_id, test_run_id, category, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS test_run_comparisons_phantom_decision_idx
  ON core.test_run_comparisons (phantom_decision_id) WHERE phantom_decision_id IS NOT NULL;

COMMIT;
