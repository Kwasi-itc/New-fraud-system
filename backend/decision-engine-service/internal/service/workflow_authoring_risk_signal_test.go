package service

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

type recordingAuthoringStore struct {
	trigger      string
	savedTrigger string
	saves        int
}

func (s *recordingAuthoringStore) List(context.Context, string, string, workflow.AuthoringActor) (workflow.AuthoringPage, error) {
	return workflow.AuthoringPage{}, nil
}
func (s *recordingAuthoringStore) ScenarioTrigger(context.Context, string, string, workflow.AuthoringActor) (string, error) {
	return s.trigger, nil
}
func (s *recordingAuthoringStore) Save(_ context.Context, _, _ string, _ workflow.AuthoringActor, r workflow.CaseRule, trigger string) (workflow.CaseRule, error) {
	s.saves++
	s.savedTrigger = trigger
	return r, nil
}
func (s *recordingAuthoringStore) Delete(context.Context, string, string, workflow.AuthoringActor, string, time.Time) error {
	return nil
}

type failingModelReader struct{ dataModelReaderStub }

func (failingModelReader) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return ports.TenantModel{}, errors.New("data-model-service unavailable")
}

func authoringTestModel() ports.TenantModel {
	return ports.TenantModel{Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
		"object_id":  {Name: "object_id", Type: "string"},
		"ip_address": {Name: "ip_address", Type: "ip_address"},
		"amount":     {Name: "amount", Type: "float"},
	}}}}
}

func signalRule(fields ...string) workflow.CaseRule {
	signals := []workflow.AuthoringRiskSignal{}
	for _, f := range fields {
		signals = append(signals, workflow.AuthoringRiskSignal{ID: uuid.NewString(), RiskSignalActionConfig: workflow.RiskSignalActionConfig{SubjectType: "ip", SubjectField: f, Signal: "declined", Weight: 10, TTLSeconds: 600}})
	}
	return workflow.CaseRule{ID: uuid.NewString(), Name: "Signals", Enabled: true, Outcomes: []string{"decline"}, ActionType: workflow.ActionTypeSetRiskSignal, TagIDs: []string{}, RiskSignals: &signals}
}

