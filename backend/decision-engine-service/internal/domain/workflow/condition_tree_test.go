package workflow

import (
	"encoding/json"
	"testing"
)

func TestConditionTree(t *testing.T) {
	tree := ConditionTree{Kind: "all", Children: []ConditionTree{
		{Kind: "outcome_in", Outcomes: []string{"review", "decline"}},
		{Kind: "any", Children: []ConditionTree{{Kind: "payload", Field: "amount", Operator: "gte", Value: json.RawMessage(`100`)}, {Kind: "payload", Field: "flagged", Operator: "eq", Value: json.RawMessage(`true`)}}},
	}}
	if err := tree.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, outcome string
		fields        map[string]any
		want          bool
	}{
		{"number", "review", map[string]any{"amount": 100}, true},
		{"boolean branch", "decline", map[string]any{"flagged": true}, true},
		{"wrong outcome", "approve", map[string]any{"amount": 1000}, false},
		{"missing", "review", nil, false},
		{"no coercion", "review", map[string]any{"amount": "1000", "flagged": "true"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tree.Matches(tc.outcome, tc.fields); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		op     string
		value  string
		fields map[string]any
		want   bool
	}{
		{"neq", `1`, nil, false}, {"exists", ``, map[string]any{"x": nil}, true}, {"not_exists", ``, nil, true},
		{"eq", `null`, map[string]any{"x": nil}, true}, {"contains", `"risk"`, map[string]any{"x": "high risk"}, true},
		{"gt", `9007199254740992`, map[string]any{"x": json.Number("9007199254740993")}, true},
	} {
		n := ConditionTree{Kind: "payload", Field: "x", Operator: tc.op, Value: json.RawMessage(tc.value)}
		if err := n.Validate(); err != nil {
			t.Fatal(err)
		}
		if n.Matches("", tc.fields) != tc.want {
			t.Fatal(tc)
		}
	}
}

func TestConditionTreeRejectsInvalidAndUnboundedInput(t *testing.T) {
	invalid := []ConditionTree{
		{Kind: "all"}, {Kind: "outcome_in", Outcomes: []string{"unknown"}}, {Kind: "outcome_in", Outcomes: []string{"review", "review"}},
		{Kind: "payload", Field: "x", Operator: "gt", Value: json.RawMessage(`"10"`)},
		{Kind: "payload", Field: "x", Operator: "eq", Value: json.RawMessage(`{}`)},
		{Kind: "always", Children: []ConditionTree{{Kind: "never"}}},
	}
	deep := ConditionTree{Kind: "always"}
	for i := 0; i < 4; i++ {
		deep = ConditionTree{Kind: "all", Children: []ConditionTree{deep}}
	}
	invalid = append(invalid, deep)
	wide := ConditionTree{Kind: "all"}
	for i := 0; i < 64; i++ {
		wide.Children = append(wide.Children, ConditionTree{Kind: "always"})
	}
	invalid = append(invalid, wide)
	for _, n := range invalid {
		if n.Validate() == nil {
			t.Fatalf("accepted invalid tree: %+v", n)
		}
	}
}

func leaf(field, operator, value string) ConditionTree {
	n := ConditionTree{Kind: "payload", Field: field, Operator: operator}
	if value != "" {
		n.Value = json.RawMessage(value)
	}
	return n
}

// TestConditionTreeNullSemantics pins both policies on missing, null and
// present fields. Missing fields behave the same under both; a present JSON
// null differs.
func TestConditionTreeNullSemantics(t *testing.T) {
	missing := map[string]any{}
	null := map[string]any{"channel": nil}
	web := map[string]any{"channel": "web"}
	app := map[string]any{"channel": "app"}
	cases := []struct {
		name              string
		tree              ConditionTree
		fields            map[string]any
		twoValued, threeV bool
	}{
		{"neq on missing", leaf("channel", "neq", `"web"`), missing, false, false},
		{"neq on null", leaf("channel", "neq", `"web"`), null, true, false},
		{"neq on other value", leaf("channel", "neq", `"web"`), app, true, true},
		{"eq on value", leaf("channel", "eq", `"web"`), web, true, true},
		{"exists on null", leaf("channel", "exists", ""), null, true, false},
		{"not_exists on null", leaf("channel", "not_exists", ""), null, false, true},
		{"not_exists on missing", leaf("channel", "not_exists", ""), missing, true, true},
		{"exists on value", leaf("channel", "exists", ""), web, true, true},
		// any(unknown, true) is true; all(unknown, true) is unknown, so no match.
		{"any with unknown and true", ConditionTree{Kind: "any", Children: []ConditionTree{leaf("channel", "neq", `"web"`), {Kind: "always"}}}, null, true, true},
		{"all with unknown and true", ConditionTree{Kind: "all", Children: []ConditionTree{leaf("channel", "neq", `"web"`), {Kind: "always"}}}, null, true, false},
		{"all with unknown and false", ConditionTree{Kind: "all", Children: []ConditionTree{leaf("channel", "neq", `"web"`), {Kind: "never"}}}, null, false, false},
		{"gt on missing number", leaf("amount", "gt", `10`), missing, false, false},
		{"outcome is never unknown", ConditionTree{Kind: "all", Children: []ConditionTree{{Kind: "outcome_in", Outcomes: []string{"review"}}, leaf("channel", "not_exists", "")}}, null, false, true},
	}
	for _, c := range cases {
		for _, semantics := range []string{"", NullSemanticsTwoValued, NullSemanticsThreeValued} {
			tree := c.tree.WithNullSemantics(semantics)
			if err := tree.Validate(); err != nil {
				t.Fatalf("%s (%q): %v", c.name, semantics, err)
			}
			want := c.twoValued
			if semantics == NullSemanticsThreeValued {
				want = c.threeV
			}
			if got := tree.Matches("review", c.fields); got != want {
				t.Errorf("%s (%q): matches = %v, want %v", c.name, semantics, got, want)
			}
		}
	}
}

func TestConditionTreeNullSemanticsValidation(t *testing.T) {
	nullValue := leaf("channel", "eq", `null`)
	if err := nullValue.Validate(); err != nil {
		t.Fatalf("two-valued null literal rejected: %v", err)
	}
	if !nullValue.Matches("review", map[string]any{"channel": nil}) {
		t.Fatal("two-valued eq(null, null) no longer matches")
	}
	if err := nullValue.WithNullSemantics(NullSemanticsThreeValued).Validate(); err == nil {
		t.Fatal("three-valued null literal accepted")
	}
	if err := (ConditionTree{Kind: "always", NullSemantics: "sql"}).Validate(); err == nil {
		t.Fatal("unknown null_semantics accepted")
	}
	nested := ConditionTree{Kind: "all", Children: []ConditionTree{{Kind: "always", NullSemantics: NullSemanticsThreeValued}}}
	if err := nested.Validate(); err == nil {
		t.Fatal("null_semantics below the root accepted")
	}
	// Absent on input stays absent in JSON (stored trees are unchanged).
	raw, _ := json.Marshal(ConditionTree{Kind: "always"})
	if string(raw) != `{"kind":"always"}` {
		t.Fatalf("absent semantics serialised: %s", raw)
	}
}

func TestCaseRuleNullSemanticsDefaults(t *testing.T) {
	newRule := CaseRule{ActionType: ActionTypeDoNothing, Condition: &ConditionTree{Kind: "always"}}
	if got := newRule.WithDefaults(nil).Condition.NullSemantics; got != NullSemanticsThreeValued {
		t.Fatalf("new rule semantics %q", got)
	}
	stored := CaseRule{ActionType: ActionTypeDoNothing, Condition: &ConditionTree{Kind: "always", NullSemantics: NullSemanticsTwoValued}}
	if got := newRule.WithDefaults(&stored).Condition.NullSemantics; got != NullSemanticsTwoValued {
		t.Fatalf("update without semantics changed a two-valued rule to %q", got)
	}
	legacyStored := CaseRule{ActionType: ActionTypeDoNothing, Condition: &ConditionTree{Kind: "always"}}
	if got := newRule.WithDefaults(&legacyStored).Condition.NullSemantics; got != NullSemanticsTwoValued {
		t.Fatalf("update of a pre-semantics rule gave %q", got)
	}
	upgrade := CaseRule{ActionType: ActionTypeDoNothing, Condition: &ConditionTree{Kind: "always", NullSemantics: NullSemanticsThreeValued}}
	if got := upgrade.WithDefaults(&stored).Condition.NullSemantics; got != NullSemanticsThreeValued {
		t.Fatalf("explicit upgrade ignored: %q", got)
	}
	outcomes := CaseRule{ActionType: ActionTypeCreateCase, Outcomes: []string{"review"}}
	if got := newRule.WithDefaults(&outcomes).Condition.NullSemantics; got != NullSemanticsThreeValued {
		t.Fatalf("first tree on an outcomes rule gave %q", got)
	}
}
