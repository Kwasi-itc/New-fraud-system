package monitor

import (
	"math"
	"sort"
	"time"
)

// TimeRange is a half-open UTC interval [Start, End).
type TimeRange struct {
	Start time.Time
	End   time.Time
}

// Rollup bucket resolutions (seconds), mirroring ingestion.
const (
	Resolution15m int32 = 900
	Resolution1h  int32 = 3600
	Resolution1d  int32 = 86400
)

// Bucket retention per resolution, mirroring ingestion (15m: 14 days, 1h:
// 90 days, 1d: 3 years). A window older than its resolution's retention can
// no longer be evaluated; a baseline point older than it is missing.
func RetentionFor(resolution int32) time.Duration {
	switch resolution {
	case Resolution15m:
		return 14 * 24 * time.Hour
	case Resolution1h:
		return 90 * 24 * time.Hour
	default:
		return 3 * 365 * 24 * time.Hour
	}
}

// PopulationAvailable reports whether the spec's population is complete for
// the buckets of r. It always is, except when an all_activity spec reads a
// definition whose all-activity totals are complete only for buckets
// starting at or after allActivityFrom
// (core_ingestion.rollup_definitions_v1.all_activity_from; nil: every
// bucket): a range starting earlier would read incomplete totals, which must
// be treated as missing, never as zero.
func (s Spec) PopulationAvailable(r TimeRange, allActivityFrom *time.Time) bool {
	return s.Population() != PopulationAllActivity || allActivityFrom == nil || !r.Start.Before(*allActivityFrom)
}

// Step is the schedule step.
func (w Window) Step() time.Duration { return time.Duration(w.StepMinutes) * time.Minute }

// Length is the window length.
func (w Window) Length() time.Duration { return time.Duration(w.Minutes) * time.Minute }

// Settle is the settle delay.
func (w Window) Settle() time.Duration { return time.Duration(w.SettleSeconds) * time.Second }

// AlignEnd floors t to the step grid (multiples of the step since the Unix
// epoch, UTC).
func (w Window) AlignEnd(t time.Time) time.Time {
	step := w.Step()
	return time.Unix(0, (t.UTC().UnixNano()/int64(step))*int64(step)).UTC()
}

// Bounds returns the window ending at end.
func (s Spec) Bounds(end time.Time) TimeRange {
	return TimeRange{Start: end.Add(-s.Window.Length()), End: end}
}

// Resolution is the rollup bucket resolution the window reads: hourly when
// the window and step are whole hours, else 15 minutes.
func (s Spec) Resolution() int32 {
	if s.Window.Minutes%60 == 0 && s.Window.StepMinutes%60 == 0 {
		return Resolution1h
	}
	return Resolution15m
}

// BaselineRanges returns the change-point baseline windows (the same hour of
// the week in each of the previous BaselineWeeks weeks), most recent first.
func (s Spec) BaselineRanges(window TimeRange) []TimeRange {
	if s.ChangePoint == nil {
		return nil
	}
	out := make([]TimeRange, 0, s.ChangePoint.BaselineWeeks)
	for k := 1; k <= s.ChangePoint.BaselineWeeks; k++ {
		shift := time.Duration(k) * Week
		out = append(out, TimeRange{Start: window.Start.Add(-shift), End: window.End.Add(-shift)})
	}
	return out
}

// UnusualBaselineRange returns the whole days before the window's day that
// define the usual partitions, or false when the filter is not used.
func (s Spec) UnusualBaselineRange(window TimeRange) (TimeRange, bool) {
	u := s.unusual()
	if u == nil {
		return TimeRange{}, false
	}
	day := window.Start.UTC().Truncate(24 * time.Hour)
	return TimeRange{Start: day.AddDate(0, 0, -u.LookbackDays), End: day}, true
}

func (s Spec) unusual() *UnusualPartitions {
	if f := s.Metric.Filter; f != nil && f.Partitions != nil {
		return f.Partitions.Unusual
	}
	return nil
}

// Suppressed reports whether the window overlaps a suppression window.
func (s Spec) Suppressed(window TimeRange) bool {
	if len(s.Suppression) == 0 {
		return false
	}
	for t := window.Start.UTC(); t.Before(window.End); t = t.Add(BucketMinutes * time.Minute) {
		minute := t.Hour()*60 + t.Minute()
		for _, w := range s.Suppression {
			start, _ := parseClock(w.Start)
			end, _ := parseClock(w.End)
			for _, d := range w.Days {
				day := weekdays[d]
				if start < end {
					if t.Weekday() == day && minute >= start && minute < end {
						return true
					}
					continue
				}
				// Wraps past midnight: [start, 24:00) on day, [00:00, end) on the next day.
				if (t.Weekday() == day && minute >= start) || (t.Weekday() == (day+1)%7 && minute < end) {
					return true
				}
			}
		}
	}
	return false
}

