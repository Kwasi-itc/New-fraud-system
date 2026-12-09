package anomaly

import (
	"math"
	"sort"
	"strconv"
	"time"
)

// The material-difference gate (plan section 3.8, items 4 and 5). Pure
// functions over a bounded sample of shadow scores, so the decision is
// reproducible from the comparison record it produces.

// ComparisonFormatVersion versions the comparison record JSON.
const ComparisonFormatVersion = 1

// MaxDisagreements bounds the stored disagreement sample per candidate.
const MaxDisagreements = 200

// MinAlertsForRelativeTest: the relative alert-rate test applies only when
// either model alerts on at least this many sample rows, so a change from 1
// to 2 alerts is not "100% more alerts".
const MinAlertsForRelativeTest = 10

// HistogramBinWidth is the score histogram bin width (20 bins over 0..100).
const HistogramBinWidth = 5.0

// Threshold sources.
const (
	ThresholdSourceLiveRule   = "live_rule"
	ThresholdSourceConfigured = "configured"
)

// Threshold is one alert condition "score <operator> value" on the alias.
// Operator is gt, gte, lt or lte with the score on the left.
type Threshold struct {
	Source     string  `json:"source"`
	RuleID     string  `json:"rule_id,omitempty"`
	RuleName   string  `json:"rule_name,omitempty"`
	ScenarioID string  `json:"scenario_id,omitempty"`
	Operator   string  `json:"operator"`
	Value      float64 `json:"value"`
}

// Holds reports whether score satisfies the condition.
func (t Threshold) Holds(score float64) bool {
	switch t.Operator {
	case "gt":
		return score > t.Value
	case "gte":
		return score >= t.Value
	case "lt":
		return score < t.Value
	case "lte":
		return score <= t.Value
	}
	return false
}

// GateInput is everything one gate evaluation needs.
type GateInput struct {
	Now                  time.Time
	AliasID              string
	CandidateModelID     string
	ActiveModelID        string
	CandidateApproximate bool
	ActiveApproximate    bool
	// ActiveSubmittedAt is the active model's submission time (zero without
	// an active model).
	ActiveSubmittedAt time.Time
	ShadowStartedAt   time.Time
	Settings          TrainingSettings
	Samples           []GateSample
	// SampleTruncated: the read hit Settings.Shadow.MaxGateSample.
	SampleTruncated bool
	// RuleThresholds are extracted from live rules that reference the alias.
	RuleThresholds    []Threshold
	RuleScanTruncated bool
	// RuleThresholdNote explains rules whose threshold could not be
	// extracted (for example a non-constant comparison).
	RuleThresholdNote string
}

// SampleCounts explain which rows the gate used.
type SampleCounts struct {
	RowsRead         int  `json:"rows_read"`
	Used             int  `json:"used"`
	Excluded         int  `json:"excluded"`
	LogMissing       int  `json:"log_missing"`
	CandidateNull    int  `json:"candidate_null"`
	ActiveNull       int  `json:"active_null"`
	OtherActiveModel int  `json:"other_active_model"`
	MaxRows          int  `json:"max_rows"`
	Truncated        bool `json:"truncated"`
}

// GateTest is one material-difference test.
type GateTest struct {
	Name    string   `json:"name"`
	Value   *float64 `json:"value"`
	Limit   float64  `json:"limit"`
	Tripped bool     `json:"tripped"`
	Note    string   `json:"note,omitempty"`
}

// ThresholdResult is the alert rate of both models at one threshold.
type ThresholdResult struct {
	Threshold
	ActiveAlertRate    *float64 `json:"active_alert_rate"`
	CandidateAlertRate float64  `json:"candidate_alert_rate"`
	AbsChange          *float64 `json:"abs_change"`
	RelChange          *float64 `json:"rel_change"`
	RelativeTested     bool     `json:"relative_tested"`
	Tripped            bool     `json:"tripped"`
}

// Quantiles of a score distribution.
type Quantiles struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P99 float64 `json:"p99"`
}

// Histograms are bounded score distributions (20 bins of width 5 over
// 0..100; a score of 100 counts in the last bin).
type Histograms struct {
	BinWidth  float64 `json:"bin_width"`
	Active    []int   `json:"active,omitempty"`
	Candidate []int   `json:"candidate"`
}

