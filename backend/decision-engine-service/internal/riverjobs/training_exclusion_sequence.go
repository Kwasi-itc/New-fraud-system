package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// TrainingExclusionSequenceArgs schedules one run of the training-exclusion
// sequencer, which publishes committed exclusions to the change feed read by
// ingestion and the trainer. It carries no tenant: the sequencer is service
// maintenance over a decision-engine owned table.
type TrainingExclusionSequenceArgs struct{}

func (TrainingExclusionSequenceArgs) Kind() string { return "training_exclusion_sequence" }

type TrainingExclusionSequenceRunner interface {
	RunTrainingExclusionSequencer(ctx context.Context) error
}

type TrainingExclusionSequenceWorker struct {
	river.WorkerDefaults[TrainingExclusionSequenceArgs]

	runner TrainingExclusionSequenceRunner
}

func NewTrainingExclusionSequenceWorker(runner TrainingExclusionSequenceRunner) TrainingExclusionSequenceWorker {
	return TrainingExclusionSequenceWorker{runner: runner}
}

func (w *TrainingExclusionSequenceWorker) Work(ctx context.Context, _ *river.Job[TrainingExclusionSequenceArgs]) error {
	return w.runner.RunTrainingExclusionSequencer(ctx)
}

func (w *TrainingExclusionSequenceWorker) Timeout(*river.Job[TrainingExclusionSequenceArgs]) time.Duration {
	return 2 * time.Minute
}

// NewTrainingExclusionSequencePeriodicJob returns the periodic job definition.
// Correctness does not depend on River uniqueness: concurrent runs serialize
// on the sequencer's advisory lock and a contended run returns immediately.
func NewTrainingExclusionSequencePeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return TrainingExclusionSequenceArgs{}, &river.InsertOpts{
				Queue:       queue,
				MaxAttempts: 3,
				UniqueOpts:  river.UniqueOpts{ByPeriod: interval},
			}
		},
		&river.PeriodicJobOpts{ID: "training_exclusion_sequence", RunOnStart: true},
	)
}
