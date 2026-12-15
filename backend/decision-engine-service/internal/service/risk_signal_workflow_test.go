package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

func riskSignalAction(id, config string) workflow.Action {
	return workflow.Action{ID: id, TenantID: "tenant-1", RuleID: "rule-1", ActionType: workflow.ActionTypeSetRiskSignal, ActionConfig: json.RawMessage(config)}
}

func TestSetRiskSignalBuildsLocalRowsNotDispatchedExecutions(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	svc := DecisionService{idGen: fixedIDGenerator{id: uuid.New()}, clock: fixedClock{now: now}}
	d := decision.Decision{ID: "decision-1", TenantID: "tenant-1", ScenarioID: "scenario-1", Outcome: decision.OutcomeDecline}
	rule := workflow.StructuredRule{
		Rule:       workflow.Rule{ID: "rule-1", TenantID: "tenant-1"},
		Conditions: []workflow.Condition{{Function: workflow.ConditionOutcomeIn, Params: json.RawMessage(`["decline"]`)}},
		Actions: []workflow.Action{
			riskSignalAction("action-field", `{"subject_type":"ip","subject_field":"ip_address","signal":"declined","weight":20,"ttl_seconds":86400}`),
			riskSignalAction("action-expr", `{"subject_type":"api_key","subject_expression":{"function":"lower","children":[{"function":"Payload","children":[{"constant":"api_key"}]}]},"signal":"declined","weight":5,"ttl_seconds":3600}`),
			riskSignalAction("action-missing", `{"subject_type":"merchant","subject_field":"merchant_id","signal":"declined","weight":5,"ttl_seconds":3600}`),
		},
	}
	runtime := asteval.Runtime{Fields: map[string]any{"ip_address": "::ffff:203.0.113.9", "api_key": "KEY-ABC"}}
	effects, err := svc.buildStructuredWorkflowExecutions(context.Background(), d, nil, runtime, []workflow.StructuredRule{rule})
	if err != nil {
		t.Fatal(err)
	}
	if len(effects.executions) != 0 {
		t.Fatalf("set_risk_signal produced dispatched executions: %#v", effects.executions)
	}
	if len(effects.riskSignals) != 2 {
		t.Fatalf("risk signals = %#v, want 2 (missing subject skipped)", effects.riskSignals)
	}
	ip, key := effects.riskSignals[0], effects.riskSignals[1]
	if ip.SubjectType != "ip" || ip.SubjectValue != "203.0.113.9" || ip.Weight != 20 || ip.SourceDecisionID != "decision-1" || ip.SourceWorkflowActionID != "action-field" || !ip.ExpiresAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("ip signal = %#v", ip)
	}
	if key.SubjectType != "api_key" || key.SubjectValue != "key-abc" || !key.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("expression signal = %#v", key)
	}

	d.Outcome = decision.OutcomeApprove
	effects, err = svc.buildStructuredWorkflowExecutions(context.Background(), d, nil, runtime, []workflow.StructuredRule{rule})
	if err != nil || len(effects.riskSignals) != 0 {
		t.Fatalf("non-matching rule wrote signals: %#v %v", effects, err)
	}
}

type recordingRiskSignalRepo struct {
	created []platform.RiskSignal
	err     error
}

func (r *recordingRiskSignalRepo) CreateMany(_ context.Context, items []platform.RiskSignal) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	r.created = append(r.created, items...)
	return len(items), nil
}

func (r *recordingRiskSignalRepo) ActiveSummary(context.Context, string, string, string, time.Time) (platform.RiskSignalSummary, error) {
	return platform.RiskSignalSummary{}, nil
}

func (r *recordingRiskSignalRepo) HasActiveSignal(context.Context, string, string, string, string, time.Time) (bool, error) {
	return false, errors.New("unexpected risk signal read")
}

type riskSignalMutationStore struct {
	decisionMutationStoreStub
	riskSignals ports.RiskSignalRepository
}

