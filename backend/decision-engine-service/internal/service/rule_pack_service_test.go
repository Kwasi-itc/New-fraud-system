package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/rulepacks"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type rulePackModelReader struct{ model ports.TenantModel }

func (r rulePackModelReader) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return r.model, nil
}
func (rulePackModelReader) CreateIndexJob(context.Context, string, string, string, []string, string) (ports.ManagedIndexJob, error) {
	return ports.ManagedIndexJob{}, nil
}
func (rulePackModelReader) ListIndexJobs(context.Context, string) ([]ports.ManagedIndexJob, error) {
	return nil, nil
}
func (rulePackModelReader) RetryIndexJob(context.Context, string, string) error { return nil }

// rulePackDefinitions is an in-memory definition catalogue standing in for
// ingestion's read views.
type rulePackDefinitions struct {
	profiles map[string]ports.ProfileDefinition
	sets     map[string]ports.SeenValueSet
}

func (d rulePackDefinitions) ProfileDefinition(_ context.Context, _ string, name, _ string) (ports.ProfileDefinition, bool, error) {
	p, ok := d.profiles[name]
	return p, ok, nil
}
func (rulePackDefinitions) EntityProfile(context.Context, string, ports.ProfileDefinition, string, string) (ports.EntityProfile, bool, error) {
	return ports.EntityProfile{}, false, nil
}
func (d rulePackDefinitions) SeenValueSet(_ context.Context, _ string, name string) (ports.SeenValueSet, bool, error) {
	s, ok := d.sets[name]
	return s, ok, nil
}
func (rulePackDefinitions) SeenValueObservation(context.Context, string, ports.SeenValueSet, string, string, string) (ports.SeenValueObservation, error) {
	return ports.SeenValueObservation{}, nil
}

const rulePackTable = "events"

// rulePackReferenceModel has one field per pack role, named f_<role>, of the role's
// preferred type (alternate picks the last accepted type instead).
func rulePackReferenceModel(p *rulepacks.Pack, alternate bool) (ports.TenantModel, map[string]string) {
	fields := map[string]ports.TenantModelField{"object_id": {Name: "object_id", Type: "string"}}
	roles := map[string]string{}
	for _, role := range p.Roles {
		typ := role.Types[0]
		if alternate {
			typ = role.Types[len(role.Types)-1]
		}
		name := "f_" + role.ID
		fields[name] = ports.TenantModelField{Name: name, Type: typ, Nullable: true}
		roles[role.ID] = name
	}
	return ports.TenantModel{RevisionID: "rev-1", RecordLookupField: "object_id", ManagedSystemFields: []string{"object_id"},
		Tables: map[string]ports.TenantModelTable{rulePackTable: {Name: rulePackTable, Fields: fields}}}, roles
}

func rulePackTestService(model ports.TenantModel, defs rulePackDefinitions) RulePackService {
	v := NewValidationService(rulePackModelReader{model}, nil, nil, nil)
	v.SetAggregatePushdownPolicy("enabled", []string{"count", "count_distinct", "sum", "avg"})
	if defs.profiles == nil {
		defs.profiles = map[string]ports.ProfileDefinition{}
	}
	if defs.sets == nil {
		defs.sets = map[string]ports.SeenValueSet{}
	}
	v.SetStatisticsReaders(defs, defs)
	return RulePackService{Validator: v}
}

// Every shipped template, with every rule selected and every role bound,
// must pass the decision engine's real validators (structural, type and
// statistical-reference checks) with both the preferred and the alternate
// field types.
func TestEveryShippedTemplateValidatesAgainstReferenceModel(t *testing.T) {
	packs, err := rulepacks.Catalogue()
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) < 2 {
		t.Fatalf("expected at least two packs, got %d", len(packs))
	}
	for _, p := range packs {
		for _, alternate := range []bool{false, true} {
			model, roles := rulePackReferenceModel(p, alternate)
			svc := rulePackTestService(model, rulePackDefinitions{})
			preview, err := svc.preview(context.Background(), "t1", p, rulepacks.Selection{ObjectType: rulePackTable, Roles: roles})
			if err != nil {
				t.Fatalf("%s (alternate=%v): %v", p.ID, alternate, err)
			}
			if !preview.Importable {
				t.Fatalf("%s (alternate=%v) does not validate: %v", p.ID, alternate, preview.Blocking)
			}
			if got := len(preview.Plan.SelectedRules()); got != len(p.Rules) {
				t.Fatalf("%s: %d of %d rules selected", p.ID, got, len(p.Rules))
			}
			if len(preview.Validation.Waiting) != 0 {
				t.Fatalf("%s: proposed definitions must validate as usable, waiting=%v", p.ID, preview.Validation.Waiting)
			}
			content, _, err := rulePackContent(p, preview)
			if err != nil {
				t.Fatalf("%s content: %v", p.ID, err)
			}
			parsed, err := a.ParseSetupContent(content)
			if err != nil {
				t.Fatalf("%s stored content: %v", p.ID, err)
			}
			if parsed.RulePack == nil || parsed.RulePack.PackID != p.ID || len(parsed.Scenario.Rules) != len(p.Rules) {
				t.Fatalf("%s: unexpected stored content %+v", p.ID, parsed.RulePack)
			}
		}
	}
}

