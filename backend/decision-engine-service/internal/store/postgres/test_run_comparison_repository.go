package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// MaxTestRunComparisonPage bounds one page of the comparison list.
const MaxTestRunComparisonPage = 200

type TestRunComparisonRepository struct{ q queryable }

func NewTestRunComparisonRepository(q queryable) TestRunComparisonRepository {
	return TestRunComparisonRepository{q: q}
}

func (r TestRunComparisonRepository) Create(ctx context.Context, item decision.TestRunComparison) error {
	if !decision.ValidOutcomeChange(item.Category) {
		return fmt.Errorf("unknown outcome-change category %q", item.Category)
	}
	if len(item.LiveOnlyRules) > decision.MaxStoredLiveOnlyRuleChanges {
		return fmt.Errorf("at most %d live-only rule changes may be stored, got %d", decision.MaxStoredLiveOnlyRuleChanges, len(item.LiveOnlyRules))
	}
	var liveOnly []byte
	if len(item.LiveOnlyRules) > 0 {
		var err error
		if liveOnly, err = json.Marshal(item.LiveOnlyRules); err != nil {
			return err
		}
	}
	_, err := r.q.Exec(ctx, `
		INSERT INTO core.test_run_comparisons (
			id, tenant_id, test_run_id, phantom_decision_id, object_id, category, live_semantics, draft_semantics,
			live_triggered, draft_triggered, live_outcome, draft_outcome, live_score, draft_score, changed_rule_count, created_at,
			live_only_rule_count, live_only_rules
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),NULLIF($12,''),$13,$14,$15,$16,$17,$18)`,
		item.ID, item.TenantID, item.TestRunID, item.PhantomDecisionID, item.ObjectID, item.Category, item.LiveSemantics, item.DraftSemantics,
		item.LiveTriggered, item.DraftTriggered, item.LiveOutcome, item.DraftOutcome, item.LiveScore, item.DraftScore, item.ChangedRuleCount, item.CreatedAt,
		item.LiveOnlyRuleCount, liveOnly)
	return err
}

// testRunComparisonLiveOnlySQL reads one comparison's live-only rule changes
// through the partial index test_run_comparisons_phantom_decision_idx; the
// tenant and test run are checked on the single matching row.
const testRunComparisonLiveOnlySQL = `
	SELECT live_only_rule_count, live_only_rules FROM core.test_run_comparisons
	WHERE phantom_decision_id = $1 AND tenant_id = $2 AND test_run_id = $3`

// TestRunComparisonLiveOnlySQLForTests exposes the live-only query for plan tests.
const TestRunComparisonLiveOnlySQLForTests = testRunComparisonLiveOnlySQL

func (r TestRunComparisonRepository) LiveOnlyRuleChanges(ctx context.Context, tenantID, testRunID, phantomDecisionID string) (decision.LiveOnlyRuleChanges, bool, error) {
	var out decision.LiveOnlyRuleChanges
	var raw []byte
	err := r.q.QueryRow(ctx, testRunComparisonLiveOnlySQL, phantomDecisionID, tenantID, testRunID).Scan(&out.Count, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return decision.LiveOnlyRuleChanges{}, false, nil
	}
	if err != nil {
		return decision.LiveOnlyRuleChanges{}, false, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.Rules); err != nil {
			return decision.LiveOnlyRuleChanges{}, true, fmt.Errorf("decode live-only rule changes: %w", err)
		}
	}
	return out, true, nil
}

// testRunComparisonCountSQL is one index-only scan of
// test_run_comparisons_category_idx for the test run.
const testRunComparisonCountSQL = `
	SELECT category, count(*) FROM core.test_run_comparisons
	WHERE tenant_id = $1 AND test_run_id = $2
	GROUP BY category`

// TestRunComparisonCountSQLForTests exposes the count query for plan tests.
const TestRunComparisonCountSQLForTests = testRunComparisonCountSQL

