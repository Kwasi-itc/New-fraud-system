package ruleperf

import (
	"testing"
	"time"
)

func TestParseWindowDaysCaps(t *testing.T) {
	for raw, want := range map[string]int{"": DefaultWindowDays, "7": 7, " 30 ": 30, "90": 90, "1": 1} {
		if got, err := ParseWindowDays(raw); err != nil || got != want {
			t.Fatalf("ParseWindowDays(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "-7", "91", "365", "7d", "x", "1.5"} {
		if _, err := ParseWindowDays(raw); err == nil {
			t.Fatalf("ParseWindowDays(%q) accepted", raw)
		}
	}
}

func TestPrecisionNeedsMinimumResolvedSample(t *testing.T) {
	var c CaseOutcomes
	if p, s := c.Precision(); p != nil || s != PrecisionNoResolvedCases {
		t.Fatalf("empty: %v %s", p, s)
	}
	c.AddCases("closed", OutcomeConfirmedRisk, 14, 20)
	c.AddCases("closed", OutcomeFalsePositive, 5, 5)
	c.AddCases("closed", OutcomeValuableAlert, 7, 7)
	c.AddCases("closed", "unset", 1, 1)
	c.AddCases("open", "", 3, 4)
	if p, s := c.Precision(); p != nil || s != PrecisionInsufficientSample || c.Resolved() != 19 {
		t.Fatalf("19 resolved: %v %s", p, s)
	}
	c.AddCases("closed", OutcomeConfirmedRisk, 1, 1)
	p, s := c.Precision()
	if s != PrecisionOK || p == nil || *p != 0.75 {
		t.Fatalf("20 resolved: %v %s", p, s)
	}
	if c.Cases != 31 || c.Open != 3 || c.Closed() != 28 || c.ClosedWithoutOutcome != 1 || c.DecisionsInCases != 38 {
		t.Fatalf("counts %+v", c)
	}
}

func TestNewWindowBoundsByWatermarkAndCoverage(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 34, 0, 0, time.UTC)
	w := NewWindow(7, now, nil, nil)
	if !w.To.Equal(w.From) || w.Complete() {
		t.Fatalf("no rollup: %+v", w)
	}
	covered := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	rolled := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	w = NewWindow(7, now, &covered, &rolled)
	if !w.From.Equal(time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)) || !w.To.Equal(rolled) || w.Complete() || !w.ReadFrom().Equal(covered) {
		t.Fatalf("partial coverage: %+v", w)
	}
	w = NewWindow(2, now, &covered, &rolled)
	if !w.Complete() || !w.ReadFrom().Equal(w.From) {
		t.Fatalf("full coverage: %+v", w)
	}
}

func TestScoreBand(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cases := map[string]*float64{"no_score": nil, "0_49": f(49.99), "50_69": f(50), "70_89": f(89.9), "90_100": f(90)}
	for want, score := range cases {
		if got := ScoreBand(score); got != want {
			t.Fatalf("ScoreBand(%v) = %s, want %s", score, got, want)
		}
	}
}
