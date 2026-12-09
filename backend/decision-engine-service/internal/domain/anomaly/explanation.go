package anomaly

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// Per-decision explanations ("why is this unusual?").
//
// Ranking: the path-shortening attribution of the compiled forest (see
// Model.TopContributions), summed over a feature's inputs (the value and its
// missing indicator). It needs nothing but the trees, so it is the same for
// every artifact.
//
// Phrasing: the artifact's optional "explanation" section stores, per input,
// a summary of the training distribution (fixed quantiles, and the exact
// value frequencies of inputs with few distinct values). The engine compares
// the scored value with it ("higher than 99.7% of training decisions",
// "seen in 0.4% of training decisions") and describes what the feature
// means from its expression (z-score, ratio to a baseline, time-of-day
// rarity, ...). Artifacts without the section keep scoring; their
// explanations say so (ExplanationUnavailable).

// Artifact section limits and method tags.
const (
	ExplanationDistributionMethod = "marginal_distribution.v1"
	// ExplanationMethod names the ranking and phrasing the engine applies.
	ExplanationMethod = "path_shortening.v1+marginal_distribution.v1"
	// MaxExplanationQuantiles bounds the quantile points per input.
	MaxExplanationQuantiles = 101
	// MaxExplanationFrequencies bounds the exact value frequencies per
	// input; inputs with more distinct training values carry quantiles only.
	MaxExplanationFrequencies = 64
	// MaxExplanationFeatures is the number of features an explanation lists.
	MaxExplanationFeatures = 5
	// MaxExplanationStatementBytes bounds one rendered statement.
	MaxExplanationStatementBytes = 320
	// MaxExplanationLabelBytes bounds every label copied into an
	// explanation (category values, profile, set, field and table names).
	MaxExplanationLabelBytes = 64
	// MaxExplanationBytes bounds the JSON encoding of one Explanation
	// (checked after rendering; see fitExplanation).
	MaxExplanationBytes = 4096
)

// ArtifactExplanation is the artifact's optional distribution section: one
// entry per model input, in input order.
type ArtifactExplanation struct {
	Method string                      `json:"method"`
	Inputs []ArtifactInputDistribution `json:"inputs"`
}

// ArtifactInputDistribution summarises one input over the training rows.
// Rows counts the rows where the input was present (not missing);
// MissingShare is the fraction of training rows where it was missing.
// Quantiles are [p, value] points over the present values with p strictly
// increasing from 0 (the minimum) to 1 (the maximum) and values
// non-decreasing; empty when Rows is 0. Frequencies, when present, are
// [value, share] for every distinct present value (at most
// MaxExplanationFrequencies), values strictly increasing, shares summing to 1.
type ArtifactInputDistribution struct {
	Name         string       `json:"name"`
	Rows         int64        `json:"rows"`
	MissingShare float64      `json:"missing_share"`
	Quantiles    [][2]float64 `json:"quantiles"`
	Frequencies  [][2]float64 `json:"frequencies,omitempty"`
}

func (e *ArtifactExplanation) validate(inputs []ArtifactInput) error {
	if e.Method != ExplanationDistributionMethod {
		return Invalid("explanation.method must be %q", ExplanationDistributionMethod)
	}
	if len(e.Inputs) != len(inputs) {
		return Invalid("explanation must describe every input in order (%d inputs, %d described)", len(inputs), len(e.Inputs))
	}
	for i, d := range e.Inputs {
		if d.Name != inputs[i].Name {
			return Invalid("explanation input %d is %q; the artifact's input %d is %q", i, d.Name, i, inputs[i].Name)
		}
		if d.Rows < 0 || !(d.MissingShare >= 0 && d.MissingShare <= 1) {
			return Invalid("explanation input %q needs rows >= 0 and missing_share in [0,1]", d.Name)
		}
		if d.Rows == 0 {
			if len(d.Quantiles) != 0 || len(d.Frequencies) != 0 {
				return Invalid("explanation input %q has no present rows and must carry no quantiles or frequencies", d.Name)
			}
			continue
		}
		q := d.Quantiles
		if len(q) < 2 || len(q) > MaxExplanationQuantiles {
			return Invalid("explanation input %q needs 2 to %d quantile points", d.Name, MaxExplanationQuantiles)
		}
		if q[0][0] != 0 || q[len(q)-1][0] != 1 {
			return Invalid("explanation input %q quantiles must start at p=0 and end at p=1", d.Name)
		}
		for j, p := range q {
			if !finite(p[0]) || !finite(p[1]) {
				return Invalid("explanation input %q has a non-finite quantile point", d.Name)
			}
			if j > 0 && (p[0] <= q[j-1][0] || p[1] < q[j-1][1]) {
				return Invalid("explanation input %q quantiles must have strictly increasing p and non-decreasing values", d.Name)
			}
		}
		if len(d.Frequencies) > MaxExplanationFrequencies {
			return Invalid("explanation input %q lists more than %d frequencies", d.Name, MaxExplanationFrequencies)
		}
		total := 0.0
		for j, f := range d.Frequencies {
			if !finite(f[0]) || !(f[1] > 0 && f[1] <= 1) {
				return Invalid("explanation input %q frequencies need finite values and shares in (0,1]", d.Name)
			}
			if j > 0 && f[0] <= d.Frequencies[j-1][0] {
				return Invalid("explanation input %q frequency values must be strictly increasing", d.Name)
			}
			total += f[1]
		}
		if len(d.Frequencies) > 0 && math.Abs(total-1) > 1e-6 {
			return Invalid("explanation input %q frequency shares must sum to 1", d.Name)
		}
	}
	return nil
}