// Disagreement is one decision where the models disagree.
type Disagreement struct {
	DecisionID     string    `json:"decision_id"`
	EvaluatedAt    time.Time `json:"evaluated_at"`
	ObjectID       string    `json:"object_id"`
	ActiveScore    float64   `json:"active_score"`
	CandidateScore float64   `json:"candidate_score"`
	Difference     float64   `json:"difference"`
}

// Comparison is the full gate record, stored on the candidate evaluation and
// on the approval it raises.
type Comparison struct {
	FormatVersion        int               `json:"format_version"`
	ComputedAt           time.Time         `json:"computed_at"`
	AliasID              string            `json:"alias_id"`
	CandidateModelID     string            `json:"candidate_model_id"`
	ActiveModelID        string            `json:"active_model_id,omitempty"`
	FirstModel           bool              `json:"first_model"`
	CandidateApproximate bool              `json:"candidate_approximate"`
	ActiveApproximate    bool              `json:"active_approximate"`
	ActiveAgeHours       *float64          `json:"active_age_hours"`
	StaleModelAgeHours   int               `json:"stale_model_age_hours"`
	ActiveStale          bool              `json:"active_stale"`
	ShadowStartedAt      time.Time         `json:"shadow_started_at"`
	ShadowHours          float64           `json:"shadow_hours"`
	Sample               SampleCounts      `json:"sample"`
	SufficientSample     bool              `json:"sufficient_sample"`
	Shadow               ShadowSettings    `json:"shadow_settings"`
	Gate                 GateSettings      `json:"gate_settings"`
	RankCorrelation      *float64          `json:"rank_correlation"`
	TopFraction          float64           `json:"top_fraction"`
	TopK                 int               `json:"top_k"`
	TopOverlap           *float64          `json:"top_overlap"`
	MeanAbsDifference    *float64          `json:"mean_abs_difference"`
	ThresholdSource      string            `json:"threshold_source"`
	ThresholdNote        string            `json:"threshold_note,omitempty"`
	Thresholds           []ThresholdResult `json:"thresholds"`
	Tests                []GateTest        `json:"tests"`
	Histograms           Histograms        `json:"histograms"`
	ActiveQuantiles      *Quantiles        `json:"active_quantiles,omitempty"`
	CandidateQuantiles   *Quantiles        `json:"candidate_quantiles,omitempty"`
	Material             bool              `json:"material"`
	Outcome              string            `json:"outcome"`
	ApprovalReason       string            `json:"approval_reason,omitempty"`
	Reasons              []string          `json:"reasons"`
}

// GateResult is the comparison plus the bounded disagreement sample, which
// is stored separately because it names decisions.
type GateResult struct {
	Comparison    Comparison
	Disagreements []Disagreement
}

func f64(v float64) *float64 { return &v }

