package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ruleperf"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Rule performance (README "Rule performance"). Reads are gated by the route
// capability scenarios:read and, in the service, decisions:read: the response
// aggregates decisions and their case outcomes per rule. It carries counts
// only, never case or decision ids, contents or findings.
const (
	CapabilityRulePerformanceScenarios = "scenarios:read"
	CapabilityRulePerformanceDecisions = "decisions:read"
	// rulePerformanceRuleLimit bounds the rules one scenario read returns.
	rulePerformanceRuleLimit = 500
)

// ErrRulePerformanceNotFound is returned for a scenario or rule that does not
// belong to the tenant.
var ErrRulePerformanceNotFound = errors.New("scenario or rule not found")

// RulePerformanceReader is the read side of the rule performance store.
type RulePerformanceReader interface {
	RollupState(ctx context.Context, tenantID string) (ruleperf.RollupState, bool, error)
	ScenarioExists(ctx context.Context, tenantID, scenarioID string) (bool, string, error)
	RuleCounts(ctx context.Context, tenantID, scenarioID, ruleID string, from, to time.Time) ([]ruleperf.RuleCounts, error)
	RuleDaily(ctx context.Context, tenantID, scenarioID, ruleID string, from, to time.Time) ([]ruleperf.DailyCounts, error)
	AnomalyCounts(ctx context.Context, tenantID, scenarioID string, from, to time.Time) ([]ruleperf.AnomalyCounts, error)
	CaseOutcomes(ctx context.Context, tenantID, scenarioID, ruleID string, from, to time.Time) ([]ruleperf.CaseOutcomeRow, error)
	RuleMetadata(ctx context.Context, tenantID, scenarioID, liveIterationID string, ruleIDs []string, limit int) ([]ruleperf.RuleMeta, error)
}

// RulePerformanceService serves the rule performance API.
type RulePerformanceService struct {
	Replica ReportSnapshot
	Reader  RulePerformanceReader
	Clock   ports.Clock
}

// ReportSnapshot runs a complete report on a caught-up, read-only snapshot.
// No partial result escapes when a standby fails midway through the report.
type ReportSnapshot func(context.Context, func(context.Context, RulePerformanceReader) error) error

func readReport[T any](ctx context.Context, s RulePerformanceService, run func(context.Context, RulePerformanceService) (T, error)) (T, error) {
	if s.Replica != nil {
		var result T
		err := s.Replica(ctx, func(snapshot context.Context, reader RulePerformanceReader) error {
			copy := s
			copy.Reader = reader
			var err error
			result, err = run(snapshot, copy)
			return err
		})
		if err == nil || errors.Is(err, ErrRulePerformanceNotFound) {
			return result, err
		}
		if ctx.Err() != nil {
			var zero T
			return zero, ctx.Err()
		}
	}
	return run(ctx, s)
}

// RulePerformanceRule is one rule's performance over the window.
type RulePerformanceRule struct {
	Meta     ruleperf.RuleMeta
	Counts   ruleperf.ExecutionCounts
	Outcomes ruleperf.CaseOutcomes
}

// RulePerformanceBand is one anomaly_score alias band.
type RulePerformanceBand struct {
	Alias    string
	Band     string
	Counts   ruleperf.ExecutionCounts
	Outcomes ruleperf.CaseOutcomes
}

// ScenarioRulePerformance is the scenario read.
type ScenarioRulePerformance struct {
	ScenarioID string
	Window     ruleperf.Window
	Rules      []RulePerformanceRule
	// RulesTruncated is true when more than the rule limit had data.
	RulesTruncated bool
	Anomaly        []RulePerformanceBand
	// Totals are the case outcomes of every case-linked decision of the
	// window, whichever rules hit.
	Totals ruleperf.CaseOutcomes
}

// SingleRulePerformance is the rule read.
type SingleRulePerformance struct {
	ScenarioID string
	Window     ruleperf.Window
	Rule       RulePerformanceRule
	Daily      []ruleperf.DailyCounts
}

func (s RulePerformanceService) authorize(ctx context.Context, tenantID string) error {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenantID ||
		!p.Can(CapabilityRulePerformanceScenarios) || !p.Can(CapabilityRulePerformanceDecisions) {
		return auth.Forbidden()
	}
	return nil
}

func (s RulePerformanceService) window(ctx context.Context, tenantID string, days int) (ruleperf.Window, error) {
	st, ok, err := s.Reader.RollupState(ctx, tenantID)
	if err != nil {
		return ruleperf.Window{}, err
	}
	if !ok {
		return ruleperf.NewWindow(days, s.Clock.Now(), nil, nil), nil
	}
	return ruleperf.NewWindow(days, s.Clock.Now(), &st.CoveredFrom, &st.RolledUpTo), nil
}

