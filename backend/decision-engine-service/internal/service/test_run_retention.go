package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// DefaultTestRunRetention keeps a test run, its phantom decisions,
// evaluation trees and comparisons for 90 days after it ends (cancelled, or
// expired).
const DefaultTestRunRetention = 90 * 24 * time.Hour

// TestRunRetentionService deletes test runs that ended more than retention
// ago. A run that is still active (status up and not expired) never
// qualifies: its end is in the future. No publication or approval
// references a test run (publications reference scenario iterations), so
// nothing else pins a run. Work is bounded per call: at most maxBatches
// short transactions of at most batchSize rows each.
type TestRunRetentionService struct {
	Pruner     ports.TestRunPruner
	Clock      ports.Clock
	Retention  time.Duration
	BatchSize  int
	MaxBatches int
	Logger     *slog.Logger
}

// TestRunRetentionResult reports one prune pass.
type TestRunRetentionResult struct {
	RunsDeleted int
	RowsDeleted int
	Batches     int
	// Truncated is true when the batch limit was reached before every
	// prunable run listed was deleted; the next pass continues.
	Truncated bool
}

// Prune runs one bounded pass.
func (s TestRunRetentionService) Prune(ctx context.Context) (TestRunRetentionResult, error) {
	var out TestRunRetentionResult
	if s.Pruner == nil || s.Clock == nil {
		return out, fmt.Errorf("test run retention is not configured")
	}
	if s.Retention <= 0 || s.BatchSize <= 0 || s.MaxBatches <= 0 {
		return out, fmt.Errorf("test run retention requires a positive retention, batch size and batch limit")
	}
	cutoff := s.Clock.Now().UTC().Add(-s.Retention)
	runs, err := s.Pruner.ListPrunableTestRuns(ctx, cutoff, s.MaxBatches)
	if err != nil {
		return out, fmt.Errorf("list prunable test runs: %w", err)
	}
	for _, run := range runs {
		for {
			if out.Batches >= s.MaxBatches {
				out.Truncated = true
				s.log(cutoff, out)
				return out, nil
			}
			if err := ctx.Err(); err != nil {
				return out, err
			}
			batch, err := s.Pruner.PruneTestRunBatch(ctx, run, cutoff, s.BatchSize)
			out.Batches++
			if err != nil {
				return out, fmt.Errorf("prune test run %s: %w", run.ID, err)
			}
			out.RowsDeleted += batch.RowsDeleted
			if batch.RunDeleted {
				out.RunsDeleted++
				break
			}
		}
	}
	// A full listing may hide more runs behind it.
	out.Truncated = len(runs) == s.MaxBatches
	s.log(cutoff, out)
	return out, nil
}

func (s TestRunRetentionService) log(cutoff time.Time, r TestRunRetentionResult) {
	logger := s.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("test_run_retention_completed", "ended_before", cutoff, "runs_deleted", r.RunsDeleted, "rows_deleted", r.RowsDeleted,
		"batches", r.Batches, "truncated", r.Truncated)
}

// RunTestRunRetention adapts the service to the River worker contract.
func (s TestRunRetentionService) RunTestRunRetention(ctx context.Context) error {
	_, err := s.Prune(ctx)
	return err
}