func (r TestRunComparisonRepository) CountByCategory(ctx context.Context, tenantID, testRunID string) (map[string]int, error) {
	rows, err := r.q.Query(ctx, testRunComparisonCountSQL, tenantID, testRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int, len(decision.OutcomeChangeCategories()))
	for _, category := range decision.OutcomeChangeCategories() {
		out[category] = 0
	}
	for rows.Next() {
		var category string
		var count int64
		if err := rows.Scan(&category, &count); err != nil {
			return nil, err
		}
		out[category] = int(count)
	}
	return out, rows.Err()
}

// testRunComparisonListSQL is a keyset range read of
// test_run_comparisons_category_idx.
const testRunComparisonListSQL = `
	SELECT id, tenant_id, test_run_id, phantom_decision_id, object_id, category, live_semantics, draft_semantics,
		live_triggered, draft_triggered, coalesce(live_outcome, ''), coalesce(draft_outcome, ''), live_score, draft_score,
		changed_rule_count, created_at, live_only_rule_count
	FROM core.test_run_comparisons
	WHERE tenant_id = $1 AND test_run_id = $2 AND category = $3
	  AND ($4::timestamptz IS NULL OR (created_at, id) < ($4::timestamptz, $5::uuid))
	ORDER BY created_at DESC, id DESC
	LIMIT $6`

// TestRunComparisonListSQLForTests exposes the list query for plan tests.
const TestRunComparisonListSQLForTests = testRunComparisonListSQL

func (r TestRunComparisonRepository) List(ctx context.Context, tenantID, testRunID string, filter ports.TestRunComparisonListFilter) ([]decision.TestRunComparison, error) {
	if !decision.ValidOutcomeChange(filter.Category) {
		return nil, fmt.Errorf("unknown outcome-change category %q", filter.Category)
	}
	limit := filter.Limit
	if limit <= 0 || limit > MaxTestRunComparisonPage {
		limit = MaxTestRunComparisonPage
	}
	var beforeID any
	if filter.BeforeCreatedAt != nil {
		beforeID = filter.BeforeID
	}
	rows, err := r.q.Query(ctx, testRunComparisonListSQL, tenantID, testRunID, filter.Category, filter.BeforeCreatedAt, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]decision.TestRunComparison, 0, limit)
	for rows.Next() {
		var item decision.TestRunComparison
		if err := rows.Scan(&item.ID, &item.TenantID, &item.TestRunID, &item.PhantomDecisionID, &item.ObjectID, &item.Category, &item.LiveSemantics, &item.DraftSemantics,
			&item.LiveTriggered, &item.DraftTriggered, &item.LiveOutcome, &item.DraftOutcome, &item.LiveScore, &item.DraftScore,
			&item.ChangedRuleCount, &item.CreatedAt, &item.LiveOnlyRuleCount); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r TestRunComparisonRepository) PhantomRuleExecutions(ctx context.Context, tenantID, testRunID, phantomDecisionID string) ([]decision.PhantomRuleExecution, bool, error) {
	var exists bool
	err := r.q.QueryRow(ctx, `SELECT true FROM core.phantom_decisions WHERE id = $1 AND tenant_id = $2 AND test_run_id = $3`,
		phantomDecisionID, tenantID, testRunID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	rows, err := r.q.Query(ctx, `
		SELECT pre.id, pre.phantom_decision_id, pre.rule_id, pre.rule_name, pre.outcome, coalesce(pre.skip_reason, ''), pre.score_modifier,
			coalesce(pre.live_outcome, ''), pre.evaluation, pre.created_at
		FROM core.phantom_rule_executions pre
		JOIN core.rules r ON r.id = pre.rule_id
		WHERE pre.phantom_decision_id = $1
		ORDER BY r.display_order, pre.created_at, pre.id`, phantomDecisionID)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	var out []decision.PhantomRuleExecution
	for rows.Next() {
		var item decision.PhantomRuleExecution
		var evaluation []byte
		if err := rows.Scan(&item.ID, &item.PhantomDecisionID, &item.RuleID, &item.RuleName, &item.Outcome, &item.SkipReason, &item.ScoreModifier,
			&item.LiveOutcome, &evaluation, &item.CreatedAt); err != nil {
			return nil, true, err
		}
		if item.Evaluation, err = unmarshalRuleEvaluation(evaluation); err != nil {
			return nil, true, err
		}
		out = append(out, item)
	}
	return out, true, rows.Err()
}