// EvaluateGate filters the sample, computes every metric and decides the
// outcome: CandidateApprovalRequested (with ApprovalReason), CandidateNotMaterial
// or CandidateInconclusive.
func EvaluateGate(in GateInput) GateResult {
	s := in.Settings
	c := Comparison{
		FormatVersion: ComparisonFormatVersion, ComputedAt: in.Now.UTC(), AliasID: in.AliasID, CandidateModelID: in.CandidateModelID,
		ActiveModelID: in.ActiveModelID, FirstModel: in.ActiveModelID == "", CandidateApproximate: in.CandidateApproximate,
		ActiveApproximate: in.ActiveApproximate, StaleModelAgeHours: s.Promotion.StaleModelAgeHours, ShadowStartedAt: in.ShadowStartedAt.UTC(),
		ShadowHours: in.Now.Sub(in.ShadowStartedAt).Hours(), Shadow: s.Shadow, Gate: s.Gate, TopFraction: s.Gate.TopFraction,
		Histograms: Histograms{BinWidth: HistogramBinWidth}, Thresholds: []ThresholdResult{}, Tests: []GateTest{}, Reasons: []string{},
	}
	if in.ActiveModelID != "" {
		age := in.Now.Sub(in.ActiveSubmittedAt).Hours()
		c.ActiveAgeHours = &age
		c.ActiveStale = age > float64(s.Promotion.StaleModelAgeHours)
	}
	c.Sample = SampleCounts{RowsRead: len(in.Samples), MaxRows: s.Shadow.MaxGateSample, Truncated: in.SampleTruncated}
	var cand, act []float64
	var used []GateSample
	for _, row := range in.Samples {
		switch {
		case row.LogMissing:
			c.Sample.LogMissing++
		case row.Excluded:
			c.Sample.Excluded++
		case row.Score == nil:
			c.Sample.CandidateNull++
		case in.ActiveModelID != "" && row.ActiveModelID != in.ActiveModelID:
			c.Sample.OtherActiveModel++
		case in.ActiveModelID != "" && row.ActiveScore == nil:
			c.Sample.ActiveNull++
		default:
			used = append(used, row)
			cand = append(cand, *row.Score)
			if in.ActiveModelID != "" {
				act = append(act, *row.ActiveScore)
			}
		}
	}
	c.Sample.Used = len(used)
	c.SufficientSample = len(used) >= s.Shadow.MinSamples
	c.Histograms.Candidate = histogram(cand)
	if len(cand) > 0 {
		c.CandidateQuantiles = quantiles(cand)
	}
	if in.ActiveModelID != "" {
		c.Histograms.Active = histogram(act)
		if len(act) > 0 {
			c.ActiveQuantiles = quantiles(act)
		}
	}

	// Thresholds: the live rules' constants, else configured cut-offs.
	thresholds := in.RuleThresholds
	c.ThresholdSource = ThresholdSourceLiveRule
	c.ThresholdNote = in.RuleThresholdNote
	if in.RuleScanTruncated {
		c.ThresholdNote = joinNote(c.ThresholdNote, "live rule scan hit its row limit; thresholds may be incomplete")
	}
	if len(thresholds) == 0 {
		c.ThresholdSource = ThresholdSourceConfigured
		c.ThresholdNote = joinNote(c.ThresholdNote, "no live rule compares this alias with a constant; configured gate.fallback_score_cutoffs used (score >= cut-off)")
		for _, v := range s.Gate.FallbackScoreCutoffs {
			thresholds = append(thresholds, Threshold{Source: ThresholdSourceConfigured, Operator: "gte", Value: v})
		}
	}
	thresholds = dedupeThresholds(thresholds)
	n := len(used)
	material := false
	for _, t := range thresholds {
		r := ThresholdResult{Threshold: t}
		cAlerts := countHolds(cand, t)
		if n > 0 {
			r.CandidateAlertRate = float64(cAlerts) / float64(n)
		}
		if in.ActiveModelID != "" && n > 0 {
			aAlerts := countHolds(act, t)
			a := float64(aAlerts) / float64(n)
			r.ActiveAlertRate = &a
			abs := math.Abs(r.CandidateAlertRate - a)
			r.AbsChange = &abs
			if a > 0 {
				r.RelChange = f64(abs / a)
			}
			r.RelativeTested = max(aAlerts, cAlerts) >= MinAlertsForRelativeTest
			r.Tripped = abs > s.Gate.MaxAlertRateAbsChange ||
				(r.RelativeTested && (a == 0 || abs/a > s.Gate.MaxAlertRateRelChange))
			if r.Tripped {
				material = true
			}
		}
		c.Thresholds = append(c.Thresholds, r)
	}

	var disagreements []Disagreement
	if in.ActiveModelID != "" && n >= 2 {
		rho := spearman(act, cand)
		test := GateTest{Name: "rank_correlation", Limit: s.Gate.MinRankCorrelation}
		if math.IsNaN(rho) {
			test.Tripped, test.Note = true, "undefined (a model gave every row the same score); treated as material"
		} else {
			c.RankCorrelation = f64(rho)
			test.Value = f64(rho)
			test.Tripped = rho < s.Gate.MinRankCorrelation
		}
		c.Tests = append(c.Tests, test)
		k, overlap := topOverlap(act, cand, s.Gate.TopFraction)
		c.TopK = k
		c.TopOverlap = f64(overlap)
		c.Tests = append(c.Tests, GateTest{Name: "top_overlap", Value: f64(overlap), Limit: s.Gate.MinTopOverlap, Tripped: overlap < s.Gate.MinTopOverlap})
		for _, r := range c.Thresholds {
			name := "alert_rate_change"
			c.Tests = append(c.Tests, GateTest{Name: name, Value: r.AbsChange, Limit: s.Gate.MaxAlertRateAbsChange, Tripped: r.Tripped,
				Note: thresholdLabel(r.Threshold)})
		}
		for _, t := range c.Tests {
			if t.Tripped {
				material = true
			}
		}
		var sum float64
		for i := range cand {
			sum += math.Abs(cand[i] - act[i])
		}
		c.MeanAbsDifference = f64(sum / float64(n))
		disagreements = topDisagreements(used, MaxDisagreements)
	}
	c.Material = material

	switch {
	case c.FirstModel:
		c.Outcome, c.ApprovalReason = CandidateApprovalRequested, ApprovalReasonFirstModel
		c.Reasons = append(c.Reasons, "the alias has no active model; a first model always needs approval")
		if !c.SufficientSample {
			c.Reasons = append(c.Reasons, "shadow period ended with fewer usable scores than shadow.min_samples")
		}
	case !c.SufficientSample:
		c.Reasons = append(c.Reasons, "shadow period ended with fewer usable scores than shadow.min_samples; the material-difference tests were not decisive")
		c.Material = false
		switch {
		case c.ActiveStale:
			c.Outcome, c.ApprovalReason = CandidateApprovalRequested, ApprovalReasonStaleActive
			c.Reasons = append(c.Reasons, "the active model is older than promotion.stale_model_age_hours")
		case c.ActiveApproximate && !c.CandidateApproximate:
			c.Outcome, c.ApprovalReason = CandidateApprovalRequested, ApprovalReasonReplacesApproximate
			c.Reasons = append(c.Reasons, "the active model is approximate and the candidate is not")
		default:
			c.Outcome = CandidateInconclusive
		}
	case material:
		c.Outcome, c.ApprovalReason = CandidateApprovalRequested, ApprovalReasonMaterialDifference
		for _, t := range c.Tests {
			if t.Tripped {
				c.Reasons = append(c.Reasons, "tripped: "+t.Name+labelSuffix(t.Note))
			}
		}
		if c.ActiveStale {
			c.Reasons = append(c.Reasons, "the active model is also stale")
		}
	case c.ActiveStale:
		c.Outcome, c.ApprovalReason = CandidateApprovalRequested, ApprovalReasonStaleActive
		c.Reasons = append(c.Reasons, "not materially different, but the active model is older than promotion.stale_model_age_hours")
	case c.ActiveApproximate && !c.CandidateApproximate:
		c.Outcome, c.ApprovalReason = CandidateApprovalRequested, ApprovalReasonReplacesApproximate
		c.Reasons = append(c.Reasons, "not materially different, but the active model is approximate and the candidate is not")
	default:
		c.Outcome = CandidateNotMaterial
		c.Reasons = append(c.Reasons, "not materially different from the active model, which is not stale: kept as a record")
	}
	if c.CandidateApproximate {
		c.Reasons = append(c.Reasons, "the candidate is approximate (trained on backfilled vectors)")
	}
	return GateResult{Comparison: c, Disagreements: disagreements}
}

