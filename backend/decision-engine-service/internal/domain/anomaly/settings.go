package anomaly

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// TrainingSettings are the data that drive training, shadow evaluation and
// promotion (STATISTICAL_INTELLIGENCE_PLAN.md sections 1 and 3.8). They are
// settings, not code: process defaults (DefaultTrainingSettings), overridden
// per tenant and then per feature set (core.anomaly_training_settings).
type TrainingSettings struct {
	Schedule  ScheduleSettings  `json:"schedule"`
	Training  TrainingLimits    `json:"training"`
	Algorithm AlgorithmSettings `json:"algorithm"`
	Shadow    ShadowSettings    `json:"shadow"`
	Gate      GateSettings      `json:"gate"`
	Promotion PromotionSettings `json:"promotion"`
}

// ScheduleSettings: a training request is inserted for a feature set when
// its latest request is at least IntervalHours old.
type ScheduleSettings struct {
	IntervalHours int `json:"interval_hours"`
}

// TrainingLimits describe one training run.
type TrainingLimits struct {
	WindowDays   int   `json:"window_days"`
	MinRows      int64 `json:"min_rows"`
	MaxRows      int64 `json:"max_rows"`
	LeaseSeconds int   `json:"lease_seconds"`
	MaxAttempts  int   `json:"max_attempts"`
}

// AlgorithmSettings are the isolation-forest hyper-parameters the trainer
// must use (scikit-learn IsolationForest names), and the calibration and
// parity sizes of the artifact.
type AlgorithmSettings struct {
	Family            string  `json:"family"`
	NEstimators       int     `json:"n_estimators"`
	MaxSamples        int     `json:"max_samples"`
	MaxFeatures       float64 `json:"max_features"`
	Bootstrap         bool    `json:"bootstrap"`
	RandomSeed        *int64  `json:"random_seed"`
	CalibrationPoints int     `json:"calibration_points"`
	ParityVectors     int     `json:"parity_vectors"`
}

// ShadowSettings bound a candidate's shadow period: the gate runs once
// MinHours have passed and MinSamples usable shadow scores exist, or at
// MaxHours with whatever sample exists. MaxGateSample bounds the rows read.
type ShadowSettings struct {
	MinSamples    int `json:"min_samples"`
	MinHours      int `json:"min_hours"`
	MaxHours      int `json:"max_hours"`
	MaxGateSample int `json:"max_gate_sample"`
}

// GateSettings are the material-difference thresholds. A candidate differs
// materially when any test trips.
type GateSettings struct {
	MinRankCorrelation    float64   `json:"min_rank_correlation"`
	TopFraction           float64   `json:"top_fraction"`
	MinTopOverlap         float64   `json:"min_top_overlap"`
	MaxAlertRateAbsChange float64   `json:"max_alert_rate_abs_change"`
	MaxAlertRateRelChange float64   `json:"max_alert_rate_rel_change"`
	FallbackScoreCutoffs  []float64 `json:"fallback_score_cutoffs"`
}

// PromotionSettings: an active model older than StaleModelAgeHours is stale,
// and its next candidate always requests approval.
type PromotionSettings struct {
	StaleModelAgeHours int `json:"stale_model_age_hours"`
}

// DefaultTrainingSettings are the plan's section 1 defaults (training every
// 12 h on a 60-day window, stale after 7 days) plus documented engineering
// defaults for the rest.
func DefaultTrainingSettings() TrainingSettings {
	return TrainingSettings{
		Schedule: ScheduleSettings{IntervalHours: 12},
		Training: TrainingLimits{WindowDays: 60, MinRows: 1000, MaxRows: 500_000, LeaseSeconds: 900, MaxAttempts: 3},
		Algorithm: AlgorithmSettings{Family: FamilyIsolationForest, NEstimators: 200, MaxSamples: 256, MaxFeatures: 1.0,
			CalibrationPoints: 101, ParityVectors: 64},
		Shadow: ShadowSettings{MinSamples: 1000, MinHours: 24, MaxHours: 168, MaxGateSample: 20_000},
		Gate: GateSettings{MinRankCorrelation: 0.90, TopFraction: 0.05, MinTopOverlap: 0.70, MaxAlertRateAbsChange: 0.01,
			MaxAlertRateRelChange: 0.50, FallbackScoreCutoffs: []float64{90, 95, 99}},
		Promotion: PromotionSettings{StaleModelAgeHours: 168},
	}
}

// SettingViolation is one out-of-range value: Key is its dotted path
// (training.max_rows), Message the full sentence ("training.max_rows must
// be ...").
type SettingViolation struct {
	Key     string `json:"key"`
	Message string `json:"message"`
}

// Validate checks every value's range against the engine's limits.
func (s TrainingSettings) Validate(limits Limits) error {
	violations := s.Violations(limits)
	if len(violations) == 0 {
		return nil
	}
	msgs := make([]string, len(violations))
	for i, v := range violations {
		msgs[i] = v.Message
	}
	return Invalid("training settings are invalid: %s", strings.Join(msgs, "; "))
}

