package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// TestRunRetentionArgs schedules one bounded prune of test runs that ended
// more than TEST_RUN_RETENTION ago. It carries no tenant: the prune is
// service maintenance over decision-engine owned tables.
type TestRunRetentionArgs struct{}

func (TestRunRetentionArgs) Kind() string { return "test_run_retention" }

// TestRunRetentionRunner runs one prune pass.
type TestRunRetentionRunner interface {
	RunTestRunRetention(ctx context.Context) error
}

// TestRunRetentionWorker works TestRunRetentionArgs.
type TestRunRetentionWorker struct {
	river.WorkerDefaults[TestRunRetentionArgs]

	runner TestRunRetentionRunner
}

// NewTestRunRetentionWorker returns the worker.
func NewTestRunRetentionWorker(runner TestRunRetentionRunner) TestRunRetentionWorker {
	return TestRunRetentionWorker{runner: runner}
}

func (w *TestRunRetentionWorker) Work(ctx context.Context, _ *river.Job[TestRunRetentionArgs]) error {
	return w.runner.RunTestRunRetention(ctx)
}

// Timeout bounds one pass (at most TEST_RUN_PRUNE_MAX_BATCHES short
// transactions), well below longestWorkerTimeout and River's rescue
// threshold; a truncated pass continues at the next interval.
func (w *TestRunRetentionWorker) Timeout(*river.Job[TestRunRetentionArgs]) time.Duration {
	return 5 * time.Minute
}

// NewTestRunRetentionPeriodicJob returns the periodic job definition. River's
// elected leader inserts it; uniqueness by period keeps at most one job per
// interval even across leader changes.
func NewTestRunRetentionPeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return TestRunRetentionArgs{}, &river.InsertOpts{
				Queue:       queue,
				MaxAttempts: 3,
				UniqueOpts:  river.UniqueOpts{ByPeriod: interval},
			}
		},
		&river.PeriodicJobOpts{ID: "test_run_retention", RunOnStart: false},
	)
}
