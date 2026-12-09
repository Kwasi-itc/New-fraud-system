package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

func TestEvaluateRulesPreservesOrderAndSnoozes(t *testing.T) {
	t.Parallel()

	snoozeGroupID := "sg-1"
	rules := []scenario.Rule{
		{
			ID:            "rule-1",
			Name:          "matched",
			ScoreModifier: 30,
			Formula:       []byte(`{"function":"eq","children":[{"constant":"review"},{"constant":"review"}]}`),
		},
		{
			ID:            "rule-2",
			Name:          "snoozed",
			ScoreModifier: 50,
			SnoozeGroupID: &snoozeGroupID,
			Formula:       []byte(`{"constant":true}`),
		},
		{
			ID:            "rule-3",
			Name:          "not-matched",
			ScoreModifier: 70,
			Formula:       []byte(`{"constant":false}`),
		},
	}

	results, err := evaluateRules(
		context.Background(),
		rules,
		asteval.Runtime{TenantID: "tenant-1", ObjectID: "obj-1", ObjectType: "transactions", Fields: map[string]any{}},
		map[string]struct{}{snoozeGroupID: {}},
		2,
	)
	if err != nil {
		t.Fatalf("evaluateRules() error = %v", err)
	}
	if len(results) != len(rules) {
		t.Fatalf("evaluateRules() len = %d, want %d", len(results), len(rules))
	}

	if results[0].Rule.ID != "rule-1" || !results[0].Matched || results[0].Snoozed {
		t.Fatalf("unexpected result[0] = %#v", results[0])
	}
	if results[0].Evaluation == nil {
		t.Fatalf("result[0].Evaluation = nil, want captured evidence")
	}
	if got := results[0].Evaluation.ReturnValue; got != true {
		t.Fatalf("result[0].Evaluation.ReturnValue = %#v, want true", got)
	}
	if results[1].Rule.ID != "rule-2" || results[1].Matched || !results[1].Snoozed {
		t.Fatalf("unexpected result[1] = %#v", results[1])
	}
	if results[1].Evaluation != nil {
		t.Fatalf("result[1].Evaluation = %#v, want nil for snoozed rule", results[1].Evaluation)
	}
	if results[2].Rule.ID != "rule-3" || results[2].Matched || results[2].Snoozed {
		t.Fatalf("unexpected result[2] = %#v", results[2])
	}
	if results[2].Evaluation == nil || results[2].Evaluation.ReturnValue != false {
		t.Fatalf("result[2].Evaluation = %#v, want evidence with false result", results[2].Evaluation)
	}
}

func TestEvaluateRulesSkipsNullOperandFailureAndContinues(t *testing.T) {
	t.Parallel()

	rules := []scenario.Rule{
		{
			ID:            "null-median",
			Name:          "baseline multiplication",
			ScoreModifier: 100,
			Formula:       []byte(`{"function":"gte","children":[{"function":"field_ref","named_children":{"field":{"constant":"amount"}}},{"function":"multiply","children":[{"function":"field_ref","named_children":{"field":{"constant":"user_median_amount_90d"}}},{"constant":10}]}]}`),
		},
		{
			ID:            "null-check",
			Name:          "explicit null check",
			ScoreModifier: 5,
			Formula:       []byte(`{"function":"is_null","children":[{"function":"field_ref","named_children":{"field":{"constant":"user_median_amount_90d"}}}]}`),
		},
		{
			ID:            "independent-hit",
			Name:          "independent rule",
			ScoreModifier: 10,
			Formula:       []byte(`{"constant":true}`),
		},
		{
			ID:      "null-boolean-child",
			Name:    "nullable boolean child",
			Formula: []byte(`{"function":"and","children":[{"function":"is_multiple_of","named_children":{"value":{"function":"field_ref","named_children":{"field":{"constant":"user_median_amount_90d"}}},"divider":{"constant":2}}},{"constant":true}]}`),
		},
	}

	results, err := evaluateRules(
		context.Background(),
		rules,
		asteval.Runtime{Fields: map[string]any{"amount": 200.0, "user_median_amount_90d": nil}},
		nil,
		2,
	)
	if err != nil {
		t.Fatalf("evaluateRules() error = %v", err)
	}
	// A skipped rule keeps the evaluated part of its tree (it used to be
	// dropped, losing the null_reason evidence).
	if !results[0].Skipped || results[0].Matched || results[0].Evaluation == nil {
		t.Fatalf("null-dependent rule result = %#v, want skipped without a match, with evidence", results[0])
	}
	if multiply := results[0].Evaluation.Children[1]; multiply.Details["null_reason"] != asteval.NullReasonNullOperand {
		t.Fatalf("skipped evidence = %#v, want the multiply node marked null", results[0].Evaluation)
	}
	if results[0].SkipReason != "multiply left operand is null" {
		t.Fatalf("skip reason = %q, want multiply left operand is null", results[0].SkipReason)
	}
	if results[1].Skipped || !results[1].Matched {
		t.Fatalf("explicit null-check result = %#v, want a regular hit", results[1])
	}
	if results[2].Skipped || !results[2].Matched {
		t.Fatalf("independent result = %#v, want an ordinary hit", results[2])
	}
	if !results[3].Skipped || results[3].SkipReason != "and child 1 is null" {
		t.Fatalf("nullable boolean result = %#v, want a null-caused skip", results[3])
	}
}

