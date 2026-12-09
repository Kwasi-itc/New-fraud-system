// Package ruleperf defines rule performance from case outcomes: per-rule
// execution counts over a window, the case outcomes of the decisions a rule
// hit, and precision among resolved cases (README "Rule performance").
//
// Counting rule (attribution). A decision can hit several rules and a case can
// hold several decisions. For one rule and one window:
//
//   - executions, hits and hit decision outcomes count rule executions of the
//     decisions created in the window (hourly rollups);
//   - decisions_in_cases counts the window's decisions on which the rule hit
//     that are currently linked to a case;
//   - cases counts distinct current cases among those decisions, and each such
//     case contributes its current status/outcome exactly once to every rule
//     that hit at least one of its decisions in the window. A case is never
//     split between rules and never counted twice for one rule.
//
// Precision = confirmed_risk / (confirmed_risk + false_positive) over those
// cases. valuable_alert and closures without an outcome are reported but are
// not in the denominator. Precision is withheld (nil) below
// MinResolvedForPrecision resolved cases; the counts are always returned.
package ruleperf

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultWindowDays is the window used when the request names none.
	DefaultWindowDays = 30
	// MaxWindowDays caps the window. Rollups are kept RetentionDays (>= this).
	MaxWindowDays = 90
	// MinResolvedForPrecision is the smallest number of resolved cases
	// (confirmed_risk + false_positive) for which a precision is computed.
	// Below it a percentage would swing by 5+ points per case; the API then
	// returns the counts and precision_status "insufficient_sample".
	MinResolvedForPrecision = 20
)

// Case outcome values (case-manager cases.outcome, TRAINING_STATE_CONTRACT.md).
const (
	OutcomeConfirmedRisk = "confirmed_risk"
	OutcomeFalsePositive = "false_positive"
	OutcomeValuableAlert = "valuable_alert"
)

// Precision status values.
const (
	PrecisionOK                 = "ok"
	PrecisionInsufficientSample = "insufficient_sample"
	PrecisionNoResolvedCases    = "no_resolved_cases"
)

// Score bands of anomaly_score, in display order. They match the SQL function
// core.rule_performance_score_band (migration 000059).
var ScoreBands = []string{"90_100", "70_89", "50_69", "0_49", "no_score"}

// ParseWindowDays validates the window_days query value ("" means default).
func ParseWindowDays(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultWindowDays, nil
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days < 1 || days > MaxWindowDays {
		return 0, fmt.Errorf("window_days must be an integer from 1 to %d", MaxWindowDays)
	}
	return days, nil
}

// Window is the period a performance read covers. Decisions created in
// [From, To) are counted; To is the rollup watermark (never later than the
// request time), so execution counts and case outcomes cover the same
// decisions.
type Window struct {
	Days int
	// From is the start of the requested window, truncated to the hour.
	From time.Time
	// To is the exclusive end actually covered (rollup watermark).
	To time.Time
	// RequestedAt is when the read was made.
	RequestedAt time.Time
	// CoveredFrom is the first hour the tenant's rollup covers (nil when the
	// rollup has not run for the tenant yet).
	CoveredFrom *time.Time
}

// ReadFrom is the start actually read: the later of From and the rollup's
// coverage start, so execution counts and case outcomes cover the same
// decisions.
func (w Window) ReadFrom() time.Time {
	if w.CoveredFrom != nil && w.CoveredFrom.After(w.From) {
		return *w.CoveredFrom
	}
	return w.From
}

// Complete reports whether the rollup covers the whole requested window.
func (w Window) Complete() bool {
	return w.CoveredFrom != nil && !w.CoveredFrom.After(w.From) && w.To.After(w.From)
}

// NewWindow derives the window from the request time and the tenant's rollup
// state (coveredFrom/rolledUpTo nil when the rollup has not run yet).
func NewWindow(days int, now time.Time, coveredFrom, rolledUpTo *time.Time) Window {
	now = now.UTC()
	from := now.Add(-time.Duration(days) * 24 * time.Hour).Truncate(time.Hour)
	w := Window{Days: days, From: from, To: from, RequestedAt: now}
	if coveredFrom != nil && rolledUpTo != nil {
		c := coveredFrom.UTC()
		w.CoveredFrom = &c
		to := rolledUpTo.UTC()
		if to.After(now) {
			to = now
		}
		if to.After(from) {
			w.To = to
		}
	}
	return w
}

