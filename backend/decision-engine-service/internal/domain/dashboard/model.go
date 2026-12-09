// Package dashboard holds the live dashboard's decision activity model
// (README "Live dashboard"): fixed windows with a fixed number of buckets,
// read from the per-minute rollup of migration 000058.
package dashboard

import (
	"fmt"
	"time"
)

// Window is one of the fixed recent windows the dashboard offers.
type Window struct {
	// Name is the query value: 15m, 1h or 24h.
	Name string
	// Bucket is the bucket width; every bucket starts on a multiple of it
	// since the Unix epoch (UTC).
	Bucket time.Duration
	// Buckets is the fixed number of buckets in the window.
	Buckets int
}

// Windows lists the supported windows. Bucket widths are multiples of the
// rollup's one-minute resolution.
var Windows = []Window{
	{Name: "15m", Bucket: time.Minute, Buckets: 15},
	{Name: "1h", Bucket: 2 * time.Minute, Buckets: 30},
	{Name: "24h", Bucket: 30 * time.Minute, Buckets: 48},
}

// ParseWindow returns the window named by the query value (empty: 1h).
func ParseWindow(name string) (Window, error) {
	if name == "" {
		name = "1h"
	}
	for _, w := range Windows {
		if w.Name == name {
			return w, nil
		}
	}
	return Window{}, fmt.Errorf("window must be one of 15m, 1h or 24h")
}

// Range returns the window's bounds at now: the window ends at the end of the
// bucket containing now (that last bucket is still in progress) and covers
// Buckets buckets.
func (w Window) Range(now time.Time) (start, end time.Time) {
	end = now.UTC().Truncate(w.Bucket).Add(w.Bucket)
	return end.Add(-time.Duration(w.Buckets) * w.Bucket), end
}

// Outcomes are the decision outcomes, in display order.
var Outcomes = []string{"approve", "review", "block_and_review", "decline"}

// OutcomeCounts counts decisions by outcome. Total includes every outcome.
type OutcomeCounts struct {
	Approve        int64 `json:"approve"`
	Review         int64 `json:"review"`
	BlockAndReview int64 `json:"block_and_review"`
	Decline        int64 `json:"decline"`
	Total          int64 `json:"total"`
}

// Add counts n decisions of outcome. An outcome outside Outcomes counts only
// toward Total.
func (c *OutcomeCounts) Add(outcome string, n int64) {
	switch outcome {
	case "approve":
		c.Approve += n
	case "review":
		c.Review += n
	case "block_and_review":
		c.BlockAndReview += n
	case "decline":
		c.Decline += n
	}
	c.Total += n
}

// Bucket is one bucket of the decision timeline.
type Bucket struct {
	Start time.Time `json:"start"`
	OutcomeCounts
}

// RuleHits is one entry of the top triggered rules.
type RuleHits struct {
	ScenarioID   string `json:"scenario_id"`
	ScenarioName string `json:"scenario_name"`
	// RuleKey is the rule's stable_rule_id (shared by its versions) or,
	// when it has none, its id.
	RuleKey  string `json:"rule_key"`
	RuleName string `json:"rule_name"`
	Hits     int64  `json:"hits"`
}

// AnomalyBin is one fixed anomaly-score bin: [From, To), with 100 in the last
// bin.
type AnomalyBin struct {
	From      int   `json:"from"`
	To        int   `json:"to"`
	Decisions int64 `json:"decisions"`
}

// AnomalyBinCount and AnomalyBinWidth define the fixed bins over 0-100.
const (
	AnomalyBinCount = 10
	AnomalyBinWidth = 10
)

// TopRulesLimit bounds the top triggered rules.
const TopRulesLimit = 10

// Retention is how long per-minute counts are kept. It exceeds the longest
// window plus one bucket.
const Retention = 48 * time.Hour

// AnomalyDistribution is the window's anomaly-score distribution. Decisions
// with several anomaly scores count once, by their highest score; decisions
// without a score are counted in OutcomeCounts only.
type AnomalyDistribution struct {
	Bins              []AnomalyBin `json:"bins"`
	ScoredDecisions   int64        `json:"scored_decisions"`
	UnscoredDecisions int64        `json:"unscored_decisions"`
}

// Activity is the dashboard's decision activity for one window.
type Activity struct {
	Window        string              `json:"window"`
	BucketSeconds int                 `json:"bucket_seconds"`
	WindowStart   time.Time           `json:"window_start"`
	WindowEnd     time.Time           `json:"window_end"`
	AsOf          time.Time           `json:"as_of"`
	Buckets       []Bucket            `json:"buckets"`
	Totals        OutcomeCounts       `json:"totals"`
	TopRules      []RuleHits          `json:"top_rules"`
	TopRulesLimit int                 `json:"top_rules_limit"`
	Anomaly       AnomalyDistribution `json:"anomaly_scores"`
	// LastDecisionAt is the tenant's most recent decision (any time; null
	// when it has none), read directly from core.decisions.
	LastDecisionAt *time.Time `json:"last_decision_at"`
	// CoverageFrom is where the rollup's counts start: decisions created
	// earlier are not counted.
	CoverageFrom time.Time `json:"coverage_from"`
	// DrainedThrough: every decision committed before it is counted (null:
	// the rollup job has not run yet).
	DrainedThrough *time.Time `json:"drained_through"`
	// LatencyRecorded is false: decision latency is not recorded per
	// decision or per tenant.
	LatencyRecorded bool `json:"latency_recorded"`
}

// Snapshot is what the store reads for one window.
type Snapshot struct {
	// Buckets are decision counts by bucket start and outcome.
	Buckets        map[time.Time]map[string]int64
	AnomalyBins    [AnomalyBinCount]int64
	TopRules       []RuleHits
	LastDecisionAt *time.Time
	CoverageFrom   time.Time
	DrainedThrough *time.Time
}
