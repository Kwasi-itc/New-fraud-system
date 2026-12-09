package service

import (
	"context"
	"log/slog"
)

// AnomalyPromotionJobs adapts the Phase 5 runs to the River workers.
type AnomalyPromotionJobs struct {
	Registry AnomalyRegistryService
	// BackfillBatchSize decisions per backfill batch; BackfillMaxBatches
	// batches per job run.
	BackfillBatchSize  int
	BackfillMaxBatches int
}

func (j AnomalyPromotionJobs) RunTrainingScheduleJob(ctx context.Context) error {
	report, err := j.Registry.RunTrainingSchedule(ctx)
	slog.Default().Info("anomaly training schedule run", "aliases", report.AliasesScanned, "inserted", report.RequestsInserted,
		"reclaimed", report.LeasesReclaimed, "lease_failed", report.LeasesFailed, "skipped", report.Skipped, "error", err,
		"process_training_counters", j.trainingCounters())
	return err
}

// trainingCounters are this process's cumulative training counters. The
// worker serves no HTTP endpoint, so its share (scheduler, gate, sweep
// reclaims) is reported on the job log lines, the worker's metrics
// convention; the API's share is on GET /v1/admin/runtime-metrics.
func (j AnomalyPromotionJobs) trainingCounters() any {
	if j.Registry.Runtime == nil {
		return nil
	}
	return j.Registry.Runtime.Metrics().Training
}

func (j AnomalyPromotionJobs) RunCandidateGateJob(ctx context.Context) error {
	report, err := j.Registry.RunCandidateGate(ctx)
	slog.Default().Info("anomaly candidate gate run", "candidates", report.Candidates, "outcomes", report.Outcomes, "error", err,
		"process_training_counters", j.trainingCounters())
	return err
}

func (j AnomalyPromotionJobs) RunFeatureBackfillJob(ctx context.Context) error {
	batch, batches := j.BackfillBatchSize, j.BackfillMaxBatches
	if batch <= 0 {
		batch = 500
	}
	if batches <= 0 {
		batches = 20
	}
	report, err := j.Registry.RunBackfill(ctx, batch, batches)
	if report.BackfillID != "" || err != nil {
		slog.Default().Info("anomaly feature backfill run", "backfill_id", report.BackfillID, "batches", report.Batches,
			"scanned", report.Scanned, "written", report.Written, "status", report.Status, "error", err)
	}
	return err
}
