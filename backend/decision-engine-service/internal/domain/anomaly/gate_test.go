package anomaly_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

var gateNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func gateSettings() anomaly.TrainingSettings {
	s := anomaly.DefaultTrainingSettings()
	s.Shadow.MinSamples = 100
	s.Shadow.MaxGateSample = 5000
	return s
}

// gateRows pairs active and candidate scores row by row.
func gateRows(active, candidate []float64) []anomaly.GateSample {
	rows := make([]anomaly.GateSample, len(candidate))
	for i := range candidate {
		c := candidate[i]
		rows[i] = anomaly.GateSample{DecisionID: fmt.Sprintf("d-%04d", i), EvaluatedAt: gateNow.Add(-time.Duration(i) * time.Second),
			ObjectID: "tx", Score: &c}
		if active != nil {
			a := active[i]
			rows[i].ActiveScore, rows[i].ActiveModelID = &a, "active"
		}
	}
	return rows
}

// ramp is 1,000 distinct scores 0.0 .. 99.9.
func ramp() []float64 {
	out := make([]float64, 1000)
	for i := range out {
		out[i] = float64(i) / 10
	}
	return out
}

func gateInput(active, candidate []float64) anomaly.GateInput {
	in := anomaly.GateInput{Now: gateNow, AliasID: "alias", CandidateModelID: "candidate", ShadowStartedAt: gateNow.Add(-30 * time.Hour),
		Settings: gateSettings(), Samples: gateRows(active, candidate),
		RuleThresholds: []anomaly.Threshold{{Source: anomaly.ThresholdSourceLiveRule, RuleName: "anomalous payment", Operator: "gte", Value: 70}}}
	if active != nil {
		in.ActiveModelID, in.ActiveSubmittedAt = "active", gateNow.Add(-48*time.Hour)
	}
	return in
}

func tripped(c anomaly.Comparison, name string) bool {
	for _, t := range c.Tests {
		if t.Name == name && t.Tripped {
			return true
		}
	}
	return false
}

func TestEvaluateGateNotMaterialWhenEquivalent(t *testing.T) {
	r := anomaly.EvaluateGate(gateInput(ramp(), ramp()))
	c := r.Comparison
	if c.Outcome != anomaly.CandidateNotMaterial || c.Material || c.ApprovalReason != "" {
		t.Fatalf("outcome = %s material=%v reason=%s %v", c.Outcome, c.Material, c.ApprovalReason, c.Reasons)
	}
	if c.RankCorrelation == nil || *c.RankCorrelation < 0.9999 || c.TopOverlap == nil || *c.TopOverlap != 1 || c.TopK != 50 {
		t.Fatalf("metrics = rho %v overlap %v k %d", c.RankCorrelation, c.TopOverlap, c.TopK)
	}
	if c.ThresholdSource != anomaly.ThresholdSourceLiveRule || len(c.Thresholds) != 1 || c.Thresholds[0].Tripped {
		t.Fatalf("thresholds = %s %+v", c.ThresholdSource, c.Thresholds)
	}
	if c.Sample.Used != 1000 || !c.SufficientSample {
		t.Fatalf("sample = %+v", c.Sample)
	}
	// The record round-trips as JSON (stored in the comparison column).
	if _, err := json.Marshal(c); err != nil {
		t.Fatal(err)
	}
}

func TestEvaluateGateFirstModelAlwaysNeedsApproval(t *testing.T) {
	for _, n := range []int{1000, 10} {
		in := gateInput(nil, ramp()[:n])
		c := anomaly.EvaluateGate(in).Comparison
		if !c.FirstModel || c.Outcome != anomaly.CandidateApprovalRequested || c.ApprovalReason != anomaly.ApprovalReasonFirstModel {
			t.Fatalf("n=%d: outcome = %s reason=%s", n, c.Outcome, c.ApprovalReason)
		}
		if c.RankCorrelation != nil || len(c.Tests) != 0 || c.Thresholds[0].ActiveAlertRate != nil {
			t.Fatalf("n=%d: a first model has no comparison tests: %+v", n, c.Tests)
		}
	}
}

func TestEvaluateGateMaterialByRankCorrelation(t *testing.T) {
	active := ramp()
	candidate := make([]float64, len(active))
	for i := range active {
		candidate[i] = active[len(active)-1-i]
	}
	c := anomaly.EvaluateGate(gateInput(active, candidate)).Comparison
	if c.Outcome != anomaly.CandidateApprovalRequested || c.ApprovalReason != anomaly.ApprovalReasonMaterialDifference || !tripped(c, "rank_correlation") {
		t.Fatalf("outcome = %s reason=%s tests=%+v", c.Outcome, c.ApprovalReason, c.Tests)
	}
}