func (s RulePerformanceService) configured() error {
	if s.Reader == nil || s.Clock == nil {
		return fmt.Errorf("rule performance is not configured")
	}
	return nil
}

// Scenario returns every rule of the scenario that executed in the window,
// plus the rules of its live iteration, and its anomaly_score bands.
func (s RulePerformanceService) Scenario(ctx context.Context, tenantID, scenarioID string, days int) (ScenarioRulePerformance, error) {
	if err := s.configured(); err != nil {
		return ScenarioRulePerformance{}, err
	}
	if err := s.authorize(ctx, tenantID); err != nil {
		return ScenarioRulePerformance{}, err
	}
	return readReport(ctx, s, func(ctx context.Context, s RulePerformanceService) (ScenarioRulePerformance, error) {
		return s.scenario(ctx, tenantID, scenarioID, days)
	})
}

func (s RulePerformanceService) scenario(ctx context.Context, tenantID, scenarioID string, days int) (ScenarioRulePerformance, error) {
	exists, live, err := s.Reader.ScenarioExists(ctx, tenantID, scenarioID)
	if err != nil {
		return ScenarioRulePerformance{}, err
	}
	if !exists {
		return ScenarioRulePerformance{}, ErrRulePerformanceNotFound
	}
	w, err := s.window(ctx, tenantID, days)
	if err != nil {
		return ScenarioRulePerformance{}, err
	}
	out := ScenarioRulePerformance{ScenarioID: scenarioID, Window: w}
	var counts []ruleperf.RuleCounts
	var anomaly []ruleperf.AnomalyCounts
	var outcomes []ruleperf.CaseOutcomeRow
	if w.To.After(w.ReadFrom()) {
		if counts, err = s.Reader.RuleCounts(ctx, tenantID, scenarioID, "", w.ReadFrom(), w.To); err != nil {
			return out, err
		}
		if anomaly, err = s.Reader.AnomalyCounts(ctx, tenantID, scenarioID, w.ReadFrom(), w.To); err != nil {
			return out, err
		}
		if outcomes, err = s.Reader.CaseOutcomes(ctx, tenantID, scenarioID, "", w.ReadFrom(), w.To); err != nil {
			return out, err
		}
	}
	byRule := map[string]*RulePerformanceRule{}
	ruleIDs := make([]string, 0, len(counts))
	for _, c := range counts {
		ruleIDs = append(ruleIDs, c.RuleID)
		byRule[c.RuleID] = &RulePerformanceRule{Meta: ruleperf.RuleMeta{RuleID: c.RuleID}, Counts: c.ExecutionCounts}
	}
	bands := map[string]*RulePerformanceBand{}
	for _, a := range anomaly {
		bands[ruleperf.AnomalyKey(a.Alias, a.Band)] = &RulePerformanceBand{Alias: a.Alias, Band: a.Band, Counts: a.ExecutionCounts}
	}
	for _, row := range outcomes {
		switch row.Kind {
		case "rule":
			r := byRule[row.Key]
			if r == nil {
				// Case-linked decisions whose hour is not folded yet cannot
				// occur (both are bounded by the watermark); keep the
				// outcomes visible rather than dropping them.
				r = &RulePerformanceRule{Meta: ruleperf.RuleMeta{RuleID: row.Key}}
				byRule[row.Key] = r
				ruleIDs = append(ruleIDs, row.Key)
			}
			r.Outcomes.AddCases(row.Status, row.Outcome, row.Cases, row.Decisions)
		case "anomaly":
			key := ruleperf.AnomalyKey(row.Key, row.Band)
			b := bands[key]
			if b == nil {
				b = &RulePerformanceBand{Alias: row.Key, Band: row.Band}
				bands[key] = b
			}
			b.Outcomes.AddCases(row.Status, row.Outcome, row.Cases, row.Decisions)
		case "scenario":
			out.Totals.AddCases(row.Status, row.Outcome, row.Cases, row.Decisions)
		}
	}
	metas, err := s.Reader.RuleMetadata(ctx, tenantID, scenarioID, live, ruleIDs, rulePerformanceRuleLimit+1)
	if err != nil {
		return out, err
	}
	for _, m := range metas {
		r := byRule[m.RuleID]
		if r == nil {
			r = &RulePerformanceRule{}
			byRule[m.RuleID] = r
		}
		r.Meta = m
	}
	rules := make([]RulePerformanceRule, 0, len(byRule))
	for _, r := range byRule {
		rules = append(rules, *r)
	}
	// Live rules in display order, then other rules by hits.
	sort.SliceStable(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if a.Meta.Live != b.Meta.Live {
			return a.Meta.Live
		}
		if a.Meta.Live {
			if a.Meta.DisplayOrder != b.Meta.DisplayOrder {
				return a.Meta.DisplayOrder < b.Meta.DisplayOrder
			}
			return a.Meta.RuleID < b.Meta.RuleID
		}
		if a.Counts.Hits != b.Counts.Hits {
			return a.Counts.Hits > b.Counts.Hits
		}
		if a.Meta.IterationVersion != b.Meta.IterationVersion {
			return a.Meta.IterationVersion > b.Meta.IterationVersion
		}
		return a.Meta.RuleID < b.Meta.RuleID
	})
	if len(rules) > rulePerformanceRuleLimit {
		rules, out.RulesTruncated = rules[:rulePerformanceRuleLimit], true
	}
	out.Rules = rules
	out.Anomaly = sortedBands(bands)
	return out, nil
}