func TestEvaluateRulesDoesNotSkipNonNullTypeErrors(t *testing.T) {
	t.Parallel()

	rules := []scenario.Rule{{
		ID:      "invalid-type",
		Name:    "invalid numeric operand",
		Formula: []byte(`{"function":"multiply","children":[{"function":"field_ref","named_children":{"field":{"constant":"user_median_amount_90d"}}},{"constant":10}]}`),
	}}
	_, err := evaluateRules(
		context.Background(),
		rules,
		asteval.Runtime{Fields: map[string]any{"user_median_amount_90d": "not-a-number"}},
		nil,
		1,
	)
	if err == nil || errors.As(err, new(*asteval.NullOperandError)) {
		t.Fatalf("evaluateRules() error = %v, want a fatal non-null type error", err)
	}
}

func TestShouldSuppressRuleCancellation(t *testing.T) {
	t.Parallel()

	t.Run("suppresses sibling cancellation with richer cause", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancelCause(context.Background())
		cause := fmt.Errorf("aggregate pushdown failed: unexpected status from ingestion-service: 429")
		cancel(cause)

		if !shouldSuppressRuleCancellation(ctx, context.Canceled) {
			t.Fatalf("shouldSuppressRuleCancellation() = false, want true")
		}
	})

	t.Run("does not suppress plain parent cancellation", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if shouldSuppressRuleCancellation(ctx, context.Canceled) {
			t.Fatalf("shouldSuppressRuleCancellation() = true, want false")
		}
	})

	t.Run("does not suppress non-cancellation errors", func(t *testing.T) {
		t.Parallel()

		if shouldSuppressRuleCancellation(context.Background(), fmt.Errorf("boom")) {
			t.Fatalf("shouldSuppressRuleCancellation() = true, want false")
		}
	})
}

