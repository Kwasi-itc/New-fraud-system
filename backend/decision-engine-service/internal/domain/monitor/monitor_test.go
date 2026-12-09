package monitor

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

const testDef = "a1b2c3d4-1111-4111-8111-111111111111"

func thresholdSpec() Spec {
	s := Spec{Kind: KindThreshold, Source: Source{Type: SourceRollup, RollupDefinitionID: testDef, Population: PopulationAllActivity},
		Metric: Metric{Aggregate: AggregateCount}, Window: Window{Minutes: 60, StepMinutes: 60},
		Threshold: &ThresholdTest{Operator: ">=", Value: 10}}
	s.Normalize()
	return s
}

func TestNormalizeFillsDefaultsWithoutOverriding(t *testing.T) {
	s := Spec{Kind: KindChangePoint, Source: Source{Type: SourceRollup, RollupDefinitionID: testDef, Population: PopulationBaselineEligible},
		Metric: Metric{Aggregate: AggregateCount}, ChangePoint: &ChangePointTest{ZThreshold: 6}}
	s.Normalize()
	if s.GroupBy != GroupByGroup || s.Window.Minutes != 60 || s.Window.StepMinutes != 60 || s.Window.SettleSeconds != DefaultSettle ||
		s.ChangePoint.BaselineWeeks != 8 || s.ChangePoint.MinBaselinePoints != 4 || s.ChangePoint.ZThreshold != 6 ||
		s.ChangePoint.Direction != DirectionUp || s.Confirmation.ConsecutiveWindows != 2 || s.Confirmation.ResolveAfterWindows != 3 ||
		s.MaxGroups != DefaultMaxGroups {
		t.Fatalf("normalized = %+v %+v", s, *s.ChangePoint)
	}
	if err := s.Validate(SourceInfo{Found: true}); err != nil {
		t.Fatal(err)
	}
	d := Spec{Kind: KindThreshold, Source: Source{Type: SourceDecisionCounts}, Metric: Metric{Aggregate: AggregateCount},
		Window: Window{Minutes: 15}, Threshold: &ThresholdTest{Operator: ">", Value: 1}}
	d.Normalize()
	if d.GroupBy != GroupByNone || d.Window.StepMinutes != 15 || d.Confirmation.ConsecutiveWindows != 1 {
		t.Fatalf("decision-count defaults = %+v", d)
	}
}

