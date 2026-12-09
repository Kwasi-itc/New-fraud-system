package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

type fakeAuthoringStore struct {
	saveErr   error
	deleteErr error
	saved     int
}

func (f *fakeAuthoringStore) List(context.Context, string, string, workflow.AuthoringActor) (workflow.AuthoringPage, error) {
	return workflow.AuthoringPage{}, nil
}
func (f *fakeAuthoringStore) ScenarioTrigger(context.Context, string, string, workflow.AuthoringActor) (string, error) {
	return "transactions", nil
}
func (f *fakeAuthoringStore) Save(_ context.Context, _, _ string, _ workflow.AuthoringActor, in workflow.CaseRule, _ string) (workflow.CaseRule, error) {
	f.saved++
	return in, f.saveErr
}
func (f *fakeAuthoringStore) Delete(context.Context, string, string, workflow.AuthoringActor, string, time.Time) error {
	return f.deleteErr
}

func authoringRequest(t *testing.T, store *fakeAuthoringStore, method, ruleID string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := WorkflowAuthoringHandler{Service: service.WorkflowAuthoringService{Store: store}}
	router.Handle(method, "/tenants/:tenantId/scenarios/:scenarioId/rules/:ruleId", h.Handle)
	req := httptest.NewRequest(method, "/tenants/"+uuid.NewString()+"/scenarios/"+uuid.NewString()+"/rules/"+ruleID, bytes.NewReader(body))
	req = req.WithContext(auth.WithTestPrincipal(req.Context(), auth.Principal{Type: auth.PrincipalUser, Subject: uuid.NewString(), SessionID: uuid.New(), AuthzVersion: 1, Capabilities: map[string]bool{"workflows:write": true}}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// largestValidRule builds the largest rule ValidateInput accepts, with every
// string at its byte limit and made of characters with the longest JSON
// escape (\u0001, 6 bytes per byte).
func largestValidRule(t *testing.T) workflow.CaseRule {
	t.Helper()
	escaped := func(n int) string { return strings.Repeat("\x01", n) }
	value := json.RawMessage(`"` + strings.Repeat("v", 1998) + `"`) // 2000 raw bytes
	leaves := make([]workflow.ConditionTree, 63)
	for i := range leaves {
		leaves[i] = workflow.ConditionTree{Kind: "payload", Field: escaped(200), Operator: "neq", Value: value}
	}
	tree := workflow.ConditionTree{Kind: "any", Children: leaves, NullSemantics: workflow.NullSemanticsThreeValued}
	// A subject expression of exactly MaxAuthoringSubjectExpressionBytes of
	// compact JSON.
	prefix, suffix := `{"function":"Payload","children":[{"constant":"`, `"}]}`
	expression := json.RawMessage(prefix + strings.Repeat("e", workflow.MaxAuthoringSubjectExpressionBytes-len(prefix)-len(suffix)) + suffix)
	signals := make([]workflow.AuthoringRiskSignal, workflow.MaxAuthoringRiskSignals)
	for i := range signals {
		signals[i] = workflow.AuthoringRiskSignal{ID: uuid.NewString(), RiskSignalActionConfig: workflow.RiskSignalActionConfig{
			SubjectType: "a" + strings.Repeat("b", 63), SubjectExpression: expression, Signal: "a" + strings.Repeat("b", 99),
			Weight: platform.MinRiskSignalWeight, TTLSeconds: int64(platform.MaxRiskSignalTTL / time.Second)}}
	}
	tags := make([]string, 25)
	for i := range tags {
		tags[i] = uuid.NewString()
	}
	continues := false
	updated := time.Date(2026, 12, 4, 10, 11, 12, 123456000, time.UTC)
	rule := workflow.CaseRule{ID: uuid.NewString(), Name: escaped(200), Enabled: true, Outcomes: []string{}, Condition: &tree,
		ActionType: workflow.ActionTypeCreateCase, InboxID: uuid.NewString(), Title: escaped(200), TagIDs: tags,
		RiskSignals: &signals, ContinueEvaluation: &continues, UpdatedAt: &updated}
	if err := rule.ValidateInput(); err != nil {
		t.Fatalf("largest rule is not valid: %v", err)
	}
	return rule
}

// TestAuthoringBodyCapCoversLargestValidRule: the cap never rejects a rule
// validation would accept, with a 25% margin for whitespace. It also records
// the measured sizes the cap was derived from.
func TestAuthoringBodyCapCoversLargestValidRule(t *testing.T) {
	rule := largestValidRule(t)
	raw, err := json.Marshal(rule)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw)*5/4 > workflow.MaxAuthoringRequestBytes {
		t.Fatalf("largest valid rule is %d bytes; with a 25%% margin it exceeds the %d byte cap", len(raw), workflow.MaxAuthoringRequestBytes)
	}
	if workflow.MaxAuthoringRequestBytes-len(raw)*5/4 > 64<<10 {
		t.Fatalf("cap %d is more than 64 KiB above the largest valid rule (%d bytes) plus margin: lower it", workflow.MaxAuthoringRequestBytes, len(raw))
	}
	// One byte more in a subject expression is rejected by validation, so
	// the bound above is the real maximum.
	over := *rule.RiskSignals
	over[0].SubjectExpression = json.RawMessage(strings.Replace(string(over[0].SubjectExpression), `"e`, `"ee`, 1))
	if err := rule.ValidateInput(); err == nil {
		t.Fatal("subject expression above the bound accepted")
	}

	// A realistic large rule: 10 signals with short expression subjects and a
	// 40-leaf condition with ordinary field names and values.
	typical := json.RawMessage(`{"function":"StringConcat","named_children":{"with_separator":{"constant":true},"separator":{"constant":":"}},"children":[{"function":"Payload","children":[{"constant":"merchant_id"}]},{"function":"Payload","children":[{"constant":"terminal_id"}]}]}`)
	leaves := make([]workflow.ConditionTree, 40)
	for i := range leaves {
		leaves[i] = workflow.ConditionTree{Kind: "payload", Field: "merchant_category_code", Operator: "eq", Value: json.RawMessage(`"5999-synthetic"`)}
	}
	tree := workflow.ConditionTree{Kind: "any", Children: leaves}
	signals := make([]workflow.AuthoringRiskSignal, 10)
	for i := range signals {
		signals[i] = workflow.AuthoringRiskSignal{ID: uuid.NewString(), RiskSignalActionConfig: workflow.RiskSignalActionConfig{SubjectType: "merchant_terminal", SubjectExpression: typical, Signal: "declined_pattern", Weight: 25, TTLSeconds: 86400}}
	}
	realistic := workflow.CaseRule{ID: uuid.NewString(), Name: "Synthetic high-risk merchant routing", Enabled: true, Condition: &tree, ActionType: workflow.ActionTypeCreateCase,
		InboxID: uuid.NewString(), Title: "Synthetic review", TagIDs: []string{uuid.NewString()}, RiskSignals: &signals}
	realisticRaw, _ := json.Marshal(realistic)
	t.Logf("largest valid rule: %d bytes; realistic large rule: %d bytes; cap: %d bytes", len(raw), len(realisticRaw), workflow.MaxAuthoringRequestBytes)
	if len(realisticRaw) <= 16384 {
		t.Logf("note: the realistic rule fits the earlier 16 KiB proxy cap")
	}
}

// TestAuthoringBodyCapBoundary: a body of exactly the cap is read and saved;
// one byte more is a 413 with a clear code.
func TestAuthoringBodyCapBoundary(t *testing.T) {
	id := uuid.NewString()
	rule := map[string]any{"id": id, "name": "Synthetic exception rule", "enabled": true, "outcomes": []string{}, "action_type": "do_nothing",
		"inbox_id": "", "title": "", "tag_ids": []string{}, "updated_at": nil, "condition": map[string]any{"kind": "always"}}
	raw, _ := json.Marshal(rule)
	pad := func(n int) []byte { return append(append([]byte{}, raw...), bytes.Repeat([]byte(" "), n-len(raw))...) }

	store := &fakeAuthoringStore{}
	if w := authoringRequest(t, store, http.MethodPut, id, pad(workflow.MaxAuthoringRequestBytes)); w.Code != http.StatusOK || store.saved != 1 {
		t.Fatalf("body of exactly the cap: %d %s (saved %d)", w.Code, w.Body.String(), store.saved)
	}
	w := authoringRequest(t, store, http.MethodPut, id, pad(workflow.MaxAuthoringRequestBytes+1))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("body one byte over the cap: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Error   string         `json:"error"`
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Code != "workflow_body_too_large" || body.Error == "" ||
		body.Details["limit_bytes"] != float64(workflow.MaxAuthoringRequestBytes) || store.saved != 1 {
		t.Fatalf("413 body %s (%v)", w.Body.String(), err)
	}
	if w := authoringRequest(t, store, http.MethodDelete, id, pad(workflow.MaxAuthoringRequestBytes+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("delete over the cap: %d", w.Code)
	}
}

// TestAuthoringConflictsCarryCodes: every 409 keeps status and message and
// adds a distinct code and details.
func TestAuthoringConflictsCarryCodes(t *testing.T) {
	id := uuid.NewString()
	updated := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	rule, _ := json.Marshal(map[string]any{"id": id, "name": "Synthetic", "enabled": true, "outcomes": []string{"decline"}, "action_type": "do_nothing",
		"inbox_id": "", "title": "", "tag_ids": []string{}, "updated_at": updated, "condition": map[string]any{"kind": "always"}})
	cases := []struct {
		err     error
		status  int
		code    string
		details string
	}{
		{workflow.NewAuthoringConflict(workflow.ConflictRuleVersionStale, "stale", map[string]any{"rule_id": id, "current_updated_at": "2026-12-02T00:00:00Z"}), 409, "workflow_rule_version_stale", "current_updated_at"},
		{workflow.NewAuthoringConflict(workflow.ConflictRiskSignalIDInUse, "taken", map[string]any{"risk_signal_ids": []string{id}}), 409, "workflow_risk_signal_id_in_use", "risk_signal_ids"},
		{workflow.NewAuthoringConflict(workflow.ConflictTriggerChanged, "trigger", map[string]any{"expected_trigger_object_type": "a", "current_trigger_object_type": "b"}), 409, "workflow_trigger_changed", "current_trigger_object_type"},
		{workflow.NewAuthoringConflict(workflow.ConflictLegacyWorkflows, "legacy", map[string]any{"scenario_id": id}), 409, "workflow_legacy_workflows_active", "scenario_id"},
		{workflow.ErrAuthoringRuleNotFound, 404, "workflow_rule_not_found", ""},
		{workflow.ErrAuthoringDenied, 403, "workflow_access_denied", ""},
		{service.ErrWorkflowAuthoringModelUnavailable, 503, "data_model_unavailable", ""},
	}
	for _, c := range cases {
		w := authoringRequest(t, &fakeAuthoringStore{saveErr: c.err, deleteErr: c.err}, http.MethodDelete, id, rule)
		var body struct {
			Error   string         `json:"error"`
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != c.status || body.Code != c.code || body.Error == "" {
			t.Fatalf("%v: %d %s", c.err, w.Code, w.Body.String())
		}
		if c.details != "" {
			if _, ok := body.Details[c.details]; !ok {
				t.Fatalf("%v: details %v lack %s", c.err, body.Details, c.details)
			}
		}
	}
}