func TestNoHitExecutionPreservesShortCircuitEvidence(t *testing.T) {
	t.Parallel()
	rules := []scenario.Rule{{
		ID: "no-hit", Name: "short circuit", ScoreModifier: 50,
		Formula: []byte(`{"function":"and","children":[{"function":"gt","children":[{"constant":200},{"constant":300}]},{"function":"unknown_function"}]}`),
	}}
	results, err := evaluateRules(context.Background(), rules, asteval.Runtime{}, nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	result := results[0]
	execution := newRuleExecution(time.Now(), "decision-1", result.Rule, result.Matched, result.Evaluation)
	if execution.Outcome != "no_hit" || execution.Evaluation == nil {
		t.Fatalf("expected no-hit execution with evidence, got %#v", execution)
	}
	evidence := execution.Evaluation
	if evidence.ReturnValue != false || len(evidence.Children) != 2 {
		t.Fatalf("unexpected evidence: %#v", evidence)
	}
	if evidence.Children[0].ReturnValue != false || !evidence.Children[1].Skipped {
		t.Fatalf("expected false comparison followed by skipped condition: %#v", evidence.Children)
	}
}

func TestEvaluateScenarioRetainsNoHitEvidenceAndScore(t *testing.T) {
	t.Parallel()
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			rules := []scenario.Rule{{ID: "no-hit", Name: "no hit", ScoreModifier: 100, Formula: []byte(`{"constant":false}`)}}
			wantScore := 0
			if mixed {
				rules = append(rules, scenario.Rule{ID: "hit", Name: "hit", ScoreModifier: 10, Formula: []byte(`{"constant":true}`)})
				wantScore = 10
			}
			result, err := evaluateScenarioByIteration(
				context.Background(),
				ruleTestIDGen{value: uuid.MustParse("11111111-1111-1111-1111-111111111111")},
				ruleTestClock{now: time.Now()}, "tenant-1", "scenario-1", "iter-1",
				DecisionEvaluationRequest{ObjectID: "txn-1", ObjectType: "transactions", Fields: map[string]any{"object_id": "txn-1"}},
				scenarioIterationRepoStub{iteration: scenario.Iteration{
					ID: "iter-1", ScenarioID: "scenario-1", TenantID: "tenant-1",
					TriggerFormula: []byte(`{"constant":true}`), ScoreReviewThreshold: intPtrTest(50),
				}},
				ruleRepoStub{rules: rules},
				dataModelReaderStub{model: ports.TenantModel{
					RevisionID: "rev-1", RecordLookupField: "object_id",
					Tables: map[string]ports.TenantModelTable{"transactions": {
						Name: "transactions", Fields: map[string]ports.TenantModelField{
							"object_id": {Name: "object_id", Type: "string"},
						},
					}},
				}},
				stubTenantDataReader{}, stubDecisionRepo{}, nil, nil, nil, nil,
				asteval.AggregatePushdownModeEnabled, nil, 2,
			)
			if err != nil {
				t.Fatal(err)
			}
			if result.Decision == nil || result.Decision.Score != wantScore || result.Decision.Outcome != "approve" {
				t.Fatalf("unexpected decision: %#v", result.Decision)
			}
			if len(result.RuleExecutions) != len(rules) {
				t.Fatalf("got %d executions, want %d", len(result.RuleExecutions), len(rules))
			}
			for i, execution := range result.RuleExecutions {
				if execution.Evaluation == nil || execution.Evaluation.ReturnValue != (i == 1) {
					t.Fatalf("unexpected execution evidence: %#v", execution)
				}
			}
		})
	}
}

