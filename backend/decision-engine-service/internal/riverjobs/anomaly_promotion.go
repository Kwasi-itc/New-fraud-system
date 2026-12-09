package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// Phase 5 periodic jobs (no tenant: each run walks its own bounded work
// queue). All three run on a dedicated queue with one worker each, so a
// run never overlaps itself within a process, and their state changes are
// guarded in the database (SKIP LOCKED, re-checked state) so overlapping
// runs across processes are safe too.

// AnomalyTrainingScheduleArgs runs the training scheduler.
type AnomalyTrainingScheduleArgs struct{}

func (AnomalyTrainingScheduleArgs) Kind() string { return "anomaly_training_schedule" }

// AnomalyCandidateGateArgs runs the material-difference gate.
type AnomalyCandidateGateArgs struct{}

func (AnomalyCandidateGateArgs) Kind() string { return "anomaly_candidate_gate" }

// AnomalyFeatureBackfillArgs advances the approximate backfill.
type AnomalyFeatureBackfillArgs struct{}

func (AnomalyFeatureBackfillArgs) Kind() string { return "anomaly_feature_backfill" }

// AnomalyPromotionRunner is implemented by service.AnomalyPromotionJobs.
type AnomalyPromotionRunner interface {
	RunTrainingScheduleJob(ctx context.Context) error
	RunCandidateGateJob(ctx context.Context) error
	RunFeatureBackfillJob(ctx context.Context) error
}

type AnomalyTrainingScheduleWorker struct {
	river.WorkerDefaults[AnomalyTrainingScheduleArgs]
	runner AnomalyPromotionRunner
}

func NewAnomalyTrainingScheduleWorker(runner AnomalyPromotionRunner) AnomalyTrainingScheduleWorker {
	return AnomalyTrainingScheduleWorker{runner: runner}
}

func (w *AnomalyTrainingScheduleWorker) Work(ctx context.Context, _ *river.Job[AnomalyTrainingScheduleArgs]) error {
	return w.runner.RunTrainingScheduleJob(ctx)
}

func (w *AnomalyTrainingScheduleWorker) Timeout(*river.Job[AnomalyTrainingScheduleArgs]) time.Duration {
	return 5 * time.Minute
}

type AnomalyCandidateGateWorker struct {
	river.WorkerDefaults[AnomalyCandidateGateArgs]
	runner AnomalyPromotionRunner
}

func NewAnomalyCandidateGateWorker(runner AnomalyPromotionRunner) AnomalyCandidateGateWorker {
	return AnomalyCandidateGateWorker{runner: runner}
}

func (w *AnomalyCandidateGateWorker) Work(ctx context.Context, _ *river.Job[AnomalyCandidateGateArgs]) error {
	return w.runner.RunCandidateGateJob(ctx)
}

func (w *AnomalyCandidateGateWorker) Timeout(*river.Job[AnomalyCandidateGateArgs]) time.Duration {
	return 5 * time.Minute
}

type AnomalyFeatureBackfillWorker struct {
	river.WorkerDefaults[AnomalyFeatureBackfillArgs]
	runner AnomalyPromotionRunner
}

func NewAnomalyFeatureBackfillWorker(runner AnomalyPromotionRunner) AnomalyFeatureBackfillWorker {
	return AnomalyFeatureBackfillWorker{runner: runner}
}

func (w *AnomalyFeatureBackfillWorker) Work(ctx context.Context, _ *river.Job[AnomalyFeatureBackfillArgs]) error {
	return w.runner.RunFeatureBackfillJob(ctx)
}

func (w *AnomalyFeatureBackfillWorker) Timeout(*river.Job[AnomalyFeatureBackfillArgs]) time.Duration {
	return 5 * time.Minute
}

func anomalyPeriodicJob(id string, interval time.Duration, queue string, args river.JobArgs) *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return args, &river.InsertOpts{Queue: queue, MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByPeriod: interval}}
		},
		&river.PeriodicJobOpts{ID: id, RunOnStart: true},
	)
}

// NewAnomalyTrainingSchedulePeriodicJob inserts the scheduler every interval
// (the per-feature-set cadence is the schedule.interval_hours setting; the
// tick only bounds how late a due request is inserted).
func NewAnomalyTrainingSchedulePeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return anomalyPeriodicJob("anomaly_training_schedule", interval, queue, AnomalyTrainingScheduleArgs{})
}

// NewAnomalyCandidateGatePeriodicJob inserts the gate every interval.
func NewAnomalyCandidateGatePeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return anomalyPeriodicJob("anomaly_candidate_gate", interval, queue, AnomalyCandidateGateArgs{})
}

// NewAnomalyFeatureBackfillPeriodicJob inserts the backfill runner every
// interval; each run advances the oldest queued backfill by a bounded
// number of batches.
func NewAnomalyFeatureBackfillPeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return anomalyPeriodicJob("anomaly_feature_backfill", interval, queue, AnomalyFeatureBackfillArgs{})
}
