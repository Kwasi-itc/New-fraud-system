package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// DashboardRollupArgs schedules one bounded pass of the live dashboard's
// decision rollup (README "Live dashboard"): drain the decision feed into
// per-minute counts, then prune minutes past retention. It carries no
// tenant: the rollup is service maintenance over decision-engine owned
// tables.
type DashboardRollupArgs struct{}

func (DashboardRollupArgs) Kind() string { return "dashboard_rollup" }

// DashboardRollupRunner is implemented by service.DashboardRollup.
type DashboardRollupRunner interface {
	Run(ctx context.Context) (int, error)
}

type DashboardRollupWorker struct {
	river.WorkerDefaults[DashboardRollupArgs]

	runner DashboardRollupRunner
}

func NewDashboardRollupWorker(runner DashboardRollupRunner) DashboardRollupWorker {
	return DashboardRollupWorker{runner: runner}
}

func (w *DashboardRollupWorker) Work(ctx context.Context, _ *river.Job[DashboardRollupArgs]) error {
	_, err := w.runner.Run(ctx)
	return err
}

func (w *DashboardRollupWorker) Timeout(*river.Job[DashboardRollupArgs]) time.Duration {
	return 2 * time.Minute
}

// NewDashboardRollupPeriodicJob returns the periodic job definition: River's
// elected leader inserts it, unique per interval.
func NewDashboardRollupPeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return anomalyPeriodicJob("dashboard_rollup", interval, queue, DashboardRollupArgs{})
}