func TestRulePackPreviewMarksUnmappedRolesUnavailable(t *testing.T) {
	p, _, err := rulepacks.Find("payments-api-key-misuse")
	if err != nil || p == nil {
		t.Fatalf("pack: %v", err)
	}
	model, roles := rulePackReferenceModel(p, false)
	delete(roles, "callback_url")
	roles["route"] = ""
	svc := rulePackTestService(model, rulePackDefinitions{})
	preview, err := svc.preview(context.Background(), "t1", p, rulepacks.Selection{ObjectType: rulePackTable, Roles: roles})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.Importable {
		t.Fatalf("the available rules should still validate: %v", preview.Blocking)
	}
	unavailable := map[string]rulepacks.PlannedRule{}
	for _, r := range preview.Plan.Rules {
		if !r.Available {
			unavailable[r.ID] = r
		}
	}
	for _, r := range preview.Plan.Rules {
		if r.ID == "out_of_band_callback" && (!r.Available || !strings.Contains(r.VariantNote, "narration only")) {
			t.Fatalf("without a callback URL field the narration-only variant should be used, got %+v", r)
		}
	}
	for _, id := range []string{"route_fan_out", "first_sensitive_route"} {
		r, ok := unavailable[id]
		if !ok || r.Reason == "" || len(r.MissingRole) == 0 {
			t.Fatalf("rule %s should be unavailable with a reason, got %+v", id, r)
		}
	}
	raw, _, err := rulePackContent(p, preview)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := a.ParseSetupContent(raw)
	if len(content.RulePack.Unavailable) != len(unavailable) {
		t.Fatalf("stored %d unavailable rules, want %d", len(content.RulePack.Unavailable), len(unavailable))
	}
	for _, r := range content.Scenario.Rules {
		if _, bad := unavailable[strings.TrimPrefix(r.ItemID, "rule_")]; bad {
			t.Fatalf("unavailable rule %s was stored as an item", r.ItemID)
		}
	}
	var stored map[string]any
	_ = json.Unmarshal(raw, &stored)
	if stored["notice"] != RulePackNotice || stored["generator"].(map[string]any)["provider"] != "none" {
		t.Fatalf("content must be labelled as generated from a pack: %v %v", stored["notice"], stored["generator"])
	}
}

func TestRulePackResolverReusesOrRenamesDefinitions(t *testing.T) {
	p, _, _ := rulepacks.Find("payouts-disbursements")
	model, roles := rulePackReferenceModel(p, false)
	profileName := p.Prefix + "_account_payout_amount"
	setName := p.Prefix + "_account_beneficiaries"
	tf := roles["event_time"]
	defs := rulePackDefinitions{
		// Same structure, still building: reused, and reported as waiting.
		profiles: map[string]ports.ProfileDefinition{profileName: {ProfileName: profileName, Status: "backfilling", TableName: rulePackTable,
			EntityField: roles["account"], TimeField: tf, ValueField: roles["amount"]}},
		// Another structure owns the name; the _2 name is disabled: _3 is proposed.
		sets: map[string]ports.SeenValueSet{
			setName:        {SetName: setName, Status: "active", TableName: rulePackTable, EntityField: roles["account"], ValueField: roles["product"]},
			setName + "_2": {SetName: setName + "_2", Status: "disabled", TableName: rulePackTable, EntityField: roles["account"], ValueField: roles["counterparty"]},
		},
	}
	svc := rulePackTestService(model, defs)
	preview, err := svc.preview(context.Background(), "t1", p, rulepacks.Selection{ObjectType: rulePackTable, Roles: roles})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]rulepacks.PlannedDefinition{}
	for _, d := range preview.Plan.Definitions {
		got[d.ID] = d
	}
	if d := got["account_payout_amount"]; d.Source != "existing" || d.Name != profileName || d.Status != "backfilling" {
		t.Fatalf("profile should be reused: %+v", d)
	}
	if d := got["account_beneficiaries"]; d.Source != "proposed" || d.Name != setName+"_3" {
		t.Fatalf("set should be renamed: %+v", d)
	}
	if len(preview.Validation.Waiting) == 0 || !preview.Importable {
		t.Fatalf("a building definition is waiting, not blocking: waiting=%v blocking=%v", preview.Validation.Waiting, preview.Blocking)
	}
	raw, _, err := rulePackContent(p, preview)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := a.ParseSetupContent(raw)
	for _, d := range content.Definitions {
		if d.Name == profileName {
			t.Fatal("an existing definition must not be proposed again")
		}
	}
}

func TestRulePackPreviewReportsSelectionProblems(t *testing.T) {
	p, _, _ := rulepacks.Find("collections-amount-anomalies")
	model, roles := rulePackReferenceModel(p, false)
	roles["amount"] = roles["account"] // string field for a numeric role
	svc := rulePackTestService(model, rulePackDefinitions{})
	_, err := svc.preview(context.Background(), "t1", p, rulepacks.Selection{ObjectType: rulePackTable, Roles: roles,
		Rules: []rulepacks.RuleChoice{{ID: "missing_rule"}}})
	e, ok := err.(*a.Error)
	if !ok || e.Status != 422 || e.Code != "rule_pack_selection_invalid" {
		t.Fatalf("want 422 selection error, got %v", err)
	}
	if problems, _ := e.Details.([]rulepacks.Problem); len(problems) < 2 {
		t.Fatalf("every problem should be reported at once: %+v", e.Details)
	}
}
