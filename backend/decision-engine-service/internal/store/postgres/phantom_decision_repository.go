package postgres

import (
	"context"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type PhantomDecisionRepository struct{ q queryable }

func NewPhantomDecisionRepository(q queryable) PhantomDecisionRepository {
	return PhantomDecisionRepository{q: q}
}

func (r PhantomDecisionRepository) Create(ctx context.Context, item decision.PhantomDecision) (decision.PhantomDecision, error) {
	const stmt = `
		insert into core.phantom_decisions (
			id, test_run_id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at
		) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		returning id, test_run_id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at
	`
	var out decision.PhantomDecision
	var outcome string
	err := r.q.QueryRow(ctx, stmt, item.ID, item.TestRunID, item.TenantID, item.ScenarioID, item.ScenarioIterationID, item.ObjectID, item.ObjectType, string(item.Outcome), item.Score, item.Triggered, item.CreatedAt).
		Scan(&out.ID, &out.TestRunID, &out.TenantID, &out.ScenarioID, &out.ScenarioIterationID, &out.ObjectID, &out.ObjectType, &outcome, &out.Score, &out.Triggered, &out.CreatedAt)
	out.Outcome = decision.Outcome(outcome)
	return out, err
}

// PhantomOutcomeSummarySQL counts a run's phantom decisions per outcome and
// score (pinned plan: an index-only scan of
// phantom_decisions_run_outcome_score_idx, migration 000050; documentation/
// test-run-retention-query-plans.txt).
const PhantomOutcomeSummarySQL = `SELECT outcome, score, count(*)::int FROM core.phantom_decisions
	WHERE tenant_id = $1 AND test_run_id = $2 GROUP BY outcome, score ORDER BY outcome, score`

// PhantomRuleStatsSQL counts a run's phantom rule executions per rule and
// outcome: the run's phantom decision ids from the same index, then each
// decision's executions by phantom_rule_executions_decision_idx (pinned
// plan). The LATERAL subquery's OFFSET 0 keeps it from being flattened into
// a join the planner may run as a hash join over all of
// phantom_rule_executions (every tenant's test runs); the work stays
// proportional to the run. The rule name is the one recorded with the
// executions (one per rule in an iteration; min() picks it
// deterministically).
const PhantomRuleStatsSQL = `SELECT e.rule_id::text, min(e.rule_name),
		count(*) FILTER (WHERE e.outcome = 'hit')::int,
		count(*) FILTER (WHERE e.outcome NOT IN ('hit', 'snoozed', 'skipped'))::int,
		count(*) FILTER (WHERE e.outcome = 'snoozed')::int,
		count(*) FILTER (WHERE e.outcome = 'skipped')::int,
		count(*)::int
	FROM core.phantom_decisions d
	CROSS JOIN LATERAL (SELECT x.rule_id, x.rule_name, x.outcome FROM core.phantom_rule_executions x
		WHERE x.phantom_decision_id = d.id OFFSET 0) e
	WHERE d.tenant_id = $1 AND d.test_run_id = $2
	GROUP BY e.rule_id ORDER BY e.rule_id`

// SummarizeByTestRun implements ports.PhantomDecisionRepository.
func (r PhantomDecisionRepository) SummarizeByTestRun(ctx context.Context, tenantID, testRunID string) ([]ports.PhantomOutcomeCount, error) {
	rows, err := r.q.Query(ctx, PhantomOutcomeSummarySQL, tenantID, testRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.PhantomOutcomeCount
	for rows.Next() {
		var c ports.PhantomOutcomeCount
		if err := rows.Scan(&c.Outcome, &c.Score, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RuleStatsByTestRun implements ports.PhantomDecisionRepository.
func (r PhantomDecisionRepository) RuleStatsByTestRun(ctx context.Context, tenantID, testRunID string) ([]ports.PhantomRuleOutcomeCounts, error) {
	rows, err := r.q.Query(ctx, PhantomRuleStatsSQL, tenantID, testRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.PhantomRuleOutcomeCounts
	for rows.Next() {
		var c ports.PhantomRuleOutcomeCounts
		if err := rows.Scan(&c.RuleID, &c.RuleName, &c.Hit, &c.NoHit, &c.Snoozed, &c.Skipped, &c.Total); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
