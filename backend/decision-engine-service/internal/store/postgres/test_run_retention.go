package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// TestRunRetentionRepository implements ports.TestRunPruner over
// core.test_runs and its children (phantom_decisions,
// phantom_rule_executions, test_run_comparisons). Statements are pinned in
// documentation/test-run-retention-query-plans.txt.
type TestRunRetentionRepository struct {
	db *pgxpool.Pool
}

// NewTestRunRetentionRepository returns the repository.
func NewTestRunRetentionRepository(db *pgxpool.Pool) TestRunRetentionRepository {
	return TestRunRetentionRepository{db: db}
}

// testRunEndedAt is the end of a test run: cancellation time for a
// cancelled run, otherwise its expiry. It matches the expression of
// test_runs_ended_at_idx (migration 000049) exactly.
const testRunEndedAt = `(CASE WHEN status = 'down' THEN updated_at ELSE expires_at END)`

// TestRunPrunableSQL lists runs that ended before $1, oldest end first
// (pinned plan: test_runs_ended_at_idx).
const TestRunPrunableSQL = `SELECT tenant_id::text, id::text FROM core.test_runs
	WHERE ` + testRunEndedAt + ` < $1 ORDER BY ` + testRunEndedAt + `, tenant_id, id LIMIT $2`

// TestRunLockPrunableSQL locks one run if it still ended before $3 (primary
// key). The row lock also excludes a concurrent child insert (its foreign
// key check takes KEY SHARE on the run).
const TestRunLockPrunableSQL = `SELECT 1 FROM core.test_runs WHERE tenant_id = $1 AND id = $2 AND ` + testRunEndedAt + ` < $3 FOR UPDATE`

// TestRunPrunePhantomDecisionsSQL deletes at most $3 of a run's phantom
// decisions (phantom_decisions_test_run_idx); their rule executions and
// comparisons cascade (phantom_rule_executions_decision_idx,
// test_run_comparisons_phantom_decision_idx).
//
// The ids are collected first (ARRAY subquery, an InitPlan) in index order,
// so the collection stops after $3 entries of phantom_decisions_test_run_idx
// and the delete itself probes the primary key, whatever the run's size or
// share of the table.
const TestRunPrunePhantomDecisionsSQL = `DELETE FROM core.phantom_decisions WHERE id = ANY(ARRAY(
	SELECT id FROM core.phantom_decisions WHERE test_run_id = $2 AND tenant_id = $1 ORDER BY created_at DESC LIMIT $3))`

// TestRunPruneComparisonsSQL deletes at most $3 of a run's remaining
// comparisons (evaluations where the draft did not trigger, so no phantom
// decision exists; test_run_comparisons_category_idx prefix).
const TestRunPruneComparisonsSQL = `DELETE FROM core.test_run_comparisons WHERE id = ANY(ARRAY(
	SELECT id FROM core.test_run_comparisons WHERE tenant_id = $1 AND test_run_id = $2 LIMIT $3))`

// TestRunDeleteSQL deletes the emptied run row (primary key).
const TestRunDeleteSQL = `DELETE FROM core.test_runs WHERE tenant_id = $1 AND id = $2`

// ListPrunableTestRuns implements ports.TestRunPruner.
func (r TestRunRetentionRepository) ListPrunableTestRuns(ctx context.Context, endedBefore time.Time, limit int) ([]ports.TestRunRef, error) {
	rows, err := r.db.Query(ctx, TestRunPrunableSQL, endedBefore, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.TestRunRef
	for rows.Next() {
		var ref ports.TestRunRef
		if err := rows.Scan(&ref.TenantID, &ref.ID); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// PruneTestRunBatch implements ports.TestRunPruner.
func (r TestRunRetentionRepository) PruneTestRunBatch(ctx context.Context, run ports.TestRunRef, endedBefore time.Time, batch int) (ports.TestRunPruneBatch, error) {
	var out ports.TestRunPruneBatch
	if batch < 1 {
		return out, fmt.Errorf("test run prune batch must be positive")
	}
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		// Bound lock waits and the batch: the run is long ended, so a wait
		// means something unexpected holds it; the next job retries.
		for _, stmt := range []string{`SET LOCAL lock_timeout = '5s'`, `SET LOCAL statement_timeout = '60s'`} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return err
			}
		}
		var one int
		if err := tx.QueryRow(ctx, TestRunLockPrunableSQL, run.TenantID, run.ID, endedBefore).Scan(&one); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				out.RunDeleted = true // already deleted (or never prunable)
				return nil
			}
			return err
		}
		tag, err := tx.Exec(ctx, TestRunPrunePhantomDecisionsSQL, run.TenantID, run.ID, batch)
		if err != nil {
			return err
		}
		out.RowsDeleted = int(tag.RowsAffected())
		if out.RowsDeleted >= batch {
			return nil
		}
		tag, err = tx.Exec(ctx, TestRunPruneComparisonsSQL, run.TenantID, run.ID, batch-out.RowsDeleted)
		if err != nil {
			return err
		}
		out.RowsDeleted += int(tag.RowsAffected())
		if out.RowsDeleted >= batch {
			return nil
		}
		if _, err := tx.Exec(ctx, TestRunDeleteSQL, run.TenantID, run.ID); err != nil {
			return err
		}
		out.RunDeleted = true
		return nil
	})
	if err != nil {
		return ports.TestRunPruneBatch{}, err
	}
	return out, nil
}

var _ ports.TestRunPruner = TestRunRetentionRepository{}
