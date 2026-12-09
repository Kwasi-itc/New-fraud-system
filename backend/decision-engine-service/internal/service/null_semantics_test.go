package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

const (
	nullField    = `{"function":"field_ref","named_children":{"field":{"constant":"channel_score"}}}`
	nullFieldGt  = `{"function":"gt","children":[` + nullField + `,{"constant":100}]}`
	nullFieldNeq = `{"function":"neq","children":[` + nullField + `,{"constant":5}]}`
)

func nullSemanticsScenario(t *testing.T, semantics, trigger string) DecisionEvaluationResult {
	t.Helper()
	rules := []scenario.Rule{
		{ID: "negated", Name: "negated comparison", ScoreModifier: 40, Formula: []byte(`{"function":"not","children":[` + nullFieldGt + `]}`)},
		{ID: "neq", Name: "not equal", ScoreModifier: 30, Formula: []byte(nullFieldNeq)},
		{ID: "plain", Name: "plain comparison", ScoreModifier: 20, Formula: []byte(nullFieldGt)},
		{ID: "explicit", Name: "explicit null test", ScoreModifier: 5, Formula: []byte(`{"function":"or","children":[{"function":"is_null","children":[` + nullField + `]},` + nullFieldGt + `]}`)},
		{ID: "defaulted", Name: "defaulted comparison", ScoreModifier: 7, Formula: []byte(`{"function":"coalesce","children":[` + nullFieldGt + `,{"constant":false}]}`)},
	}
	result, err := evaluateScenarioByIteration(
		context.Background(),
		ruleTestIDGen{value: uuid.MustParse("44444444-4444-4444-4444-444444444444")},
		ruleTestClock{now: time.Now()}, "tenant-1", "scenario-1", "iter-1",
		DecisionEvaluationRequest{ObjectID: "txn-1", ObjectType: "transactions", Fields: map[string]any{"object_id": "txn-1", "channel_score": nil}},
		scenarioIterationRepoStub{iteration: scenario.Iteration{
			ID: "iter-1", ScenarioID: "scenario-1", TenantID: "tenant-1", EvaluationSemantics: semantics,
			TriggerFormula: []byte(trigger), ScoreReviewThreshold: intPtrTest(50),
		}},
		ruleRepoStub{rules: rules},
		dataModelReaderStub{model: ports.TenantModel{
			RevisionID: "rev-1", RecordLookupField: "object_id",
			Tables: map[string]ports.TenantModelTable{"transactions": {
				Name: "transactions", Fields: map[string]ports.TenantModelField{
					"object_id":     {Name: "object_id", Type: "string"},
					"channel_score": {Name: "channel_score", Type: "float", Nullable: true},
				},
			}},
		}},
		stubTenantDataReader{}, stubDecisionRepo{}, nil, nil, nil, nil,
		asteval.AggregatePushdownModeEnabled, nil, 2,
	)
	if err != nil {
		t.Fatalf("%s: evaluateScenarioByIteration() error = %v", semantics, err)
	}
	return result
}

// TestNullComparisonOutcomesByPinnedSemantics shows what changes for a
// scenario when it moves from v2 to v3: rules that were hits only because a
// comparison with null answered false (negation, neq) are skipped, plain
// comparisons go from no_hit to skipped (same score), and the explicit null
// idioms keep working. The decision outcome can change.
func TestNullComparisonOutcomesByPinnedSemantics(t *testing.T) {
	t.Parallel()
	want := map[string]map[string]string{
		scenario.EvaluationSemanticsV2: {"negated": "hit", "neq": "hit", "plain": "no_hit", "explicit": "hit", "defaulted": "no_hit"},
		scenario.EvaluationSemanticsV3: {"negated": "skipped", "neq": "skipped", "plain": "skipped", "explicit": "hit", "defaulted": "no_hit"},
	}
	wantScore := map[string]int{scenario.EvaluationSemanticsV2: 75, scenario.EvaluationSemanticsV3: 5}
	wantOutcome := map[string]decision.Outcome{scenario.EvaluationSemanticsV2: decision.OutcomeReview, scenario.EvaluationSemanticsV3: decision.OutcomeApprove}
	for semantics, outcomes := range want {
		result := nullSemanticsScenario(t, semantics, `{"constant":true}`)
		if result.Decision == nil || result.Decision.Score != wantScore[semantics] || result.Decision.Outcome != wantOutcome[semantics] {
			t.Fatalf("%s decision = %#v, want score %d outcome %s", semantics, result.Decision, wantScore[semantics], wantOutcome[semantics])
		}
		for _, exec := range result.RuleExecutions {
			if exec.Outcome != outcomes[exec.RuleID] {
				t.Fatalf("%s rule %s outcome = %s, want %s (skip reason %q)", semantics, exec.RuleID, exec.Outcome, outcomes[exec.RuleID], exec.SkipReason)
			}
			if exec.Evaluation == nil {
				t.Fatalf("%s rule %s has no evidence", semantics, exec.RuleID)
			}
			if exec.Outcome != "skipped" {
				continue
			}
			if exec.SkipReason == "" || exec.Evaluation.Details["null_reason"] != asteval.NullReasonNullOperand {
				t.Fatalf("%s rule %s skipped without reason/evidence: %q %#v", semantics, exec.RuleID, exec.SkipReason, exec.Evaluation)
			}
		}
	}
	if got := nullSemanticsScenario(t, scenario.EvaluationSemanticsV3, `{"constant":true}`).RuleExecutions[1].SkipReason; got != "neq left operand is null" {
		t.Fatalf("neq skip reason = %q", got)
	}
}

// TestNullTriggerDoesNotTrigger: a trigger is a selection condition, so a
// null trigger result under v3 means "not triggered", not an error.
func TestNullTriggerDoesNotTrigger(t *testing.T) {
	t.Parallel()
	notEqual := `{"function":"not","children":[{"function":"eq","children":[` + nullField + `,{"constant":5}]}]}`
	if result := nullSemanticsScenario(t, scenario.EvaluationSemanticsV3, notEqual); result.Triggered {
		t.Fatalf("v3 null trigger triggered: %#v", result)
	}
	if result := nullSemanticsScenario(t, scenario.EvaluationSemanticsV2, notEqual); !result.Triggered {
		t.Fatalf("v2 trigger not(eq(null, 5)) is true and must still trigger: %#v", result)
	}
}

func TestIterationValidateRejectsUnknownSemantics(t *testing.T) {
	t.Parallel()
	base := scenario.Iteration{ScenarioID: "s", TenantID: "t", Status: scenario.IterationStatusDraft}
	for _, value := range []string{"", "v1", "v2", "v3"} {
		item := base
		item.EvaluationSemantics = value
		if err := item.Validate(); err != nil {
			t.Fatalf("%q rejected: %v", value, err)
		}
	}
	item := base
	item.EvaluationSemantics = "v9"
	if err := item.Validate(); err == nil {
		t.Fatal("unknown semantics accepted")
	}
	if scenario.EvaluationSemanticsLatest != scenario.EvaluationSemanticsV3 || asteval.SemanticsV3 != scenario.EvaluationSemanticsV3 {
		t.Fatal("latest semantics drifted from the evaluator's v3")
	}
}
