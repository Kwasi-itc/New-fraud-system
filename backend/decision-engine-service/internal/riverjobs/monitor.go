package riverjobs

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Monitor jobs (Phase 6). The scheduler, decision-count aggregator and
// retention run on the monitor maintenance queue (one worker); evaluations
// fan out on the monitor queue (MONITOR_QUEUE_WORKERS per process); case
// delivery runs on its own queue (one worker). Overlap is guarded in the
// database: a monitor is evaluated only under its lease (claimed with SKIP
// LOCKED, every window commit fenced by the lease token and watermark), and
// deliveries are claimed with SKIP LOCKED and a lease.

// MonitorScheduleArgs leases due monitors and enqueues their evaluations.
type MonitorScheduleArgs struct{}

func (MonitorScheduleArgs) Kind() string { return "monitor_schedule" }

// MonitorEvaluateArgs evaluates one leased monitor's due windows.
type MonitorEvaluateArgs struct {
	TenantID   string `json:"tenant_id"`
	MonitorID  string `json:"monitor_id"`
	LeaseToken string `json:"lease_token"`
}

func (MonitorEvaluateArgs) Kind() string { return "monitor_evaluate" }

// MonitorDecisionCountsArgs advances the decision-count aggregation.
type MonitorDecisionCountsArgs struct{}

func (MonitorDecisionCountsArgs) Kind() string { return "monitor_decision_counts" }

// MonitorCaseDeliveryArgs delivers pending signal events to case-manager.
type MonitorCaseDeliveryArgs struct{}

func (MonitorCaseDeliveryArgs) Kind() string { return "monitor_case_delivery" }

// MonitorRetentionArgs prunes expired monitor history.
type MonitorRetentionArgs struct{}

func (MonitorRetentionArgs) Kind() string { return "monitor_retention" }

// MonitorRunner is implemented by service.MonitorEngine.
type MonitorRunner interface {
	RunMonitor(ctx context.Context, claim ports.MonitorClaim) error
	AggregateDecisionCounts(ctx context.Context) (int, error)
	DeliverCaseSignals(ctx context.Context) (int, error)
	Prune(ctx context.Context) (int, error)
}

// MonitorEvaluationEnqueuer inserts evaluation jobs in the caller's
// transaction (the lease and the jobs commit together).
type MonitorEvaluationEnqueuer struct {
	Client *river.Client[pgx.Tx]
	Queue  string
}

// EnqueueTx inserts one evaluation job per claim. A job carries the lease
// token; a lost lease makes it a no-op. MaxAttempts is 1: a failed run is
// rescheduled by the engine with back-off, and a crashed run's lease
// expires and is reclaimed by the scheduler.
func (e MonitorEvaluationEnqueuer) EnqueueTx(ctx context.Context, tx pgx.Tx, claims []ports.MonitorClaim) error {
	if e.Client == nil {
		return errors.New("monitor evaluation enqueuer has no River client")
	}
	params := make([]river.InsertManyParams, len(claims))
	for i, c := range claims {
		params[i] = river.InsertManyParams{
			Args:       MonitorEvaluateArgs{TenantID: c.TenantID, MonitorID: c.MonitorID, LeaseToken: c.LeaseToken},
			InsertOpts: &river.InsertOpts{Queue: e.Queue, MaxAttempts: 1},
		}
	}
	_, err := e.Client.InsertManyTx(ctx, tx, params)
	return err
}

// MonitorScheduleWorker runs the scheduler with the worker's own River
// client (from the job context), so the jobs are inserted on the
// service's River schema in the claiming transaction.
type MonitorScheduleWorker struct {
	river.WorkerDefaults[MonitorScheduleArgs]
	engine        scheduleDueFunc
	evaluateQueue string
}

type scheduleDueFunc func(ctx context.Context, enq MonitorEvaluationEnqueuer) (int, error)