func TestEvaluateGateMaterialByTopOverlapOnly(t *testing.T) {
	// Swap the top 5% with ranks 850..899: the score multiset is unchanged
	// (identical alert rates) and the rank correlation stays above 0.99, but
	// the candidate's top 50 shares nothing with the active model's.
	active := ramp()
	candidate := append([]float64(nil), active...)
	for i := 0; i < 50; i++ {
		candidate[950+i], candidate[850+i] = candidate[850+i], candidate[950+i]
	}
	r := anomaly.EvaluateGate(gateInput(active, candidate))
	c := r.Comparison
	if !tripped(c, "top_overlap") || tripped(c, "rank_correlation") || c.Thresholds[0].Tripped {
		t.Fatalf("tests = %+v thresholds = %+v", c.Tests, c.Thresholds)
	}
	if c.Outcome != anomaly.CandidateApprovalRequested || c.ApprovalReason != anomaly.ApprovalReasonMaterialDifference || *c.TopOverlap != 0 {
		t.Fatalf("outcome = %s overlap = %v", c.Outcome, *c.TopOverlap)
	}
	if len(r.Disagreements) == 0 || r.Disagreements[0].Difference < 9 {
		t.Fatalf("disagreements = %d, first %+v", len(r.Disagreements), r.Disagreements)
	}
}

func TestEvaluateGateMaterialByAlertRate(t *testing.T) {
	// Same order, scores lifted (0.9 v + 15, no ties): rank and top-set tests
	// pass, the alert rate at the live rule's 70 rises from 30% to 38.8%.
	active := ramp()
	candidate := make([]float64, len(active))
	for i, v := range active {
		candidate[i] = 0.9*v + 15
	}
	c := anomaly.EvaluateGate(gateInput(active, candidate)).Comparison
	if tripped(c, "rank_correlation") || tripped(c, "top_overlap") || !tripped(c, "alert_rate_change") {
		t.Fatalf("tests = %+v", c.Tests)
	}
	th := c.Thresholds[0]
	if !th.Tripped || th.ActiveAlertRate == nil || *th.ActiveAlertRate != 0.3 || th.CandidateAlertRate != 0.388 || !th.RelativeTested {
		t.Fatalf("threshold = %+v", th)
	}
	if c.Outcome != anomaly.CandidateApprovalRequested || c.ApprovalReason != anomaly.ApprovalReasonMaterialDifference {
		t.Fatalf("outcome = %s", c.Outcome)
	}
}

func TestEvaluateGateRelativeTestNeedsTenAlerts(t *testing.T) {
	// One alert becomes two (+100% relative, +0.1 pp absolute): below
	// MinAlertsForRelativeTest the relative test does not apply.
	active := ramp()
	candidate := append([]float64(nil), active...)
	candidate[990] = 100
	in := gateInput(active, candidate)
	in.RuleThresholds = []anomaly.Threshold{{Source: anomaly.ThresholdSourceLiveRule, Operator: "gte", Value: 99.9}}
	c := anomaly.EvaluateGate(in).Comparison
	th := c.Thresholds[0]
	if th.RelativeTested || th.Tripped || th.RelChange == nil || *th.RelChange != 1 {
		t.Fatalf("threshold = %+v", th)
	}
	if c.Outcome != anomaly.CandidateNotMaterial {
		t.Fatalf("outcome = %s tests=%+v", c.Outcome, c.Tests)
	}
}

func TestEvaluateGateConfiguredFallbackThresholds(t *testing.T) {
	in := gateInput(ramp(), ramp())
	in.RuleThresholds = nil
	c := anomaly.EvaluateGate(in).Comparison
	if c.ThresholdSource != anomaly.ThresholdSourceConfigured || len(c.Thresholds) != 3 || c.Thresholds[0].Value != 90 ||
		c.Thresholds[2].Value != 99 || c.Thresholds[1].Operator != "gte" || !strings.Contains(c.ThresholdNote, "fallback_score_cutoffs") {
		t.Fatalf("thresholds = %s %+v %q", c.ThresholdSource, c.Thresholds, c.ThresholdNote)
	}
}