// Violations lists every value out of range, in a fixed order (empty when
// the settings are valid).
func (s TrainingSettings) Violations(limits Limits) []SettingViolation {
	var out []SettingViolation
	check := func(ok bool, key, format string, args ...any) {
		if !ok {
			out = append(out, SettingViolation{Key: key, Message: key + " " + fmt.Sprintf(format, args...)})
		}
	}
	check(s.Schedule.IntervalHours >= 1 && s.Schedule.IntervalHours <= 720, "schedule.interval_hours", "must be 1 to 720")
	check(s.Training.WindowDays >= 1 && s.Training.WindowDays <= 3650, "training.window_days", "must be 1 to 3650")
	check(s.Training.MinRows >= 16 && s.Training.MinRows <= 100_000_000, "training.min_rows", "must be 16 to 100000000")
	check(s.Training.MaxRows >= s.Training.MinRows && s.Training.MaxRows <= 100_000_000, "training.max_rows", "must be at least min_rows and at most 100000000")
	check(s.Training.LeaseSeconds >= 60 && s.Training.LeaseSeconds <= 86_400, "training.lease_seconds", "must be 60 to 86400")
	check(s.Training.MaxAttempts >= 1 && s.Training.MaxAttempts <= 10, "training.max_attempts", "must be 1 to 10")
	check(s.Algorithm.Family == FamilyIsolationForest, "algorithm.family", "must be %q", FamilyIsolationForest)
	maxTrees := limits.MaxTrees
	if maxTrees == 0 {
		maxTrees = DefaultLimits().MaxTrees
	}
	check(s.Algorithm.NEstimators >= 1 && s.Algorithm.NEstimators <= maxTrees, "algorithm.n_estimators", "must be 1 to %d", maxTrees)
	check(s.Algorithm.MaxSamples >= 2 && s.Algorithm.MaxSamples <= 4096, "algorithm.max_samples", "must be 2 to 4096")
	check(s.Algorithm.MaxFeatures > 0 && s.Algorithm.MaxFeatures <= 1 && !math.IsNaN(s.Algorithm.MaxFeatures), "algorithm.max_features", "must be in (0, 1]")
	maxCal := limits.MaxCalibration
	if maxCal == 0 {
		maxCal = DefaultLimits().MaxCalibration
	}
	check(s.Algorithm.CalibrationPoints >= 2 && s.Algorithm.CalibrationPoints <= maxCal, "algorithm.calibration_points", "must be 2 to %d", maxCal)
	maxParity := limits.MaxParityVectors
	if maxParity == 0 {
		maxParity = DefaultLimits().MaxParityVectors
	}
	check(s.Algorithm.ParityVectors >= 1 && s.Algorithm.ParityVectors <= maxParity, "algorithm.parity_vectors", "must be 1 to %d", maxParity)
	check(s.Shadow.MinSamples >= 50 && s.Shadow.MinSamples <= 1_000_000, "shadow.min_samples", "must be 50 to 1000000")
	check(s.Shadow.MinHours >= 0 && s.Shadow.MinHours <= 720, "shadow.min_hours", "must be 0 to 720")
	check(s.Shadow.MaxHours >= s.Shadow.MinHours && s.Shadow.MaxHours >= 1 && s.Shadow.MaxHours <= 2160, "shadow.max_hours", "must be at least min_hours, 1 to 2160")
	check(s.Shadow.MaxGateSample >= s.Shadow.MinSamples && s.Shadow.MaxGateSample <= 100_000, "shadow.max_gate_sample", "must be at least min_samples and at most 100000")
	unit := func(v float64) bool { return v >= 0 && v <= 1 && !math.IsNaN(v) }
	check(unit(s.Gate.MinRankCorrelation), "gate.min_rank_correlation", "must be 0 to 1")
	check(s.Gate.TopFraction >= 0.001 && s.Gate.TopFraction <= 0.5, "gate.top_fraction", "must be 0.001 to 0.5")
	check(unit(s.Gate.MinTopOverlap), "gate.min_top_overlap", "must be 0 to 1")
	check(unit(s.Gate.MaxAlertRateAbsChange), "gate.max_alert_rate_abs_change", "must be 0 to 1")
	check(s.Gate.MaxAlertRateRelChange >= 0 && s.Gate.MaxAlertRateRelChange <= 100, "gate.max_alert_rate_rel_change", "must be 0 to 100")
	check(len(s.Gate.FallbackScoreCutoffs) >= 1 && len(s.Gate.FallbackScoreCutoffs) <= 10, "gate.fallback_score_cutoffs", "must have 1 to 10 values")
	for _, c := range s.Gate.FallbackScoreCutoffs {
		check(c >= 0 && c <= 100 && !math.IsNaN(c), "gate.fallback_score_cutoffs", "values must be 0 to 100")
	}
	check(s.Promotion.StaleModelAgeHours >= 1 && s.Promotion.StaleModelAgeHours <= 8760, "promotion.stale_model_age_hours", "must be 1 to 8760")
	return out
}

