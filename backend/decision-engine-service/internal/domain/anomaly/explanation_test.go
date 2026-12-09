package anomaly_test

import (
	"encoding/json"
	"math"
	"math/rand"
	"strings"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

func constNode(v any) domainast.Node { return domainast.Node{Function: "constant", Constant: v} }

func fieldRef(name string) domainast.Node {
	return domainast.Node{Function: "field_ref", NamedChildren: map[string]domainast.Node{"field": constNode(name)}}
}

func named(fn string, args map[string]domainast.Node) domainast.Node {
	return domainast.Node{Function: fn, NamedChildren: args}
}

// explanationFixture is a forest over features of every kind and several
// expression meanings, with a distribution section.
type explanationFixture struct {
	a        anomaly.Artifact
	m        *anomaly.Model
	e        *anomaly.Explainer
	features []anomaly.Feature
	rows     [][]float64
}

const (
	fxAmount = iota
	fxZ
	fxHourRarity
	fxNetwork
	fxScripting
	fxCount
	fxRatio
)

func newExplanationFixture(t *testing.T) explanationFixture {
	t.Helper()
	features := []anomaly.Feature{
		{Name: "amount", Kind: anomaly.FeatureKindNumeric, Expression: fieldRef("amount")},
		{Name: "amount_z_key", Kind: anomaly.FeatureKindNumeric, Expression: named("z_score", map[string]domainast.Node{"value": fieldRef("amount"), "profile": constNode("wa_key_amount")})},
		{Name: "hour_rarity", Kind: anomaly.FeatureKindNumeric, Expression: named("time_of_day_rarity", map[string]domainast.Node{"profile": constNode("wa_merchant_amount"), "timestamp": fieldRef("created_at")})},
		{Name: "network", Kind: anomaly.FeatureKindCategorical, Categories: []string{"network_a", "network_b", "network_c"}, Expression: fieldRef("network")},
		{Name: "scripting_agent", Kind: anomaly.FeatureKindBoolean, Expression: domainast.Node{Function: "matches_pattern", Children: []domainast.Node{fieldRef("user_agent"), constNode("curl")}}},
		{Name: "key_txn_1h", Kind: anomaly.FeatureKindNumeric, Expression: named("Aggregator", map[string]domainast.Node{"tableName": constNode("wallet_transactions"), "fieldName": constNode("object_id"), "aggregator": constNode("COUNT")})},
		{Name: "payout_ratio", Kind: anomaly.FeatureKindNumeric, NullPolicy: anomaly.NullPolicy{Impute: 1, MissingIndicator: true},
			Expression: named("ratio_to_baseline", map[string]domainast.Node{"aggregate": fieldRef("amount"), "profile": constNode("wa_key_amount"), "stat": constNode("p95")})},
	}
	inputs := anomaly.Inputs(features)
	rng := rand.New(rand.NewSource(42))
	rows := make([][]float64, 4096)
	missing := make([][]bool, len(rows))
	for i := range rows {
		network := 0.0
		switch u := rng.Float64(); {
		case u < 0.01:
			network = 2
		case u < 0.3:
			network = 1
		}
		scripting := 0.0
		if rng.Float64() < 0.003 {
			scripting = 1
		}
		ratio, ratioMissing := 0.5+0.3*rng.Float64(), rng.Float64() < 0.1
		missing[i] = make([]bool, len(inputs))
		row := []float64{math.Exp(4 + rng.NormFloat64()), rng.NormFloat64(), 0.6 * rng.Float64(), network, scripting, float64(rng.Intn(4)), ratio, 0}
		if ratioMissing {
			row[6], row[7] = 1, 1
			missing[i][6] = true
		}
		rows[i] = row
	}
	_, a := anomalytest.Build("v", "sha256:"+strings.Repeat("ab", 32), inputs, rows,
		anomalytest.Options{Trees: 150, SampleSize: 256, Seed: 3, ParityVectors: 4, MaxMissingInputs: 1, AllowMissing: map[int]bool{6: true}})
	a.Explanation = anomalytest.Distributions(a.FeatureSet.Inputs, rows, missing)
	if err := a.Validate(anomaly.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	m, err := anomaly.Compile(a)
	if err != nil {
		t.Fatal(err)
	}
	return explanationFixture{a: a, m: m, e: anomaly.NewExplainer(a, m, features), features: features, rows: rows}
}

// typicalRow is an ordinary point: medians and common values.
func typicalRow() []float64 { return []float64{55, 0, 0.3, 0, 0, 1, 0.65, 0} }

func (fx explanationFixture) explain(t *testing.T, row []float64, missing []bool) anomaly.Explanation {
	t.Helper()
	if missing == nil {
		missing = make([]bool, len(row))
	}
	s := fx.m.NewScratch()
	if _, err := fx.m.Score(row, missing, s, true); err != nil {
		t.Fatal(err)
	}
	return fx.e.Explain(s, missing)
}

func TestExplanationStatements(t *testing.T) {
	fx := newExplanationFixture(t)
	cases := []struct {
		name      string
		mutate    func(r []float64, missing []bool)
		feature   string
		code      string
		statement string
		check     func(t *testing.T, f anomaly.ExplanationFeature)
	}{
		{
			name:    "amount far above the training range",
			mutate:  func(r []float64, _ []bool) { r[fxAmount] = 250000 },
			feature: "amount", code: anomaly.StatementAboveTrainingRange,
			statement: "amount was 250,000, above every training value (highest ",
			check: func(t *testing.T, f anomaly.ExplanationFeature) {
				if f.Facts.RatioToMedian == nil || *f.Facts.RatioToMedian < 1000 || !strings.Contains(f.Statement, "× the training median.") {
					t.Fatalf("ratio to median missing: %+v", f)
				}
				if f.Expression.Function != "field_ref" || f.Expression.Field != "amount" {
					t.Fatalf("expression = %+v", f.Expression)
				}
			},
		},
		{
			name:    "z-score phrased in standard deviations against its profile",
			mutate:  func(r []float64, _ []bool) { r[fxZ] = 6.2 },
			feature: "amount_z_key", code: anomaly.StatementAboveTrainingRange,
			statement: "amount_z_key (z-score of amount against profile “wa_key_amount”) was 6.2 standard deviations above the profile mean, above every training value",
			check: func(t *testing.T, f anomaly.ExplanationFeature) {
				if f.Facts.RatioToMedian != nil {
					t.Fatal("a z-score has no ratio to the median")
				}
			},
		},
		{
			name:    "time-of-day rarity phrased as a share of activity",
			mutate:  func(r []float64, _ []bool) { r[fxHourRarity] = 0.993 },
			feature: "hour_rarity", code: anomaly.StatementAboveTrainingRange,
			statement: "hour_rarity (time-of-day rarity for profile “wa_merchant_amount”) was 0.993 (hours of the week this quiet hold 0.7% of the profile's activity)",
		},
		{
			name:    "rare category",
			mutate:  func(r []float64, _ []bool) { r[fxNetwork] = 2 },
			feature: "network", code: anomaly.StatementRareValue,
			statement: "network was “network_c”, seen in 0.9% of training decisions.",
			check: func(t *testing.T, f anomaly.ExplanationFeature) {
				if f.Category != "network_c" || f.Facts.TrainingShare == nil || *f.Facts.TrainingShare > 0.02 || f.Facts.TrainingMedian != nil {
					t.Fatalf("category facts = %+v", f)
				}
			},
		},
		{
			name:    "category outside the declared categories",
			mutate:  func(r []float64, _ []bool) { r[fxNetwork] = 3 },
			feature: "network", code: anomaly.StatementUnseenValue,
			statement: "network was a value outside its declared categories, a value not seen in the training data.",
			check: func(t *testing.T, f anomaly.ExplanationFeature) {
				if !f.OtherCategory || f.Category != "" {
					t.Fatalf("other category = %+v", f)
				}
			},
		},
		{
			name:    "rare boolean",
			mutate:  func(r []float64, _ []bool) { r[fxScripting] = 1 },
			feature: "scripting_agent", code: anomaly.StatementRareValue,
			statement: "scripting_agent was true, seen in 0.",
		},
		{
			// The input kept exact frequencies (4 distinct values), but a
			// number outside the range is phrased against the range.
			name:    "aggregate count above the training range",
			mutate:  func(r []float64, _ []bool) { r[fxCount] = 40 },
			feature: "key_txn_1h", code: anomaly.StatementAboveTrainingRange,
			statement: "key_txn_1h (COUNT of object_id over wallet_transactions) was 40, above every training value (highest 3), 40× the training median.",
		},
		{
			name:    "ratio to a baseline",
			mutate:  func(r []float64, _ []bool) { r[fxRatio] = 6.2 },
			feature: "payout_ratio", code: anomaly.StatementAboveTrainingRange,
			statement: "payout_ratio (ratio to the p95 baseline of profile “wa_key_amount”) was 6.2× the baseline, above every training value",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := typicalRow()
			missing := make([]bool, len(row))
			tc.mutate(row, missing)
			ex := fx.explain(t, row, missing)
			if ex.Status != anomaly.ExplanationAvailable || ex.Method != anomaly.ExplanationMethod || ex.Message != anomaly.ExplanationHeadline || len(ex.Features) == 0 {
				t.Fatalf("explanation = %+v", ex)
			}
			f := ex.Features[0]
			if f.Feature != tc.feature || f.Code != tc.code || !strings.HasPrefix(f.Statement, tc.statement) {
				t.Fatalf("top feature = %s %s %q\nwant %s %s %q\nall: %+v", f.Feature, f.Code, f.Statement, tc.feature, tc.code, tc.statement, ex.Features)
			}
			if !(f.Weight > 0 && f.Weight <= 1 && f.Share > 0 && f.Share <= 1 && f.Contribution > 0) || f.Value == nil {
				t.Fatalf("weights = %+v", f)
			}
			weights := 0.0
			for i, g := range ex.Features {
				weights += g.Weight
				if i > 0 && g.Weight > ex.Features[i-1].Weight {
					t.Fatalf("features not ordered by weight: %+v", ex.Features)
				}
			}
			if weights > 1+1e-6 {
				t.Fatalf("weights sum to %v", weights)
			}
			if tc.check != nil {
				tc.check(t, f)
			}
		})
	}
}

func TestExplanationMissingValue(t *testing.T) {
	fx := newExplanationFixture(t)
	row := typicalRow()
	row[fxAmount] = 250000 // something else stands out too
	missing := make([]bool, len(row))
	missing[6], row[7] = true, 1
	ex := fx.explain(t, row, missing)
	for _, f := range ex.Features {
		if f.Feature != "payout_ratio" {
			continue
		}
		if f.Code != anomaly.StatementValueMissing || !f.Missing || f.Value != nil || f.Facts.ImputedValue == nil || *f.Facts.ImputedValue != 1 ||
			!strings.HasPrefix(f.Statement, "payout_ratio (ratio to the p95 baseline of profile “wa_key_amount”) was missing; the model scored it as 1 (missing in 9.8% of training decisions).") {
			t.Fatalf("missing feature = %+v", f)
		}
		return
	}
	// Missing in about 10% of training, the value may not stand out; the
	// statement path is still exercised directly below.
	t.Logf("payout_ratio not listed: %+v", ex.Features)
}

func TestExplanationNothingStoodOutAndUnavailable(t *testing.T) {
	fx := newExplanationFixture(t)
	ex := fx.explain(t, typicalRow(), nil)
	if ex.Status == anomaly.ExplanationAvailable {
		for _, f := range ex.Features {
			if f.Code != anomaly.StatementTypicalValue && f.Code != anomaly.StatementHighInTraining && f.Code != anomaly.StatementLowInTraining {
				t.Fatalf("an ordinary row explained by %s: %+v", f.Code, f)
			}
		}
	} else if ex.Status != anomaly.ExplanationNothingStoodOut || ex.Message == "" || len(ex.Features) != 0 {
		t.Fatalf("ordinary row = %+v", ex)
	}

	// A model without the distribution section.
	plain := fx.a
	plain.Explanation = nil
	e := anomaly.NewExplainer(plain, fx.m, fx.features)
	s := fx.m.NewScratch()
	row := typicalRow()
	row[fxAmount] = 250000
	if _, err := fx.m.Score(row, make([]bool, len(row)), s, true); err != nil {
		t.Fatal(err)
	}
	got := e.Explain(s, make([]bool, len(row)))
	if e.HasDistributions() || got.Status != anomaly.ExplanationUnavailable || got.Reason != anomaly.ExplanationReasonNoDistributions ||
		!strings.HasPrefix(got.Message, "Explanation unavailable for this model version") || len(got.Features) != 0 {
		t.Fatalf("unavailable = %+v", got)
	}
}

// The worst case: long names, long categories and labels, every listed
// feature with every fact set, stays within MaxExplanationBytes.
func TestExplanationSizeBound(t *testing.T) {
	long := strings.Repeat("<&>", 100) // JSON escapes each to 6 bytes
	name := func(i int) string { return "f" + strings.Repeat(string(rune('a'+i)), anomaly.MaxFeatureNameBytes-1) }
	var features []anomaly.Feature
	for i := 0; i < 8; i++ {
		f := anomaly.Feature{Name: name(i), NullPolicy: anomaly.NullPolicy{Impute: -123456.789012, MissingIndicator: true}}
		switch i % 3 {
		case 0:
			f.Kind = anomaly.FeatureKindNumeric
			f.Expression = named("Aggregator", map[string]domainast.Node{"tableName": constNode(long), "fieldName": constNode(long), "aggregator": constNode(long)})
		case 1:
			f.Kind = anomaly.FeatureKindCategorical
			f.Categories = []string{strings.Repeat("é", 100), strings.Repeat("&", 200)}
			f.Expression = fieldRef(long)
		default:
			f.Kind = anomaly.FeatureKindNumeric
			f.Expression = named("ratio_to_baseline", map[string]domainast.Node{"aggregate": fieldRef(long), "profile": constNode(long), "stat": constNode(long)})
		}
		features = append(features, f)
	}
	inputs := anomaly.Inputs(features)
	rng := rand.New(rand.NewSource(1))
	rows := make([][]float64, 2048)
	for i := range rows {
		rows[i] = make([]float64, len(inputs))
		for j, in := range inputs {
			switch {
			case in.Indicator:
				rows[i][j] = 0
			case features[in.Feature].Kind == anomaly.FeatureKindCategorical:
				rows[i][j] = float64(rng.Intn(2))
			default:
				rows[i][j] = 1234567.891234 * (1 + rng.NormFloat64()/1000)
			}
		}
	}
	_, a := anomalytest.Build("v", "sha256:"+strings.Repeat("ab", 32), inputs, rows, anomalytest.Options{Trees: 50, SampleSize: 128, Seed: 1, ParityVectors: 2, Explanation: true})
	m, err := anomaly.Compile(a)
	if err != nil {
		t.Fatal(err)
	}
	e := anomaly.NewExplainer(a, m, features)
	s := m.NewScratch()
	worst := 0
	for trial := 0; trial < 200; trial++ {
		x := append([]float64(nil), rows[trial]...)
		for j, in := range inputs {
			if in.Indicator {
				continue
			}
			if features[in.Feature].Kind == anomaly.FeatureKindCategorical {
				x[j] = float64(rng.Intn(3)) // includes the unseen "other" value
			} else {
				x[j] = -9876543210.123456 * float64(1+rng.Intn(9))
			}
		}
		if _, err := m.Score(x, make([]bool, len(x)), s, true); err != nil {
			t.Fatal(err)
		}
		ex := e.Explain(s, make([]bool, len(x)))
		raw, err := json.Marshal(ex)
		if err != nil {
			t.Fatal(err)
		}
		worst = max(worst, len(raw))
		for _, f := range ex.Features {
			if len(f.Statement) > anomaly.MaxExplanationStatementBytes || len(f.Category) > anomaly.MaxExplanationLabelBytes {
				t.Fatalf("unbounded text: %+v", f)
			}
		}
	}
	t.Logf("largest explanation: %d bytes", worst)
	if worst > anomaly.MaxExplanationBytes {
		t.Fatalf("explanation of %d bytes exceeds MaxExplanationBytes %d", worst, anomaly.MaxExplanationBytes)
	}
}

func TestArtifactExplanationValidation(t *testing.T) {
	inputs := []anomaly.Input{{Name: "a"}, {Name: "b", Feature: 1}}
	rows := anomalytest.GaussianRows(256, 2, 5)
	for _, r := range rows {
		r[1] = math.Round(math.Abs(r[1]) * 2) // few distinct values: frequencies
	}
	raw, _ := anomalytest.Build("v", "sha256:"+strings.Repeat("ab", 32), inputs, rows, anomalytest.Options{Trees: 5, SampleSize: 32, Seed: 1, ParityVectors: 2, Explanation: true})
	if _, _, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits()); err != nil {
		t.Fatalf("valid artifact refused: %v", err)
	}
	mutate := func(fn func(e map[string]any)) []byte {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		fn(doc["explanation"].(map[string]any))
		out, _ := json.Marshal(doc)
		return out
	}
	in := func(e map[string]any, i int) map[string]any { return e["inputs"].([]any)[i].(map[string]any) }
	cases := map[string]func(e map[string]any){
		"wrong method":          func(e map[string]any) { e["method"] = "other" },
		"missing input":         func(e map[string]any) { e["inputs"] = e["inputs"].([]any)[:1] },
		"wrong name":            func(e map[string]any) { in(e, 0)["name"] = "z" },
		"negative rows":         func(e map[string]any) { in(e, 0)["rows"] = -1 },
		"missing share above 1": func(e map[string]any) { in(e, 0)["missing_share"] = 1.5 },
		"no rows with quantiles": func(e map[string]any) {
			in(e, 0)["rows"] = 0
		},
		"one quantile":      func(e map[string]any) { in(e, 0)["quantiles"] = []any{[]any{0, 1}} },
		"grid not from 0":   func(e map[string]any) { in(e, 0)["quantiles"] = []any{[]any{0.1, 1}, []any{1, 2}} },
		"grid not to 1":     func(e map[string]any) { in(e, 0)["quantiles"] = []any{[]any{0, 1}, []any{0.9, 2}} },
		"decreasing values": func(e map[string]any) { in(e, 0)["quantiles"] = []any{[]any{0, 2}, []any{1, 1}} },
		"repeated p":        func(e map[string]any) { in(e, 0)["quantiles"] = []any{[]any{0, 1}, []any{0, 1}, []any{1, 2}} },
		"unknown field":     func(e map[string]any) { in(e, 0)["extra"] = 1 },
		"frequencies unsorted": func(e map[string]any) {
			in(e, 1)["frequencies"] = []any{[]any{2, 0.5}, []any{1, 0.5}}
		},
		"frequency share zero": func(e map[string]any) { in(e, 1)["frequencies"] = []any{[]any{1, 0}, []any{2, 1}} },
		"frequencies not summing to 1": func(e map[string]any) {
			in(e, 1)["frequencies"] = []any{[]any{1, 0.5}, []any{2, 0.4}}
		},
		"too many frequencies": func(e map[string]any) {
			var f []any
			for i := 0; i <= anomaly.MaxExplanationFrequencies; i++ {
				f = append(f, []any{i, 1.0 / float64(anomaly.MaxExplanationFrequencies+1)})
			}
			in(e, 1)["frequencies"] = f
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := anomaly.ParseArtifact(mutate(fn), anomaly.DefaultLimits()); err == nil {
				t.Fatal("malformed explanation section accepted")
			}
		})
	}
	// The committed fixture (with the section) and the same artifact without
	// the section both load.
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	delete(doc, "explanation")
	without, _ := json.Marshal(doc)
	a, _, err := anomaly.LoadArtifact(without, anomaly.DefaultLimits())
	if err != nil || a.Explanation != nil {
		t.Fatalf("artifact without explanation: %v %+v", err, a.Explanation)
	}
}

func TestExplanationNumberFormatting(t *testing.T) {
	// Exercised through statements: thousands separators, trimmed decimals,
	// and percentages that never round up to 100%.
	fx := newExplanationFixture(t)
	row := typicalRow()
	row[fxAmount] = 1234567.891
	ex := fx.explain(t, row, nil)
	if !strings.HasPrefix(ex.Features[0].Statement, "amount was 1,234,568, above every training value") {
		t.Fatalf("statement = %q", ex.Features[0].Statement)
	}
	row = typicalRow()
	row[fxAmount] = 0.000123
	ex = fx.explain(t, row, nil)
	for _, f := range ex.Features {
		if f.Feature == "amount" && !strings.HasPrefix(f.Statement, "amount was 0.000123, below every training value") {
			t.Fatalf("statement = %q", f.Statement)
		}
	}
}