func sortedBands(bands map[string]*RulePerformanceBand) []RulePerformanceBand {
	order := map[string]int{}
	for i, b := range ruleperf.ScoreBands {
		order[b] = i
	}
	out := make([]RulePerformanceBand, 0, len(bands))
	for _, b := range bands {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Alias != out[j].Alias {
			return out[i].Alias < out[j].Alias
		}
		return order[out[i].Band] < order[out[j].Band]
	})
	return out
}

// Rule returns one rule's performance and its daily executions and hits.
func (s RulePerformanceService) Rule(ctx context.Context, tenantID, scenarioID, ruleID string, days int) (SingleRulePerformance, error) {
	if err := s.configured(); err != nil {
		return SingleRulePerformance{}, err
	}
	if err := s.authorize(ctx, tenantID); err != nil {
		return SingleRulePerformance{}, err
	}
	return readReport(ctx, s, func(ctx context.Context, s RulePerformanceService) (SingleRulePerformance, error) {
		return s.rule(ctx, tenantID, scenarioID, ruleID, days)
	})
}

func (s RulePerformanceService) rule(ctx context.Context, tenantID, scenarioID, ruleID string, days int) (SingleRulePerformance, error) {
	exists, live, err := s.Reader.ScenarioExists(ctx, tenantID, scenarioID)
	if err != nil {
		return SingleRulePerformance{}, err
	}
	if !exists {
		return SingleRulePerformance{}, ErrRulePerformanceNotFound
	}
	metas, err := s.Reader.RuleMetadata(ctx, tenantID, scenarioID, "", []string{ruleID}, 1)
	if err != nil {
		return SingleRulePerformance{}, err
	}
	if len(metas) == 0 {
		return SingleRulePerformance{}, ErrRulePerformanceNotFound
	}
	metas[0].Live = live != "" && live == metas[0].IterationID
	w, err := s.window(ctx, tenantID, days)
	if err != nil {
		return SingleRulePerformance{}, err
	}
	out := SingleRulePerformance{ScenarioID: scenarioID, Window: w, Rule: RulePerformanceRule{Meta: metas[0]}, Daily: []ruleperf.DailyCounts{}}
	if !w.To.After(w.ReadFrom()) {
		return out, nil
	}
	counts, err := s.Reader.RuleCounts(ctx, tenantID, scenarioID, ruleID, w.ReadFrom(), w.To)
	if err != nil {
		return out, err
	}
	for _, c := range counts {
		out.Rule.Counts.Add(c.ExecutionCounts)
	}
	outcomes, err := s.Reader.CaseOutcomes(ctx, tenantID, scenarioID, ruleID, w.ReadFrom(), w.To)
	if err != nil {
		return out, err
	}
	for _, row := range outcomes {
		if row.Kind == "rule" && row.Key == ruleID {
			out.Rule.Outcomes.AddCases(row.Status, row.Outcome, row.Cases, row.Decisions)
		}
	}
	if out.Daily, err = s.Reader.RuleDaily(ctx, tenantID, scenarioID, ruleID, w.ReadFrom(), w.To); err != nil {
		return out, err
	}
	return out, nil
}

// RulePerformanceRollupStore is the write side used by the rollup job.
type RulePerformanceRollupStore interface {
	RollupTenants(ctx context.Context) ([]string, error)
	RollupState(ctx context.Context, tenantID string) (ruleperf.RollupState, bool, error)
	InitRollupState(ctx context.Context, tenantID string, start, now time.Time) (ruleperf.RollupState, error)
	NextDecisionAt(ctx context.Context, tenantID string, from, to time.Time) (time.Time, bool, error)
	FoldHours(ctx context.Context, tenantID string, from, to, now time.Time) (bool, error)
	PruneBefore(ctx context.Context, tenantID string, cutoff time.Time, limit int) (int64, error)
}

