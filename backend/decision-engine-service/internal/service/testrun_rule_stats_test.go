package service

import (
	"context"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// phantomDecisionStatsStub returns fixed aggregates. The aggregation itself
// (skipped counted separately from no_hit, one statement per read) is
// covered against PostgreSQL by TestIntegrationTestRunStatsQueryCount.
type phantomDecisionStatsStub struct {
	summary []ports.PhantomOutcomeCount
	rules   []ports.PhantomRuleOutcomeCounts
}

func (s phantomDecisionStatsStub) Create(_ context.Context, item decision.PhantomDecision) (decision.PhantomDecision, error) {
	return item, nil
}

func (s phantomDecisionStatsStub) SummarizeByTestRun(context.Context, string, string) ([]ports.PhantomOutcomeCount, error) {
	return s.summary, nil
}

func (s phantomDecisionStatsStub) RuleStatsByTestRun(context.Context, string, string) ([]ports.PhantomRuleOutcomeCounts, error) {
	return s.rules, nil
}

func TestRuleStatsMapsSkippedSeparatelyFromNoHit(t *testing.T) {
	t.Parallel()
	service := TestRunService{phantomDecisionRepo: phantomDecisionStatsStub{
		rules: []ports.PhantomRuleOutcomeCounts{{RuleID: "rule-1", RuleName: "baseline", Hit: 1, NoHit: 1, Snoozed: 1, Skipped: 1, Total: 4}},
	}}
	stats, err := service.RuleStats(context.Background(), "tenant-1", "run-1")
	if err != nil {
		t.Fatalf("RuleStats() error = %v", err)
	}
	if len(stats) != 1 || stats[0].RuleID != "rule-1" || stats[0].RuleName != "baseline" || stats[0].HitCount != 1 || stats[0].NoHitCount != 1 ||
		stats[0].SnoozedCount != 1 || stats[0].SkippedCount != 1 || stats[0].TotalCount != 4 {
		t.Fatalf("unexpected stats: %#v", stats)
	}
}

func TestDecisionSummariesMapsCounts(t *testing.T) {
	t.Parallel()
	service := TestRunService{phantomDecisionRepo: phantomDecisionStatsStub{
		summary: []ports.PhantomOutcomeCount{{Outcome: "approve", Score: 0, Count: 3}, {Outcome: "decline", Score: 40, Count: 1}},
	}}
	got, err := service.DecisionSummaries(context.Background(), "tenant-1", "run-1")
	if err != nil || len(got) != 2 || got[0] != (TestRunDecisionSummary{Outcome: "approve", Score: 0, Count: 3}) || got[1].Count != 1 {
		t.Fatalf("DecisionSummaries() = %#v, %v", got, err)
	}
}