// Explanation statuses.
const (
	ExplanationAvailable = "available"
	// ExplanationUnavailable: the model's artifact carries no distribution
	// section (trained before explanations existed); retrain to get reasons.
	ExplanationUnavailable = "unavailable"
	// ExplanationNothingStoodOut: no input shortened the isolation paths.
	ExplanationNothingStoodOut = "nothing_stood_out"

	ExplanationReasonNoDistributions = "model_version_without_explanation_data"
)

// Statement codes: stable identifiers of how a feature's value compares with
// the training data. Clients may branch on them; new codes may be added.
const (
	StatementAboveTrainingRange = "above_training_range"
	StatementBelowTrainingRange = "below_training_range"
	StatementHighInTraining     = "high_in_training"
	StatementLowInTraining      = "low_in_training"
	StatementRareValue          = "rare_value"
	StatementUnseenValue        = "unseen_value"
	StatementValueMissing       = "value_missing"
	StatementTypicalValue       = "typical_value"
)

// Explanation is the per-decision explanation stored with the anomaly
// evidence (rule evaluation details and the decision's anomaly lineage).
type Explanation struct {
	Status   string               `json:"status"`
	Reason   string               `json:"reason,omitempty"`
	Message  string               `json:"message"`
	Method   string               `json:"method,omitempty"`
	Features []ExplanationFeature `json:"features,omitempty"`
}

// ExplanationFeature is one feature that contributed to the score.
type ExplanationFeature struct {
	Feature string `json:"feature"`
	Kind    string `json:"kind"`
	// Weight orders the features: the feature's positive path-shortening
	// attribution times the surprise of its value in training (-ln of its
	// tail probability), as a share of the total over all features (0..1).
	Weight float64 `json:"weight"`
	// Share of the decision's total positive path-shortening attribution
	// (0..1): how much the forest relied on the feature, regardless of how
	// rare the value is.
	Share float64 `json:"share"`
	// Contribution is the mean, over trees, of the path shortening (in
	// splits) credited to the feature's inputs.
	Contribution float64 `json:"contribution"`
	// Value is the encoded value scored (nil when the feature was missing).
	Value   *float64 `json:"value"`
	Missing bool     `json:"missing,omitempty"`
	// Category is the categorical value scored ("" for other kinds and for
	// a value outside the declared categories, see OtherCategory).
	Category      string             `json:"category,omitempty"`
	OtherCategory bool               `json:"other_category,omitempty"`
	Code          string             `json:"code"`
	Facts         ExplanationFacts   `json:"facts"`
	Expression    ExplanationMeaning `json:"expression"`
	Statement     string             `json:"statement"`
}