// RulePerformanceRollupService folds committed decisions into hourly rule
// buckets. An hour is folded once it ended Lag ago: Lag must exceed the
// longest time between a decision's created_at and its commit (decision
// transactions are bounded by their statement timeouts). Each fold is one
// short transaction that also advances the tenant watermark; empty hours are
// skipped with one index probe. No lock is held between folds.
type RulePerformanceRollupService struct {
	Store RulePerformanceRollupStore
	Clock ports.Clock
	// Lag after an hour's end before it is folded.
	Lag time.Duration
	// BackfillDays is how far back a tenant's first run starts.
	BackfillDays int
	// MaxFoldsPerTenant bounds the transactions per tenant per run.
	MaxFoldsPerTenant int
	// RetentionDays is how long buckets are kept (>= ruleperf.MaxWindowDays).
	RetentionDays int
	// PruneBatch bounds rows deleted per table per tenant per run.
	PruneBatch int
	Logger     *slog.Logger
}

// RulePerformanceRollupResult summarizes one run.
type RulePerformanceRollupResult struct {
	Tenants int
	Folds   int
	Pruned  int64
	// Behind counts tenants that still have hours to fold after the run.
	Behind int
}

func (s RulePerformanceRollupService) validate() error {
	switch {
	case s.Store == nil || s.Clock == nil:
		return fmt.Errorf("rule performance rollup is not configured")
	case s.Lag < time.Minute:
		return fmt.Errorf("rule performance rollup lag must be at least 1m")
	case s.BackfillDays < 0 || s.BackfillDays > ruleperf.MaxWindowDays:
		return fmt.Errorf("rule performance backfill must be 0-%d days", ruleperf.MaxWindowDays)
	case s.MaxFoldsPerTenant < 1:
		return fmt.Errorf("rule performance rollup needs a positive fold limit")
	case s.RetentionDays < ruleperf.MaxWindowDays:
		return fmt.Errorf("rule performance retention must be at least %d days", ruleperf.MaxWindowDays)
	case s.PruneBatch < 1:
		return fmt.Errorf("rule performance prune batch must be positive")
	}
	return nil
}

// Run folds every tenant's due hours, bounded per tenant, and prunes buckets
// older than the retention.
func (s RulePerformanceRollupService) Run(ctx context.Context) (RulePerformanceRollupResult, error) {
	var result RulePerformanceRollupResult
	if err := s.validate(); err != nil {
		return result, err
	}
	tenants, err := s.Store.RollupTenants(ctx)
	if err != nil {
		return result, fmt.Errorf("list rule performance tenants: %w", err)
	}
	for _, tenant := range tenants {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		folds, behind, err := s.foldTenant(ctx, tenant)
		result.Folds += folds
		if err != nil {
			return result, fmt.Errorf("fold rule performance for tenant %s: %w", tenant, err)
		}
		if behind {
			result.Behind++
		}
		cutoff := s.Clock.Now().UTC().Truncate(time.Hour).Add(-time.Duration(s.RetentionDays) * 24 * time.Hour)
		pruned, err := s.Store.PruneBefore(ctx, tenant, cutoff, s.PruneBatch)
		result.Pruned += pruned
		if err != nil {
			return result, fmt.Errorf("prune rule performance for tenant %s: %w", tenant, err)
		}
		result.Tenants++
	}
	if s.Logger != nil && (result.Folds > 0 || result.Pruned > 0 || result.Behind > 0) {
		s.Logger.Info("rule_performance_rollup.completed", "tenants", result.Tenants, "folds", result.Folds,
			"pruned", result.Pruned, "tenants_behind", result.Behind)
	}
	return result, nil
}

// foldTenant folds the tenant's due hours; behind reports remaining work.
func (s RulePerformanceRollupService) foldTenant(ctx context.Context, tenant string) (int, bool, error) {
	now := s.Clock.Now().UTC()
	target := now.Add(-s.Lag).Truncate(time.Hour)
	st, ok, err := s.Store.RollupState(ctx, tenant)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		start := target.Add(-time.Duration(s.BackfillDays) * 24 * time.Hour)
		if st, err = s.Store.InitRollupState(ctx, tenant, start, now); err != nil {
			return 0, false, err
		}
	}
	from := st.RolledUpTo.UTC()
	folds := 0
	for from.Before(target) && folds < s.MaxFoldsPerTenant {
		if err := ctx.Err(); err != nil {
			return folds, true, err
		}
		next, found, err := s.Store.NextDecisionAt(ctx, tenant, from, target)
		if err != nil {
			return folds, false, err
		}
		to := target
		if found {
			// Skip the empty hours before the next decision and fold its hour.
			to = next.UTC().Truncate(time.Hour).Add(time.Hour)
		}
		advanced, err := s.Store.FoldHours(ctx, tenant, from, to, now)
		if err != nil {
			return folds, false, err
		}
		folds++
		if !advanced {
			// Another run moved the watermark; it owns this tenant now.
			return folds, false, nil
		}
		from = to
	}
	return folds, from.Before(target), nil
}

// RunRulePerformanceRollup adapts the service to the River worker.
func (s RulePerformanceRollupService) RunRulePerformanceRollup(ctx context.Context) error {
	_, err := s.Run(ctx)
	return err
}
