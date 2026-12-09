package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// Requires DECISION_ENGINE_TEST_DATABASE_URL; runs in a disposable database
// with the data-model, ingestion and decision-engine migrations applied
// (riskIntegrationPool).

type uuidIDGenerator struct{}

func (uuidIDGenerator) New() uuid.UUID { return uuid.New() }

// TestIntegrationSkippedExecutionPersistsNullEvidence evaluates
// `gte(z_score(amount, merchant_amount), 3)` under v3 against ingestion's
// real profile view for a merchant with insufficient history, stores the
// skipped execution in core.rule_executions and reads it back: the stored
// tree carries the comparison's null operand and z_score's null_reason.
func TestIntegrationSkippedExecutionPersistsNullEvidence(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, other := uuid.NewString(), uuid.NewString()
	entityDef := uuid.NewString()
	f.rollupDefinition(t, tenant, entityDef, "merchant_id", "amount", "float", "ready", "profile", "")
	f.profileDefinition(t, tenant, entityDef, "merchant_amount", "entity", nil, "", 30)
	f.entityProfile(t, tenant, entityDef, profileRowFixture{entity: "m-new", samples: 3, mean: 10, variance: 1, p50: 10, p95: 11, p99: 12})

	scenarioID, iterationID, ruleID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.exec(t, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'null evidence', 'transactions', now(), now())`, scenarioID, tenant)
	f.exec(t, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, evaluation_semantics, created_at) VALUES ($1, $2, $3, 1, 'committed', 'v3', now())`, iterationID, scenarioID, tenant)
	f.exec(t, `INSERT INTO core.rules (id, iteration_id, tenant_id, name, created_at, updated_at) VALUES ($1, $2, $3, 'z-score', now(), now())`, ruleID, iterationID, tenant)

	z := domainast.Node{Function: "z_score", NamedChildren: map[string]domainast.Node{
		"value": {Function: "Payload", Children: []domainast.Node{{Constant: "amount"}}}, "profile": {Constant: "merchant_amount"},
	}}
	formula, _ := json.Marshal(domainast.Node{Function: "gte", Children: []domainast.Node{z, {Constant: 3.0}}})
	negated, _ := json.Marshal(domainast.Node{Function: "not", Children: []domainast.Node{{Function: "gte", Children: []domainast.Node{z, {Constant: 3.0}}}}})
	rules := []scenario.Rule{
		{ID: ruleID, Name: "z-score", ScoreModifier: 40, Formula: formula},
		{ID: ruleID, Name: "not z-score", ScoreModifier: 40, Formula: negated},
	}
	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	rt := statisticsRuntime(tenant, reader, map[string]any{"merchant_id": "m-new", "amount": 140.0}, time.Time{})
	rt.EvaluationSemantics = scenario.EvaluationSemanticsV3
	results, err := evaluateRules(ctx, rules, rt, nil, 2)
	if err != nil {
		t.Fatal(err)
	}

	decisionID := uuid.NewString()
	now := time.Now().UTC()
	execs := make([]decision.RuleExecution, 0, len(results))
	for _, r := range results {
		if !r.Skipped || r.Matched || r.Evaluation == nil {
			t.Fatalf("%s: result %#v, want skipped with evidence", r.Rule.Name, r)
		}
		exec := newRuleExecution(now, decisionID, r.Rule, r.Matched, r.Evaluation)
		exec.ID = uuid.NewString()
		exec.Outcome = "skipped"
		exec.SkipReason = r.SkipReason
		execs = append(execs, exec)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storepostgres.NewDecisionRepository(tx).Create(ctx, decision.Decision{
		ID: decisionID, TenantID: tenant, ScenarioID: scenarioID, ScenarioIterationID: iterationID,
		ObjectID: "txn-1", ObjectType: "transactions", Outcome: decision.OutcomeApprove,
		RequestBody: []byte(`{}`), Triggered: true, CreatedAt: now,
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := storepostgres.NewRuleExecutionRepository(tx).CreateMany(ctx, execs); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	stored, err := storepostgres.NewRuleExecutionRepository(pool).ListByDecision(ctx, tenant, decisionID)
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored = %#v, %v", stored, err)
	}
	for _, exec := range stored {
		if exec.Outcome != "skipped" || exec.SkipReason != "gte left operand is null (z_score insufficient_history)" {
			t.Fatalf("stored %s = %q %q", exec.RuleName, exec.Outcome, exec.SkipReason)
		}
		comparison := findEvaluation(exec.Evaluation, "gte")
		if comparison == nil || comparison.Details["null_reason"] != asteval.NullReasonNullOperand {
			t.Fatalf("stored %s comparison evidence = %#v", exec.RuleName, comparison)
		}
		if reasons, _ := comparison.Details["operand_null_reasons"].(map[string]any); reasons["left operand"] != "insufficient_history" {
			t.Fatalf("stored %s operand reasons = %#v", exec.RuleName, comparison.Details)
		}
		stat := findEvaluation(exec.Evaluation, "z_score")
		if stat == nil || stat.Details["null_reason"] != "insufficient_history" || stat.Details["sample_count"] != 3.0 {
			t.Fatalf("stored %s z_score evidence = %#v", exec.RuleName, stat)
		}
	}
	// Storage: the tree is one JSONB value per execution, as for no_hit.
	var maxBytes int
	if err := pool.QueryRow(ctx, `SELECT max(octet_length(evaluation::text)) FROM core.rule_executions WHERE decision_id = $1`, decisionID).Scan(&maxBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("skipped z_score execution evidence: %d bytes", maxBytes)
	if maxBytes > 8192 {
		t.Fatalf("skipped evidence %d bytes, expected a profile-sized tree", maxBytes)
	}
	if items, err := storepostgres.NewRuleExecutionRepository(pool).ListByDecision(ctx, other, decisionID); err != nil || len(items) != 0 {
		t.Fatalf("cross-tenant read: %#v %v", items, err)
	}
}

func findEvaluation(node *domainast.EvaluationNode, function string) *domainast.EvaluationNode {
	if node == nil {
		return nil
	}
	if node.Function == function {
		return node
	}
	for i := range node.Children {
		if found := findEvaluation(&node.Children[i], function); found != nil {
			return found
		}
	}
	for name := range node.NamedChildren {
		child := node.NamedChildren[name]
		if found := findEvaluation(&child, function); found != nil {
			return found
		}
	}
	return nil
}

// TestIntegrationDraftsUseLatestSemantics: every new draft, including one
// cloned from an older iteration, is pinned to v3; the source iteration and
// rows created before semantics existed keep theirs.
func TestIntegrationDraftsUseLatestSemantics(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, scenarioID := uuid.NewString(), uuid.NewString()
	legacyID, v2ID := uuid.NewString(), uuid.NewString()
	f.exec(t, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'semantics', 'transactions', now(), now())`, scenarioID, tenant)
	// Column default: an iteration stored before evaluation_semantics existed.
	f.exec(t, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, created_at) VALUES ($1, $2, $3, 1, 'committed', now())`, legacyID, scenarioID, tenant)
	f.exec(t, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, evaluation_semantics, created_at) VALUES ($1, $2, $3, 2, 'committed', 'v2', now())`, v2ID, scenarioID, tenant)
	f.exec(t, `INSERT INTO core.rules (id, iteration_id, tenant_id, name, formula, created_at, updated_at) VALUES ($1, $2, $3, 'r', '{"constant":true}', now(), now())`, uuid.NewString(), v2ID, tenant)

	repo := storepostgres.NewScenarioIterationRepository(pool)
	svc := NewIterationService(storepostgres.NewTransactionManager(pool), uuidIDGenerator{}, ruleTestClock{now: time.Now().UTC()}, repo, storepostgres.NewRuleRepository(pool), nil)

	draft, err := svc.CreateDraft(ctx, tenant, scenarioID)
	if err != nil || draft.EvaluationSemantics != scenario.EvaluationSemanticsV3 {
		t.Fatalf("CreateDraft = %q, %v; want v3", draft.EvaluationSemantics, err)
	}
	for _, source := range []string{legacyID, v2ID} {
		clone, err := svc.CreateDraftFromIteration(ctx, tenant, scenarioID, source)
		if err != nil || clone.EvaluationSemantics != scenario.EvaluationSemanticsV3 {
			t.Fatalf("clone of %s = %q, %v; want v3", source, clone.EvaluationSemantics, err)
		}
		stored, err := repo.GetByID(ctx, tenant, scenarioID, clone.ID)
		if err != nil || stored.EvaluationSemantics != scenario.EvaluationSemanticsV3 {
			t.Fatalf("stored clone = %q, %v", stored.EvaluationSemantics, err)
		}
	}
	for id, want := range map[string]string{legacyID: "v1", v2ID: "v2"} {
		stored, err := repo.GetByID(ctx, tenant, scenarioID, id)
		if err != nil || stored.EvaluationSemantics != want {
			t.Fatalf("published iteration %s = %q, %v; want %s unchanged", id, stored.EvaluationSemantics, err, want)
		}
	}
}
