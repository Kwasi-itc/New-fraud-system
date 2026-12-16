package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
)

type RuleExecutionRepository struct{ q queryable }

func NewRuleExecutionRepository(q queryable) RuleExecutionRepository {
	return RuleExecutionRepository{q: q}
}

func (r RuleExecutionRepository) CreateMany(ctx context.Context, items []decision.RuleExecution) ([]decision.RuleExecution, error) {
	if len(items) == 0 {
		return []decision.RuleExecution{}, nil
	}
	// One atomic statement, with a fixed number of parameters regardless of
	// rule count. RETURNING has no ordering guarantee, so retain ordinality.
	const stmt = `
		WITH input AS (
			SELECT * FROM unnest(
				$1::text[], $2::text[], $3::text[], $4::text[], $5::text[],
				$6::text[], $7::integer[], $8::text[], $9::timestamptz[]
			) WITH ORDINALITY AS i(id, decision_id, rule_id, rule_name, outcome,
				skip_reason, score_modifier, evaluation, created_at, position)
		), stored AS (
			INSERT INTO core.rule_executions (
				id, decision_id, rule_id, rule_name, outcome, skip_reason, score_modifier, evaluation, created_at
			)
			SELECT id::uuid, decision_id::uuid, rule_id::uuid, rule_name, outcome,
				NULLIF(skip_reason, ''), score_modifier, NULLIF(evaluation, '')::jsonb, created_at
			FROM input
			RETURNING id, decision_id, rule_id, rule_name, outcome, skip_reason, score_modifier, evaluation, created_at
		)
		SELECT s.id, s.decision_id, s.rule_id, s.rule_name, s.outcome, COALESCE(s.skip_reason, ''),
			s.score_modifier, s.evaluation, s.created_at
		FROM stored s JOIN input i ON i.id::uuid = s.id
		ORDER BY i.position
	`
	n := len(items)
	ids, decisions, rules := make([]string, n), make([]string, n), make([]string, n)
	names, outcomes, reasons := make([]string, n), make([]string, n), make([]string, n)
	scores, evaluations, timestamps := make([]int, n), make([]string, n), make([]time.Time, n)
	for i, item := range items {
		raw, err := marshalRuleEvaluation(item.Evaluation)
		if err != nil {
			return nil, err
		}
		ids[i], decisions[i], rules[i] = item.ID, item.DecisionID, item.RuleID
		names[i], outcomes[i], reasons[i] = item.RuleName, item.Outcome, item.SkipReason
		scores[i], evaluations[i], timestamps[i] = item.ScoreModifier, string(raw), item.CreatedAt
	}
	rows, err := r.q.Query(ctx, stmt, ids, decisions, rules, names, outcomes, reasons, scores, evaluations, timestamps)
	if err != nil {
		return nil, err
	}
	stored, err := collectRuleExecutions(rows)
	if err != nil {
		return nil, err
	}
	if len(stored) != n {
		return nil, fmt.Errorf("stored %d rule results, expected %d", len(stored), n)
	}
	return stored, nil
}

func (r RuleExecutionRepository) ListByDecision(ctx context.Context, tenantID, decisionID string) ([]decision.RuleExecution, error) {
	const stmt = `
		select re.id, re.decision_id, re.rule_id, re.rule_name, re.outcome, coalesce(re.skip_reason, ''), re.score_modifier, re.evaluation, re.created_at
		from core.rule_executions re
		join core.decisions d on d.id = re.decision_id
		where d.tenant_id = $1 and re.decision_id = $2
		order by re.created_at asc
	`
	rows, err := r.q.Query(ctx, stmt, tenantID, decisionID)
	if err != nil {
		return nil, err
	}
	return collectRuleExecutions(rows)
}

func collectRuleExecutions(rows pgx.Rows) ([]decision.RuleExecution, error) {
	defer rows.Close()
	var items []decision.RuleExecution
	for rows.Next() {
		var item decision.RuleExecution
		var evaluationBytes []byte
		if err := rows.Scan(
			&item.ID,
			&item.DecisionID,
			&item.RuleID,
			&item.RuleName,
			&item.Outcome,
			&item.SkipReason,
			&item.ScoreModifier,
			&evaluationBytes,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		var err error
		item.Evaluation, err = unmarshalRuleEvaluation(evaluationBytes)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func nullableSkipReason(reason string) any {
	if reason == "" {
		return nil
	}
	return reason
}

func marshalRuleEvaluation(evaluation *domainast.EvaluationNode) ([]byte, error) {
	if evaluation == nil {
		return nil, nil
	}
	return json.Marshal(evaluation)
}

func unmarshalRuleEvaluation(raw []byte) (*domainast.EvaluationNode, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var evaluation *domainast.EvaluationNode
	if err := json.Unmarshal(raw, &evaluation); err != nil {
		return nil, err
	}
	return evaluation, nil
}
