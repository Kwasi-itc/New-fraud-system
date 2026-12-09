package riverjobs

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// TrainingExclusionBackfillArgs runs (or resumes) one tenant's
// training-exclusion backfill (core.training_exclusion_backfills). The row
// holds the cursor and progress; the River job only schedules it.
type TrainingExclusionBackfillArgs struct {
	TenantID   string `json:"tenant_id"`
	BackfillID string `json:"backfill_id"`
}

func (TrainingExclusionBackfillArgs) Kind() string { return "training_exclusion_backfill" }

// TrainingExclusionBackfillRunner is implemented by
// service.TrainingExclusionBackfillService.
type TrainingExclusionBackfillRunner interface {
	Run(ctx context.Context, tenantID, backfillID string, attempt, maxAttempts int) (bool, error)
}

// TrainingExclusionBackfillEnqueuer inserts backfill jobs in the creating
// transaction.
type TrainingExclusionBackfillEnqueuer struct {
	Client      *river.Client[pgx.Tx]
	Queue       string
	MaxAttempts int
}

func (e TrainingExclusionBackfillEnqueuer) EnqueueBackfillTx(ctx context.Context, tx pgx.Tx, tenantID, backfillID string) error {
	if e.Client == nil {
		return errors.New("training exclusion backfill enqueuer has no River client")
	}
	_, err := e.Client.InsertTx(ctx, tx, TrainingExclusionBackfillArgs{TenantID: tenantID, BackfillID: backfillID},
		&river.InsertOpts{Queue: e.Queue, MaxAttempts: max(1, e.MaxAttempts)})
	return err
}

// TrainingExclusionBackfillWorker advances a backfill by a bounded number of
// batches per attempt and snoozes until it is complete, so one backfill
// never holds a worker (or a database connection) for long.
type TrainingExclusionBackfillWorker struct {
	river.WorkerDefaults[TrainingExclusionBackfillArgs]
	runner  TrainingExclusionBackfillRunner
	pause   time.Duration
	timeout time.Duration
}

// NewTrainingExclusionBackfillWorker returns the worker; pause is the snooze
// between attempts (it spreads the backfill's load), timeout bounds one
// attempt.
func NewTrainingExclusionBackfillWorker(runner TrainingExclusionBackfillRunner, pause, timeout time.Duration) TrainingExclusionBackfillWorker {
	return TrainingExclusionBackfillWorker{runner: runner, pause: pause, timeout: timeout}
}

func (w *TrainingExclusionBackfillWorker) Work(ctx context.Context, job *river.Job[TrainingExclusionBackfillArgs]) error {
	done, err := w.runner.Run(ctx, job.Args.TenantID, job.Args.BackfillID, job.Attempt, job.MaxAttempts)
	if err != nil {
		return err
	}
	if !done {
		pause := w.pause
		if pause < time.Second {
			pause = time.Second
		}
		return river.JobSnooze(pause)
	}
	return nil
}

func (w *TrainingExclusionBackfillWorker) Timeout(*river.Job[TrainingExclusionBackfillArgs]) time.Duration {
	return w.timeout
}
