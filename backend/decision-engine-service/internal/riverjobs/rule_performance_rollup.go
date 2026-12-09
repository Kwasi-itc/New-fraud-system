package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
)

// RulePerformanceRollupArgs schedules one bounded run of the rule performance
// rollup (README "Rule performance"): every tenant's due hours are folded into
// hourly rule buckets and expired buckets pruned. It carries no tenant.
type RulePerformanceRollupArgs struct{}

func (RulePerformanceRollupArgs) Kind() string { return "rule_performance_rollup" }

type RulePerformanceRollupRunner interface {
	RunRulePerformanceRollup(ctx context.Context) error
}

type RulePerformanceRollupWorker struct {
	river.WorkerDefaults[RulePerformanceRollupArgs]

	runner RulePerformanceRollupRunner
}

func NewRulePerformanceRollupWorker(runner RulePerformanceRollupRunner) RulePerformanceRollupWorker {
	return RulePerformanceRollupWorker{runner: runner}
}

func (w *RulePerformanceRollupWorker) Work(ctx context.Context, _ *river.Job[RulePerformanceRollupArgs]) error {
	return w.runner.RunRulePerformanceRollup(ctx)
}

func (w *RulePerformanceRollupWorker) Timeout(*river.Job[RulePerformanceRollupArgs]) time.Duration {
	return 5 * time.Minute
}

// NewRulePerformanceRollupPeriodicJob returns the periodic job definition.
// Correctness does not depend on River uniqueness: concurrent runs serialize
// on each tenant's rollup state row and a run that finds the watermark moved
// leaves the tenant to the other run.
func NewRulePerformanceRollupPeriodicJob(interval time.Duration, queue string) *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return RulePerformanceRollupArgs{}, &river.InsertOpts{
				Queue:       queue,
				MaxAttempts: 3,
				UniqueOpts:  river.UniqueOpts{ByPeriod: interval},
			}
		},
		&river.PeriodicJobOpts{ID: "rule_performance_rollup", RunOnStart: true},
	)
}
