package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// TestIntegrationTestRunLiveVsDraftComparison runs test-run evaluations of a
// v2 live iteration against a v3 draft through TestRunService with the real
// repositories (migration 000045): categories and counts, keyset pages,
// trees stored only for differing executions, tenant and test-run scoping,
// and rollback of the phantom decision when the comparison insert fails.
func TestIntegrationTestRunLiveVsDraftComparison(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, other := uuid.NewString(), uuid.NewString()
	scenarioID, liveID, draftID := uuid.NewString(), uuid.NewString(), uuid.NewString()

	field := func(name string) domainast.Node {
		return domainast.Node{Function: "field_ref", NamedChildren: map[string]domainast.Node{"field": {Constant: name}}}
	}
	formula := func(node domainast.Node) []byte { raw, _ := json.Marshal(node); return raw }
	trueFormula := formula(domainast.Node{Constant: true})
	draftTrigger := formula(domainast.Node{Function: "gt", Children: []domainast.Node{field("amount"), {Constant: 20.0}}})
	// not(eq(null, "card")): v2 true (hit), v3 null (skipped).
	notCard := formula(domainast.Node{Function: "not", Children: []domainast.Node{{Function: "eq", Children: []domainast.Node{field("optional_field"), {Constant: "card"}}}}})
	big := formula(domainast.Node{Function: "gt", Children: []domainast.Node{field("amount"), {Constant: 1000.0}}})
	small := formula(domainast.Node{Function: "gt", Children: []domainast.Node{field("amount"), {Constant: 10.0}}})

	f.exec(t, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'comparison', 'transactions', now(), now())`, scenarioID, tenant)
	insertIteration := `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, trigger_formula, score_review_threshold, score_block_and_review_threshold, score_decline_threshold, evaluation_semantics, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 10, 20, 30, $7, now())`
	f.exec(t, insertIteration, liveID, scenarioID, tenant, 1, "committed", trueFormula, "v2")
	f.exec(t, insertIteration, draftID, scenarioID, tenant, 2, "draft", draftTrigger, "v3")
	f.exec(t, `UPDATE core.scenarios SET live_iteration_id = $1 WHERE id = $2`, liveID, scenarioID)
	insertRule := `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now())`
	f.exec(t, insertRule, uuid.NewString(), liveID, tenant, 1, "not card", notCard, 30, "s-card")
	f.exec(t, insertRule, uuid.NewString(), liveID, tenant, 2, "big", big, 5, "s-big")
	f.exec(t, insertRule, uuid.NewString(), draftID, tenant, 1, "not card (v3)", notCard, 30, "s-card")
	f.exec(t, insertRule, uuid.NewString(), draftID, tenant, 2, "big", big, 5, "s-big")
	f.exec(t, insertRule, uuid.NewString(), draftID, tenant, 3, "small", small, 1, "s-small")

	model := &publicationDataModelReader{model: ports.TenantModel{RevisionID: "rev-1", RecordLookupField: "object_id", Tables: map[string]ports.TenantModelTable{
		"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
			"object_id":      {Name: "object_id", Type: "string"},
			"optional_field": {Name: "optional_field", Type: "string", Nullable: true},
			"amount":         {Name: "amount", Type: "float"},
		}},
	}}}
	svc := NewTestRunService(storepostgres.NewTransactionManager(pool), uuidIDGenerator{}, systemClockForTests{},
		storepostgres.NewScenarioRepository(pool), storepostgres.NewScenarioIterationRepository(pool), storepostgres.NewRuleRepository(pool),
		model, stubTenantDataReader{}, decisionCreateRepoStub{}, storepostgres.NewTestRunRepository(pool),
		storepostgres.NewPhantomDecisionRepository(pool), storepostgres.NewPhantomRuleExecutionRepository(pool),
		stubCustomListRepo{}, stubRecordTagRepo{}, stubRiskRepo{}, stubIPFlagRepo{}, "enabled", []string{"count"}, 2)
	svc.SetComparisonRepository(storepostgres.NewTestRunComparisonRepository(pool))

	run, err := svc.Create(ctx, tenant, scenarioID, draftID, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	evaluate := func(objectID string, optional any, amount float64) TestRunEvaluationResult {
		t.Helper()
		res, err := svc.Evaluate(ctx, tenant, run.ID, DecisionEvaluationRequest{ObjectID: objectID, ObjectType: "transactions",
			Fields: map[string]any{"object_id": objectID, "optional_field": optional, "amount": amount}})
		if err != nil {
			t.Fatalf("%s: %v", objectID, err)
		}
		return res
	}

	// Null optional field: live hits "not card" (decline 30), the v3 draft
	// skips it and hits "small" (approve 1).
	a := evaluate("txn-a", nil, 50)
	cmp := a.SemanticsParity.LiveVsDraft
	if cmp == nil || cmp.Category != decision.OutcomeChangeOutcome || cmp.LiveSemantics != "v2" || cmp.DraftSemantics != "v3" || cmp.LiveOutcome != "decline" || cmp.DraftOutcome != "approve" {
		t.Fatalf("txn-a comparison %#v", cmp)
	}
	if a.SemanticsParity.Error != "" || a.SemanticsParity.V3Triggered != true {
		t.Fatalf("txn-a parity %#v", a.SemanticsParity)
	}
	if len(cmp.RuleChanges) != 2 || cmp.RuleChanges[0].MatchedBy != "stable_rule_id" || cmp.RuleChanges[0].LiveOutcome != "hit" || cmp.RuleChanges[0].DraftOutcome != "skipped" ||
		cmp.RuleChanges[1].RuleName != "small" || cmp.RuleChanges[1].LiveOutcome != RuleOutcomeAbsent {
		t.Fatalf("txn-a rule changes %#v", cmp.RuleChanges)
	}
	// "card": both no_hit on "not card"; only the new rule differs.
	b := evaluate("txn-b", "card", 50)
	if b.SemanticsParity.LiveVsDraft.Category != decision.OutcomeChangeScore {
		t.Fatalf("txn-b %#v", b.SemanticsParity.LiveVsDraft)
	}
	// amount 5: the draft trigger does not fire.
	c := evaluate("txn-c", "card", 5)
	if c.SemanticsParity.LiveVsDraft.Category != decision.OutcomeChangeTrigger || c.Phantom.Triggered {
		t.Fatalf("txn-c %#v", c.SemanticsParity.LiveVsDraft)
	}
	evaluate("txn-d", nil, 60)

	changes, err := svc.OutcomeChanges(ctx, tenant, run.ID, ports.TestRunComparisonListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if changes.Total != 4 || changes.Counts[decision.OutcomeChangeOutcome] != 2 || changes.Counts[decision.OutcomeChangeScore] != 1 ||
		changes.Counts[decision.OutcomeChangeTrigger] != 1 || changes.Counts[decision.OutcomeChangeNone] != 0 || len(changes.Counts) != 5 || changes.Items != nil {
		t.Fatalf("counts %#v", changes)
	}
	page, err := svc.OutcomeChanges(ctx, tenant, run.ID, ports.TestRunComparisonListFilter{Category: decision.OutcomeChangeOutcome, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].ObjectID != "txn-d" || page.NextCursor == nil {
		t.Fatalf("first page %#v %v", page, err)
	}
	next, err := svc.OutcomeChanges(ctx, tenant, run.ID, *page.NextCursor)
	if err != nil || len(next.Items) != 1 || next.Items[0].ObjectID != "txn-a" || next.NextCursor != nil || next.Items[0].PhantomDecisionID == nil {
		t.Fatalf("second page %#v %v", next, err)
	}
	trigger, err := svc.OutcomeChanges(ctx, tenant, run.ID, ports.TestRunComparisonListFilter{Category: decision.OutcomeChangeTrigger, Limit: 10})
	if err != nil || len(trigger.Items) != 1 || trigger.Items[0].PhantomDecisionID != nil || trigger.Items[0].DraftTriggered {
		t.Fatalf("trigger page %#v %v", trigger, err)
	}

	// Stored trees: only the differing executions of txn-a.
	execs, found, err := svc.PhantomRuleExecutions(ctx, tenant, run.ID, *next.Items[0].PhantomDecisionID)
	if err != nil || !found || len(execs) != 3 {
		t.Fatalf("phantom executions %#v %v %v", execs, found, err)
	}
	for _, exec := range execs {
		differs := exec.RuleName != "big"
		if differs != (exec.Evaluation != nil) || differs != (exec.LiveOutcome != "") {
			t.Fatalf("%s: live_outcome %q, tree %v", exec.RuleName, exec.LiveOutcome, exec.Evaluation != nil)
		}
	}
	if execs[0].LiveOutcome != "hit" || findEvaluation(execs[0].Evaluation, "eq") == nil {
		t.Fatalf("stored tree for the null comparison: %#v", execs[0])
	}
	if a.Phantom.RuleExecutions[0].Evaluation == nil || a.Phantom.RuleExecutions[1].Evaluation != nil {
		t.Fatalf("evaluate response trees: %#v", a.Phantom.RuleExecutions)
	}
	var treeBytes int
	if err := pool.QueryRow(ctx, `SELECT coalesce(max(octet_length(evaluation::text)), 0) FROM core.phantom_rule_executions WHERE phantom_decision_id = $1`, *next.Items[0].PhantomDecisionID).Scan(&treeBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("largest stored phantom evaluation tree: %d bytes", treeBytes)

	// Tenant and test-run scoping.
	if _, err := svc.OutcomeChanges(ctx, other, run.ID, ports.TestRunComparisonListFilter{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cross-tenant counts: %v", err)
	}
	if items, found, err := svc.PhantomRuleExecutions(ctx, other, run.ID, *next.Items[0].PhantomDecisionID); err != nil || found || items != nil {
		t.Fatalf("cross-tenant phantom executions: %v %v %v", items, found, err)
	}
	if _, found, err := svc.PhantomRuleExecutions(ctx, tenant, uuid.NewString(), *next.Items[0].PhantomDecisionID); err != nil || found {
		t.Fatalf("other test run's phantom executions: %v %v", found, err)
	}
	counts, err := storepostgres.NewTestRunComparisonRepository(pool).CountByCategory(ctx, other, run.ID)
	if err != nil || counts[decision.OutcomeChangeOutcome] != 0 {
		t.Fatalf("cross-tenant repository counts %#v %v", counts, err)
	}

	// Rollback: a comparison that names another tenant's test run violates
	// the (tenant_id, test_run_id) foreign key, and the phantom decision
	// written earlier in the same transaction is rolled back with it.
	phantomID := uuid.NewString()
	err = storepostgres.NewTransactionManager(pool).Run(ctx, func(store ports.MutationStore) error {
		if _, err := store.PhantomDecisions().Create(ctx, decision.PhantomDecision{ID: phantomID, TestRunID: run.ID, TenantID: tenant, ScenarioID: scenarioID,
			ScenarioIterationID: draftID, ObjectID: "txn-x", ObjectType: "transactions", Outcome: decision.OutcomeApprove, Triggered: true, CreatedAt: time.Now()}); err != nil {
			return err
		}
		return store.TestRunComparisons().Create(ctx, decision.TestRunComparison{ID: uuid.NewString(), TenantID: other, TestRunID: run.ID, PhantomDecisionID: &phantomID,
			ObjectID: "txn-x", Category: decision.OutcomeChangeNone, LiveSemantics: "v2", DraftSemantics: "v3", CreatedAt: time.Now()})
	})
	if err == nil {
		t.Fatal("comparison for another tenant's test run was accepted")
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.phantom_decisions WHERE id = $1`, phantomID).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("phantom decision survived the rollback: %d %v", leaked, err)
	}
}