func labelSuffix(note string) string {
	if note == "" {
		return ""
	}
	return " (" + note + ")"
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func thresholdLabel(t Threshold) string {
	ops := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}
	label := "score " + ops[t.Operator] + " " + formatFloat(t.Value)
	if t.RuleName != "" {
		label += " in rule " + t.RuleName
	}
	return label
}

func formatFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

func dedupeThresholds(in []Threshold) []Threshold {
	seen := map[[2]any]bool{}
	var out []Threshold
	for _, t := range in {
		key := [2]any{t.Operator, t.Value}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Value != out[j].Value {
			return out[i].Value < out[j].Value
		}
		return out[i].Operator < out[j].Operator
	})
	return out
}

func countHolds(scores []float64, t Threshold) int {
	n := 0
	for _, s := range scores {
		if t.Holds(s) {
			n++
		}
	}
	return n
}

func histogram(scores []float64) []int {
	bins := make([]int, int(100/HistogramBinWidth))
	for _, s := range scores {
		i := int(s / HistogramBinWidth)
		if i < 0 {
			i = 0
		}
		if i >= len(bins) {
			i = len(bins) - 1
		}
		bins[i]++
	}
	return bins
}

func quantiles(scores []float64) *Quantiles {
	sorted := append([]float64(nil), scores...)
	sort.Float64s(sorted)
	q := func(p float64) float64 { return sorted[int(math.Round(p*float64(len(sorted)-1)))] }
	return &Quantiles{P50: q(0.5), P90: q(0.9), P99: q(0.99)}
}

