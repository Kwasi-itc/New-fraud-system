package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
)

func authoringSignal(id, field, name string, weight int) workflow.AuthoringRiskSignal {
	return workflow.AuthoringRiskSignal{ID: id, RiskSignalActionConfig: workflow.RiskSignalActionConfig{SubjectType: "ip", SubjectField: field, Signal: name, Weight: weight, TTLSeconds: 3600}}
}

func signalsPtr(items ...workflow.AuthoringRiskSignal) *[]workflow.AuthoringRiskSignal {
	out := append([]workflow.AuthoringRiskSignal{}, items...)
	return &out
}

// TestRiskSignalWorkflowAuthoring covers set_risk_signal in the authoring
// contract: risk-signal-only rules and case rules with risk signals, inbox
// authorization, version conflicts, replays, audit, rollback and the round
// trip of rules created through the v1 workflow-rules API.
func TestRiskSignalWorkflowAuthoring(t *testing.T) {
	db := workflowTestDB(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, scenario, inbox := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Signals','signals_test','active',now(),now())`, tenant)
	exec(`INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payments','transaction',now(),now())`, scenario, tenant)
	exec(`INSERT INTO case_manager.inboxes(id,tenant_id,name,created_at,updated_at) VALUES($1,$2,'Fraud',now(),now())`, inbox, tenant)
	member := func(role string, inInbox bool) workflow.AuthoringActor {
		user, sid := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO identity.users(id,display_name) VALUES($1,'User')`, user)
		exec(`INSERT INTO identity.memberships(tenant_id,user_id,roles) VALUES($1,$2,ARRAY[$3::text])`, tenant, user, role)
		exec(`INSERT INTO identity.sessions(id,digest,tenant_id,user_id,expires_at,idle_until) VALUES($1,$4::bytea,$2,$3,now()+interval '1 hour',now()+interval '1 hour')`, sid, tenant, user, []byte(sid))
		if inInbox {
			exec(`INSERT INTO case_manager.inbox_users(id,tenant_id,inbox_id,user_id,created_at) VALUES($1,$2,$3,$4,now())`, uuid.NewString(), tenant, inbox, user)
		}
		return workflow.AuthoringActor{UserID: user, SessionID: sid, Version: 1}
	}
	admin := member("platform_admin", true)
	outsider := member("platform_admin", false) // workflows:write, no inbox access
	viewer := member("platform_viewer", true)   // workflows:read only
	repo := WorkflowAuthoringRepository{DB: db}
	events := func(rule string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM core.workflow_authoring_events WHERE tenant_id=$1 AND rule_id=$2`, tenant, rule).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	actionsOf := func(rule string) []workflow.Action {
		t.Helper()
		v, err := loadStructuredRule(ctx, db, tenant, scenario, rule)
		if err != nil {
			t.Fatal(err)
		}
		return v.Actions
	}

	// A case rule first, owned by the inbox.
	caseRule, err := repo.Save(ctx, tenant, scenario, admin, workflow.CaseRule{ID: uuid.NewString(), Name: "Review", Enabled: true, Outcomes: []string{"review"}, ActionType: workflow.ActionTypeCreateCase, InboxID: inbox, Title: "Review case", TagIDs: []string{}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if caseRule.RiskSignals == nil || len(*caseRule.RiskSignals) != 0 || caseRule.ContinueEvaluation == nil || *caseRule.ContinueEvaluation {
		t.Fatalf("case rule defaults = %+v", caseRule)
	}

	var signalRule workflow.CaseRule
	t.Run("risk-signal rule without inbox access", func(t *testing.T) {
		in := workflow.CaseRule{ID: uuid.NewString(), Name: "Flag declined IPs", Enabled: true, Outcomes: []string{"decline"}, ActionType: workflow.ActionTypeSetRiskSignal,
			RiskSignals: signalsPtr(authoringSignal(uuid.NewString(), "ip_address", "declined", 20), authoringSignal(uuid.NewString(), "device_ip", "declined_device", 5))}
		signalRule, err = repo.Save(ctx, tenant, scenario, outsider, in, "")
		if err != nil {
			t.Fatal(err)
		}
		if signalRule.ActionType != workflow.ActionTypeSetRiskSignal || !signalRule.Continues() || len(signalRule.Signals()) != 2 || signalRule.Signals()[0].ID != in.Signals()[0].ID || signalRule.Signals()[1].Signal != "declined_device" {
			t.Fatalf("saved = %+v", signalRule)
		}
		values, err := NewWorkflowRuleRepository(db).ListStructured(ctx, tenant, scenario)
		if err != nil || len(values) != 2 || values[0].Rule.ID != signalRule.ID || !values[0].Rule.Fallthrough || len(values[0].Actions) != 2 {
			t.Fatalf("continuing risk-signal rule must be evaluated first: %+v %v", values, err)
		}
		for _, a := range values[0].Actions {
			if a.ActionType != workflow.ActionTypeSetRiskSignal {
				t.Fatalf("unexpected action %+v", a)
			}
			if _, err := workflow.ParseRiskSignalActionConfig(a.ActionConfig); err != nil {
				t.Fatalf("stored config rejected by the v1 parser: %v", err)
			}
		}
		page, err := repo.List(ctx, tenant, scenario, outsider)
		if err != nil || len(page.Rules) != 1 || page.Rules[0].ID != signalRule.ID || page.OtherRules != 0 {
			t.Fatalf("outsider sees only the inbox-free rule: %+v %v", page, err)
		}
		page, err = repo.List(ctx, tenant, scenario, viewer)
		if err != nil || len(page.Rules) != 2 {
			t.Fatalf("viewer list = %+v %v", page, err)
		}
		// Replay of the original request after a lost acknowledgement.
		if again, err := repo.Save(ctx, tenant, scenario, outsider, in, ""); err != nil || !again.UpdatedAt.Equal(*signalRule.UpdatedAt) {
			t.Fatalf("replay = %+v %v", again, err)
		}
		if n := events(signalRule.ID); n != 1 {
			t.Fatalf("audit events = %d", n)
		}
		var snapshot string
		if err := db.QueryRow(ctx, `SELECT snapshot::text FROM core.workflow_authoring_events WHERE rule_id=$1`, signalRule.ID).Scan(&snapshot); err != nil || !strings.Contains(snapshot, "declined_device") || !strings.Contains(snapshot, `"continue_evaluation": true`) {
			t.Fatalf("audit snapshot = %s %v", snapshot, err)
		}
	})

	t.Run("authorization", func(t *testing.T) {
		withSignals := caseRule
		withSignals.RiskSignals = signalsPtr(authoringSignal(uuid.NewString(), "ip_address", "reviewed", 3))
		if _, err := repo.Save(ctx, tenant, scenario, outsider, withSignals, ""); !errors.Is(err, workflow.ErrAuthoringDenied) {
			t.Fatalf("outsider changed a case rule of a private inbox: %v", err)
		}
		changed := signalRule
		changed.Name = "Viewer edit"
		if _, err := repo.Save(ctx, tenant, scenario, viewer, changed, ""); !errors.Is(err, workflow.ErrAuthoringDenied) {
			t.Fatalf("viewer wrote a risk-signal rule: %v", err)
		}
		foreign := outsider
		foreign.SessionID = uuid.NewString()
		if _, err := repo.Save(ctx, tenant, scenario, foreign, changed, ""); !errors.Is(err, workflow.ErrAuthoringDenied) {
			t.Fatalf("foreign session: %v", err)
		}
		if _, err := repo.Save(ctx, uuid.NewString(), scenario, outsider, changed, ""); !errors.Is(err, workflow.ErrAuthoringDenied) {
			t.Fatalf("foreign tenant: %v", err)
		}
		if err := repo.Delete(ctx, tenant, scenario, viewer, signalRule.ID, *signalRule.UpdatedAt); !errors.Is(err, workflow.ErrAuthoringDenied) {
			t.Fatalf("viewer delete: %v", err)
		}
	})

	t.Run("case rule with risk signals", func(t *testing.T) {
		caseActionID := ""
		for _, a := range actionsOf(caseRule.ID) {
			caseActionID = a.ID
		}
		first, second := authoringSignal(uuid.NewString(), "ip_address", "reviewed", 3), authoringSignal(uuid.NewString(), "card_ip", "reviewed_card", 4)
		in := caseRule
		in.RiskSignals = signalsPtr(first, second)
		saved, err := repo.Save(ctx, tenant, scenario, admin, in, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(saved.Signals()) != 2 || saved.Continues() {
			t.Fatalf("saved = %+v", saved)
		}
		actions := actionsOf(caseRule.ID)
		if len(actions) != 3 || actions[0].ID != caseActionID || actions[0].ActionType != workflow.ActionTypeCreateCase || actions[1].ID != first.ID || actions[2].ID != second.ID {
			t.Fatalf("actions = %+v (case action %s must stay first with a stable id)", actions, caseActionID)
		}
		// A client that predates risk_signals edits the name only: signals stay.
		legacy := saved
		legacy.RiskSignals, legacy.ContinueEvaluation = nil, nil
		legacy.Name = "Review (renamed)"
		renamed, err := repo.Save(ctx, tenant, scenario, admin, legacy, "")
		if err != nil || len(renamed.Signals()) != 2 || renamed.Name != "Review (renamed)" {
			t.Fatalf("legacy edit = %+v %v", renamed, err)
		}
		// Stale version.
		stale := saved
		stale.Name = "Stale"
		_, err = repo.Save(ctx, tenant, scenario, admin, stale, "")
		requireAuthoringConflict(t, err, workflow.ConflictRuleVersionStale)
		// Remove one signal and change the other.
		edit := renamed
		changed := second
		changed.Weight = 9
		edit.RiskSignals = signalsPtr(changed)
		trimmed, err := repo.Save(ctx, tenant, scenario, admin, edit, "")
		if err != nil || len(trimmed.Signals()) != 1 || trimmed.Signals()[0].ID != second.ID || trimmed.Signals()[0].Weight != 9 {
			t.Fatalf("trim = %+v %v", trimmed, err)
		}
		if actions := actionsOf(caseRule.ID); len(actions) != 2 || actions[0].ID != caseActionID || actions[1].ID != second.ID {
			t.Fatalf("actions after trim = %+v", actions)
		}
		// Kind changes are rejected, not silently reordered.
		kind := trimmed
		kind.ActionType, kind.InboxID, kind.Title = workflow.ActionTypeSetRiskSignal, "", ""
		if _, err := repo.Save(ctx, tenant, scenario, admin, kind, ""); !errors.Is(err, workflow.ErrAuthoringInvalid) {
			t.Fatalf("kind change: %v", err)
		}
		// A do_nothing rule cannot keep signals.
		noop := trimmed
		noop.ActionType, noop.InboxID, noop.Title, noop.RiskSignals = workflow.ActionTypeDoNothing, "", "", nil
		noop.Condition, noop.Outcomes = &workflow.ConditionTree{Kind: "outcome_in", Outcomes: []string{"review"}}, []string{}
		if _, err := repo.Save(ctx, tenant, scenario, admin, noop, ""); !errors.Is(err, workflow.ErrAuthoringInvalid) {
			t.Fatalf("do_nothing with kept signals: %v", err)
		}
		// A signal id that belongs to another rule is never taken over.
		steal := trimmed
		steal.RiskSignals = signalsPtr(trimmed.Signals()[0], authoringSignal(signalRule.Signals()[0].ID, "ip_address", "x", 1))
		_, err = repo.Save(ctx, tenant, scenario, admin, steal, "")
		if c := requireAuthoringConflict(t, err, workflow.ConflictRiskSignalIDInUse); fmt.Sprint(c.Details["risk_signal_ids"]) != fmt.Sprint([]string{signalRule.Signals()[0].ID}) {
			t.Fatalf("foreign signal id details: %v", c.Details)
		}
		caseRule = trimmed
	})

	t.Run("audit failure rolls back signal changes", func(t *testing.T) {
		exec(`CREATE FUNCTION core.fail_signal_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test failure'; END $$; CREATE TRIGGER fail_signal_audit BEFORE INSERT ON core.workflow_authoring_events FOR EACH ROW EXECUTE FUNCTION core.fail_signal_audit()`)
		before := actionsOf(caseRule.ID)
		in := caseRule
		in.RiskSignals = signalsPtr(authoringSignal(uuid.NewString(), "ip_address", "rolled_back", 1))
		if _, err := repo.Save(ctx, tenant, scenario, admin, in, ""); err == nil {
			t.Fatal("audit failure committed")
		}
		after := actionsOf(caseRule.ID)
		if len(after) != len(before) || after[1].ID != before[1].ID || string(after[1].ActionConfig) != string(before[1].ActionConfig) {
			t.Fatalf("partial save: %+v", after)
		}
		exec(`DROP TRIGGER fail_signal_audit ON core.workflow_authoring_events`)
	})

	t.Run("concurrent edits of one rule", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				edit := signalRule
				edit.Name = "Concurrent " + string(rune('A'+i))
				_, err := repo.Save(ctx, tenant, scenario, outsider, edit, "")
				errs <- err
			}(i)
		}
		wg.Wait()
		close(errs)
		ok, conflicts := 0, 0
		for err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, workflow.ErrAuthoringConflict):
				conflicts++
			default:
				t.Fatal(err)
			}
		}
		if ok != 1 || conflicts != 3 {
			t.Fatalf("ok=%d conflicts=%d, want exactly one winner", ok, conflicts)
		}
		page, err := repo.List(ctx, tenant, scenario, outsider)
		if err != nil {
			t.Fatal(err)
		}
		signalRule = page.Rules[0]
	})

	t.Run("trigger change between validation and write", func(t *testing.T) {
		edit := signalRule
		edit.Name = "Validated against another trigger"
		_, err := repo.Save(ctx, tenant, scenario, outsider, edit, "customer")
		if c := requireAuthoringConflict(t, err, workflow.ConflictTriggerChanged); c.Details["expected_trigger_object_type"] != "customer" || c.Details["current_trigger_object_type"] != "transaction" {
			t.Fatalf("trigger mismatch details: %v", c.Details)
		}
		if got, err := repo.ScenarioTrigger(ctx, tenant, scenario, outsider); err != nil || got != "transaction" {
			t.Fatalf("trigger = %s %v", got, err)
		}
	})

	t.Run("v1 rules round-trip", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		ruleID, actionID := uuid.NewString(), uuid.NewString()
		rules, conditions, actions := NewWorkflowRuleRepository(db), NewWorkflowConditionRepository(db), NewWorkflowActionRepository(db)
		// Exactly what POST .../workflow-rules, .../conditions and .../actions
		// store: no fallthrough, an outcome_in condition and a raw v1 config.
		if _, err := rules.Create(ctx, workflow.Rule{ID: ruleID, TenantID: tenant, ScenarioID: scenario, Name: "v1 decline signal", Priority: 50, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if _, err := conditions.Create(ctx, workflow.Condition{ID: uuid.NewString(), TenantID: tenant, RuleID: ruleID, Function: workflow.ConditionOutcomeIn, Params: json.RawMessage(`["decline", "block_and_review"]`), CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		v1Config := json.RawMessage(`{"subject_type":"api_key","subject_expression":{"function":"lower","children":[{"function":"Payload","children":[{"constant":"api_key"}]}]},"signal":"declined","weight":-15,"ttl_seconds":86400}`)
		if _, err := actions.Create(ctx, workflow.Action{ID: actionID, TenantID: tenant, RuleID: ruleID, ActionType: workflow.ActionTypeSetRiskSignal, ActionConfig: v1Config, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		// A v1 rule the contract cannot represent stays counted, untouched.
		otherID := uuid.NewString()
		if _, err := rules.Create(ctx, workflow.Rule{ID: otherID, TenantID: tenant, ScenarioID: scenario, Name: "v1 two conditions", Priority: 51, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		for _, fn := range []workflow.ConditionType{workflow.ConditionAlways, workflow.ConditionOutcomeIn} {
			params := json.RawMessage(`null`)
			if fn == workflow.ConditionOutcomeIn {
				params = json.RawMessage(`["review"]`)
			}
			if _, err := conditions.Create(ctx, workflow.Condition{ID: uuid.NewString(), TenantID: tenant, RuleID: otherID, Function: fn, Params: params, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := actions.Create(ctx, workflow.Action{ID: uuid.NewString(), TenantID: tenant, RuleID: otherID, ActionType: workflow.ActionTypeSetRiskSignal, ActionConfig: v1Config, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}

		page, err := repo.List(ctx, tenant, scenario, outsider)
		if err != nil {
			t.Fatal(err)
		}
		var got *workflow.CaseRule
		for i := range page.Rules {
			if page.Rules[i].ID == ruleID {
				got = &page.Rules[i]
			}
		}
		if got == nil || page.OtherRules != 1 || got.ActionType != workflow.ActionTypeSetRiskSignal || got.Continues() || len(got.Outcomes) != 2 ||
			len(got.Signals()) != 1 || got.Signals()[0].ID != actionID || got.Signals()[0].Weight != -15 || got.Signals()[0].SubjectField != "" {
			t.Fatalf("v1 rule as authored = %+v (other_rules %d)", got, page.OtherRules)
		}
		// GET -> PUT unchanged: no write, no audit, same version.
		echo, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var put workflow.CaseRule
		if err := json.Unmarshal(echo, &put); err != nil {
			t.Fatal(err)
		}
		same, err := repo.Save(ctx, tenant, scenario, outsider, put, "")
		if err != nil || !same.UpdatedAt.Equal(now) || events(ruleID) != 0 {
			t.Fatalf("unchanged round trip = %+v %v (events %d)", same, err, events(ruleID))
		}
		// An edit keeps the action identity, the semantics of the v1 config,
		// the rule's place in the evaluation order and its stop behaviour.
		put.Name = "v1 decline signal (edited)"
		edited, err := repo.Save(ctx, tenant, scenario, outsider, put, "")
		if err != nil {
			t.Fatal(err)
		}
		stored, err := loadStructuredRule(ctx, db, tenant, scenario, ruleID)
		if err != nil || stored.Rule.Priority != 50 || stored.Rule.Fallthrough || len(stored.Actions) != 1 || stored.Actions[0].ID != actionID ||
			stored.Conditions[0].Function != workflow.ConditionOutcomeIn || edited.Name != put.Name {
			t.Fatalf("edited v1 rule = %+v %v", stored, err)
		}
		var before, after any
		_ = json.Unmarshal(v1Config, &before)
		_ = json.Unmarshal(stored.Actions[0].ActionConfig, &after)
		if b, _ := json.Marshal(before); string(b) != func() string { a, _ := json.Marshal(after); return string(a) }() {
			t.Fatalf("v1 config changed: %s -> %s", v1Config, stored.Actions[0].ActionConfig)
		}
		other, err := loadStructuredRule(ctx, db, tenant, scenario, otherID)
		if err != nil || len(other.Conditions) != 2 || !other.Rule.UpdatedAt.Equal(now) {
			t.Fatalf("unrepresentable rule touched: %+v %v", other, err)
		}
	})

	t.Run("delete a risk-signal rule without inbox access", func(t *testing.T) {
		if err := repo.Delete(ctx, tenant, scenario, outsider, signalRule.ID, *signalRule.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		page, err := repo.List(ctx, tenant, scenario, outsider)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Rules {
			if r.ID == signalRule.ID {
				t.Fatal("deleted rule listed")
			}
		}
	})
}
