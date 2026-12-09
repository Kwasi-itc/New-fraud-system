package anomaly_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

func TestDefaultTrainingSettingsAreValid(t *testing.T) {
	s := anomaly.DefaultTrainingSettings()
	if err := s.Validate(anomaly.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	// Plan section 1 defaults.
	if s.Schedule.IntervalHours != 12 || s.Training.WindowDays != 60 || s.Promotion.StaleModelAgeHours != 168 {
		t.Fatalf("defaults = %+v", s)
	}
}

func TestApplyOverridesMergesNestedKeys(t *testing.T) {
	base := anomaly.DefaultTrainingSettings()
	out, err := base.ApplyOverrides(json.RawMessage(`{"training": {"min_rows": 5000}, "gate": {"top_fraction": 0.1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Training.MinRows != 5000 || out.Training.WindowDays != base.Training.WindowDays || out.Gate.TopFraction != 0.1 ||
		out.Gate.MinRankCorrelation != base.Gate.MinRankCorrelation {
		t.Fatalf("merged = %+v", out)
	}
	for _, empty := range []string{``, `null`, `{}`} {
		if same, err := base.ApplyOverrides(json.RawMessage(empty)); err != nil || same.Training != base.Training {
			t.Fatalf("%q: %+v %v", empty, same, err)
		}
	}
}

func TestApplyOverridesReplacesFallbackCutoffs(t *testing.T) {
	base := anomaly.DefaultTrainingSettings()
	out, err := base.ApplyOverrides(json.RawMessage(`{"gate": {"fallback_score_cutoffs": [80]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Gate.FallbackScoreCutoffs) != 1 || out.Gate.FallbackScoreCutoffs[0] != 80 {
		t.Fatalf("cut-offs = %v, want [80] (replaced, not merged)", out.Gate.FallbackScoreCutoffs)
	}
	if len(base.Gate.FallbackScoreCutoffs) != 3 {
		t.Fatalf("the base was modified: %v", base.Gate.FallbackScoreCutoffs)
	}
}

func TestOverridesRejectUnknownKeysAndBadValues(t *testing.T) {
	base := anomaly.DefaultTrainingSettings()
	for name, raw := range map[string]string{
		"unknown top-level key":  `{"traning": {"min_rows": 10}}`,
		"unknown nested key":     `{"training": {"min_row": 10}}`,
		"wrong type":             `{"training": {"min_rows": "many"}}`,
		"not an object":          `[1]`,
		"min_rows below 16":      `{"training": {"min_rows": 8}}`,
		"max below min":          `{"training": {"min_rows": 1000, "max_rows": 999}}`,
		"lease too short":        `{"training": {"lease_seconds": 30}}`,
		"gate sample below min":  `{"shadow": {"min_samples": 2000, "max_gate_sample": 1000}}`,
		"top fraction too large": `{"gate": {"top_fraction": 0.9}}`,
		"empty cut-off list":     `{"gate": {"fallback_score_cutoffs": []}}`,
		"cut-off above 100":      `{"gate": {"fallback_score_cutoffs": [101]}}`,
		"unsupported family":     `{"algorithm": {"family": "lof"}}`,
	} {
		_, err := anomaly.NormalizeOverrides(base, json.RawMessage(raw), anomaly.DefaultLimits())
		var e *anomaly.Error
		if err == nil || !errors.As(err, &e) || e.Code != "invalid_request" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := anomaly.NormalizeOverrides(base, json.RawMessage(`{"x": "`+strings.Repeat("a", 17<<10)+`"}`), anomaly.DefaultLimits()); err == nil {
		t.Error("an oversized document was accepted")
	}
}

func TestNormalizeOverridesCanonicalForm(t *testing.T) {
	out, err := anomaly.NormalizeOverrides(anomaly.DefaultTrainingSettings(), json.RawMessage(` { "training" : { "min_rows" : 2000 } } `), anomaly.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"training":{"min_rows":2000}}` {
		t.Fatalf("normalized = %s", out)
	}
	if out, err := anomaly.NormalizeOverrides(anomaly.DefaultTrainingSettings(), nil, anomaly.DefaultLimits()); err != nil || string(out) != `{}` {
		t.Fatalf("empty = %s %v", out, err)
	}
}
