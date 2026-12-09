package postgres

import (
	"bytes"
	"encoding/json"
	"reflect"
)

// Compare immutable exported definitions without treating JSON property order as
// a rule change. Keep raw JSON in the envelope so numeric evidence is not rounded.
func enrichAdaptationComparison(raw json.RawMessage) (json.RawMessage, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	type baselineRule struct {
		ID          string          `json:"id"`
		StableID    string          `json:"stable_rule_id"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Formula     json.RawMessage `json:"formula"`
		Score       int             `json:"score_modifier"`
	}
	var baseline struct {
		Scenario map[string]json.RawMessage `json:"scenario"`
		Rules    []baselineRule             `json:"rules"`
	}
	var content struct {
		Definition struct {
			Trigger string `json:"trigger_formula_json"`
			Review  int    `json:"score_review_threshold"`
			Block   int    `json:"score_block_and_review_threshold"`
			Decline int    `json:"score_decline_threshold"`
			Rules   []struct {
				StableID    string `json:"stable_rule_id"`
				Name        string `json:"name"`
				Description string `json:"description"`
				Formula     string `json:"formula_json"`
				Score       int    `json:"score_modifier"`
			} `json:"rules"`
		} `json:"definition"`
	}
	_ = json.Unmarshal(envelope["baseline"], &baseline)
	if err := json.Unmarshal(envelope["content"], &content); err != nil {
		return raw, nil
	} // Explicit legacy content remains readable.
	oldRules := map[string]baselineRule{}
	for _, r := range baseline.Rules {
		id := r.StableID
		if id == "" {
			id = r.ID
		}
		oldRules[id] = r
	}
	rules := []map[string]any{}
	for index, r := range content.Definition.Rules {
		change := "added"
		var before any
		if old, ok := oldRules[r.StableID]; ok {
			change = "changed"
			before = old.Score
			if old.Score == r.Score && old.Name == r.Name && old.Description == r.Description && sameAdaptationAST(old.Formula, []byte(r.Formula)) {
				change = "preserved"
			}
		}
		rules = append(rules, map[string]any{"index": index, "change": change, "before_score": before, "after_score": r.Score})
	}
	comparison := map[string]any{"rules": rules}
	if trigger, ok := baseline.Scenario["trigger_formula"]; ok {
		comparison["trigger_changed"] = !sameAdaptationAST(trigger, []byte(content.Definition.Trigger))
	}
	thresholds := []map[string]any{}
	for _, v := range []struct {
		Name  string
		After int
	}{{"score_review_threshold", content.Definition.Review}, {"score_block_and_review_threshold", content.Definition.Block}, {"score_decline_threshold", content.Definition.Decline}} {
		var before any
		if b := baseline.Scenario[v.Name]; len(b) > 0 {
			var n json.Number
			if json.Unmarshal(b, &n) == nil {
				before = n
			}
		}
		thresholds = append(thresholds, map[string]any{"name": v.Name, "before": before, "after": v.After})
	}
	comparison["thresholds"] = thresholds
	encoded, err := json.Marshal(comparison)
	if err != nil {
		return nil, err
	}
	envelope["comparison"] = encoded
	return json.Marshal(envelope)
}
func sameAdaptationAST(left, right []byte) bool {
	var a, b any
	decode := func(raw []byte, value *any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return d.Decode(value)
	}
	return decode(left, &a) == nil && decode(right, &b) == nil && reflect.DeepEqual(a, b)
}