func TestValidateRejects(t *testing.T) {
	partitioned := SourceInfo{Found: true, Partitioned: true, NumericValue: true}
	cases := map[string]func(*Spec){
		"unknown kind":            func(s *Spec) { s.Kind = "sweep" },
		"threshold and cp":        func(s *Spec) { s.ChangePoint = &ChangePointTest{} },
		"uppercase def id":        func(s *Spec) { s.Source.RollupDefinitionID = strings.ToUpper(testDef) },
		"window not on grid":      func(s *Spec) { s.Window.Minutes = 50 },
		"step above window":       func(s *Spec) { s.Window.Minutes, s.Window.StepMinutes = 15, 30 },
		"step not dividing a day": func(s *Spec) { s.Window.Minutes, s.Window.StepMinutes = 105, 105 },
		"settle too long":         func(s *Spec) { s.Window.SettleSeconds = 7200 },
		"bad operator":            func(s *Spec) { s.Threshold.Operator = "==" },
		"nan threshold":           func(s *Spec) { s.Threshold.Value = math.NaN() },
		"distinct groups by group": func(s *Spec) {
			s.Metric.Aggregate, s.Metric.MinGroupCount = AggregateDistinctGroups, 1
		},
		"two partition filters": func(s *Spec) {
			s.Metric.Filter = &Filter{Partitions: &PartitionFilter{In: []string{"a"}, NotIn: []string{"b"}}}
		},
		"unusual in denominator": func(s *Spec) {
			s.Metric.Ratio = &Ratio{Denominator: Filter{Partitions: &PartitionFilter{Unusual: &UnusualPartitions{LookbackDays: 30, MaxShare: 0.05, MinBaselineRows: 1}}}}
		},
		"scenario filter on rollup": func(s *Spec) { s.Metric.Filter = &Filter{ScenarioIDs: []string{testDef}} },
		"ratio on mean":             func(s *Spec) { s.Metric.Aggregate, s.Metric.Ratio = AggregateMean, &Ratio{} },
		"bad suppression day": func(s *Spec) {
			s.Suppression = []WeeklyWindow{{Days: []string{"monday"}, Start: "22:00", End: "02:00"}}
		},
		"suppression off grid": func(s *Spec) { s.Suppression = []WeeklyWindow{{Days: []string{"mon"}, Start: "22:10", End: "02:00"}} },
		"bad inbox":            func(s *Spec) { s.Case = &CaseRouting{InboxID: "inbox"} },
		"unknown placeholder":  func(s *Spec) { s.Case = &CaseRouting{InboxID: testDef, TitleTemplate: "{merchant}"} },
		"group cap":            func(s *Spec) { s.MaxGroups = MaxGroupsLimit + 1 },
		"resolve after":        func(s *Spec) { s.Confirmation.ResolveAfterWindows = 97 },
	}
	for name, mutate := range cases {
		s := thresholdSpec()
		mutate(&s)
		err := s.Validate(partitioned)
		if e, ok := err.(*Error); !ok || e.Code != "invalid_request" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	s := thresholdSpec()
	if err := s.Validate(SourceInfo{}); err == nil {
		t.Error("unknown rollup definition accepted")
	}
	s.Metric.Filter = &Filter{Partitions: &PartitionFilter{In: []string{"a"}}}
	if err := s.Validate(SourceInfo{Found: true}); err == nil {
		t.Error("partition filter on an unpartitioned definition accepted")
	}
	s = thresholdSpec()
	s.Metric.Aggregate = AggregateSum
	if err := s.Validate(SourceInfo{Found: true}); err == nil {
		t.Error("sum over a non-numeric value accepted")
	}
	cp := Spec{Kind: KindChangePoint, Source: Source{Type: SourceRollup, RollupDefinitionID: testDef, Population: PopulationAllActivity},
		Metric: Metric{Aggregate: AggregateCount}, ChangePoint: &ChangePointTest{}, Window: Window{Minutes: 120, StepMinutes: 60}}
	cp.Normalize()
	if e, ok := cp.Validate(SourceInfo{Found: true}).(*Error); !ok || e.Fields[0].Path != "window" {
		t.Errorf("two-hour change-point window: %v", e)
	}
}

func TestMeasure(t *testing.T) {
	s := thresholdSpec()
	s.Metric.Filter = &Filter{Partitions: &PartitionFilter{In: []string{"insufficient_funds"}}}
	s.Metric.Ratio = &Ratio{MinDenominator: 10}
	cells := []Cell{{Group: "m", Partition: "insufficient_funds", Rows: 3}, {Group: "m", Partition: "", Rows: 9}}
	if m := s.Measure(cells, nil); m.Value == nil || *m.Value != 0.25 || *m.Denominator != 12 {
		t.Fatalf("ratio = %+v", m)
	}
	if m := s.Measure(cells[:1], nil); m.Value != nil || m.Reason != ReasonBelowMinDenominator {
		t.Fatalf("small denominator = %+v", m)
	}

	// Unusual partitions: the share of clients outside the group's usual set.
	u := &UnusualPartitions{LookbackDays: 30, MaxShare: 0.05, MinBaselineRows: 50}
	usualSet, ok := u.UsualSet([]Cell{{Partition: "app", Rows: 960}, {Partition: "curl", Rows: 5}})
	if !ok || !usualSet["app"] || usualSet["curl"] {
		t.Fatalf("usual set = %v %v", usualSet, ok)
	}
	if _, ok := u.UsualSet([]Cell{{Partition: "app", Rows: 10}}); ok {
		t.Fatal("usual set from too little history")
	}
	f2 := thresholdSpec()
	f2.Metric.Filter = &Filter{Partitions: &PartitionFilter{Unusual: u}}
	f2.Metric.Ratio = &Ratio{MinDenominator: 20}
	window := []Cell{{Group: "merchant-g", Partition: "app", Rows: 40}, {Group: "merchant-g", Partition: "curl", Rows: 30}}
	if m := f2.Measure(window, Usual{"merchant-g": usualSet}); m.Value == nil || math.Abs(*m.Value-30.0/70) > 1e-12 {
		t.Fatalf("unusual share = %+v", m)
	}
	if m := f2.Measure(window, Usual{}); m.Reason != ReasonInsufficientPartitionBaseline {
		t.Fatalf("no usual set = %+v", m)
	}

	h2 := thresholdSpec()
	h2.GroupBy = GroupByNone
	h2.Metric = Metric{Aggregate: AggregateDistinctGroups, MinGroupCount: 1, Filter: &Filter{Partitions: &PartitionFilter{In: []string{"nsf"}}}}
	all := []Cell{{Group: "a", Partition: "nsf", Rows: 1}, {Group: "b", Partition: "nsf", Rows: 2}, {Group: "c", Partition: "", Rows: 9}}
	if m := h2.Measure(all, nil); *m.Value != 2 {
		t.Fatalf("distinct groups = %v", *m.Value)
	}

	mean := thresholdSpec()
	mean.Metric.Aggregate = AggregateMean
	if m := mean.Measure([]Cell{{Group: "a", ValueCount: 4, ValueSum: 10}}, nil); *m.Value != 2.5 {
		t.Fatalf("mean = %v", *m.Value)
	}
	if m := mean.Measure([]Cell{{Group: "a"}}, nil); m.Value != nil || m.Reason != ReasonNoValues {
		t.Fatalf("mean of nothing = %+v", m)
	}
}

func value(v float64) Measure { return Measure{Value: &v, Numerator: v} }

func TestEvaluateThresholdAndChangePoint(t *testing.T) {
	s := thresholdSpec()
	for _, tc := range []struct {
		op   string
		v    float64
		want bool
	}{{">=", 10, true}, {">", 10, false}, {"<", 9, true}, {"<=", 11, false}} {
		s.Threshold.Operator = tc.op
		if r := s.Evaluate(value(tc.v), nil); !r.Evaluable || r.Breached != tc.want {
			t.Errorf("%s %v: %+v", tc.op, tc.v, r)
		}
	}
	if r := s.Evaluate(Measure{Reason: ReasonNoValues}, nil); r.Evaluable || r.Reason != ReasonNoValues {
		t.Fatalf("null measure = %+v", r)
	}

	cp := Spec{Kind: KindChangePoint, Source: Source{Type: SourceRollup, RollupDefinitionID: testDef}, Metric: Metric{Aggregate: AggregateCount},
		ChangePoint: &ChangePointTest{Direction: DirectionBoth}}
	cp.Normalize()
	if r := cp.Evaluate(value(100), []float64{20, 21, 22}); r.Evaluable || r.Reason != ReasonInsufficientBaseline || r.BaselinePoints != 3 {
		t.Fatalf("short baseline = %+v", r)
	}
	// Constant counts: MAD 0, the Poisson floor sqrt(20) keeps 25 normal.
	flat := []float64{20, 20, 20, 20, 20}
	if r := cp.Evaluate(value(25), flat); r.Breached || *r.Statistic > 2 {
		t.Fatalf("poisson floor = %+v", r)
	}
	if r := cp.Evaluate(value(60), flat); !r.Breached || *r.Expected != 20 {
		t.Fatalf("shift up = %+v", r)
	}
	if r := cp.Evaluate(value(0), flat); !r.Breached || *r.Threshold >= 20 {
		t.Fatalf("drop with direction both = %+v", r)
	}
	cp.ChangePoint.Direction = DirectionUp
	if r := cp.Evaluate(value(0), flat); r.Breached {
		t.Fatal("drop breached an up-only monitor")
	}
	cp.ChangePoint.MinAbsChange = 50
	if r := cp.Evaluate(value(60), flat); r.Breached {
		t.Fatal("min_abs_change ignored")
	}
	// Non-count aggregates use the fractional floor.
	cp.ChangePoint.MinAbsChange = 0
	cp.Metric.Aggregate = AggregateMean
	if r := cp.Evaluate(value(1100), []float64{1000, 1000, 1000, 1000}); r.Breached { // scale 100, z 1
		t.Fatalf("fraction floor = %+v", r)
	}
}

func TestAdvanceConfirmationCooldownAndResolution(t *testing.T) {
	s := thresholdSpec()
	s.Confirmation = Confirmation{ConsecutiveWindows: 2, ResolveAfterWindows: 2, UpdateCooldownMinutes: 120}
	end := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	breach := Result{Evaluable: true, Breached: true}
	normal := Result{Evaluable: true}
	if st := s.Advance(breach, 0, nil, end); st.Action != ActionNone || st.Streak != 1 || !st.Observe {
		t.Fatalf("first breach = %+v", st)
	}
	if st := s.Advance(breach, 1, nil, end); st.Action != ActionOpen || !st.Deliver || st.Streak != 2 {
		t.Fatalf("confirmed = %+v", st)
	}
	if st := s.Advance(normal, 1, nil, end); st.Action != ActionNone || st.Streak != 0 || st.Observe {
		t.Fatalf("streak reset = %+v", st)
	}
	if st := s.Advance(Result{}, 1, nil, end); st.Streak != 1 {
		t.Fatalf("unevaluable window changed the streak: %+v", st)
	}
	delivered := end
	open := &OpenSignal{LastDeliveredWindowEnd: &delivered}
	if st := s.Advance(breach, 2, open, end.Add(time.Hour)); st.Action != ActionUpdate || st.Deliver {
		t.Fatalf("inside cool-down = %+v", st)
	}
	if st := s.Advance(breach, 2, open, end.Add(2*time.Hour)); !st.Deliver {
		t.Fatalf("after cool-down = %+v", st)
	}
	if st := s.Advance(normal, 2, open, end.Add(time.Hour)); st.Action != ActionNormal || st.NormalStreak != 1 {
		t.Fatalf("first normal = %+v", st)
	}
	open.NormalStreak = 1
	if st := s.Advance(normal, 0, open, end.Add(time.Hour)); st.Action != ActionResolve || !st.Deliver {
		t.Fatalf("resolve = %+v", st)
	}
}

func TestSuppressedAlignAndTitle(t *testing.T) {
	s := thresholdSpec()
	s.Window = Window{Minutes: 15, StepMinutes: 15}
	s.Suppression = []WeeklyWindow{{Days: []string{"sat"}, Start: "22:00", End: "02:00"}}
	sat := time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC) // Saturday
	for _, tc := range []struct {
		end  time.Time
		want bool
	}{
		{sat.Add(15 * time.Minute), true},
		{time.Date(2026, 11, 29, 1, 45, 0, 0, time.UTC), true},  // Sunday morning, wrapped
		{time.Date(2026, 11, 29, 2, 15, 0, 0, time.UTC), false}, // after the end
		{time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC), false}, // window 21:45-22:00
		{time.Date(2026, 11, 27, 23, 15, 0, 0, time.UTC), false},
	} {
		if got := s.Suppressed(s.Bounds(tc.end)); got != tc.want {
			t.Errorf("suppressed(%s) = %v", tc.end, got)
		}
	}
	w := Window{Minutes: 60, StepMinutes: 15}
	if got := w.AlignEnd(time.Date(2026, 11, 30, 9, 44, 59, 0, time.UTC)); !got.Equal(time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("align = %s", got)
	}
	if s.Resolution() != Resolution15m || thresholdSpec().Resolution() != Resolution1h {
		t.Fatal("resolution choice")
	}
	start := time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)
	if got := RenderTitle("{severity}: {monitor_name} on {group} from {window_start}", "g8", "acct-01", "critical", start, start.Add(15*time.Minute)); got != "critical: g8 on acct-01 from 2026-11-30T09:30:00Z" {
		t.Fatalf("title = %q", got)
	}
	if got := RenderTitle("", "h2", "", "high", start, start); got != "Monitor h2: all" {
		t.Fatalf("default title = %q", got)
	}
	if err := ValidateTitleTemplate("a\nb"); err == nil {
		t.Fatal("multi-line title accepted")
	}
}

