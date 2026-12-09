package postgres

import (
	"testing"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// Evidence persisted before EvaluationNode.Details existed must decode
// unchanged, and evidence without details must serialize exactly as before.
func TestRuleExecutionEvidenceWithoutDetailsIsBackwardCompatible(t *testing.T) {
	t.Parallel()

	legacy := `{"function":"gt","return_value":true,"children":[{"function":"Payload","constant":"amount","return_value":500},{"function":"constant","constant":300,"return_value":300}]}`
	decoded, err := unmarshalRuleEvaluation([]byte(legacy))
	if err != nil {
		t.Fatalf("unmarshalRuleEvaluation(legacy) error = %v", err)
	}
	if decoded.Details != nil || decoded.Children[0].Details != nil {
		t.Fatalf("legacy evidence decoded with details: %#v", decoded)
	}
	encoded, err := marshalRuleEvaluation(decoded)
	if err != nil {
		t.Fatalf("marshalRuleEvaluation() error = %v", err)
	}
	if string(encoded) != legacy {
		t.Fatalf("re-encoded legacy evidence changed:\n got %s\nwant %s", encoded, legacy)
	}
}

func TestRuleExecutionEvidenceDetailsRoundTrip(t *testing.T) {
	t.Parallel()

	original := &domainast.EvaluationNode{
		Function:    "risk_signal_score",
		ReturnValue: 30.0,
		Details: map[string]any{
			"subject_type":  "ip",
			"subject_value": "203.0.113.7",
			"signal_count":  2.0,
		},
	}
	raw, err := marshalRuleEvaluation(original)
	if err != nil {
		t.Fatalf("marshalRuleEvaluation() error = %v", err)
	}
	decoded, err := unmarshalRuleEvaluation(raw)
	if err != nil {
		t.Fatalf("unmarshalRuleEvaluation() error = %v", err)
	}
	if decoded.Details["subject_type"] != "ip" || decoded.Details["subject_value"] != "203.0.113.7" || decoded.Details["signal_count"] != 2.0 {
		t.Fatalf("details did not round trip: %#v", decoded.Details)
	}
}
