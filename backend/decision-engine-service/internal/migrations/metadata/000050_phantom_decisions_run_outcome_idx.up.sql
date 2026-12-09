-- Test-run statistics (README "Test runs", statistics). Separate
-- single-statement file so the index builds CONCURRENTLY outside a
-- transaction (core.phantom_decisions can be large). Serves
-- GET .../decision-data-by-score (one GROUP BY outcome, score as an
-- index-only scan of the run's entries) and the run's phantom decision ids
-- for GET .../data-by-rule-execution, both tenant-qualified. The older
-- phantom_decisions_test_run_idx (test_run_id, created_at) stays for the
-- retention job's ordered batches.
CREATE INDEX CONCURRENTLY IF NOT EXISTS phantom_decisions_run_outcome_score_idx ON core.phantom_decisions (tenant_id, test_run_id, outcome, score);