// TestIntegrationTestRunLiveOnlyRuleChanges: a live rule with no draft
// counterpart is part of changed_rule_count but has no phantom rule
// execution. The comparison now stores it (migration 000051), so the count
// equals the stored changed executions plus the live-only changes, and the
// rule-executions read returns both. Also checks the 000051 down/up cycle.
func TestIntegrationTestRunLiveOnlyRuleChanges(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, other := uuid.NewString(), uuid.NewString()
	scenarioID, liveID, draftID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	formula := func(node domainast.Node) []byte { raw, _ := json.Marshal(node); return raw }
	amountOver := func(limit float64) []byte {
		return formula(domainast.Node{Function: "gt", Children: []domainast.Node{
			{Function: "field_ref", NamedChildren: map[string]domainast.Node{"field": {Constant: "amount"}}}, {Constant: limit}}})
	}
	trueFormula := formula(domainast.Node{Constant: true})
	f.exec(t, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'live only', 'transactions', now(), now())`, scenarioID, tenant)
	insertIteration := `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, trigger_formula, score_review_threshold, score_block_and_review_threshold, score_decline_threshold, evaluation_semantics, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 10, 20, 30, 'v3', now())`
	f.exec(t, insertIteration, liveID, scenarioID, tenant, 1, "committed", trueFormula)
	f.exec(t, insertIteration, draftID, scenarioID, tenant, 2, "draft", trueFormula)
	f.exec(t, `UPDATE core.scenarios SET live_iteration_id = $1 WHERE id = $2`, liveID, scenarioID)
	insertRule := `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now())`
	retiredID := uuid.NewString()
	f.exec(t, insertRule, uuid.NewString(), liveID, tenant, 1, "large", amountOver(100), 5, "s-large")
	f.exec(t, insertRule, retiredID, liveID, tenant, 2, "retired", amountOver(10), 3, "s-retired")
	f.exec(t, insertRule, uuid.NewString(), draftID, tenant, 1, "large", amountOver(40), 5, "s-large")

	model := &publicationDataModelReader{model: ports.TenantModel{RevisionID: "rev-1", RecordLookupField: "object_id", Tables: map[string]ports.TenantModelTable{
		"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
			"object_id": {Name: "object_id", Type: "string"},
			"amount":    {Name: "amount", Type: "float"},
		}},
	}}}
	svc := NewTestRunService(storepostgres.NewTransactionManager(pool), uuidIDGenerator{}, systemClockForTests{},
		storepostgres.NewScenarioRepository(pool), storepostgres.NewScenarioIterationRepository(pool), storepostgres.NewRuleRepository(pool),
		model, stubTenantDataReader{}, decisionCreateRepoStub{}, storepostgres.NewTestRunRepository(pool),
		storepostgres.NewPhantomDecisionRepository(pool), storepostgres.NewPhantomRuleExecutionRepository(pool),
		stubCustomListRepo{}, stubRecordTagRepo{}, stubRiskRepo{}, stubIPFlagRepo{}, "enabled", []string{"count"}, 2)
	svc.SetComparisonRepository(storepostgres.NewTestRunComparisonRepository(pool))
	run, err := svc.Create(ctx, tenant, scenarioID, draftID, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// amount 50: live "large" no_hit, "retired" hit (live only); draft "large" hit.
	res, err := svc.Evaluate(ctx, tenant, run.ID, DecisionEvaluationRequest{ObjectID: "txn-1", ObjectType: "transactions",
		Fields: map[string]any{"object_id": "txn-1", "amount": 50.0}})
	if err != nil {
		t.Fatal(err)
	}
	if cmp := res.SemanticsParity.LiveVsDraft; cmp == nil || len(cmp.RuleChanges) != 2 {
		t.Fatalf("rule changes %#v", cmp)
	}
	page, err := svc.OutcomeChanges(ctx, tenant, run.ID, ports.TestRunComparisonListFilter{Category: decision.OutcomeChangeScore, Limit: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("score page %#v %v", page, err)
	}
	item := page.Items[0]
	if item.ChangedRuleCount != 2 || item.LiveOnlyRuleCount == nil || *item.LiveOnlyRuleCount != 1 || item.PhantomDecisionID == nil {
		t.Fatalf("comparison %#v", item)
	}
	execs, found, err := svc.PhantomRuleExecutions(ctx, tenant, run.ID, *item.PhantomDecisionID)
	if err != nil || !found {
		t.Fatalf("executions %v %v", found, err)
	}
	changedExecs := 0
	for _, exec := range execs {
		if exec.LiveOutcome != "" {
			changedExecs++
		}
	}
	liveOnly, found, err := svc.LiveOnlyRuleChanges(ctx, tenant, run.ID, *item.PhantomDecisionID)
	if err != nil || !found || liveOnly.Count == nil || len(liveOnly.Rules) != 1 {
		t.Fatalf("live-only %#v %v %v", liveOnly, found, err)
	}
	if changedExecs+*liveOnly.Count != item.ChangedRuleCount {
		t.Fatalf("changed_rule_count %d != %d changed executions + %d live-only", item.ChangedRuleCount, changedExecs, *liveOnly.Count)
	}
	if got := liveOnly.Rules[0]; got != (decision.LiveOnlyRuleChange{RuleName: "retired", LiveRuleID: retiredID, StableRuleID: "s-retired", LiveOutcome: "hit"}) {
		t.Fatalf("live-only rule %#v", got)
	}
	// Tenant and test-run scoping of the new read.
	if _, found, err := svc.LiveOnlyRuleChanges(ctx, other, run.ID, *item.PhantomDecisionID); err != nil || found {
		t.Fatalf("cross-tenant live-only read: %v %v", found, err)
	}
	if _, found, err := svc.LiveOnlyRuleChanges(ctx, tenant, uuid.NewString(), *item.PhantomDecisionID); err != nil || found {
		t.Fatalf("other test run's live-only read: %v %v", found, err)
	}
	// The database refuses a live-only count above changed_rule_count.
	bad := 3
	err = storepostgres.NewTestRunComparisonRepository(pool).Create(ctx, decision.TestRunComparison{ID: uuid.NewString(), TenantID: tenant, TestRunID: run.ID,
		ObjectID: "txn-x", Category: decision.OutcomeChangeNone, LiveSemantics: "v3", DraftSemantics: "v3", ChangedRuleCount: 2, LiveOnlyRuleCount: &bad, CreatedAt: time.Now()})
	if err == nil {
		t.Fatal("live_only_rule_count above changed_rule_count accepted")
	}

	// 000051 down drops the columns and the reads still work without them
	// being written; up restores them with legacy rows reading as unknown.
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "migrations", "metadata")
	apply := func(name string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		execOrFatal(t, pool, string(raw))
	}
	columns := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM information_schema.columns WHERE table_schema = 'core' AND table_name = 'test_run_comparisons'
			AND column_name IN ('live_only_rule_count', 'live_only_rules')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	apply("000051_test_run_comparison_live_only_rules.down.sql")
	if n := columns(); n != 0 {
		t.Fatalf("columns after down: %d", n)
	}
	apply("000051_test_run_comparison_live_only_rules.up.sql")
	apply("000051_test_run_comparison_live_only_rules.up.sql") // idempotent
	if n := columns(); n != 2 {
		t.Fatalf("columns after up: %d", n)
	}
	legacy, found, err := svc.LiveOnlyRuleChanges(ctx, tenant, run.ID, *item.PhantomDecisionID)
	if err != nil || !found || legacy.Count != nil || legacy.Rules != nil {
		t.Fatalf("pre-000051 row after re-apply: %#v %v %v", legacy, found, err)
	}
}

type systemClockForTests struct{}

func (systemClockForTests) Now() time.Time { return time.Now().UTC() }