// Cell is one source row aggregated over a time range: a rollup bucket group
// and partition, or a decision-count scenario and outcome (Partition holds
// the outcome).
type Cell struct {
	Group      string
	Partition  string
	Scenario   string
	Rows       int64
	ValueCount int64
	ValueSum   float64
}

// Usual maps a group to its usual partition values. A group without an
// entry had too little history to define them.
type Usual map[string]map[string]bool

// UsualSet derives a group's usual partitions from its baseline cells.
func (u UnusualPartitions) UsualSet(baseline []Cell) (map[string]bool, bool) {
	var total int64
	per := map[string]int64{}
	for _, c := range baseline {
		total += c.Rows
		per[c.Partition] += c.Rows
	}
	if total < u.MinBaselineRows || total <= 0 {
		return nil, false
	}
	usual := map[string]bool{}
	for p, n := range per {
		if float64(n)/float64(total) > u.MaxShare {
			usual[p] = true
		}
	}
	return usual, true
}

// Measure is the metric value of one series in one window.
type Measure struct {
	Value       *float64
	Numerator   float64
	Denominator *float64
	Reason      string
}

// Null reasons.
const (
	ReasonNoValues                      = "no_values"
	ReasonBelowMinDenominator           = "below_min_denominator"
	ReasonInsufficientPartitionBaseline = "insufficient_partition_baseline"
	ReasonInsufficientBaseline          = "insufficient_baseline"
)

// CountLike reports whether the aggregate is a count (Poisson-like noise).
func (s Spec) CountLike() bool {
	switch s.Metric.Aggregate {
	case AggregateCount, AggregateDistinctPartitions, AggregateDistinctGroups:
		return true
	}
	return false
}

// matches reports whether c passes f. usable is false when the filter needs
// a usual-partition set the group does not have.
func (s Spec) matches(f *Filter, c Cell, usual Usual) (match, usable bool) {
	if f == nil {
		return true, true
	}
	if p := f.Partitions; p != nil {
		switch {
		case p.In != nil:
			return contains(p.In, c.Partition), true
		case p.NotIn != nil:
			return !contains(p.NotIn, c.Partition), true
		case p.Unusual != nil:
			set, ok := usual[c.Group]
			if !ok {
				return false, false
			}
			return !set[c.Partition], true
		}
	}
	if len(f.ScenarioIDs) > 0 && !contains(f.ScenarioIDs, c.Scenario) {
		return false, true
	}
	if len(f.Outcomes) > 0 && !contains(f.Outcomes, c.Partition) {
		return false, true
	}
	return true, true
}

// Measure computes the metric over the cells of one series and window. For
// a per-group series the cells belong to that group; for a tenant-wide
// series they hold every group (a group without a usual-partition set is
// then left out entirely).
func (s Spec) Measure(cells []Cell, usual Usual) Measure {
	m := s.Metric
	needsUsual := s.unusual() != nil
	if needsUsual && s.GroupBy == GroupByGroup && len(cells) > 0 {
		if _, ok := usual[cells[0].Group]; !ok {
			return Measure{Reason: ReasonInsufficientPartitionBaseline}
		}
	}
	var rows, valueCount int64
	var sum float64
	partitions := map[string]bool{}
	groups := map[string]int64{}
	var denRows int64
	var denSum float64
	for _, c := range cells {
		if needsUsual {
			if _, ok := usual[c.Group]; !ok {
				continue
			}
		}
		if ok, _ := s.matches(m.Filter, c, usual); ok {
			rows += c.Rows
			valueCount += c.ValueCount
			sum += c.ValueSum
			if c.Rows > 0 {
				partitions[c.Partition] = true
			}
			groups[c.Group] += c.Rows
		}
		if m.Ratio != nil {
			if ok, _ := s.matches(&m.Ratio.Denominator, c, usual); ok {
				denRows += c.Rows
				denSum += c.ValueSum
			}
		}
	}
	var num float64
	switch m.Aggregate {
	case AggregateCount:
		num = float64(rows)
	case AggregateSum:
		num = sum
	case AggregateMean:
		if valueCount == 0 {
			return Measure{Reason: ReasonNoValues}
		}
		v := sum / float64(valueCount)
		return Measure{Value: &v, Numerator: v}
	case AggregateDistinctPartitions:
		num = float64(len(partitions))
	case AggregateDistinctGroups:
		n := 0
		for _, count := range groups {
			if count >= m.MinGroupCount {
				n++
			}
		}
		num = float64(n)
	}
	if m.Ratio == nil {
		v := num
		return Measure{Value: &v, Numerator: num}
	}
	den := float64(denRows)
	if m.Aggregate == AggregateSum {
		den = denSum
	}
	if den <= 0 || den < m.Ratio.MinDenominator {
		return Measure{Numerator: num, Denominator: &den, Reason: ReasonBelowMinDenominator}
	}
	v := num / den
	return Measure{Value: &v, Numerator: num, Denominator: &den}
}

