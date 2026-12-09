package adaptation

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseSetupContentItemsAndDependencies(t *testing.T) {
	def := "def-a"
	raw := `{"kind":"tenant_setup","definitions":[{"item_id":"def-a","kind":"profile","name":"p"}],
 "feature_set":{"item_id":"feature_set","features":[{"item_id":"feat-a","depends_on":[{"kind":"profile","name":"p","source":"proposed","item_id":"def-a"}]},{"item_id":"feat-b","depends_on":[{"kind":"profile","name":"old","source":"existing","item_id":null}]}]},
 "scenario":{"item_id":"scenario","rules":[{"item_id":"rule-a"}]}}`
	c, err := ParseSetupContent(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range c.Items() {
		ids = append(ids, item.Section+":"+item.ItemID)
	}
	if strings.Join(ids, ",") != "definition:def-a,feature_set:feature_set,feature:feat-a,feature:feat-b,scenario:scenario,rule:rule-a" {
		t.Fatalf("items: %v", ids)
	}
	items := c.Items()[2:4]
	problems := UnappliedDependencies(items, map[string]string{def: ItemAccepted})
	if len(problems) != 1 || problems[0].ItemID != "feat-a" || problems[0].State != ItemAccepted {
		t.Fatalf("problems: %+v", problems)
	}
	if len(UnappliedDependencies(items, map[string]string{def: ItemApplied})) != 0 {
		t.Fatal("applied dependency reported")
	}
	for _, bad := range []string{
		`{"kind":"new_scenario"}`,
		`{"kind":"tenant_setup","definitions":[{"item_id":"x"},{"item_id":"x"}]}`,
		`{"kind":"tenant_setup","definitions":[{"item_id":"Upper"}]}`,
		`{"kind":"tenant_setup","definitions":[` + strings.Repeat(`{"item_id":"a"},`, MaxSetupDefinitions) + `{"item_id":"b"}]}`,
	} {
		if _, err := ParseSetupContent(json.RawMessage(bad)); err == nil {
			t.Fatalf("accepted %s", bad[:40])
		}
	}
	if (SetupDecision{Revision: 1, Decision: "accept"}).Validate() != nil || (SetupDecision{Revision: 1, Decision: "approve"}).Validate() == nil {
		t.Fatal("decision validation")
	}
	if (SetupApply{Revision: 1, Section: ApplyFeatureSet}).Validate() != nil || (SetupApply{Revision: 0, Section: ApplyScenario}).Validate() == nil {
		t.Fatal("apply validation")
	}
}

// The worker stores items it dropped during validation, and the model-written
// compact expression text, next to the reviewable items. They are not items:
// decoding ignores them, so a dropped item can never be decided or applied.
func TestParseSetupContentIgnoresDroppedItemsAndExpressionText(t *testing.T) {
	raw := `{"kind":"tenant_setup","schema_version":1,"response_schema_version":2,
 "definitions":[],
 "feature_set":{"item_id":"feature_set","features":[{"item_id":"feat-a","expression_json":"{\"function\":\"field_ref\"}","expression_text":"$amount"}]},
 "scenario":{"item_id":"scenario","trigger_formula_json":"{\"constant\":true}","trigger_formula_text":"true",
  "rules":[{"item_id":"rule-a","formula_json":"{\"function\":\"gte\"}","formula_text":"gte($amount, 1)"}]},
 "dropped_items":[{"item_id":"rule-b","section":"rule","cause":"invalid","reasons":["local/invalid_expression: ..."]},
  {"item_id":"def-x","section":"definition","cause":"invalid","reasons":["..."]}]}`
	c, err := ParseSetupContent(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Items()) != 4 {
		t.Fatalf("items: %+v", c.Items())
	}
	for _, dropped := range []string{"rule-b", "def-x"} {
		if _, found := c.Item(dropped); found {
			t.Fatalf("dropped item %s is reviewable", dropped)
		}
	}
	if c.Scenario.Rules[0].FormulaJSON != `{"function":"gte"}` {
		t.Fatalf("formula: %q", c.Scenario.Rules[0].FormulaJSON)
	}
}
