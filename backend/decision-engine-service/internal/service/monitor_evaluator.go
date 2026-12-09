package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// MonitorGroupBatch is the number of groups read per source query.
const MonitorGroupBatch = 500

// MonitorWindowEvaluator measures and tests one window of a monitor against
// its source. The scheduled engine and the replay API both use it, so a
// replay evaluates exactly what the engine would.
type MonitorWindowEvaluator struct {
	Source ports.MonitorSourceReader
}

// MonitorSeries is one series' result in a window.
type MonitorSeries struct {
	Group  string
	Result monitor.Result
}

// MonitorWindowReport is the outcome of one window.
type MonitorWindowReport struct {
	Window          monitor.TimeRange
	Series          []MonitorSeries
	GroupsEvaluated int
	Truncated       bool
	// Unavailable is set when the window cannot be evaluated at all:
	// skipped_retention (the source no longer holds it),
	// skipped_population_unavailable (an all_activity window starting before
	// the definition's all_activity_from) or outside_coverage (decision
	// counts do not cover it).
	Unavailable string
}

// Unavailability reasons.
const (
	MonitorUnavailableRetention  = monitor.OutcomeSkippedRetention
	MonitorUnavailablePopulation = monitor.OutcomeSkippedPopulation
	MonitorUnavailableCoverage   = "outside_coverage"
)

// MonitorSourceBounds is what limits the windows a source can answer for,
// besides bucket retention. Callers fill it from the source state they read
// for the run.
type MonitorSourceBounds struct {
	// Coverage is the tenant's decision-count coverage (decision_counts
	// sources; nil: not aggregated).
	Coverage *monitor.DecisionCoverage
	// AllActivityFrom is the rollup definition's all_activity_from (rollup
	// sources): all_activity reads of buckets starting before it are
	// incomplete. nil: complete for every bucket.
	AllActivityFrom *time.Time
}

// MonitorRollupBounds returns the bounds of a rollup definition (nil: none
// known, which only happens when the definition is gone; the reads then find
// no buckets).
func MonitorRollupBounds(def *monitor.RollupDefinition) MonitorSourceBounds {
	if def == nil {
		return MonitorSourceBounds{}
	}
	return MonitorSourceBounds{AllActivityFrom: def.AllActivityFrom}
}

// BreachedFn reports whether a group's window starting at start breached
// (it is then left out of later baselines).
type BreachedFn func(group string, start time.Time) bool

// Evaluate evaluates spec over window. now bounds the source retention;
// bounds holds the decision-count coverage (decision_counts) or the rollup
// definition's all-activity marker (rollup).
func (e MonitorWindowEvaluator) Evaluate(ctx context.Context, tenantID string, spec monitor.Spec, window monitor.TimeRange, now time.Time,
	breached BreachedFn, bounds MonitorSourceBounds) (MonitorWindowReport, error) {
	if spec.Source.Type == monitor.SourceDecisionCounts {
		return e.evaluateDecisions(ctx, tenantID, spec, window, breached, bounds.Coverage)
	}
	return e.evaluateRollup(ctx, tenantID, spec, window, now, breached, bounds.AllActivityFrom)
}

// evaluateRollup evaluates a rollup window. For population all_activity,
// allActivityFrom bounds the buckets whose all-activity totals are complete
// (README "Monitors", "Populations"): a window starting before it is not
// evaluable (skipped_population_unavailable), a change-point baseline week
// starting before it is missing (like one past retention), and an
// unusual-partition lookback starting before it leaves every group without a
// usual set (insufficient_partition_baseline, not evaluable). Nothing
// incomplete is ever read as zero.
func (e MonitorWindowEvaluator) evaluateRollup(ctx context.Context, tenantID string, spec monitor.Spec, window monitor.TimeRange, now time.Time,
	breached BreachedFn, allActivityFrom *time.Time) (MonitorWindowReport, error) {
	report := MonitorWindowReport{Window: window}
	res := spec.Resolution()
	oldest := now.Add(-monitor.RetentionFor(res))
	if window.Start.Before(oldest) {
		report.Unavailable = MonitorUnavailableRetention
		return report, nil
	}
	if !spec.PopulationAvailable(window, allActivityFrom) {
		report.Unavailable = MonitorUnavailablePopulation
		return report, nil
	}
	ranges := []monitor.TimeRange{window}
	for _, b := range spec.BaselineRanges(window) {
		// A baseline window the source no longer holds, or whose population
		// is incomplete, is missing, not zero.
		if !b.Start.Before(oldest) && spec.PopulationAvailable(b, allActivityFrom) {
			ranges = append(ranges, b)
		}
	}
	unusualRange, hasUnusual := spec.UnusualBaselineRange(window)
	// An incomplete lookback defines no usual partitions for any group.
	unusualUnavailable := hasUnusual && !spec.PopulationAvailable(unusualRange, allActivityFrom)
	population := spec.Population()
	def := spec.Source.RollupDefinitionID
	perRange := make([][]monitor.Cell, len(ranges))
	usual := monitor.Usual{}
	after := ""
	for {
		remaining := spec.MaxGroups - report.GroupsEvaluated
		limit := min(MonitorGroupBatch, remaining+1)
		groups, err := e.Source.RollupGroups(ctx, tenantID, def, res, after, limit)
		if err != nil {
			return report, fmt.Errorf("list rollup groups: %w", err)
		}
		if len(groups) == 0 {
			break
		}
		more := len(groups) == limit
		if len(groups) > remaining {
			groups = groups[:remaining]
			report.Truncated = true
			more = false
		}
		cells, err := e.Source.RollupCells(ctx, tenantID, def, population, res, groups, ranges)
		if err != nil {
			return report, fmt.Errorf("read rollup buckets: %w", err)
		}
		if hasUnusual && !unusualUnavailable {
			baseCells, err := e.Source.RollupCells(ctx, tenantID, def, population, monitor.Resolution1d, groups, []monitor.TimeRange{unusualRange})
			if err != nil {
				return report, fmt.Errorf("read usual-partition baseline: %w", err)
			}
			byGroup := map[string][]monitor.Cell{}
			for _, c := range baseCells {
				byGroup[c.Cell.Group] = append(byGroup[c.Cell.Group], c.Cell)
			}
			u := spec.Metric.Filter.Partitions.Unusual
			for _, g := range groups {
				if set, ok := u.UsualSet(byGroup[g]); ok {
					usual[g] = set
				}
			}
		}
		if spec.GroupBy == monitor.GroupByGroup {
			byGroup := map[string][][]monitor.Cell{}
			for _, c := range cells {
				if byGroup[c.Cell.Group] == nil {
					byGroup[c.Cell.Group] = make([][]monitor.Cell, len(ranges))
				}
				byGroup[c.Cell.Group][c.Range] = append(byGroup[c.Cell.Group][c.Range], c.Cell)
			}
			for _, g := range groups {
				byRange := byGroup[g]
				if byRange == nil {
					byRange = make([][]monitor.Cell, len(ranges))
				}
				report.Series = append(report.Series, MonitorSeries{Group: g, Result: e.series(spec, g, ranges, byRange, usual, breached)})
			}
		} else {
			for _, c := range cells {
				perRange[c.Range] = append(perRange[c.Range], c.Cell)
			}
		}
		report.GroupsEvaluated += len(groups)
		after = groups[len(groups)-1]
		if !more {
			break
		}
	}
	if spec.GroupBy == monitor.GroupByNone {
		result := e.series(spec, "", ranges, perRange, usual, breached)
		if unusualUnavailable {
			// Measure leaves out groups without a usual set, which would make
			// the tenant-wide value 0; with no usual set known for any group
			// the series is not evaluable instead.
			result = monitor.Result{Reason: monitor.ReasonInsufficientPartitionBaseline}
		}
		report.Series = []MonitorSeries{{Group: "", Result: result}}
	}
	return report, nil
}

