package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// RiskStatePruneResult reports one prune run.
type RiskStatePruneResult struct {
	RiskSignalsDeleted      int
	CustomListEntriesPruned int
	// Truncated is true when a run stopped at MaxBatches with expired rows
	// possibly remaining; the next scheduled run continues.
	Truncated bool
}

// RiskStatePruneService deletes expired carried risk state in bounded batches.
// Each batch is its own short statement (autocommit), so no lock is held
// across batches and decisions keep writing while a prune runs.
type RiskStatePruneService struct {
	pruner     ports.RiskStatePruner
	clock      ports.Clock
	batchSize  int
	maxBatches int
	retention  time.Duration
}

func NewRiskStatePruneService(pruner ports.RiskStatePruner, clock ports.Clock, batchSize, maxBatches int, retention time.Duration) RiskStatePruneService {
	return RiskStatePruneService{pruner: pruner, clock: clock, batchSize: batchSize, maxBatches: maxBatches, retention: retention}
}

// PruneExpiredRiskState deletes rows that expired at least retention ago.
// Reads already ignore expired rows, so the retention only keeps recently
// expired state available for investigation.
func (s RiskStatePruneService) PruneExpiredRiskState(ctx context.Context) (RiskStatePruneResult, error) {
	if s.pruner == nil || s.clock == nil {
		return RiskStatePruneResult{}, fmt.Errorf("risk state prune is not configured")
	}
	if s.batchSize <= 0 || s.maxBatches <= 0 || s.retention < 0 {
		return RiskStatePruneResult{}, fmt.Errorf("risk state prune requires a positive batch size and batch limit and a non-negative retention")
	}
	cutoff := s.clock.Now().Add(-s.retention)
	var result RiskStatePruneResult
	signalsDone, entriesDone := false, false
	for batch := 0; batch < s.maxBatches && !(signalsDone && entriesDone); batch++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !signalsDone {
			deleted, err := s.pruner.PruneExpiredRiskSignals(ctx, cutoff, s.batchSize)
			if err != nil {
				return result, fmt.Errorf("prune expired risk signals: %w", err)
			}
			result.RiskSignalsDeleted += deleted
			signalsDone = deleted < s.batchSize
		}
		if !entriesDone {
			deleted, err := s.pruner.PruneExpiredCustomListEntries(ctx, cutoff, s.batchSize)
			if err != nil {
				return result, fmt.Errorf("prune expired custom list entries: %w", err)
			}
			result.CustomListEntriesPruned += deleted
			entriesDone = deleted < s.batchSize
		}
	}
	result.Truncated = !(signalsDone && entriesDone)
	slog.Default().Info("risk_state_prune_completed",
		"cutoff", cutoff,
		"risk_signals_deleted", result.RiskSignalsDeleted,
		"custom_list_entries_deleted", result.CustomListEntriesPruned,
		"truncated", result.Truncated,
	)
	return result, nil
}

// RunRiskStatePrune adapts the service to the River worker contract.
func (s RiskStatePruneService) RunRiskStatePrune(ctx context.Context) error {
	_, err := s.PruneExpiredRiskState(ctx)
	return err
}