// ApplyOverrides returns s with the keys present in raw (a partial
// TrainingSettings document) replaced. Unknown keys are refused, so a typo
// never silently falls back to a default. An empty or null document leaves
// s unchanged.
func (s TrainingSettings) ApplyOverrides(raw json.RawMessage) (TrainingSettings, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return s, nil
	}
	out := s
	// Fallback cut-offs replace the list (not merged element-wise).
	out.Gate.FallbackScoreCutoffs = append([]float64(nil), s.Gate.FallbackScoreCutoffs...)
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return s, Invalid("training settings must be a JSON object")
	}
	if _, ok := probe["gate"]; ok {
		var gate map[string]json.RawMessage
		if err := json.Unmarshal(probe["gate"], &gate); err == nil {
			if _, ok := gate["fallback_score_cutoffs"]; ok {
				out.Gate.FallbackScoreCutoffs = nil
			}
		}
	}
	if err := decoder.Decode(&out); err != nil {
		return s, Invalid("training settings contain an unknown key or a value of the wrong type: %v", err)
	}
	return out, nil
}

// NormalizeOverrides validates a partial settings document against the base
// it would be applied to and returns it in compact canonical form. It
// rejects unknown keys and values outside their ranges once applied.
func NormalizeOverrides(base TrainingSettings, raw json.RawMessage, limits Limits) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if len(trimmed) > 16<<10 {
		return nil, Invalid("training settings must be at most 16 KiB")
	}
	var generic map[string]any
	if err := json.Unmarshal(trimmed, &generic); err != nil {
		return nil, Invalid("training settings must be a JSON object")
	}
	applied, err := base.ApplyOverrides(trimmed)
	if err != nil {
		return nil, err
	}
	if err := applied.Validate(limits); err != nil {
		return nil, err
	}
	return json.Marshal(generic)
}

// CodeTrainingSettingsConflict refuses a settings write that is valid on its
// own but makes another scope's effective settings invalid.
const CodeTrainingSettingsConflict = "training_settings_conflict"

// SettingsConflict names the other scope whose effective settings the write
// would make invalid, and the keys out of range there.
type SettingsConflict struct {
	// Scope is "tenant" (a feature-set write conflicts with the tenant
	// override) or "feature_set" (a tenant write conflicts with that feature
	// set's override).
	Scope          string   `json:"scope"`
	FeatureSetID   string   `json:"feature_set_id,omitempty"`
	FeatureSetName string   `json:"feature_set_name,omitempty"`
	Keys           []string `json:"keys"`
	Message        string   `json:"message"`
}

// SettingsConflictError carries every conflict found (at most
// MaxReportedSettingsConflicts; Truncated says more exist).
type SettingsConflictError struct {
	Err       *Error
	Conflicts []SettingsConflict
	Truncated bool
}

// MaxReportedSettingsConflicts bounds the conflicts one refusal lists.
const MaxReportedSettingsConflicts = 20

func (e *SettingsConflictError) Error() string { return e.Err.Message }

// Unwrap exposes the coded error.
func (e *SettingsConflictError) Unwrap() error { return e.Err }

// NewSettingsConflict builds a conflict for scope from the combined
// settings' violations.
func NewSettingsConflict(scope, featureSetID, featureSetName string, violations []SettingViolation) SettingsConflict {
	c := SettingsConflict{Scope: scope, FeatureSetID: featureSetID, FeatureSetName: featureSetName}
	msgs := make([]string, 0, len(violations))
	seen := map[string]bool{}
	for _, v := range violations {
		if !seen[v.Key] {
			seen[v.Key] = true
			c.Keys = append(c.Keys, v.Key)
		}
		msgs = append(msgs, v.Message)
	}
	where := "the tenant override"
	if scope == "feature_set" {
		where = fmt.Sprintf("feature set %q (%s)", featureSetName, featureSetID)
	}
	c.Message = fmt.Sprintf("combined with %s: %s", where, strings.Join(msgs, "; "))
	return c
}

// SettingsConflicts wraps conflicts in the refusal.
func SettingsConflicts(conflicts []SettingsConflict, truncated bool) *SettingsConflictError {
	msgs := make([]string, len(conflicts))
	for i, c := range conflicts {
		msgs[i] = c.Message
	}
	more := ""
	if truncated {
		more = fmt.Sprintf(" (first %d conflicts listed)", len(conflicts))
	}
	return &SettingsConflictError{Err: &Error{Code: CodeTrainingSettingsConflict, Message: fmt.Sprintf(
		"the overrides are valid on their own but would make other scopes' effective training settings invalid%s: %s", more, strings.Join(msgs, " | "))},
		Conflicts: conflicts, Truncated: truncated}
}