// ExplanationFacts are the numbers a statement was built from.
type ExplanationFacts struct {
	// TrainingRank is the interpolated fraction of training values at or
	// below the value (from the stored quantiles).
	TrainingRank *float64 `json:"training_rank,omitempty"`
	// TrainingShare is the fraction of training rows with exactly this value
	// (inputs with stored frequencies only).
	TrainingShare        *float64 `json:"training_share,omitempty"`
	TrainingMedian       *float64 `json:"training_median,omitempty"`
	TrainingMin          *float64 `json:"training_min,omitempty"`
	TrainingMax          *float64 `json:"training_max,omitempty"`
	RatioToMedian        *float64 `json:"ratio_to_median,omitempty"`
	TrainingMissingShare *float64 `json:"training_missing_share,omitempty"`
	ImputedValue         *float64 `json:"imputed_value,omitempty"`
}

// ExplanationMeaning describes a feature's expression: its top-level
// function and the named profile, statistic, seen-value set, field,
// aggregation and table it reads (labels only, truncated).
type ExplanationMeaning struct {
	Function   string `json:"function"`
	Field      string `json:"field,omitempty"`
	Profile    string `json:"profile,omitempty"`
	Stat       string `json:"stat,omitempty"`
	Set        string `json:"set,omitempty"`
	Aggregator string `json:"aggregator,omitempty"`
	Table      string `json:"table,omitempty"`
}

// ExplanationHeadline is the wording that accompanies every available
// explanation.
const ExplanationHeadline = "These inputs contributed most to the anomaly score. They describe what was unusual about this decision compared with the training data, not what caused it."

// UnavailableExplanation is the explanation of a model without distribution
// summaries.
func UnavailableExplanation() Explanation {
	return Explanation{Status: ExplanationUnavailable, Reason: ExplanationReasonNoDistributions,
		Message: "Explanation unavailable for this model version: it was trained before explanations were recorded. Retrain the model to get reasons."}
}

// Explainer renders explanations for one compiled model and the feature set
// version it is bound to. It is immutable and safe for concurrent use.
type Explainer struct {
	model    *Model
	features []Feature
	meanings []ExplanationMeaning
	// value[f] / indicator[f]: input index of feature f's value and of its
	// missing indicator (-1 when none).
	value     []int
	indicator []int
	inputOf   []int // feature of each input
	dists     []ArtifactInputDistribution
}

// NewExplainer prepares explanations for model m compiled from a, bound to
// the feature set version whose features are given (a.CheckInputsMatch must
// have passed).
func NewExplainer(a Artifact, m *Model, features []Feature) *Explainer {
	e := &Explainer{model: m, features: features, meanings: make([]ExplanationMeaning, len(features)),
		value: make([]int, len(features)), indicator: make([]int, len(features))}
	for f := range features {
		e.meanings[f] = describeExpression(features[f].Expression)
		e.value[f], e.indicator[f] = -1, -1
	}
	for i, in := range Inputs(features) {
		e.inputOf = append(e.inputOf, in.Feature)
		if in.Indicator {
			e.indicator[in.Feature] = i
		} else {
			e.value[in.Feature] = i
		}
	}
	if a.Explanation != nil {
		e.dists = a.Explanation.Inputs
	}
	return e
}

// HasDistributions reports whether the model carries distribution summaries.
func (e *Explainer) HasDistributions() bool { return e.dists != nil }

// Explain builds the explanation of the last Score call on s (with
// contributions=true); missing is the per-input missing mask scored.
func (e *Explainer) Explain(s *Scratch, missing []bool) Explanation {
	if e.dists == nil {
		return UnavailableExplanation()
	}
	var attrBuf, weightBuf [MaxFeatures]float64
	attribution := attrBuf[:len(e.features)]
	weight := weightBuf[:len(e.features)]
	for i, f := range e.inputOf {
		attribution[f] += e.model.Attribution(s, i)
	}
	totalAttribution, totalWeight := 0.0, 0.0
	for f, c := range attribution {
		if c <= 0 {
			continue
		}
		totalAttribution += c
		weight[f] = c * e.surprise(f, s, missing)
		totalWeight += weight[f]
	}
	if totalWeight <= 0 {
		return Explanation{Status: ExplanationNothingStoodOut, Method: ExplanationMethod,
			Message: "No input both shortened the isolation paths and took an unusual value: the model found nothing that stood out in this decision."}
	}
	top := topPositive(weight, MaxExplanationFeatures)
	out := Explanation{Status: ExplanationAvailable, Method: ExplanationMethod, Message: ExplanationHeadline,
		Features: make([]ExplanationFeature, 0, len(top))}
	for _, f := range top {
		item := e.feature(f, attribution[f], attribution[f]/totalAttribution, s, missing)
		item.Weight = round6(weight[f] / totalWeight)
		out.Features = append(out.Features, item)
	}
	fitExplanation(&out)
	return out
}

