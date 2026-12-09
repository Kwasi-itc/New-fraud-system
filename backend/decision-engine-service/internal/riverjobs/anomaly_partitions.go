package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// AnomalyFeatureLogPartitionsArgs schedules one feature-log partition
// maintenance run (create partitions ahead, drop expired ones). It carries no
// tenant: partitions are service maintenance over core.anomaly_feature_log.
type AnomalyFeatureLogPartitionsArgs struct{}

func (AnomalyFeatureLogPartitionsArgs) Kind() string { return "anomaly_feature_log_partitions" }

type AnomalyFeatureLogPartitionsRunner interface {
	RunAnomalyFeatureLogPartitions(ctx context.Context) error
}

type AnomalyFeatureLogPartitionsWorker struct {
	river.WorkerDefaults[AnomalyFeatureLogPartitionsArgs]

	runner AnomalyFeatureLogPartitionsRunner
}

func NewAnomalyFeatureLogPartitionsWorker(runner AnomalyFeatureLogPartitionsRunner) AnomalyFeatureLogPartitionsWorker {
	return AnomalyFeatureLogPartitionsWorker{runner: runner}
}

func (w *AnomalyFeatureLogPartitionsWorker) Work(ctx context.Context, _ *river.Job[AnomalyFeatureLogPartitionsArgs]) error {
	return w.runner.RunAnomalyFeatureLogPartitions(ctx)
}

func (w *AnomalyFeatureLogPartitionsWorker) Timeout(*river.Job[AnomalyFeatureLogPartitionsArgs]) time.Duration {
	return 5 * time.Minute
}

// NewAnomalyFeatureLogPartitionsPeriodicJob returns the periodic job. River's
// elected leader inserts it; uniqueness by period keeps at most one job per
// interval; RunOnStart creates missing partitions right after a deploy.
func NewAnomalyFeatureLogPartitionsPeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return AnomalyFeatureLogPartitionsArgs{}, &river.InsertOpts{
				Queue:       queue,
				MaxAttempts: 5,
				UniqueOpts:  river.UniqueOpts{ByPeriod: interval},
			}
		},
		&river.PeriodicJobOpts{ID: "anomaly_feature_log_partitions", RunOnStart: true},
	)
}
