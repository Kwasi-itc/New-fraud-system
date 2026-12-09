package postgres

import (
	"encoding/json"
	"testing"
)

func TestAdaptationComparisonIgnoresPropertyOrderAndPreservesLargeNumbers(t *testing.T) {
	left := []byte(`{"function":"gt","children":[{"constant":9007199254740993},{"constant":1}]}`)
	right := []byte(`{"children":[{"constant":9007199254740993},{"constant":1}],"function":"gt"}`)
	if !sameAdaptationAST(left, right) {
		t.Fatal("property order produced a false rule change")
	}
	if sameAdaptationAST(left, []byte(`{"function":"gt","children":[{"constant":9007199254740992},{"constant":1}]}`)) {
		t.Fatal("rounded distinct numeric constants")
	}
	raw := json.RawMessage(`{"baseline":{"rules":[{"id":"a","stable_rule_id":"stable","name":"Rule","description":"Test","score_modifier":50,"formula":{"constant":true}}]},"content":{"definition":{"rules":[{"stable_rule_id":"stable","name":"Rule","description":"Test","score_modifier":50,"formula_json":"{\"constant\":true}"}]}}}`)
	out, e := enrichAdaptationComparison(raw)
	if e != nil {
		t.Fatal(e)
	}
	var got struct {
		Comparison struct {
			Rules []struct {
				Change string `json:"change"`
			} `json:"rules"`
		} `json:"comparison"`
	}
	if e = json.Unmarshal(out, &got); e != nil || got.Comparison.Rules[0].Change != "preserved" {
		t.Fatalf("comparison %s: %v", out, e)
	}
}
