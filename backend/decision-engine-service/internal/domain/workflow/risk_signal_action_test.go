package workflow

import (
	"encoding/json"
	"testing"
	"time"
)

func TestParseRiskSignalActionConfig(t *testing.T) {
	t.Parallel()
	cfg, err := ParseRiskSignalActionConfig(json.RawMessage(`{"subject_type":"ip","subject_field":"ip_address","signal":"reconnaissance","weight":25,"ttl_seconds":86400}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TTL() != 24*time.Hour || cfg.Weight != 25 || cfg.SubjectField != "ip_address" {
		t.Fatalf("decoded %#v", cfg)
	}
	if _, err := ParseRiskSignalActionConfig(json.RawMessage(`{"subject_type":"api_key","subject_expression":{"function":"Payload","children":[{"constant":"api_key"}]},"signal":"declined","weight":-5,"ttl_seconds":60}`)); err != nil {
		t.Fatalf("expression subject: %v", err)
	}
	invalid := map[string]string{
		"not an object":       `[]`,
		"unknown key":         `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":1,"ttl_seconds":60,"ttl":5}`,
		"no subject":          `{"subject_type":"ip","signal":"s","weight":1,"ttl_seconds":60}`,
		"both subjects":       `{"subject_type":"ip","subject_field":"ip","subject_expression":{"function":"Payload"},"signal":"s","weight":1,"ttl_seconds":60}`,
		"expression not node": `{"subject_type":"ip","subject_expression":"ip","signal":"s","weight":1,"ttl_seconds":60}`,
		"bad subject type":    `{"subject_type":"IP","subject_field":"ip","signal":"s","weight":1,"ttl_seconds":60}`,
		"bad signal":          `{"subject_type":"ip","subject_field":"ip","signal":"Has Space","weight":1,"ttl_seconds":60}`,
		"zero weight":         `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":0,"ttl_seconds":60}`,
		"weight too large":    `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":1001,"ttl_seconds":60}`,
		"fractional weight":   `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":1.5,"ttl_seconds":60}`,
		"ttl too short":       `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":1,"ttl_seconds":59}`,
		"ttl too long":        `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":1,"ttl_seconds":7776001}`,
		"ttl overflow":        `{"subject_type":"ip","subject_field":"ip","signal":"s","weight":1,"ttl_seconds":9223372036854775807}`,
		"padded field":        `{"subject_type":"ip","subject_field":" ip","signal":"s","weight":1,"ttl_seconds":60}`,
	}
	for name, raw := range invalid {
		if _, err := ParseRiskSignalActionConfig(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: accepted %s", name, raw)
		}
	}
}

func TestSetRiskSignalIsAStructuredActionOnly(t *testing.T) {
	t.Parallel()
	config := json.RawMessage(`{"subject_type":"ip","subject_field":"ip_address","signal":"declined","weight":10,"ttl_seconds":3600}`)
	action := Action{TenantID: "t", RuleID: "r", ActionType: ActionTypeSetRiskSignal, ActionConfig: config}
	if err := action.Validate(); err != nil {
		t.Fatalf("structured action rejected: %v", err)
	}
	action.ActionConfig = json.RawMessage(`{"subject_type":"ip","signal":"declined","weight":10,"ttl_seconds":3600}`)
	if err := action.Validate(); err == nil {
		t.Fatal("invalid structured action accepted")
	}
	legacy := Definition{TenantID: "t", ScenarioID: "s", Name: "n", AllowedOutcomes: []string{"decline"}, ActionType: ActionTypeSetRiskSignal, ActionConfig: config}
	if err := legacy.Validate(); err == nil {
		t.Fatal("legacy workflow definitions must not accept set_risk_signal")
	}
	if IsCaseAction(ActionTypeSetRiskSignal) {
		t.Fatal("set_risk_signal must not be routed to case intake")
	}
}