func TestValidateReportsFieldPaths(t *testing.T) {
	cases := []struct {
		mutate func(*Spec)
		path   string
		code   string
	}{
		{func(s *Spec) { s.Window.Minutes = 50 }, "window.minutes", FieldOutOfRange},
		{func(s *Spec) { s.Threshold.Operator = "==" }, "threshold.operator", FieldInvalid},
		{func(s *Spec) { s.Case = &CaseRouting{InboxID: "inbox"} }, "case.inbox_id", FieldMalformed},
		{func(s *Spec) {
			s.Suppression = []WeeklyWindow{{Days: []string{"mon"}, Start: "22:00", End: "02:00"}, {Days: []string{"mon"}, Start: "22:10", End: "02:00"}}
		}, "suppression_windows[1].start", FieldInvalid},
		{func(s *Spec) { s.Metric.Filter = &Filter{Partitions: &PartitionFilter{In: []string{}}} }, "metric.filter.partitions.in", FieldOutOfRange},
	}
	for _, c := range cases {
		s := thresholdSpec()
		c.mutate(&s)
		err := s.Validate(SourceInfo{Found: true, Partitioned: true})
		e, ok := err.(*Error)
		if !ok || len(e.Fields) != 1 || e.Fields[0].Path != c.path || e.Fields[0].Code != c.code || e.Fields[0].Message != e.Message {
			t.Errorf("%s: err = %#v", c.path, err)
		}
		// The service passes "spec" (no trailing dot).
		for _, prefix := range []string{"spec.", "spec"} {
			prefixed, _ := WithPathPrefix(err, prefix).(*Error)
			if prefixed == nil || prefixed.Fields[0].Path != "spec."+c.path || e.Fields[0].Path != c.path {
				t.Errorf("%s: prefixed with %q = %#v", c.path, prefix, prefixed)
			}
		}
	}
}