// fitExplanation enforces MaxExplanationBytes on the JSON encoding: labels
// and statements are bounded, but JSON escaping of user-authored text
// (category values, profile names) can grow them, so the encoded size is
// checked and the lowest-weighted features dropped until it fits (the first
// feature's statement is shortened as a last resort).
func fitExplanation(ex *Explanation) {
	for {
		raw, err := json.Marshal(ex)
		if err != nil || len(raw) <= MaxExplanationBytes {
			return
		}
		if len(ex.Features) > 1 {
			ex.Features = ex.Features[:len(ex.Features)-1]
			continue
		}
		f := &ex.Features[0]
		if len(f.Statement) <= 64 {
			f.Category, f.Expression = truncateUTF8(f.Category, 16), ExplanationMeaning{Function: truncateUTF8(f.Expression.Function, 16)}
			if raw, err = json.Marshal(ex); err != nil || len(raw) > MaxExplanationBytes {
				f.Statement = ""
			}
			return
		}
		f.Statement = truncateUTF8(f.Statement, len(f.Statement)/2)
	}
}

// minTail floors the tail probability so a value outside the training range
// has a finite surprise (-ln 1e-6 = 13.8).
const minTail = 1e-6

// surprise is -ln of how rare feature f's scored value is in training: for
// inputs with stored frequencies the share of training rows whose value was
// no more frequent than this one (discreteTail; for a missing value, the
// training missing share), otherwise the two-sided tail 2*min(F, 1-F) from
// the quantiles. Ordinary values give a surprise near 0.
func (e *Explainer) surprise(f int, s *Scratch, missing []bool) float64 {
	vi := e.value[f]
	d := e.dists[vi]
	var tail float64
	switch {
	case missing != nil && missing[vi]:
		tail = d.MissingShare
	case d.Rows == 0:
		tail = 0
	case len(d.Frequencies) > 0:
		_, tail = discreteTail(d.Frequencies, s.x[vi])
	case e.features[f].Kind != FeatureKindNumeric:
		return 0 // no frequencies kept: rarity unknown
	default:
		x, q := s.x[vi], d.Quantiles
		if x < q[0][1] || x > q[len(q)-1][1] {
			tail = 0
		} else {
			r := rankOf(q, x)
			tail = 2 * math.Min(r, 1-r)
		}
	}
	return -math.Log(math.Max(tail, minTail))
}