func TestWorkflowAuthoringValidatesRiskSignalSubjectsBeforeWriting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor := workflow.AuthoringActor{UserID: uuid.NewString(), SessionID: uuid.NewString(), Version: 1}
	store := &recordingAuthoringStore{trigger: "transactions"}
	svc := WorkflowAuthoringService{Store: store, Model: dataModelReaderStub{model: authoringTestModel()}}
	if _, err := svc.Save(ctx, uuid.NewString(), uuid.NewString(), actor, signalRule("ip_address")); err != nil || store.saves != 1 || store.savedTrigger != "transactions" {
		t.Fatalf("valid subject = %v saves %d trigger %q", err, store.saves, store.savedTrigger)
	}
	for name, field := range map[string]string{"unknown field": "ip_addr", "numeric field": "amount"} {
		if _, err := svc.Save(ctx, uuid.NewString(), uuid.NewString(), actor, signalRule("ip_address", field)); !errors.Is(err, workflow.ErrAuthoringInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Domain limits come from the shared validator (same as the v1 API).
	bad := signalRule("ip_address")
	(*bad.RiskSignals)[0].Weight = 0
	if _, err := svc.Save(ctx, uuid.NewString(), uuid.NewString(), actor, bad); err == nil {
		t.Error("zero weight accepted")
	}
	if store.saves != 1 {
		t.Fatalf("invalid rules reached the store: %d", store.saves)
	}
	unavailable := WorkflowAuthoringService{Store: store, Model: failingModelReader{}}
	if _, err := unavailable.Save(ctx, uuid.NewString(), uuid.NewString(), actor, signalRule("ip_address")); !errors.Is(err, ErrWorkflowAuthoringModelUnavailable) {
		t.Fatalf("model unavailable = %v", err)
	}
	// Rules without submitted signals need no model read.
	plain := workflow.CaseRule{ID: uuid.NewString(), Name: "Case", Enabled: true, Outcomes: []string{"review"}, ActionType: workflow.ActionTypeCreateCase, InboxID: uuid.NewString(), Title: "Case", TagIDs: []string{}}
	if _, err := unavailable.Save(ctx, uuid.NewString(), uuid.NewString(), actor, plain); err != nil || store.savedTrigger != "" {
		t.Fatalf("case rule without signals = %v trigger %q", err, store.savedTrigger)
	}
}

type authoredWorkflowRules struct {
	noopWorkflowRuleRepo
	real             storepostgres.WorkflowRuleRepository
	tenant, scenario string
}

func (r authoredWorkflowRules) ListStructured(ctx context.Context, _, _ string) ([]workflow.StructuredRule, error) {
	return r.real.ListStructured(ctx, r.tenant, r.scenario)
}

// TestAuthoredRiskSignalIsWrittenByTheNextDecision authors a set_risk_signal
// rule through the authoring service against the real shared schema (identity,
// case-manager and decision migrations), then evaluates a decision that reads
// the stored rules with the real ListStructured query. The decision's
// transaction store must receive the signal from the authored action.
func TestAuthoredRiskSignalIsWrittenByTheNextDecision(t *testing.T) {
	dsn := os.Getenv("DECISION_ENGINE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set DECISION_ENGINE_TEST_DATABASE_URL")
	}
	t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant, scenario, user, sid := uuid.New(), uuid.NewString(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Authoring e2e','authoring_e2e','active',now(),now())`, []any{tenant}},
		{`INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payments','transactions',now(),now())`, []any{scenario, tenant}},
		{`INSERT INTO identity.users(id,display_name) VALUES($1,'Builder')`, []any{user}},
		{`INSERT INTO identity.memberships(tenant_id,user_id,roles) VALUES($1,$2,ARRAY['platform_builder'])`, []any{tenant, user}},
		{`INSERT INTO identity.sessions(id,digest,tenant_id,user_id,expires_at,idle_until) VALUES($1,$4,$2,$3,now()+interval '1 hour',now()+interval '1 hour')`, []any{sid, tenant, user, []byte(sid.String())}},
	} {
		if _, err := db.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	principal := auth.Principal{Type: auth.PrincipalUser, Subject: user.String(), TenantID: tenant, SessionID: sid, AuthzVersion: 1,
		Capabilities: map[string]bool{"workflows:read": true, "workflows:write": true}}
	authorCtx := auth.WithTestPrincipal(ctx, principal)
	actor := workflow.AuthoringActor{UserID: user.String(), SessionID: sid.String(), Version: 1}
	author := WorkflowAuthoringService{Store: storepostgres.WorkflowAuthoringRepository{DB: db}, Model: dataModelReaderStub{model: authoringTestModel()}}
	signalID := uuid.NewString()
	signals := []workflow.AuthoringRiskSignal{{ID: signalID, RiskSignalActionConfig: workflow.RiskSignalActionConfig{SubjectType: "api_key", SubjectField: "object_id", Signal: "reviewed", Weight: 7, TTLSeconds: 600}}}
	saved, err := author.Save(authorCtx, tenant.String(), scenario, actor, workflow.CaseRule{ID: uuid.NewString(), Name: "Flag reviewed objects", Enabled: true, Outcomes: []string{"review"}, ActionType: workflow.ActionTypeSetRiskSignal, RiskSignals: &signals})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := author.List(authorCtx, tenant.String(), scenario, actor); err != nil || len(page.Rules) != 1 || page.Rules[0].ID != saved.ID {
		t.Fatalf("authored rule not listed: %+v %v", page, err)
	}

	repo := &recordingRiskSignalRepo{}
	decisions := newRiskSignalDecisionService(t, repo)
	decisions.workflowRuleRepo = authoredWorkflowRules{real: storepostgres.NewWorkflowRuleRepository(db), tenant: tenant.String(), scenario: scenario}
	result, err := decisions.EvaluateScenario(ctx, "tenant-1", "scenario-1", failureTestEvaluationRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.Decision.Outcome != "review" {
		t.Fatalf("fixture outcome = %s", result.Decision.Outcome)
	}
	if len(repo.created) != 1 {
		t.Fatalf("signals written in the decision transaction = %#v", repo.created)
	}
	got := repo.created[0]
	if got.SourceWorkflowActionID != signalID || got.SourceDecisionID != result.Decision.ID || got.SubjectType != "api_key" || got.SubjectValue != "txn-1" ||
		got.SignalName != "reviewed" || got.Weight != 7 || !got.ExpiresAt.Equal(got.CreatedAt.Add(10*time.Minute)) {
		t.Fatalf("signal = %#v", got)
	}
}