// An explicit settle_seconds of 0 is rejected (it used to be replaced by the
// default silently); an omitted one takes the default.
func TestSettleSecondsZeroRejectedOmittedDefaulted(t *testing.T) {
	decode := func(window string) Spec {
		var s Spec
		raw := `{"kind":"threshold","source":{"type":"rollup","rollup_definition_id":"` + testDef + `","population":"all_activity"},"metric":{"aggregate":"count"},` +
			`"window":` + window + `,"threshold":{"operator":">=","value":1}}`
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		s.Normalize()
		return s
	}
	omitted := decode(`{"minutes":15}`)
	if omitted.Window.SettleSeconds != DefaultSettle || omitted.Validate(SourceInfo{Found: true}) != nil {
		t.Fatalf("omitted settle = %d", omitted.Window.SettleSeconds)
	}
	for _, v := range []string{"0", "59", "3601"} {
		s := decode(`{"minutes":15,"settle_seconds":` + v + `}`)
		e, ok := s.Validate(SourceInfo{Found: true}).(*Error)
		if !ok || e.Fields[0].Path != "window.settle_seconds" || e.Fields[0].Code != FieldOutOfRange {
			t.Fatalf("settle %s: %v (normalized %d)", v, e, s.Window.SettleSeconds)
		}
	}
	if s := decode(`{"minutes":15,"settle_seconds":60}`); s.Validate(SourceInfo{Found: true}) != nil || s.Window.SettleSeconds != 60 {
		t.Fatal("settle 60 rejected")
	}
	var w Window
	if err := json.Unmarshal([]byte(`{"minutes":15,"extra":1}`), &w); err == nil {
		t.Fatal("unknown window field accepted")
	}
	// The stored form round-trips.
	raw, _ := json.Marshal(omitted)
	var back Spec
	if err := json.Unmarshal(raw, &back); err != nil || back.Window.SettleSeconds != DefaultSettle || back.Validate(SourceInfo{Found: true}) != nil {
		t.Fatalf("round trip: %v %+v", err, back.Window)
	}
}