// NewMonitorScheduleWorker returns the scheduler worker. schedule is
// MonitorEngine.ScheduleDue adapted to the enqueuer.
func NewMonitorScheduleWorker(schedule func(ctx context.Context, enq MonitorEvaluationEnqueuer) (int, error), evaluateQueue string) MonitorScheduleWorker {
	return MonitorScheduleWorker{engine: schedule, evaluateQueue: evaluateQueue}
}

func (w *MonitorScheduleWorker) Work(ctx context.Context, _ *river.Job[MonitorScheduleArgs]) error {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return err
	}
	_, err = w.engine(ctx, MonitorEvaluationEnqueuer{Client: client, Queue: w.evaluateQueue})
	return err
}

func (w *MonitorScheduleWorker) Timeout(*river.Job[MonitorScheduleArgs]) time.Duration {
	return time.Minute
}

// MonitorEvaluateWorker evaluates one monitor.
type MonitorEvaluateWorker struct {
	river.WorkerDefaults[MonitorEvaluateArgs]
	runner  MonitorRunner
	timeout time.Duration
}

// NewMonitorEvaluateWorker returns the evaluation worker; timeout should be
// shorter than the lease so a stuck run stops before its lease expires.
func NewMonitorEvaluateWorker(runner MonitorRunner, timeout time.Duration) MonitorEvaluateWorker {
	return MonitorEvaluateWorker{runner: runner, timeout: timeout}
}

func (w *MonitorEvaluateWorker) Work(ctx context.Context, job *river.Job[MonitorEvaluateArgs]) error {
	a := job.Args
	return w.runner.RunMonitor(ctx, ports.MonitorClaim{TenantID: a.TenantID, MonitorID: a.MonitorID, LeaseToken: a.LeaseToken})
}

func (w *MonitorEvaluateWorker) Timeout(*river.Job[MonitorEvaluateArgs]) time.Duration {
	return w.timeout
}

// MonitorDecisionCountsWorker runs the decision-count aggregation.
type MonitorDecisionCountsWorker struct {
	river.WorkerDefaults[MonitorDecisionCountsArgs]
	runner MonitorRunner
}

func NewMonitorDecisionCountsWorker(runner MonitorRunner) MonitorDecisionCountsWorker {
	return MonitorDecisionCountsWorker{runner: runner}
}

func (w *MonitorDecisionCountsWorker) Work(ctx context.Context, _ *river.Job[MonitorDecisionCountsArgs]) error {
	_, err := w.runner.AggregateDecisionCounts(ctx)
	return err
}

func (w *MonitorDecisionCountsWorker) Timeout(*river.Job[MonitorDecisionCountsArgs]) time.Duration {
	return 5 * time.Minute
}

// MonitorCaseDeliveryWorker runs case delivery.
type MonitorCaseDeliveryWorker struct {
	river.WorkerDefaults[MonitorCaseDeliveryArgs]
	runner MonitorRunner
}

func NewMonitorCaseDeliveryWorker(runner MonitorRunner) MonitorCaseDeliveryWorker {
	return MonitorCaseDeliveryWorker{runner: runner}
}

func (w *MonitorCaseDeliveryWorker) Work(ctx context.Context, _ *river.Job[MonitorCaseDeliveryArgs]) error {
	_, err := w.runner.DeliverCaseSignals(ctx)
	return err
}

func (w *MonitorCaseDeliveryWorker) Timeout(*river.Job[MonitorCaseDeliveryArgs]) time.Duration {
	return 5 * time.Minute
}

// MonitorRetentionWorker prunes monitor history.
type MonitorRetentionWorker struct {
	river.WorkerDefaults[MonitorRetentionArgs]
	runner MonitorRunner
}

func NewMonitorRetentionWorker(runner MonitorRunner) MonitorRetentionWorker {
	return MonitorRetentionWorker{runner: runner}
}

