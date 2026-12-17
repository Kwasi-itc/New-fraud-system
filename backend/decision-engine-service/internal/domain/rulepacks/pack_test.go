package rulepacks

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

func field(t string) ports.TenantModelField { return ports.TenantModelField{Type: t} }

// testModel has one API transactions table with every field the shipped
// packs can bind, and an unrelated entity table.
func testModel() ports.TenantModel {
	return ports.TenantModel{RevisionID: "rev-1", RecordLookupField: "object_id", ManagedSystemFields: []string{"object_id", "updated_at"},
		Tables: map[string]ports.TenantModelTable{
			"payments": {Name: "payments", Fields: map[string]ports.TenantModelField{
				"object_id": field("string"), "updated_at": field("timestamp"), "created_at": field("timestamp"),
				"key_id": field("string"), "merchant_id": field("string"), "source_ip": field("ip_address"), "user_agent": field("string"),
				"route": field("string"), "amount": field("float"), "narration": field("string"), "customer_wallet": field("string"),
				"status": field("string"), "txn_type": field("string"),
			}},
			"merchants": {Name: "merchants", Fields: map[string]ports.TenantModelField{"object_id": field("string"), "merchant_name": field("string")}},
		}}
}

func mustPack(t *testing.T, id string) *Pack {
	t.Helper()
	p, ok, err := Find(id)
	if err != nil || !ok {
		t.Fatalf("pack %s: %v %v", id, ok, err)
	}
	return p
}

func TestCatalogueLoads(t *testing.T) {
	packs, err := Catalogue()
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) < 2 {
		t.Fatalf("expected at least two packs, got %d", len(packs))
	}
	for _, p := range packs {
		for _, r := range p.Rules {
			if len("rule-"+r.ID) > 64 {
				t.Fatalf("%s/%s: item id too long", p.ID, r.ID)
			}
		}
		if !strings.HasPrefix(p.Generator(), "rule-pack:"+p.ID+"@") {
			t.Fatalf("generator %s", p.Generator())
		}
	}
}