func (e *Explainer) feature(f int, contribution, share float64, s *Scratch, missing []bool) ExplanationFeature {
	feat := e.features[f]
	vi := e.value[f]
	out := ExplanationFeature{Feature: feat.Name, Kind: feat.Kind, Share: round6(share), Contribution: round6(contribution),
		Expression: e.meanings[f]}
	d := e.dists[vi]
	if d.Rows > 0 || d.MissingShare > 0 {
		out.Facts.TrainingMissingShare = ptr(round6(d.MissingShare))
	}
	if missing != nil && missing[vi] {
		out.Missing = true
		out.Code = StatementValueMissing
		out.Facts.ImputedValue = ptr(feat.NullPolicy.Impute)
		out.Statement = e.statement(f, out, "was missing; the model scored it as "+formatNumber(feat.NullPolicy.Impute)+
			" ("+missingClause(d.MissingShare)+")")
		return out
	}
	x := s.x[vi]
	out.Value = ptr(x)
	if feat.Kind == FeatureKindCategorical {
		if idx := int(x); idx >= 0 && idx < len(feat.Categories) && float64(idx) == x {
			out.Category = truncateLabel(feat.Categories[idx])
		} else {
			out.OtherCategory = true
		}
	}
	if d.Rows == 0 {
		// Never present in training: any present value is unseen.
		out.Code = StatementUnseenValue
		out.Statement = e.statement(f, out, "was "+e.valueText(f, out)+", while it was missing in every training decision")
		return out
	}
	numeric := feat.Kind == FeatureKindNumeric
	// A number outside the training range is phrased against the range
	// even when its input kept exact frequencies.
	outside := numeric && (x < d.Quantiles[0][1] || x > d.Quantiles[len(d.Quantiles)-1][1])
	if len(d.Frequencies) > 0 && !outside {
		share, tail := discreteTail(d.Frequencies, x)
		out.Facts.TrainingShare = ptr(round6(share))
		switch {
		case share == 0:
			out.Code = StatementUnseenValue
			out.Statement = e.statement(f, out, "was "+e.valueText(f, out)+", a value not seen in the training data")
			return out
		case tail < rareShare:
			out.Code = StatementRareValue
			out.Statement = e.statement(f, out, "was "+e.valueText(f, out)+", "+shareClause(share))
			return out
		case !numeric:
			out.Code = StatementTypicalValue
			out.Statement = e.statement(f, out, "was "+e.valueText(f, out)+", "+shareClause(share)+typicalSuffix(out.Code))
			return out
		}
	} else if !numeric {
		// More distinct training values than the summary keeps
		// frequencies for: rarity cannot be stated (surprise is 0, so such
		// a feature is only listed when nothing else is).
		out.Code = StatementTypicalValue
		out.Statement = e.statement(f, out, "was "+e.valueText(f, out)+"; its training frequency is not recorded"+typicalSuffix(out.Code))
		return out
	}
	q := d.Quantiles
	lo, hi := q[0][1], q[len(q)-1][1]
	median := quantileAt(q, 0.5)
	rank := rankOf(q, x)
	out.Facts.TrainingMin, out.Facts.TrainingMax = ptr(sig6(lo)), ptr(sig6(hi))
	out.Facts.TrainingMedian = ptr(sig6(median))
	out.Facts.TrainingRank = ptr(round6(rank))
	plain := plainNumeric(e.meanings[f].Function)
	if plain && median > 0 && x > 0 {
		if r := x / median; r >= 2 || r <= 0.5 {
			out.Facts.RatioToMedian = ptr(sig6(r))
		}
	}
	var clause string
	switch {
	case x > hi:
		out.Code = StatementAboveTrainingRange
		clause = "above every training value (highest " + formatNumber(hi) + ")"
	case x < lo:
		out.Code = StatementBelowTrainingRange
		clause = "below every training value (lowest " + formatNumber(lo) + ")"
	case rank >= 1-tailRank:
		out.Code = StatementHighInTraining
		clause = "higher than " + percent(rank) + " of training decisions (median " + formatNumber(median) + ")"
	case rank <= tailRank:
		out.Code = StatementLowInTraining
		clause = "lower than " + percent(1-rank) + " of training decisions (median " + formatNumber(median) + ")"
	default:
		out.Code = StatementTypicalValue
		clause = "within the usual training range (median " + formatNumber(median) + ")"
	}
	if r := out.Facts.RatioToMedian; r != nil && out.Code != StatementTypicalValue {
		clause += ", " + formatNumber(*r) + "× the training median"
	}
	out.Statement = e.statement(f, out, "was "+e.valueText(f, out)+", "+clause+typicalSuffix(out.Code))
	return out
}

const (
	// rareShare: a discrete value seen in fewer training rows is "rare".
	rareShare = 0.05
	// tailRank: values ranked in the outer 10% are "high" or "low".
	tailRank = 0.10
)

func typicalSuffix(code string) string {
	if code == StatementTypicalValue {
		return "; it contributed in combination with the other inputs"
	}
	return ""
}

// statement renders "<subject> <predicate>." within the byte bound.
func (e *Explainer) statement(f int, item ExplanationFeature, predicate string) string {
	text := e.subject(f) + " " + predicate + "."
	return truncateUTF8(text, MaxExplanationStatementBytes)
}

// subject names the feature and, where the expression has a known meaning,
// what it measures.
func (e *Explainer) subject(f int) string {
	name := e.features[f].Name
	m := e.meanings[f]
	of := func(prefix string) string {
		if m.Profile != "" {
			return name + " (" + prefix + " profile “" + m.Profile + "”)"
		}
		return name + " (" + strings.TrimSuffix(prefix, " of") + ")"
	}
	switch m.Function {
	case "z_score":
		return of(fieldPrefix("z-score", m.Field) + " against")
	case "percentile_rank":
		return of(fieldPrefix("percentile rank", m.Field) + " within")
	case "ratio_to_baseline":
		if m.Stat != "" {
			return of("ratio to the " + m.Stat + " baseline of")
		}
		return of("ratio to the baseline of")
	case "profile_stat":
		if m.Stat != "" {
			return of(m.Stat + " of")
		}
		return of("statistic of")
	case "time_of_day_rarity":
		return of("time-of-day rarity for")
	case "is_novel":
		if m.Set != "" {
			return name + " (value new for the entity in seen-value set “" + m.Set + "”)"
		}
		return name + " (value new for the entity)"
	case "aggregator":
		if m.Aggregator != "" {
			label := strings.ToUpper(m.Aggregator)
			if m.Field != "" {
				label += " of " + m.Field
			}
			if m.Table != "" {
				label += " over " + m.Table
			}
			return name + " (" + label + ")"
		}
	}
	return name
}

