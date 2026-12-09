package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
)

// ActionTypeSetRiskSignal writes carried risk state (core.risk_signals) for a
// subject of the evaluated object. Unlike other actions it is not dispatched:
// the row is inserted inside the decision persist transaction, so it commits
// or rolls back with the decision itself.
const ActionTypeSetRiskSignal ActionType = "set_risk_signal"

// MaxRiskSignalSubjectFieldBytes bounds subject_field.
const MaxRiskSignalSubjectFieldBytes = 200

// RiskSignalActionConfig is the action_config contract for set_risk_signal.
// Exactly one of SubjectField (a field of the evaluated object) or
// SubjectExpression (a rule-language expression evaluated against it) names
// the subject value.
type RiskSignalActionConfig struct {
	SubjectType       string          `json:"subject_type"`
	SubjectField      string          `json:"subject_field,omitempty"`
	SubjectExpression json.RawMessage `json:"subject_expression,omitempty"`
	Signal            string          `json:"signal"`
	Weight            int             `json:"weight"`
	TTLSeconds        int64           `json:"ttl_seconds"`
}

// TTL returns the configured time-to-live.
func (c RiskSignalActionConfig) TTL() time.Duration {
	return time.Duration(c.TTLSeconds) * time.Second
}

// ParseRiskSignalActionConfig decodes and validates a set_risk_signal
// configuration. Unknown keys are rejected so that misspelled settings fail at
// authoring time rather than being ignored.
func ParseRiskSignalActionConfig(raw json.RawMessage) (RiskSignalActionConfig, error) {
	var cfg RiskSignalActionConfig
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return RiskSignalActionConfig{}, fmt.Errorf("set_risk_signal action_config must be a JSON object with subject_type, subject_field or subject_expression, signal, weight and ttl_seconds: %w", err)
	}
	if decoder.More() {
		return RiskSignalActionConfig{}, fmt.Errorf("set_risk_signal action_config must be a single JSON object")
	}
	if err := cfg.Validate(); err != nil {
		return RiskSignalActionConfig{}, err
	}
	return cfg, nil
}

func (c RiskSignalActionConfig) Validate() error {
	if err := platform.ValidateRiskSubjectType(c.SubjectType); err != nil {
		return fmt.Errorf("set_risk_signal %w", err)
	}
	hasField := strings.TrimSpace(c.SubjectField) != ""
	expression := bytes.TrimSpace(c.SubjectExpression)
	hasExpression := len(expression) > 0 && !bytes.Equal(expression, []byte("null"))
	if hasField == hasExpression {
		return fmt.Errorf("set_risk_signal requires exactly one of subject_field or subject_expression")
	}
	if hasField && (len(c.SubjectField) > MaxRiskSignalSubjectFieldBytes || c.SubjectField != strings.TrimSpace(c.SubjectField)) {
		return fmt.Errorf("set_risk_signal subject_field must be a field name of at most %d bytes", MaxRiskSignalSubjectFieldBytes)
	}
	if hasExpression {
		var node map[string]json.RawMessage
		if err := json.Unmarshal(expression, &node); err != nil || node == nil {
			return fmt.Errorf("set_risk_signal subject_expression must be a rule expression object")
		}
	}
	if err := platform.ValidateRiskSignalName(c.Signal); err != nil {
		return fmt.Errorf("set_risk_signal %w", err)
	}
	if err := platform.ValidateRiskSignalWeight(c.Weight); err != nil {
		return fmt.Errorf("set_risk_signal %w", err)
	}
	// Bound seconds before converting, so a huge value cannot overflow Duration.
	ttl := platform.MaxRiskSignalTTL + time.Second
	if c.TTLSeconds > 0 && c.TTLSeconds <= int64(platform.MaxRiskSignalTTL/time.Second) {
		ttl = c.TTL()
	}
	if err := platform.ValidateRiskSignalTTL(ttl); err != nil {
		return fmt.Errorf("set_risk_signal %w", err)
	}
	return nil
}