// Population: rollup only, explicit after the service default, stored
// explicitly; a stored spec without it reads as baseline_eligible.
func TestPopulationDefaultsValidationAndAvailability(t *testing.T) {
	s := thresholdSpec()
	s.Source.Population = ""
	if e, ok := s.Validate(SourceInfo{Found: true}).(*Error); !ok || e.Fields[0].Path != "source.population" || e.Fields[0].Code != FieldRequired {
		t.Fatalf("omitted population without a default: %v", e)
	}
	s.DefaultPopulation(PopulationAllActivity)
	if s.Source.Population != PopulationAllActivity || s.Validate(SourceInfo{Found: true}) != nil {
		t.Fatalf("defaulted population = %q", s.Source.Population)
	}
	s.DefaultPopulation(PopulationBaselineEligible) // never overrides
	if s.Source.Population != PopulationAllActivity {
		t.Fatalf("default overrode an explicit population: %q", s.Source.Population)
	}
	s.Source.Population = "everything"
	if e, ok := s.Validate(SourceInfo{Found: true}).(*Error); !ok || e.Fields[0].Path != "source.population" || e.Fields[0].Code != FieldInvalid {
		t.Fatalf("unknown population: %v", e)
	}

	d := Spec{Kind: KindThreshold, Source: Source{Type: SourceDecisionCounts}, Metric: Metric{Aggregate: AggregateCount},
		Window: Window{Minutes: 15}, Threshold: &ThresholdTest{Operator: ">", Value: 1}}
	d.Normalize()
	d.DefaultPopulation(PopulationAllActivity)
	if d.Source.Population != "" || d.Population() != "" || d.Validate(SourceInfo{}) != nil {
		t.Fatalf("decision counts got a population: %+v", d.Source)
	}
	d.Source.Population = PopulationAllActivity
	if e, ok := d.Validate(SourceInfo{}).(*Error); !ok || e.Fields[0].Path != "source.population" || e.Fields[0].Code != FieldNotAllowed {
		t.Fatalf("population on decision counts: %v", e)
	}

	// Stored forms: explicit values round-trip; a pre-000052 spec without
	// the key reads as baseline_eligible.
	raw, _ := json.Marshal(thresholdSpec())
	if !strings.Contains(string(raw), `"population":"all_activity"`) {
		t.Fatalf("stored spec = %s", raw)
	}
	var legacy Spec
	if err := json.Unmarshal([]byte(`{"kind":"threshold","source":{"type":"rollup","rollup_definition_id":"`+testDef+`"}}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Population() != PopulationBaselineEligible {
		t.Fatalf("legacy population = %q", legacy.Population())
	}

	// Availability: only all_activity is bounded by the marker.
	marker := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	before := TimeRange{Start: marker.Add(-15 * time.Minute), End: marker.Add(45 * time.Minute)}
	at := TimeRange{Start: marker, End: marker.Add(time.Hour)}
	all := thresholdSpec()
	if all.PopulationAvailable(before, &marker) || !all.PopulationAvailable(at, &marker) || !all.PopulationAvailable(before, nil) {
		t.Fatal("all_activity availability")
	}
	base := thresholdSpec()
	base.Source.Population = PopulationBaselineEligible
	if !base.PopulationAvailable(before, &marker) {
		t.Fatal("baseline_eligible bounded by the all-activity marker")
	}
}