func TestEvaluateScenarioRecordsNullDependentRuleAsSkipped(t *testing.T) {
	t.Parallel()

	result, err := evaluateScenarioByIteration(
		context.Background(),
		ruleTestIDGen{value: uuid.MustParse("33333333-3333-3333-3333-333333333333")},
		ruleTestClock{now: time.Now()},
		"tenant-1",
		"scenario-1",
		"iter-1",
		DecisionEvaluationRequest{
			ObjectID:   "txn-1",
			ObjectType: "transactions",
			Fields: map[string]any{
				"object_id":              "txn-1",
				"amount":                 200.0,
				"user_median_amount_90d": nil,
			},
		},
		scenarioIterationRepoStub{iteration: scenario.Iteration{
			ID: "iter-1", ScenarioID: "scenario-1", TenantID: "tenant-1",
			TriggerFormula: []byte(`{"constant":true}`), ScoreReviewThreshold: intPtrTest(50),
		}},
		ruleRepoStub{rules: []scenario.Rule{
			{
				ID: "baseline", Name: "baseline", ScoreModifier: 100,
				Formula: []byte(`{"function":"gte","children":[{"function":"field_ref","named_children":{"field":{"constant":"amount"}}},{"function":"multiply","children":[{"function":"field_ref","named_children":{"field":{"constant":"user_median_amount_90d"}}},{"constant":10}]}]}`),
			},
			{ID: "independent", Name: "independent", ScoreModifier: 10, Formula: []byte(`{"constant":true}`)},
		}},
		dataModelReaderStub{model: ports.TenantModel{
			RevisionID: "rev-1", RecordLookupField: "object_id",
			Tables: map[string]ports.TenantModelTable{"transactions": {
				Name: "transactions", Fields: map[string]ports.TenantModelField{
					"object_id":              {Name: "object_id", Type: "string"},
					"amount":                 {Name: "amount", Type: "float"},
					"user_median_amount_90d": {Name: "user_median_amount_90d", Type: "float", Nullable: true},
				},
			}},
		}},
		stubTenantDataReader{}, stubDecisionRepo{}, nil, nil, nil, nil,
		asteval.AggregatePushdownModeEnabled, nil, 2,
	)
	if err != nil {
		t.Fatalf("evaluateScenarioByIteration() error = %v", err)
	}
	if result.Decision == nil || result.Decision.Score != 10 || result.Decision.Outcome != decision.OutcomeApprove {
		t.Fatalf("decision = %#v, want approved with score 10", result.Decision)
	}
	if len(result.RuleExecutions) != 2 {
		t.Fatalf("got %d rule executions, want 2", len(result.RuleExecutions))
	}
	if result.RuleExecutions[0].Outcome != "skipped" ||
		result.RuleExecutions[0].SkipReason != "multiply left operand is null" ||
		result.RuleExecutions[0].ScoreModifier != 100 {
		t.Fatalf("null-dependent execution = %#v, want skipped with reason and configured modifier", result.RuleExecutions[0])
	}
	if result.RuleExecutions[1].Outcome != "hit" {
		t.Fatalf("independent execution = %#v, want hit", result.RuleExecutions[1])
	}
}