func (s riskSignalMutationStore) RiskSignals() ports.RiskSignalRepository { return s.riskSignals }
func (s riskSignalMutationStore) TrainingExclusions() ports.TrainingExclusionRepository {
	return discardTrainingExclusions{}
}

type structuredWorkflowRuleRepoStub struct {
	noopWorkflowRuleRepo
	rules []workflow.StructuredRule
}

func (s structuredWorkflowRuleRepoStub) ListStructured(context.Context, string, string) ([]workflow.StructuredRule, error) {
	return s.rules, nil
}

func newRiskSignalDecisionService(t *testing.T, repo ports.RiskSignalRepository) DecisionService {
	t.Helper()
	store := riskSignalMutationStore{
		decisionMutationStoreStub: decisionMutationStoreStub{
			decisionRepo:           decisionCreateRepoStub{},
			ruleExecutionRepo:      nilRuleExecutionRepository(nil),
			workflowExecutionRepo:  workflowExecutionRepoStub{},
			screeningExecutionRepo: nilScreeningExecutionRepository(nil),
			scoringRequestRepo:     nilScoringRequestRepository(nil),
			outboxRepo:             nilOutboxEventRepository(nil),
		},
		riskSignals: repo,
	}
	svc := newFailureTestDecisionService(txManagerStub{store: store}, nilScoringConfigRepository(nil), nilScoringRequestRepository(nil), nilScreeningConfigRepository(nil))
	svc.workflowRuleRepo = structuredWorkflowRuleRepoStub{rules: []workflow.StructuredRule{{
		Rule:       workflow.Rule{ID: "rule-1", TenantID: "tenant-1", ScenarioID: "scenario-1"},
		Conditions: []workflow.Condition{{Function: workflow.ConditionAlways}},
		Actions:    []workflow.Action{riskSignalAction("33333333-3333-3333-3333-333333333333", `{"subject_type":"api_key","subject_field":"object_id","signal":"reviewed","weight":7,"ttl_seconds":600}`)},
	}}}
	return svc
}

func TestDecisionPersistInsertsRiskSignalsInTheDecisionTransaction(t *testing.T) {
	t.Parallel()
	repo := &recordingRiskSignalRepo{}
	svc := newRiskSignalDecisionService(t, repo)
	result, err := svc.EvaluateScenario(context.Background(), "tenant-1", "scenario-1", failureTestEvaluationRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.created) != 1 || repo.created[0].SourceDecisionID != result.Decision.ID || repo.created[0].SubjectValue != "txn-1" || repo.created[0].TenantID != "tenant-1" {
		t.Fatalf("signals written through the transaction store = %#v", repo.created)
	}
}

func TestDecisionFailsWhenRiskSignalInsertFails(t *testing.T) {
	t.Parallel()
	insertErr := errors.New("risk signal insert failed")
	svc := newRiskSignalDecisionService(t, &recordingRiskSignalRepo{err: insertErr})
	if _, err := svc.EvaluateScenario(context.Background(), "tenant-1", "scenario-1", failureTestEvaluationRequest()); !errors.Is(err, insertErr) {
		t.Fatalf("error = %v, want %v (decision transaction must fail and roll back)", err, insertErr)
	}
}