func fieldPrefix(base, field string) string {
	if field == "" {
		return base
	}
	return base + " of " + field
}

// valueText renders the scored value with the unit its meaning implies.
func (e *Explainer) valueText(f int, item ExplanationFeature) string {
	feat := e.features[f]
	x := *item.Value
	switch feat.Kind {
	case FeatureKindBoolean:
		if x != 0 {
			return "true"
		}
		return "false"
	case FeatureKindCategorical:
		if item.OtherCategory {
			return "a value outside its declared categories"
		}
		return "“" + item.Category + "”"
	}
	switch e.meanings[f].Function {
	case "z_score":
		dir := "above"
		if x < 0 {
			dir = "below"
		}
		return formatNumber(math.Abs(x)) + " standard deviations " + dir + " the profile mean"
	case "ratio_to_baseline":
		return formatNumber(x) + "× the baseline"
	case "percentile_rank":
		return "at percentile " + formatNumber(x) + " of the profile"
	case "time_of_day_rarity":
		// rarity = 1 - mass of the hours no busier than this one.
		return formatNumber(x) + " (hours of the week this quiet hold " + percentPlain(1-x) + " of the profile's activity)"
	}
	return formatNumber(x)
}

func plainNumeric(function string) bool {
	switch function {
	case "z_score", "percentile_rank", "ratio_to_baseline", "time_of_day_rarity":
		return false
	}
	return true
}

func shareClause(share float64) string {
	return "seen in " + percentPlain(share) + " of training decisions"
}

func missingClause(share float64) string {
	if share <= 0 {
		return "it was never missing in training"
	}
	return "missing in " + percentPlain(share) + " of training decisions"
}

// describeExpression reads the top-level function of a feature expression and
// the labels of its named arguments.
func describeExpression(n domainast.Node) ExplanationMeaning {
	m := ExplanationMeaning{Function: canonicalName(n.Function)}
	constant := func(key string) string {
		c, ok := n.NamedChildren[key]
		if !ok {
			return ""
		}
		if s, ok := c.Constant.(string); ok && (c.Function == "" || canonicalName(c.Function) == "constant") {
			return truncateLabel(s)
		}
		return ""
	}
	switch m.Function {
	case "field_ref", "payload":
		m.Field = constant("field")
		if m.Field == "" && len(n.Children) == 1 {
			if s, ok := n.Children[0].Constant.(string); ok {
				m.Field = truncateLabel(s)
			}
		}
	case "z_score", "percentile_rank":
		m.Profile = constant("profile")
		m.Field = referencedField(n.NamedChildren["value"])
	case "ratio_to_baseline", "profile_stat":
		m.Profile, m.Stat = constant("profile"), constant("stat")
	case "time_of_day_rarity":
		m.Profile = constant("profile")
	case "is_novel":
		m.Set = constant("set")
		m.Field = referencedField(n.NamedChildren["value"])
	case "aggregator":
		m.Aggregator = constant("aggregator")
		m.Field = constant("fieldName")
		m.Table = constant("tableName")
	}
	return m
}

// referencedField returns the field name of a field_ref/payload node.
func referencedField(n domainast.Node) string {
	switch canonicalName(n.Function) {
	case "field_ref", "payload":
		return describeExpression(n).Field
	}
	return ""
}

// canonicalName maps authored spellings ("Aggregator", "FieldRef",
// "z_score") to one lower-case snake form for the functions explanations
// know.
func canonicalName(name string) string {
	key := strings.ToLower(strings.ReplaceAll(name, "_", ""))
	switch key {
	case "fieldref":
		return "field_ref"
	case "zscore":
		return "z_score"
	case "percentilerank":
		return "percentile_rank"
	case "ratiotobaseline":
		return "ratio_to_baseline"
	case "profilestat":
		return "profile_stat"
	case "timeofdayrarity":
		return "time_of_day_rarity"
	case "isnovel":
		return "is_novel"
	}
	return truncateLabel(strings.ToLower(name))
}