func TestEvaluateScenarioByIterationSupportsAdvancedAggregationRules(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 26, 12, 0, 0, 0, time.UTC)
	result, err := evaluateScenarioByIteration(
		context.Background(),
		ruleTestIDGen{value: uuid.MustParse("11111111-1111-1111-1111-111111111111")},
		ruleTestClock{now: now},
		"tenant-1",
		"scenario-1",
		"iter-1",
		DecisionEvaluationRequest{
			ObjectID:   "txn-1",
			ObjectType: "transactions",
			Fields: map[string]any{
				"object_id":  "txn-1",
				"owner_id":   "customer-1",
				"created_at": now.Format(time.RFC3339),
			},
		},
		scenarioIterationRepoStub{
			iteration: scenario.Iteration{
				ID:                           "iter-1",
				ScenarioID:                   "scenario-1",
				TenantID:                     "tenant-1",
				Status:                       scenario.IterationStatusCommitted,
				TriggerFormula:               []byte(`{"constant":true}`),
				ScoreReviewThreshold:         intPtrTest(10),
				ScoreBlockAndReviewThreshold: intPtrTest(20),
				ScoreDeclineThreshold:        intPtrTest(30),
			},
		},
		ruleRepoStub{
			rules: []scenario.Rule{
				{
					ID:            "rule-agg",
					Name:          "recent-distinct-activity",
					ScoreModifier: 15,
					Formula: []byte(`{
						"function":"eq",
						"children":[
							{
								"function":"Aggregator",
								"named_children":{
									"tableName":{"constant":"transactions"},
									"fieldName":{"constant":"object_id"},
									"aggregator":{"constant":"COUNT_DISTINCT"},
									"filters":{
										"function":"List",
										"children":[
											{
												"function":"Filter",
												"named_children":{
													"tableName":{"constant":"transactions"},
													"fieldName":{"constant":"owner_id"},
													"operator":{"constant":"="},
													"value":{"function":"Payload","children":[{"constant":"owner_id"}]}
												}
											},
											{
												"function":"Filter",
												"named_children":{
													"tableName":{"constant":"transactions"},
													"fieldName":{"constant":"created_at"},
													"operator":{"constant":">="},
													"value":{
														"function":"TimeAdd",
														"named_children":{
															"timestampField":{"function":"Payload","children":[{"constant":"created_at"}]},
															"duration":{"constant":"PT24H"},
															"sign":{"constant":"-"}
														}
													}
												}
											}
										]
									}
								}
							},
							{"constant":2}
						]
					}`),
				},
			},
		},
		dataModelReaderStub{
			model: ports.TenantModel{
				RevisionID:        "rev-1",
				RecordLookupField: "object_id",
				Tables: map[string]ports.TenantModelTable{
					"transactions": {
						Name: "transactions",
						Fields: map[string]ports.TenantModelField{
							"object_id":  {Name: "object_id", Type: "string"},
							"owner_id":   {Name: "owner_id", Type: "string"},
							"created_at": {Name: "created_at", Type: "timestamp"},
						},
					},
				},
			},
		},
		stubTenantDataReader{
			records: []ports.TenantRecord{
				{ObjectID: "txn-1", ObjectType: "transactions", Fields: map[string]any{"object_id": "txn-1", "owner_id": "customer-1", "created_at": now.Add(-1 * time.Hour).Format(time.RFC3339)}},
				{ObjectID: "txn-2", ObjectType: "transactions", Fields: map[string]any{"object_id": "txn-2", "owner_id": "customer-1", "created_at": now.Add(-2 * time.Hour).Format(time.RFC3339)}},
				{ObjectID: "txn-3", ObjectType: "transactions", Fields: map[string]any{"object_id": "txn-3", "owner_id": "customer-2", "created_at": now.Add(-3 * time.Hour).Format(time.RFC3339)}},
			},
		},
		stubDecisionRepo{},
		nil,
		nil,
		nil,
		nil,
		asteval.AggregatePushdownModeEnabled,
		nil,
		0,
	)
	if err != nil {
		t.Fatalf("evaluateScenarioByIteration() error = %v", err)
	}
	if !result.Triggered {
		t.Fatalf("evaluateScenarioByIteration() Triggered = false, want true")
	}
	if result.Decision == nil {
		t.Fatalf("evaluateScenarioByIteration() Decision = nil")
	}
	if result.Decision.Score != 15 {
		t.Fatalf("evaluateScenarioByIteration() score = %d, want 15", result.Decision.Score)
	}
	if result.Decision.Outcome != "review" {
		t.Fatalf("evaluateScenarioByIteration() outcome = %s, want review", result.Decision.Outcome)
	}
	if len(result.RuleExecutions) != 1 || result.RuleExecutions[0].Outcome != "hit" {
		t.Fatalf("evaluateScenarioByIteration() rule executions = %#v", result.RuleExecutions)
	}
	if result.RuleExecutions[0].Evaluation == nil {
		t.Fatalf("evaluateScenarioByIteration() Evaluation = nil")
	}
}

func TestEvaluateScenarioByIterationRejectsMissingRequiredField(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	_, err := evaluateScenarioByIteration(
		context.Background(),
		ruleTestIDGen{value: uuid.MustParse("22222222-2222-2222-2222-222222222222")},
		ruleTestClock{now: now},
		"tenant-1",
		"scenario-1",
		"iter-1",
		DecisionEvaluationRequest{
			ObjectID:   "txn-1",
			ObjectType: "transactions",
			Fields: map[string]any{
				"object_id": "txn-1",
			},
		},
		scenarioIterationRepoStub{
			iteration: scenario.Iteration{
				ID:                           "iter-1",
				ScenarioID:                   "scenario-1",
				TenantID:                     "tenant-1",
				Status:                       scenario.IterationStatusCommitted,
				TriggerFormula:               []byte(`{"constant":true}`),
				ScoreReviewThreshold:         intPtrTest(10),
				ScoreBlockAndReviewThreshold: intPtrTest(20),
				ScoreDeclineThreshold:        intPtrTest(30),
			},
		},
		ruleRepoStub{
			rules: []scenario.Rule{
				{
					ID:            "rule-amount",
					Name:          "Test transaction amount",
					ScoreModifier: 100,
					Formula: []byte(`{
						"function":"gt",
						"children":[
							{"function":"field_ref","named_children":{"field":{"constant":"amount"}}},
							{"constant":1000}
						]
					}`),
				},
			},
		},
		dataModelReaderStub{
			model: ports.TenantModel{
				RevisionID:        "rev-1",
				RecordLookupField: "object_id",
				Tables: map[string]ports.TenantModelTable{
					"transactions": {
						Name: "transactions",
						Fields: map[string]ports.TenantModelField{
							"object_id": {Name: "object_id", Type: "string"},
							"amount":    {Name: "amount", Type: "float"},
						},
					},
				},
			},
		},
		stubTenantDataReader{},
		stubDecisionRepo{},
		nil,
		nil,
		nil,
		nil,
		asteval.AggregatePushdownModeEnabled,
		nil,
		0,
	)
	if err == nil || !strings.Contains(err.Error(), "payload_validation_failed") {
		t.Fatalf("expected missing required payload rejection, got %v", err)
	}
}