func TestValidateRiskSignalSubjectAgainstModel(t *testing.T) {
	t.Parallel()
	model := ports.TenantModel{Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
		"ip_address": {Name: "ip_address", Type: "ip_address"},
		"amount":     {Name: "amount", Type: "float"},
	}}}}
	parse := func(raw string) workflow.RiskSignalActionConfig {
		cfg, err := workflow.ParseRiskSignalActionConfig(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if err := validateRiskSignalSubject(parse(`{"subject_type":"ip","subject_field":"ip_address","signal":"s","weight":1,"ttl_seconds":60}`), model, "transactions"); err != nil {
		t.Fatalf("valid subject: %v", err)
	}
	for name, raw := range map[string]string{
		"unknown field":  `{"subject_type":"ip","subject_field":"ip_addr","signal":"s","weight":1,"ttl_seconds":60}`,
		"numeric field":  `{"subject_type":"ip","subject_field":"amount","signal":"s","weight":1,"ttl_seconds":60}`,
		"aggregator":     `{"subject_type":"ip","subject_expression":{"function":"Aggregator","named_children":{"tableName":{"constant":"transactions"},"fieldName":{"constant":"amount"},"aggregator":{"constant":"COUNT"}}},"signal":"s","weight":1,"ttl_seconds":60}`,
		"bad expression": `{"subject_type":"ip","subject_expression":{"function":"no_such_function"},"signal":"s","weight":1,"ttl_seconds":60}`,
	} {
		if err := validateRiskSignalSubject(parse(raw), model, "transactions"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type fakeRiskStatePruner struct {
	signalsRemaining, entriesRemaining int
	calls                              int
	cutoff                             time.Time
	err                                error
}

func (f *fakeRiskStatePruner) take(remaining *int, limit int) int {
	n := min(*remaining, limit)
	*remaining -= n
	return n
}

func (f *fakeRiskStatePruner) PruneExpiredRiskSignals(_ context.Context, before time.Time, limit int) (int, error) {
	f.calls++
	f.cutoff = before
	if f.err != nil {
		return 0, f.err
	}
	return f.take(&f.signalsRemaining, limit), nil
}

func (f *fakeRiskStatePruner) PruneExpiredCustomListEntries(_ context.Context, _ time.Time, limit int) (int, error) {
	f.calls++
	return f.take(&f.entriesRemaining, limit), nil
}

func TestRiskStatePruneServiceBatches(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	pruner := &fakeRiskStatePruner{signalsRemaining: 25, entriesRemaining: 3}
	svc := NewRiskStatePruneService(pruner, fixedClock{now: now}, 10, 10, time.Hour)
	result, err := svc.PruneExpiredRiskState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.RiskSignalsDeleted != 25 || result.CustomListEntriesPruned != 3 || result.Truncated {
		t.Fatalf("result = %#v", result)
	}
	if !pruner.cutoff.Equal(now.Add(-time.Hour)) {
		t.Fatalf("cutoff = %s, want now minus retention", pruner.cutoff)
	}
	// Signals: 10,10,5 (3 calls); entries: 3 (1 call) = 4 statements.
	if pruner.calls != 4 {
		t.Fatalf("statements = %d, want 4", pruner.calls)
	}

	capped := &fakeRiskStatePruner{signalsRemaining: 100}
	result, err = NewRiskStatePruneService(capped, fixedClock{now: now}, 10, 2, 0).PruneExpiredRiskState(context.Background())
	if err != nil || result.RiskSignalsDeleted != 20 || !result.Truncated {
		t.Fatalf("capped run = %#v, %v", result, err)
	}

	failing := &fakeRiskStatePruner{err: errors.New("boom")}
	if _, err := NewRiskStatePruneService(failing, fixedClock{now: now}, 10, 2, 0).PruneExpiredRiskState(context.Background()); err == nil {
		t.Fatal("prune failure was swallowed")
	}
	if _, err := NewRiskStatePruneService(pruner, fixedClock{now: now}, 0, 2, 0).PruneExpiredRiskState(context.Background()); err == nil {
		t.Fatal("invalid batch size accepted")
	}
}

func TestCustomListEntryExpiryValidation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if got, err := validateCustomListEntryExpiry(nil, now); got != nil || err != nil {
		t.Fatalf("nil expiry: %v %v", got, err)
	}
	past := now
	if _, err := validateCustomListEntryExpiry(&past, now); !errors.Is(err, ErrCustomListEntryExpiryInPast) {
		t.Fatalf("expiry equal to now accepted: %v", err)
	}
	future := now.Add(time.Minute).In(time.FixedZone("x", 3600))
	got, err := validateCustomListEntryExpiry(&future, now)
	if err != nil || got.Location() != time.UTC || !got.Equal(future) {
		t.Fatalf("future expiry = %v %v", got, err)
	}
}