// series measures one series' window (range 0) and its baseline windows
// (ranges 1..), leaving out baseline windows that breached.
func (e MonitorWindowEvaluator) series(spec monitor.Spec, group string, ranges []monitor.TimeRange, byRange [][]monitor.Cell, usual monitor.Usual,
	breached BreachedFn) monitor.Result {
	cells := byRange[0]
	if spec.GroupBy == monitor.GroupByGroup && len(cells) == 0 {
		// The group had no rows in the window; Measure needs the group to
		// check its usual-partition set.
		cells = []monitor.Cell{{Group: group}}
	}
	m := spec.Measure(cells, usual)
	var baseline []float64
	if spec.ChangePoint != nil {
		for i := 1; i < len(ranges); i++ {
			if breached != nil && breached(group, ranges[i].Start) {
				continue
			}
			bc := byRange[i]
			if spec.GroupBy == monitor.GroupByGroup && len(bc) == 0 {
				bc = []monitor.Cell{{Group: group}}
			}
			if v := spec.Measure(bc, usual).Value; v != nil {
				baseline = append(baseline, *v)
			}
		}
	}
	return spec.Evaluate(m, baseline)
}

func (e MonitorWindowEvaluator) evaluateDecisions(ctx context.Context, tenantID string, spec monitor.Spec, window monitor.TimeRange,
	breached BreachedFn, coverage *monitor.DecisionCoverage) (MonitorWindowReport, error) {
	report := MonitorWindowReport{Window: window}
	if coverage == nil || window.Start.Before(coverage.CoverageStart) || window.End.After(coverage.CompleteThrough) {
		report.Unavailable = MonitorUnavailableCoverage
		return report, nil
	}
	ranges := []monitor.TimeRange{window}
	for _, b := range spec.BaselineRanges(window) {
		if !b.Start.Before(coverage.CoverageStart) {
			ranges = append(ranges, b)
		}
	}
	cells, err := e.Source.DecisionCells(ctx, tenantID, ranges)
	if err != nil {
		return report, fmt.Errorf("read decision counts: %w", err)
	}
	groupOf := func(c monitor.Cell) string {
		if spec.GroupBy == monitor.GroupByScenario {
			return c.Scenario
		}
		return ""
	}
	byGroup := map[string][][]monitor.Cell{}
	add := func(g string) {
		if byGroup[g] == nil {
			byGroup[g] = make([][]monitor.Cell, len(ranges))
		}
	}
	if spec.GroupBy == monitor.GroupByNone {
		add("")
	} else if f := spec.Metric.Filter; f != nil && len(f.ScenarioIDs) > 0 {
		for _, id := range f.ScenarioIDs {
			add(id)
		}
	}
	for _, c := range cells {
		c.Cell.Group = groupOf(c.Cell)
		if spec.GroupBy == monitor.GroupByScenario {
			if f := spec.Metric.Filter; f != nil && len(f.ScenarioIDs) > 0 && byGroup[c.Cell.Group] == nil {
				continue
			}
		}
		add(c.Cell.Group)
		byGroup[c.Cell.Group][c.Range] = append(byGroup[c.Cell.Group][c.Range], c.Cell)
	}
	groups := make([]string, 0, len(byGroup))
	for g := range byGroup {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	if len(groups) > spec.MaxGroups {
		groups = groups[:spec.MaxGroups]
		report.Truncated = true
	}
	for _, g := range groups {
		report.Series = append(report.Series, MonitorSeries{Group: g, Result: e.series(spec, g, ranges, byGroup[g], nil, breached)})
	}
	report.GroupsEvaluated = len(groups)
	return report, nil
}