func TestResolveRuleEvaluationConcurrency(t *testing.T) {
	t.Parallel()

	if got := resolveRuleEvaluationConcurrency(0, 3); got < 1 || got > 3 {
		t.Fatalf("resolveRuleEvaluationConcurrency(default, 3) = %d, want within [1,3]", got)
	}
	if got := resolveRuleEvaluationConcurrency(10, 3); got != 3 {
		t.Fatalf("resolveRuleEvaluationConcurrency(10, 3) = %d, want 3", got)
	}
	if got := resolveRuleEvaluationConcurrency(2, 3); got != 2 {
		t.Fatalf("resolveRuleEvaluationConcurrency(2, 3) = %d, want 2", got)
	}
}

type ruleTestClock struct {
	now time.Time
}

func (f ruleTestClock) Now() time.Time {
	return f.now
}

type ruleTestIDGen struct {
	value uuid.UUID
}

func (f ruleTestIDGen) New() uuid.UUID {
	return f.value
}

type scenarioIterationRepoStub struct {
	iteration scenario.Iteration
}

func (s scenarioIterationRepoStub) Create(context.Context, scenario.Iteration) (scenario.Iteration, error) {
	return scenario.Iteration{}, nil
}
func (s scenarioIterationRepoStub) ListByScenario(context.Context, string, string) ([]scenario.Iteration, error) {
	return nil, nil
}
func (s scenarioIterationRepoStub) ListLiveScheduled(context.Context, int) ([]scenario.Iteration, error) {
	return nil, nil
}
func (s scenarioIterationRepoStub) NextVersion(context.Context, string, string) (int, error) {
	return 0, nil
}
func (s scenarioIterationRepoStub) GetByID(context.Context, string, string, string) (scenario.Iteration, error) {
	return s.iteration, nil
}
func (s scenarioIterationRepoStub) Commit(context.Context, string, string, string, time.Time) (scenario.Iteration, error) {
	return s.iteration, nil
}
func (s scenarioIterationRepoStub) Update(context.Context, scenario.Iteration) (scenario.Iteration, error) {
	return s.iteration, nil
}

type ruleRepoStub struct {
	rules []scenario.Rule
}

type dataModelReaderStub struct {
	model ports.TenantModel
}

func (s dataModelReaderStub) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return s.model, nil
}
func (s dataModelReaderStub) ListIndexJobs(context.Context, string) ([]ports.ManagedIndexJob, error) {
	return nil, nil
}
func (s dataModelReaderStub) CreateIndexJob(context.Context, string, string, string, []string, string) (ports.ManagedIndexJob, error) {
	return ports.ManagedIndexJob{}, nil
}
func (s dataModelReaderStub) RetryIndexJob(context.Context, string, string) error {
	return nil
}