func TestParseRejectsBrokenTemplates(t *testing.T) {
	raw, err := packFiles.ReadFile("packs/payments-api-key-misuse.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(string) string{
		"unknown role":        func(s string) string { return strings.Replace(s, `{"$role": "source_ip"}`, `{"$role": "nope"}`, 1) },
		"unknown parameter":   func(s string) string { return strings.Replace(s, `{"$param": "lookback"}`, `{"$param": "nope"}`, 1) },
		"unknown placeholder": func(s string) string { return strings.Replace(s, `{"$table": true}`, `{"$tables": true}`, 1) },
		"unknown key":         func(s string) string { return strings.Replace(s, `"summary":`, `"sumary": "x", "summary":`, 1) },
		"bad default":         func(s string) string { return strings.Replace(s, `"default": "P30D"`, `"default": "P9999D"`, 1) },
		"bad pattern":         func(s string) string { return strings.Replace(s, `"default": "(?i)(curl`, `"default": "(?i)((curl`, 1) },
		"thresholds":          func(s string) string { return strings.Replace(s, `"review": 30`, `"review": 300`, 1) },
	} {
		if _, err := Parse([]byte(mutate(string(raw)))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSuggestionsAndUnavailableRoles(t *testing.T) {
	p := mustPack(t, "payments-api-key-misuse")
	model := testModel()
	tables := p.SuggestTables(model)
	if tables[0].Name != "payments" {
		t.Fatalf("table suggestion: %+v", tables)
	}
	roles := p.SuggestRoles(model, "payments")
	want := map[string]string{"event_time": "created_at", "api_key": "key_id", "source_ip": "source_ip", "user_agent": "user_agent",
		"route": "route", "amount": "amount", "narration": "narration", "counterparty": "customer_wallet", "request_status": "status"}
	for role, f := range want {
		if roles[role] != f {
			t.Errorf("role %s suggested %q, want %q", role, roles[role], f)
		}
	}
	if _, ok := roles["callback_url"]; ok {
		t.Errorf("callback_url bound without a matching field: %v", roles)
	}
	// Without a route field, route rules are unavailable with the reason; the
	// callback rule falls back to its narration-only variant.
	delete(roles, "route")
	plan, err := p.Instantiate(model, Selection{ObjectType: "payments", Roles: roles}, nil)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]PlannedRule{}
	for _, r := range plan.Rules {
		byID[r.ID] = r
	}
	for _, id := range []string{"route_fan_out", "first_sensitive_route"} {
		r := byID[id]
		if r.Available || r.Formula != nil || !strings.Contains(r.Reason, "API route") || len(r.MissingRole) != 1 || r.MissingRole[0] != "route" {
			t.Errorf("%s: %+v", id, r)
		}
	}
	callback := byID["out_of_band_callback"]
	if !callback.Available || !strings.Contains(callback.VariantNote, "narration only") || strings.Contains(string(callback.Formula), "callback") {
		t.Errorf("callback fallback: %+v %s", callback, callback.Formula)
	}
	for _, d := range plan.Definitions {
		if d.ID == "key_routes" {
			t.Errorf("definition of an unavailable rule planned: %+v", d)
		}
	}
	if len(plan.SelectedRules()) != len(p.Rules)-2 {
		t.Errorf("selected available rules: %d", len(plan.SelectedRules()))
	}
}

func TestPlannedRuleSerializesReferencesAsArrays(t *testing.T) {
	p := mustPack(t, "payments-api-key-misuse")
	model := testModel()
	plan, err := p.Instantiate(model, Selection{ObjectType: "payments", Roles: p.SuggestRoles(model, "payments")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(plan.Rules)
	if err != nil {
		t.Fatal(err)
	}
	var rules []struct {
		ID          string   `json:"id"`
		Definitions []string `json:"definitions"`
		Lists       []string `json:"lists"`
	}
	if err := json.Unmarshal(data, &rules); err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if r.Definitions == nil || r.Lists == nil {
			t.Errorf("%s: definitions and lists must be JSON arrays even when empty", r.ID)
		}
	}
}

func TestInstantiateExpandsPlaceholders(t *testing.T) {
	p := mustPack(t, "payments-api-key-misuse")
	model := testModel()
	roles := p.SuggestRoles(model, "payments")
	score := 55
	sel := Selection{ObjectType: "payments", Roles: roles, Rules: []RuleChoice{
		{ID: "one_source_many_keys", Score: &score, Parameters: map[string]json.RawMessage{"window": json.RawMessage(`"PT6H"`), "min_keys": json.RawMessage(`3`)}},
		{ID: "new_source_ip"},
		{ID: "revoked_key"},
	}}
	resolved := map[string]string{}
	plan, err := p.Instantiate(model, sel, func(d PlannedDefinition) (Resolution, error) {
		resolved[d.ID] = d.Name
		return Resolution{Name: d.Name + "_2", Source: "proposed"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	selected := plan.SelectedRules()
	if len(selected) != 3 {
		t.Fatalf("selected: %d", len(selected))
	}
	many := selected[1]
	if many.ID != "one_source_many_keys" || many.Score != 55 {
		t.Fatalf("order or score: %+v", many)
	}
	f := string(many.Formula)
	for _, want := range []string{`"constant":"payments"`, `"constant":"key_id"`, `"constant":"PT6H"`, `"constant":3}`, `"TimeAdd"`} {
		if !strings.Contains(f, want) {
			t.Errorf("formula misses %s: %s", want, f)
		}
	}
	if strings.Contains(f, "$") {
		t.Errorf("unexpanded placeholder: %s", f)
	}
	if len(plan.Definitions) != 1 || plan.Definitions[0].Name != "rpk_key_source_ips_2" || resolved["key_source_ips"] != "rpk_key_source_ips" {
		t.Fatalf("definitions: %+v %v", plan.Definitions, resolved)
	}
	if !strings.Contains(string(selected[0].Formula), `"rpk_key_source_ips_2"`) {
		t.Errorf("resolved name not used: %s", selected[0].Formula)
	}
	if len(plan.Lists) != 1 || plan.Lists[0].Name != "rpk_revoked_api_keys" {
		t.Errorf("lists: %+v", plan.Lists)
	}
}

func TestInstantiateReportsInputProblems(t *testing.T) {
	p := mustPack(t, "payments-api-key-misuse")
	model := testModel()
	sel := Selection{ObjectType: "payments",
		Roles:      map[string]string{"amount": "narration", "api_key": "missing", "source_ip": "key_id", "user_agent": "key_id", "nope": "x"},
		Rules:      []RuleChoice{{ID: "unknown"}, {ID: "new_source_ip", Parameters: map[string]json.RawMessage{"lookback": json.RawMessage(`"forever"`), "x": json.RawMessage(`1`)}}},
		Thresholds: &Thresholds{Review: 50, BlockAndReview: 40, Decline: 100}}
	_, err := p.Instantiate(model, sel, nil)
	var input *InputError
	if !errors.As(err, &input) {
		t.Fatalf("expected input error, got %v", err)
	}
	paths := map[string]bool{}
	for _, pr := range input.Problems {
		paths[pr.Path] = true
	}
	for _, want := range []string{"roles.amount", "roles.api_key", "roles.user_agent", "roles.nope", "rules.unknown",
		"rules.new_source_ip.parameters.lookback", "rules.new_source_ip.parameters.x", "thresholds"} {
		if !paths[want] {
			t.Errorf("missing problem %s in %+v", want, input.Problems)
		}
	}
	if _, err := p.Instantiate(model, Selection{ObjectType: "nope"}, nil); !errors.As(err, &input) {
		t.Fatalf("unknown table: %v", err)
	}
}

func TestTriggerVariantFollowsBoundRoles(t *testing.T) {
	p := mustPack(t, "payouts-disbursements")
	model := testModel()
	roles := p.SuggestRoles(model, "payments")
	if roles["transaction_type"] != "txn_type" || roles["account"] != "merchant_id" {
		t.Fatalf("roles: %v", roles)
	}
	plan, err := p.Instantiate(model, Selection{ObjectType: "payments", Roles: roles}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plan.Trigger), `"txn_type"`) || !strings.Contains(string(plan.Trigger), `"payout"`) {
		t.Fatalf("typed trigger: %s", plan.Trigger)
	}
	delete(roles, "transaction_type")
	if plan, err = p.Instantiate(model, Selection{ObjectType: "payments", Roles: roles}, nil); err != nil || strings.Contains(string(plan.Trigger), "txn_type") {
		t.Fatalf("fallback trigger: %s %v", plan.Trigger, err)
	}
}