// ranks returns average ranks (1-based), ties sharing their mean rank.
func ranks(x []float64) []float64 {
	idx := make([]int, len(x))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return x[idx[a]] < x[idx[b]] })
	r := make([]float64, len(x))
	for i := 0; i < len(idx); {
		j := i
		for j+1 < len(idx) && x[idx[j+1]] == x[idx[i]] {
			j++
		}
		avg := float64(i+j)/2 + 1
		for k := i; k <= j; k++ {
			r[idx[k]] = avg
		}
		i = j + 1
	}
	return r
}

// Spearman is the rank correlation of x and y (Pearson correlation of their
// average ranks). NaN when fewer than two pairs or a constant series.
func Spearman(x, y []float64) float64 { return spearman(x, y) }

func spearman(x, y []float64) float64 {
	if len(x) != len(y) || len(x) < 2 {
		return math.NaN()
	}
	rx, ry := ranks(x), ranks(y)
	n := float64(len(x))
	var mx, my float64
	for i := range rx {
		mx += rx[i]
		my += ry[i]
	}
	mx /= n
	my /= n
	var sxy, sxx, syy float64
	for i := range rx {
		dx, dy := rx[i]-mx, ry[i]-my
		sxy += dx * dy
		sxx += dx * dx
		syy += dy * dy
	}
	if sxx == 0 || syy == 0 {
		return math.NaN()
	}
	return sxy / math.Sqrt(sxx*syy)
}

// TopOverlap is the overlap of the two models' top k rows, |top_k(a) ∩
// top_k(b)| / k with k = ceil(fraction*n), at least 1, made independent of
// row order: rows tied at a model's k-th score share that model's remaining
// top-k places equally (membership weight), and a row counts min(weight in
// a, weight in b). Identical scores overlap 1; a model that cannot separate
// more rows than fit in the top set gets partial credit only.
func TopOverlap(a, b []float64, fraction float64) (int, float64) { return topOverlap(a, b, fraction) }

func topOverlap(a, b []float64, fraction float64) (int, float64) {
	n := len(a)
	if n == 0 || len(b) != n {
		return 0, 0
	}
	k := int(math.Ceil(fraction * float64(n)))
	if k < 1 {
		k = 1
	}
	if k > n {
		k = n
	}
	wa, wb := topMembership(a, k), topMembership(b, k)
	var common float64
	for i := range wa {
		common += math.Min(wa[i], wb[i])
	}
	return k, common / float64(k)
}

// topMembership returns each row's share of a top-k place in x: 1 above
// the k-th value, the remaining places divided equally among rows tied at
// it, 0 below.
func topMembership(x []float64, k int) []float64 {
	sorted := append([]float64(nil), x...)
	sort.Sort(sort.Reverse(sort.Float64Slice(sorted)))
	cut := sorted[k-1]
	above, equal := 0, 0
	for _, v := range x {
		switch {
		case v > cut:
			above++
		case v == cut:
			equal++
		}
	}
	share := float64(k-above) / float64(equal)
	w := make([]float64, len(x))
	for i, v := range x {
		switch {
		case v > cut:
			w[i] = 1
		case v == cut:
			w[i] = share
		}
	}
	return w
}

func topDisagreements(rows []GateSample, limit int) []Disagreement {
	out := make([]Disagreement, 0, len(rows))
	for _, r := range rows {
		out = append(out, Disagreement{DecisionID: r.DecisionID, EvaluatedAt: r.EvaluatedAt.UTC(), ObjectID: r.ObjectID,
			ActiveScore: *r.ActiveScore, CandidateScore: *r.Score, Difference: *r.Score - *r.ActiveScore})
	}
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := math.Abs(out[i].Difference), math.Abs(out[j].Difference)
		if di != dj {
			return di > dj
		}
		if !out[i].EvaluatedAt.Equal(out[j].EvaluatedAt) {
			return out[i].EvaluatedAt.After(out[j].EvaluatedAt)
		}
		return out[i].DecisionID < out[j].DecisionID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