// Result is the test outcome for one series and window.
type Result struct {
	Evaluable      bool
	Reason         string
	Value          *float64
	Expected       *float64
	Statistic      *float64
	Threshold      *float64
	Breached       bool
	BaselinePoints int
	Numerator      float64
	Denominator    *float64
}

// Evaluate applies the monitor's test. baseline holds the metric values of
// the usable baseline windows (change point only): windows inside the
// source's coverage that did not breach.
func (s Spec) Evaluate(m Measure, baseline []float64) Result {
	r := Result{Value: m.Value, Numerator: m.Numerator, Denominator: m.Denominator, Reason: m.Reason}
	if m.Value == nil {
		return r
	}
	v := *m.Value
	if t := s.Threshold; t != nil {
		r.Evaluable = true
		th := t.Value
		r.Threshold = &th
		switch t.Operator {
		case ">":
			r.Breached = v > th
		case ">=":
			r.Breached = v >= th
		case "<":
			r.Breached = v < th
		case "<=":
			r.Breached = v <= th
		}
		return r
	}
	c := s.ChangePoint
	r.BaselinePoints = len(baseline)
	if len(baseline) < c.MinBaselinePoints {
		r.Reason = ReasonInsufficientBaseline
		return r
	}
	r.Evaluable = true
	median := Median(baseline)
	deviations := make([]float64, len(baseline))
	for i, b := range baseline {
		deviations[i] = math.Abs(b - median)
	}
	scale := 1.4826 * Median(deviations)
	floor := c.ScaleFloorFraction * math.Abs(median)
	if s.CountLike() {
		// Poisson floor: sparse counts have MAD 0 for long stretches.
		floor = math.Sqrt(math.Max(median, 1))
	}
	scale = math.Max(scale, math.Max(floor, 1e-9))
	z := (v - median) / scale
	r.Expected = &median
	r.Statistic = &z
	up := z >= c.ZThreshold && v >= c.MinObserved && v-median >= c.MinAbsChange
	down := z <= -c.ZThreshold && median >= c.MinObserved && median-v >= c.MinAbsChange
	var th float64
	switch c.Direction {
	case DirectionUp:
		r.Breached = up
		th = median + c.ZThreshold*scale
	case DirectionDown:
		r.Breached = down
		th = median - c.ZThreshold*scale
	default:
		r.Breached = up || down
		th = median + c.ZThreshold*scale
		if v < median {
			th = median - c.ZThreshold*scale
		}
	}
	r.Threshold = &th
	return r
}

// Median returns the median of values (0 for none). values is not modified.
func Median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// Signal actions for one series and window.
const (
	ActionNone    = "none"    // nothing changes for an open signal
	ActionOpen    = "open"    // a new detection signal opens
	ActionUpdate  = "update"  // the open signal breached again
	ActionNormal  = "normal"  // the open signal was normal this window
	ActionResolve = "resolve" // the open signal resolves
)

// OpenSignal is the state of a series' open detection signal.
type OpenSignal struct {
	NormalStreak int
	// LastDeliveredWindowEnd is the end of the window whose open or update
	// was last delivered (the cool-down clock; window time, not wall time,
	// so a replay behaves like the live engine).
	LastDeliveredWindowEnd *time.Time
}

// Step is the state change for one series and window.
type Step struct {
	Action       string
	Deliver      bool
	Streak       int
	NormalStreak int
	// Observe: record the window as an observation (every breach, and every
	// evaluated window while a signal is open).
	Observe bool
}

// Advance applies one window's result to a series' breach streak and open
// signal. A window that could not be evaluated changes nothing.
func (s Spec) Advance(r Result, streak int, open *OpenSignal, windowEnd time.Time) Step {
	if !r.Evaluable {
		st := Step{Action: ActionNone, Streak: streak}
		if open != nil {
			st.NormalStreak = open.NormalStreak
		}
		return st
	}
	if r.Breached {
		st := Step{Streak: streak + 1, Observe: true}
		if open != nil {
			st.Action = ActionUpdate
			cooldown := time.Duration(s.Confirmation.UpdateCooldownMinutes) * time.Minute
			st.Deliver = open.LastDeliveredWindowEnd == nil || !windowEnd.Before(open.LastDeliveredWindowEnd.Add(cooldown))
			return st
		}
		if st.Streak >= s.Confirmation.ConsecutiveWindows {
			st.Action = ActionOpen
			st.Deliver = true
			return st
		}
		st.Action = ActionNone
		return st
	}
	if open == nil {
		return Step{Action: ActionNone}
	}
	normal := open.NormalStreak + 1
	if normal >= s.Confirmation.ResolveAfterWindows {
		return Step{Action: ActionResolve, Deliver: true, NormalStreak: normal, Observe: true}
	}
	return Step{Action: ActionNormal, NormalStreak: normal, Observe: true}
}

func contains(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}
