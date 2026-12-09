package service

import (
	"context"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// countingTracer counts statements sent on a pool.
type countingTracer struct{ n atomic.Int64 }

func (c *countingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *countingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func countingPool(t *testing.T, url string) (*pgxpool.Pool, *countingTracer) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &countingTracer{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, tracer
}

// TestIntegrationTestRunStatsQueryCount: the decision summary and rule
// statistics of a test run are each one aggregate statement whatever the
// number of phantom decisions (they were 1 + N reads loading every phantom
// decision and every rule execution), with unchanged results and tenant
// scoping.
func TestIntegrationTestRunStatsQueryCount(t *testing.T) {
	pool, url := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	s := seedRetentionScenario(t, pool)
	small := seedRun(t, pool, s, "up", now, now.Add(time.Hour), 10, 2)
	large := seedRun(t, pool, s, "up", now, now.Add(time.Hour), 400, 2)
	// Varied outcomes, scores and rule outcomes on the large run.
	execOrFatal(t, pool, `UPDATE core.phantom_decisions SET outcome = CASE WHEN object_id ~ '[02468]$' THEN 'decline' ELSE 'approve' END,
		score = length(object_id) WHERE test_run_id = $1`, large)
	execOrFatal(t, pool, `UPDATE core.phantom_rule_executions e SET outcome = CASE WHEN d.object_id ~ '1$' THEN 'no_hit' WHEN d.object_id ~ '2$' THEN 'skipped'
		WHEN d.object_id ~ '3$' THEN 'snoozed' ELSE 'hit' END FROM core.phantom_decisions d WHERE d.id = e.phantom_decision_id AND d.test_run_id = $1`, large)
	other := seedRetentionScenario(t, pool)

	counted, tracer := countingPool(t, url)
	svc := TestRunService{phantomDecisionRepo: storepostgres.NewPhantomDecisionRepository(counted),
		phantomRuleExecRepo: storepostgres.NewPhantomRuleExecutionRepository(counted)}
	measure := func(run string) (int64, int64) {
		t.Helper()
		before := tracer.n.Load()
		if _, err := svc.DecisionSummaries(ctx, s.tenant, run); err != nil {
			t.Fatal(err)
		}
		mid := tracer.n.Load()
		if _, err := svc.RuleStats(ctx, s.tenant, run); err != nil {
			t.Fatal(err)
		}
		return mid - before, tracer.n.Load() - mid
	}
	smallSummary, smallRules := measure(small)
	largeSummary, largeRules := measure(large)
	t.Logf("queries: summaries %d (10 phantoms) / %d (400 phantoms); rule stats %d / %d", smallSummary, largeSummary, smallRules, largeRules)
	if smallSummary != 1 || largeSummary != 1 || smallRules != 1 || largeRules != 1 {
		t.Fatalf("query counts grow with rows: summaries %d/%d, rule stats %d/%d; want 1 each", smallSummary, largeSummary, smallRules, largeRules)
	}

	// Results match a direct count.
	summaries, err := svc.DecisionSummaries(ctx, s.tenant, large)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for i, item := range summaries {
		total += item.Count
		if i > 0 && (summaries[i-1].Outcome > item.Outcome || (summaries[i-1].Outcome == item.Outcome && summaries[i-1].Score >= item.Score)) {
			t.Fatalf("summaries not ordered by outcome, score: %+v", summaries)
		}
	}
	if total != 400 {
		t.Fatalf("summary counts sum to %d; want 400", total)
	}
	var want [4]int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE e.outcome = 'hit'), count(*) FILTER (WHERE e.outcome = 'no_hit'),
		count(*) FILTER (WHERE e.outcome = 'skipped'), count(*) FILTER (WHERE e.outcome = 'snoozed')
		FROM core.phantom_rule_executions e JOIN core.phantom_decisions d ON d.id = e.phantom_decision_id WHERE d.test_run_id = $1`, large).
		Scan(&want[0], &want[1], &want[2], &want[3]); err != nil {
		t.Fatal(err)
	}
	rules, err := svc.RuleStats(ctx, s.tenant, large)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 || rules[0].RuleID != s.rule || rules[0].RuleName != "r" || rules[0].HitCount != want[0] || rules[0].NoHitCount != want[1] ||
		rules[0].SkippedCount != want[2] || rules[0].SnoozedCount != want[3] || rules[0].TotalCount != 800 {
		t.Fatalf("rule stats = %+v; want %v of 800", rules, want)
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].RuleID < rules[j].RuleID })

	// Tenant scoping: another tenant sees nothing of this run.
	if got, err := svc.DecisionSummaries(ctx, other.tenant, large); err != nil || len(got) != 0 {
		t.Fatalf("cross-tenant summaries = %+v, %v", got, err)
	}
	if got, err := svc.RuleStats(ctx, other.tenant, large); err != nil || len(got) != 0 {
		t.Fatalf("cross-tenant rule stats = %+v, %v", got, err)
	}
}