func (w *MonitorRetentionWorker) Work(ctx context.Context, _ *river.Job[MonitorRetentionArgs]) error {
	_, err := w.runner.Prune(ctx)
	return err
}

func (w *MonitorRetentionWorker) Timeout(*river.Job[MonitorRetentionArgs]) time.Duration {
	return 10 * time.Minute
}

// NewMonitorPeriodicJobs returns the monitor periodic jobs.
func NewMonitorPeriodicJobs(scheduleInterval, decisionCountInterval, deliveryInterval, retentionInterval time.Duration,
	maintenanceQueue, deliveryQueue string) []*river.PeriodicJob {
	return []*river.PeriodicJob{
		anomalyPeriodicJob("monitor_schedule", scheduleInterval, maintenanceQueue, MonitorScheduleArgs{}),
		anomalyPeriodicJob("monitor_decision_counts", decisionCountInterval, maintenanceQueue, MonitorDecisionCountsArgs{}),
		anomalyPeriodicJob("monitor_case_delivery", deliveryInterval, deliveryQueue, MonitorCaseDeliveryArgs{}),
		anomalyPeriodicJob("monitor_retention", retentionInterval, maintenanceQueue, MonitorRetentionArgs{}),
	}
}

// MonitorReplayArgs runs (or resumes) one replay or dry-run job
// (core.monitor_replay_jobs). The job row holds the request, progress and
// checkpoint; the River job only schedules it.
type MonitorReplayArgs struct {
	TenantID string `json:"tenant_id"`
	JobID    string `json:"job_id"`
}

func (MonitorReplayArgs) Kind() string { return "monitor_replay" }

// MonitorReplayRunner is implemented by service.MonitorReplayRunner.
type MonitorReplayRunner interface {
	Run(ctx context.Context, tenantID, jobID string, attempt, maxAttempts int) (*time.Time, error)
}

// MonitorReplayEnqueuer inserts replay jobs in the submitting transaction.
type MonitorReplayEnqueuer struct {
	Client      *river.Client[pgx.Tx]
	Queue       string
	MaxAttempts int
}

// EnqueueReplayTx inserts the River job for a replay job row.
func (e MonitorReplayEnqueuer) EnqueueReplayTx(ctx context.Context, tx pgx.Tx, tenantID, jobID string) error {
	if e.Client == nil {
		return errors.New("monitor replay enqueuer has no River client")
	}
	_, err := e.Client.InsertTx(ctx, tx, MonitorReplayArgs{TenantID: tenantID, JobID: jobID},
		&river.InsertOpts{Queue: e.Queue, MaxAttempts: max(1, e.MaxAttempts)})
	return err
}

// MonitorReplayWorker runs replay jobs. A job that must wait (the tenant's
// running limit, or an unexpired lease of an earlier run) is snoozed.
type MonitorReplayWorker struct {
	river.WorkerDefaults[MonitorReplayArgs]
	runner  MonitorReplayRunner
	timeout time.Duration
}

// NewMonitorReplayWorker returns the replay worker. timeout bounds one
// attempt; a timed-out attempt resumes from its last checkpoint.
func NewMonitorReplayWorker(runner MonitorReplayRunner, timeout time.Duration) MonitorReplayWorker {
	return MonitorReplayWorker{runner: runner, timeout: timeout}
}

func (w *MonitorReplayWorker) Work(ctx context.Context, job *river.Job[MonitorReplayArgs]) error {
	retryAt, err := w.runner.Run(ctx, job.Args.TenantID, job.Args.JobID, job.Attempt, job.MaxAttempts)
	if err != nil {
		return err
	}
	if retryAt != nil {
		wait := time.Until(*retryAt)
		if wait < time.Second {
			wait = time.Second
		}
		return river.JobSnooze(wait)
	}
	return nil
}

func (w *MonitorReplayWorker) Timeout(*river.Job[MonitorReplayArgs]) time.Duration {
	return w.timeout
}