// rankOf is the interpolated fraction of training values at or below x.
func rankOf(q [][2]float64, x float64) float64 {
	n := len(q)
	if x < q[0][1] {
		return 0
	}
	if x >= q[n-1][1] {
		return 1
	}
	// Last point with value <= x (values are non-decreasing).
	i := sort.Search(n, func(j int) bool { return q[j][1] > x }) - 1
	p0, v0 := q[i][0], q[i][1]
	p1, v1 := q[i+1][0], q[i+1][1]
	if v1 == v0 {
		return p1
	}
	return p0 + (p1-p0)*(x-v0)/(v1-v0)
}

// quantileAt interpolates the value at probability p.
func quantileAt(q [][2]float64, p float64) float64 {
	i := sort.Search(len(q), func(j int) bool { return q[j][0] >= p })
	if i == 0 {
		return q[0][1]
	}
	if i >= len(q) {
		return q[len(q)-1][1]
	}
	p0, v0 := q[i-1][0], q[i-1][1]
	p1, v1 := q[i][0], q[i][1]
	return v0 + (v1-v0)*(p-p0)/(p1-p0)
}

// discreteTail returns the training share of x and the total share of the
// values that were no more frequent than x (the probability of a value at
// least as unusual): small only when x itself is rare, whatever the number
// of distinct values.
func discreteTail(freq [][2]float64, x float64) (share, tail float64) {
	share = frequencyOf(freq, x)
	if share == 0 {
		return 0, 0
	}
	for _, f := range freq {
		if f[1] <= share*(1+1e-12) {
			tail += f[1]
		}
	}
	return share, tail
}

func frequencyOf(freq [][2]float64, x float64) float64 {
	i := sort.Search(len(freq), func(j int) bool { return freq[j][0] >= x })
	if i < len(freq) && freq[i][0] == x {
		return freq[i][1]
	}
	return 0
}

// formatNumber renders a value for a sentence: thousands separators and
// whole numbers from 1,000, up to two decimals from 1, three significant
// digits below.
func formatNumber(v float64) string {
	if v == 0 {
		return "0"
	}
	a := math.Abs(v)
	var s string
	switch {
	case a >= 1e15:
		s = strconv.FormatFloat(v, 'g', 4, 64)
		return s
	case a >= 1000:
		s = groupThousands(strconv.FormatFloat(math.Round(v), 'f', 0, 64))
		return s
	case a >= 1:
		s = strconv.FormatFloat(v, 'f', 2, 64)
	default:
		s = strconv.FormatFloat(v, 'g', 3, 64)
		if strings.ContainsAny(s, "e") {
			return s
		}
	}
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

func groupThousands(s string) string {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return sign + b.String()
}

// percent renders a fraction for "higher than X%", rounded down so it never
// overstates: 99.7%, 92%, and 99.9% rather than 100% for a fraction below 1.
func percent(f float64) string {
	p := f * 100
	switch {
	case p >= 99:
		v := math.Floor(p*10) / 10
		if v >= 100 && f < 1 {
			v = 99.9
		}
		return strconv.FormatFloat(v, 'f', -1, 64) + "%"
	case p >= 10:
		return strconv.FormatFloat(math.Floor(p), 'f', -1, 64) + "%"
	default:
		return percentPlain(f)
	}
}

// percentPlain renders a share: "under 0.1%", "0.4%", "12%".
func percentPlain(f float64) string {
	p := f * 100
	switch {
	case p <= 0:
		return "0%"
	case p < 0.1:
		return "under 0.1%"
	case p < 10:
		return strconv.FormatFloat(math.Round(p*10)/10, 'f', -1, 64) + "%"
	default:
		return strconv.FormatFloat(math.Round(p), 'f', -1, 64) + "%"
	}
}

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

// sig6 rounds to six significant digits (training summary values in facts).
func sig6(v float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 6, 64), 64)
	if err != nil {
		return v
	}
	return r
}

func ptr(v float64) *float64 { return &v }

func truncateLabel(s string) string { return truncateUTF8(s, MaxExplanationLabelBytes) }

// truncateUTF8 cuts s to at most max bytes on a rune boundary, marking the
// cut with an ellipsis.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
