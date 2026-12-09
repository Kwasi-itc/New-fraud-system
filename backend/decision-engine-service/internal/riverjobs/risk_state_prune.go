package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// RiskStatePruneArgs schedules one bounded prune of expired risk signals and
// custom list entries. It carries no tenant: the prune is service maintenance
// over decision-engine owned tables.
type RiskStatePruneArgs struct{}

func (RiskStatePruneArgs) Kind() string { return "risk_state_prune" }

type RiskStatePruneRunner interface {
	RunRiskStatePrune(ctx context.Context) error
}

type RiskStatePruneWorker struct {
	river.WorkerDefaults[RiskStatePruneArgs]

	runner RiskStatePruneRunner
}

func NewRiskStatePruneWorker(runner RiskStatePruneRunner) RiskStatePruneWorker {
	return RiskStatePruneWorker{runner: runner}
}

func (w *RiskStatePruneWorker) Work(ctx context.Context, _ *river.Job[RiskStatePruneArgs]) error {
	return w.runner.RunRiskStatePrune(ctx)
}

func (w *RiskStatePruneWorker) Timeout(*river.Job[RiskStatePruneArgs]) time.Duration {
	return 5 * time.Minute
}

// NewRiskStatePrunePeriodicJob returns the periodic job definition. River's
// elected leader inserts it; uniqueness by period keeps at most one job per
// interval even across leader changes.
func NewRiskStatePrunePeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return RiskStatePruneArgs{}, &river.InsertOpts{
				Queue:       queue,
				MaxAttempts: 3,
				UniqueOpts:  river.UniqueOpts{ByPeriod: interval},
			}
		},
		&river.PeriodicJobOpts{ID: "risk_state_prune", RunOnStart: true},
	)
}