// ExecutionCounts are a rule's (or an alias band's) execution totals.
type ExecutionCounts struct {
	Executions int64
	Hits       int64
	Skipped    int64
	Snoozed    int64
	// Outcomes of the decisions on which the rule hit (for anomaly bands: of
	// every decision in the band).
	Approve        int64
	Review         int64
	BlockAndReview int64
	Decline        int64
}

// Add accumulates another row.
func (c *ExecutionCounts) Add(o ExecutionCounts) {
	c.Executions += o.Executions
	c.Hits += o.Hits
	c.Skipped += o.Skipped
	c.Snoozed += o.Snoozed
	c.Approve += o.Approve
	c.Review += o.Review
	c.BlockAndReview += o.BlockAndReview
	c.Decline += o.Decline
}

// CaseOutcomes are the case outcomes attributed to one rule (or band) under
// the counting rule above.
type CaseOutcomes struct {
	DecisionsInCases int64
	Cases            int64
	Open             int64
	ConfirmedRisk    int64
	FalsePositive    int64
	ValuableAlert    int64
	// ClosedWithoutOutcome counts closed cases whose outcome is unset or a
	// value this service does not know.
	ClosedWithoutOutcome int64
}

// AddCases attributes cases sharing one current state. decisions is the number
// of the window's case-linked decisions behind them that count for this key.
func (c *CaseOutcomes) AddCases(status, outcome string, cases, decisions int64) {
	c.Cases += cases
	c.DecisionsInCases += decisions
	switch {
	case status == "open":
		c.Open += cases
	case outcome == OutcomeConfirmedRisk:
		c.ConfirmedRisk += cases
	case outcome == OutcomeFalsePositive:
		c.FalsePositive += cases
	case outcome == OutcomeValuableAlert:
		c.ValuableAlert += cases
	default:
		c.ClosedWithoutOutcome += cases
	}
}

// Closed is the number of attributed cases that are closed.
func (c CaseOutcomes) Closed() int64 { return c.Cases - c.Open }

// Resolved is the precision denominator: confirmed_risk + false_positive.
func (c CaseOutcomes) Resolved() int64 { return c.ConfirmedRisk + c.FalsePositive }

// Precision returns confirmed_risk / resolved when the sample is large enough,
// with the status explaining a nil value.
func (c CaseOutcomes) Precision() (*float64, string) {
	resolved := c.Resolved()
	switch {
	case resolved == 0:
		return nil, PrecisionNoResolvedCases
	case resolved < MinResolvedForPrecision:
		return nil, PrecisionInsufficientSample
	}
	p := float64(c.ConfirmedRisk) / float64(resolved)
	return &p, PrecisionOK
}

// ScoreBand bands an anomaly score like core.rule_performance_score_band.
func ScoreBand(score *float64) string {
	switch {
	case score == nil:
		return "no_score"
	case *score < 50:
		return "0_49"
	case *score < 70:
		return "50_69"
	case *score < 90:
		return "70_89"
	default:
		return "90_100"
	}
}

// RuleCounts is one rule's execution totals over a window.
type RuleCounts struct {
	RuleID string
	ExecutionCounts
}

// AnomalyCounts is one alias band's decision totals over a window
// (ExecutionCounts.Executions is the number of decisions in the band).
type AnomalyCounts struct {
	Alias string
	Band  string
	ExecutionCounts
}

// CaseOutcomeRow is one aggregated row of the case attribution query: Key is
// a rule id (Kind "rule"), an alias with its Band (Kind "anomaly") or ""
// (Kind "scenario": every case-linked decision of the window).
type CaseOutcomeRow struct {
	Kind      string
	Key       string
	Band      string
	Status    string
	Outcome   string
	Cases     int64
	Decisions int64
}

// AnomalyKey builds the CaseOutcomeRow key of an alias band.
func AnomalyKey(alias, band string) string { return alias + "\x00" + band }

// RuleMeta describes a rule of the scenario.
type RuleMeta struct {
	RuleID           string
	Name             string
	IterationID      string
	IterationVersion int
	StableRuleID     string
	DisplayOrder     int
	// Live is true for rules of the scenario's live iteration.
	Live bool
}

// DailyCounts is one UTC day of a rule's executions.
type DailyCounts struct {
	Day        time.Time
	Executions int64
	Hits       int64
}

// RollupState is a tenant's rollup coverage.
type RollupState struct {
	CoveredFrom time.Time
	RolledUpTo  time.Time
}
