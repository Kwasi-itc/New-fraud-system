-- Test-run retention (README "Test runs", retention). Separate
-- single-statement file so the index builds CONCURRENTLY outside a
-- transaction. A test run ends when it is cancelled (status 'down', at
-- updated_at) or when it expires (expires_at); the prune job selects runs
-- whose end is older than TEST_RUN_RETENTION by this expression index, and
-- then deletes each run's phantom decisions, rule executions and comparisons
-- in bounded batches (internal/store/postgres/test_run_retention.go).
CREATE INDEX CONCURRENTLY IF NOT EXISTS test_runs_ended_at_idx ON core.test_runs ((CASE WHEN status = 'down' THEN updated_at ELSE expires_at END), tenant_id, id);