func TestEvaluateGateStaleAndApproximateActive(t *testing.T) {
	stale := gateInput(ramp(), ramp())
	stale.ActiveSubmittedAt = gateNow.Add(-time.Duration(gateSettings().Promotion.StaleModelAgeHours+1) * time.Hour)
	if c := anomaly.EvaluateGate(stale).Comparison; !c.ActiveStale || c.Outcome != anomaly.CandidateApprovalRequested ||
		c.ApprovalReason != anomaly.ApprovalReasonStaleActive {
		t.Fatalf("stale: %s %s", c.Outcome, c.ApprovalReason)
	}
	approx := gateInput(ramp(), ramp())
	approx.ActiveApproximate = true
	if c := anomaly.EvaluateGate(approx).Comparison; c.Outcome != anomaly.CandidateApprovalRequested ||
		c.ApprovalReason != anomaly.ApprovalReasonReplacesApproximate {
		t.Fatalf("approximate active: %s %s", c.Outcome, c.ApprovalReason)
	}
	// An approximate candidate does not replace an approximate active one.
	approx.CandidateApproximate = true
	if c := anomaly.EvaluateGate(approx).Comparison; c.Outcome != anomaly.CandidateNotMaterial {
		t.Fatalf("both approximate: %s", c.Outcome)
	}
}

func TestEvaluateGateInsufficientSample(t *testing.T) {
	short := gateInput(ramp()[:50], ramp()[:50])
	if c := anomaly.EvaluateGate(short).Comparison; c.SufficientSample || c.Outcome != anomaly.CandidateInconclusive || c.Material {
		t.Fatalf("short sample: %s material=%v", c.Outcome, c.Material)
	}
	// Even a large difference is not decisive on too few rows; a stale
	// active model still asks for approval.
	reversed := make([]float64, 50)
	for i := range reversed {
		reversed[i] = ramp()[49-i]
	}
	in := gateInput(ramp()[:50], reversed)
	in.ActiveSubmittedAt = gateNow.Add(-1000 * time.Hour)
	if c := anomaly.EvaluateGate(in).Comparison; c.Outcome != anomaly.CandidateApprovalRequested || c.ApprovalReason != anomaly.ApprovalReasonStaleActive || c.Material {
		t.Fatalf("short sample, stale active: %s %s material=%v", c.Outcome, c.ApprovalReason, c.Material)
	}
}

func TestTopOverlapTies(t *testing.T) {
	// Saturated candidate: rows 900..999 all score 100, so each holds half a
	// top-50 place; overlap with the active top 50 (rows 950..999) is 0.5.
	active := ramp()
	candidate := make([]float64, len(active))
	for i, v := range active {
		candidate[i] = min(v+10, 100)
	}
	if k, overlap := anomaly.TopOverlap(active, candidate, 0.05); k != 50 || overlap != 0.5 {
		t.Fatalf("saturated: k=%d overlap=%v", k, overlap)
	}
	// Row order does not matter: reversing both inputs gives the same value.
	ra, rc := append([]float64(nil), active...), append([]float64(nil), candidate...)
	for i, j := 0, len(ra)-1; i < j; i, j = i+1, j-1 {
		ra[i], ra[j] = ra[j], ra[i]
		rc[i], rc[j] = rc[j], rc[i]
	}
	if _, overlap := anomaly.TopOverlap(ra, rc, 0.05); overlap != 0.5 {
		t.Fatalf("reversed rows: overlap=%v", overlap)
	}
	if _, overlap := anomaly.TopOverlap(active, active, 0.05); overlap != 1 {
		t.Fatalf("identical: overlap=%v", overlap)
	}
	// Identical scores with ties at the cut still overlap completely.
	tied := []float64{10, 20, 90, 90, 90, 90, 30, 40}
	if _, overlap := anomaly.TopOverlap(tied, tied, 0.25); overlap != 1 {
		t.Fatalf("identical with ties: overlap=%v", overlap)
	}
}

func TestEvaluateGateUndefinedRankCorrelationIsMaterial(t *testing.T) {
	flat := make([]float64, 1000)
	for i := range flat {
		flat[i] = 50
	}
	c := anomaly.EvaluateGate(gateInput(ramp(), flat)).Comparison
	if c.RankCorrelation != nil || !tripped(c, "rank_correlation") || c.Outcome != anomaly.CandidateApprovalRequested {
		t.Fatalf("flat candidate: rho=%v tests=%+v outcome=%s", c.RankCorrelation, c.Tests, c.Outcome)
	}
}

func TestEvaluateGateSampleFiltering(t *testing.T) {
	in := gateInput(ramp(), ramp())
	in.Samples[0].Excluded = true
	in.Samples[1].LogMissing = true
	in.Samples[2].Score = nil
	in.Samples[3].ActiveScore = nil
	in.Samples[4].ActiveModelID = "previous-active"
	in.Samples[5].Excluded, in.Samples[5].LogMissing = true, true
	c := anomaly.EvaluateGate(in).Comparison
	want := anomaly.SampleCounts{RowsRead: 1000, Used: 994, Excluded: 1, LogMissing: 2, CandidateNull: 1, ActiveNull: 1, OtherActiveModel: 1, MaxRows: 5000}
	if c.Sample != want {
		t.Fatalf("sample = %+v, want %+v", c.Sample, want)
	}
}
