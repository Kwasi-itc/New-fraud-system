package anomaly

import (
	"encoding/json"
	"testing"
)

func TestModelShadowState(t *testing.T) {
	passed, failed := json.RawMessage(`{"passed":true}`), json.RawMessage(`{"passed":false}`)
	for _, tc := range []struct {
		name          string
		m             ModelRecord
		state, reason string
	}{
		{"shadow", ModelRecord{Status: ModelStatusShadow, ParityResult: passed}, ShadowStateShadowing, ""},
		{"trained with reason", ModelRecord{Status: ModelStatusTrained, ParityResult: passed, ShadowSkipReason: ShadowSkipVersionNotActive}, ShadowStateNotShadowing, ShadowSkipVersionNotActive},
		{"trained before reasons", ModelRecord{Status: ModelStatusTrained, ParityResult: passed}, ShadowStateNotShadowing, ShadowSkipNotRecorded},
		{"rejected", ModelRecord{Status: ModelStatusRejected, ParityResult: failed}, "", ""},
		{"active", ModelRecord{Status: ModelStatusActive, ParityResult: passed}, "", ""},
	} {
		if state, reason := tc.m.ShadowState(); state != tc.state || reason != tc.reason {
			t.Errorf("%s: %q %q, want %q %q", tc.name, state, reason, tc.state, tc.reason)
		}
	}
}

func TestSettingsViolationsNameKeys(t *testing.T) {
	s := DefaultTrainingSettings()
	if v := s.Violations(DefaultLimits()); len(v) != 0 {
		t.Fatalf("defaults violate: %+v", v)
	}
	s.Training.MaxRows = 10
	s.Shadow.MinSamples = 1
	v := s.Violations(DefaultLimits())
	if len(v) != 2 || v[0].Key != "training.max_rows" || v[1].Key != "shadow.min_samples" ||
		v[0].Message != "training.max_rows must be at least min_rows and at most 100000000" {
		t.Fatalf("violations = %+v", v)
	}
	if err := s.Validate(DefaultLimits()); err == nil {
		t.Fatal("Validate accepted invalid settings")
	}
	c := NewSettingsConflict("feature_set", "fs-1", "payments", v)
	if len(c.Keys) != 2 || c.Scope != "feature_set" {
		t.Fatalf("conflict = %+v", c)
	}
}