func (s ruleRepoStub) Create(context.Context, scenario.Rule) (scenario.Rule, error) {
	return scenario.Rule{}, nil
}
func (s ruleRepoStub) ListByIteration(context.Context, string, string, string) ([]scenario.Rule, error) {
	return s.rules, nil
}
func (s ruleRepoStub) ListRuleGroupsByScenario(context.Context, string, string) ([]string, error) {
	return nil, nil
}
func (s ruleRepoStub) GetByID(context.Context, string, string, string, string) (scenario.Rule, error) {
	return scenario.Rule{}, nil
}
func (s ruleRepoStub) Update(context.Context, scenario.Rule) (scenario.Rule, error) {
	return scenario.Rule{}, nil
}
func (s ruleRepoStub) Delete(context.Context, string, string, string, string) error {
	return nil
}

func intPtrTest(v int) *int {
	return &v
}

var (
	_ ports.Clock                       = ruleTestClock{}
	_ ports.IDGenerator                 = ruleTestIDGen{}
	_ ports.ScenarioIterationRepository = scenarioIterationRepoStub{}
	_ ports.RuleRepository              = ruleRepoStub{}
	_ ports.DataModelReader             = dataModelReaderStub{}
)

// TestEvaluateRulesSwitchFallbackError pins the rule-level outcome of a Switch
// fallback that cannot be used. Rule formulas are evaluated with evidence,
// which evaluates every named child (the fallback included) before the node
// itself, so a fallback evaluation error already failed the rule under every
// version; what v1/v2 swallowed there was a fallback that is not a score
// computation, and the trigger/condition path (EvaluateFormula, no evidence)
// swallowed fallback errors too. v1/v2 keep that published behaviour; v3 fails
// the evaluation like any other evaluation error.
func TestEvaluateRulesSwitchFallbackError(t *testing.T) {
	t.Parallel()
	switchFormula := func(fallback string) []byte {
		return []byte(`{"function":"eq","children":[{"function":"object_get","named_children":{"object":{"function":"Switch","named_children":{"field":{"function":"Payload","children":[{"constant":"amount"}]},"fallback":` + fallback + `},"children":[{"function":"ScoreComputation","named_children":{"modifier":{"constant":20}},"children":[{"function":"gt","children":[{"function":"Payload","children":[{"constant":"amount"}]},{"constant":1000}]}]}]},"key":{"constant":"modifier"}}},{"constant":0}]}`)
	}
	notScore := switchFormula(`{"constant":5}`)
	failing := switchFormula(`{"function":"ScoreComputation","named_children":{"modifier":{"function":"Payload","children":[{"constant":"label"}]}},"children":[{"constant":true}]}`)
	rules := []scenario.Rule{{ID: "rule-1", Name: "fallback-rule", ScoreModifier: 10, Formula: notScore}}
	runtimeFor := func(semantics string) asteval.Runtime {
		return asteval.Runtime{TenantID: "tenant-1", ObjectID: "obj-1", ObjectType: "transactions",
			Fields: map[string]any{"amount": 5.0, "label": "not-a-number"}, EvaluationSemantics: semantics}
	}
	for _, semantics := range []string{"v1", "v2"} {
		results, err := evaluateRules(context.Background(), rules, runtimeFor(semantics), nil, 1)
		if err != nil || len(results) != 1 || !results[0].Matched {
			t.Fatalf("%s results = %#v, err = %v; want legacy default (modifier 0) to match", semantics, results, err)
		}
		matched, err := asteval.EvaluateFormula(context.Background(), failing, runtimeFor(semantics))
		if err != nil || !matched {
			t.Fatalf("%s trigger path = %v, %v; want legacy default", semantics, matched, err)
		}
	}
	_, err := evaluateRules(context.Background(), rules, runtimeFor(asteval.SemanticsV3), nil, 1)
	if err == nil || !strings.Contains(err.Error(), `evaluate rule "fallback-rule"`) || !strings.Contains(err.Error(), "switch fallback must resolve to a score_computation result") {
		t.Fatalf("v3 rule err = %v; want the fallback error", err)
	}
	if _, err := asteval.EvaluateFormula(context.Background(), failing, runtimeFor(asteval.SemanticsV3)); err == nil || !strings.Contains(err.Error(), "modifier must resolve to number") {
		t.Fatalf("v3 trigger path err = %v; want the fallback evaluation error", err)
	}
}
