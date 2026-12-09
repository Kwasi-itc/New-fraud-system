package anomaly_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

func payload(field string) domainast.Node {
	return domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: field}}}
}

func sampleFeatures() []anomaly.Feature {
	return []anomaly.Feature{
		{Name: "amount", Kind: anomaly.FeatureKindNumeric, Expression: payload("amount"), NullPolicy: anomaly.NullPolicy{Impute: 0, MissingIndicator: true}},
		{Name: "is_card", Kind: anomaly.FeatureKindBoolean, Expression: domainast.Node{Function: "=", Children: []domainast.Node{payload("channel"), {Constant: "card"}}}},
		{Name: "currency", Kind: anomaly.FeatureKindCategorical, Expression: payload("currency"), Categories: []string{"GHS", "USD"}, NullPolicy: anomaly.NullPolicy{Impute: -1}},
	}
}

func TestContentHashIsStableAndContentSensitive(t *testing.T) {
	features, err := anomaly.NormalizeFeatures(sampleFeatures())
	if err != nil {
		t.Fatal(err)
	}
	h1, _ := anomaly.ContentHash("transactions", features)
	again, _ := anomaly.NormalizeFeatures(sampleFeatures())
	h2, _ := anomaly.ContentHash("transactions", again)
	if h1 != h2 || !strings.HasPrefix(h1, "sha256:") || len(h1) != 71 {
		t.Fatalf("hash not stable: %s %s", h1, h2)
	}
	other, _ := anomaly.ContentHash("payouts", features)
	if other == h1 {
		t.Fatal("object type is not part of the hash")
	}
	changed := append([]anomaly.Feature(nil), features...)
	changed[0].NullPolicy.Impute = 1
	if h, _ := anomaly.ContentHash("transactions", changed); h == h1 {
		t.Fatal("null policy is not part of the hash")
	}
	reordered := []anomaly.Feature{features[1], features[0], features[2]}
	if h, _ := anomaly.ContentHash("transactions", reordered); h == h1 {
		t.Fatal("feature order is not part of the hash")
	}
}

func TestInputsExpandMissingIndicators(t *testing.T) {
	inputs := anomaly.Inputs(sampleFeatures())
	var names []string
	for _, in := range inputs {
		names = append(names, in.Name)
	}
	if got := strings.Join(names, ","); got != "amount,amount__missing,is_card,currency" {
		t.Fatalf("inputs = %s", got)
	}
	if !inputs[1].Indicator || inputs[1].Feature != 0 || inputs[3].Impute != -1 {
		t.Fatalf("input metadata = %+v", inputs)
	}
}

func TestFeatureShapeValidation(t *testing.T) {
	base := sampleFeatures()
	if err := anomaly.ValidateFeatureList(base); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func([]anomaly.Feature) []anomaly.Feature{
		"bad name":            func(f []anomaly.Feature) []anomaly.Feature { f[0].Name = "Amount"; return f },
		"indicator suffix":    func(f []anomaly.Feature) []anomaly.Feature { f[0].Name = "x__missing"; return f },
		"duplicate":           func(f []anomaly.Feature) []anomaly.Feature { f[1].Name = "amount"; return f },
		"unknown kind":        func(f []anomaly.Feature) []anomaly.Feature { f[0].Kind = "text"; return f },
		"categories numeric":  func(f []anomaly.Feature) []anomaly.Feature { f[0].Categories = []string{"a"}; return f },
		"no categories":       func(f []anomaly.Feature) []anomaly.Feature { f[2].Categories = nil; return f },
		"duplicate category":  func(f []anomaly.Feature) []anomaly.Feature { f[2].Categories = []string{"a", "a"}; return f },
		"non-finite impute":   func(f []anomaly.Feature) []anomaly.Feature { f[0].NullPolicy.Impute = math.Inf(1); return f },
		"constant expression": func(f []anomaly.Feature) []anomaly.Feature { f[0].Expression = domainast.Node{Constant: 1.0}; return f },
	}
	for name, mutate := range cases {
		features := mutate(sampleFeatures())
		err := anomaly.ValidateFeatureList(features)
		var invalid *anomaly.Error
		if !errors.As(err, &invalid) {
			t.Fatalf("%s: expected a validation error, got %v", name, err)
		}
	}
	if err := anomaly.ValidateFeatureList(nil); err == nil {
		t.Fatal("empty feature list accepted")
	}
	tooMany := make([]anomaly.Feature, anomaly.MaxFeatures+1)
	for i := range tooMany {
		tooMany[i] = anomaly.Feature{Name: fmt.Sprintf("f%d", i), Kind: "numeric", Expression: payload("x")}
	}
	if err := anomaly.ValidateFeatureList(tooMany); err == nil {
		t.Fatal("too many features accepted")
	}
}

func TestEncodeValue(t *testing.T) {
	f := sampleFeatures()
	cases := []struct {
		feature anomaly.Feature
		in      any
		want    float64
		missing bool
		err     bool
	}{
		{f[0], 12.5, 12.5, false, false},
		{f[0], int64(7), 7, false, false},
		{f[0], nil, 0, true, false},
		{f[0], math.NaN(), 0, true, false},
		{f[0], "12", 0, false, true},
		{f[1], true, 1, false, false},
		{f[1], false, 0, false, false},
		{f[1], 1.0, 0, false, true},
		{f[2], "USD", 1, false, false},
		{f[2], "EUR", 2, false, false},
		{f[2], nil, 0, true, false},
	}
	for i, tc := range cases {
		got, missing, err := anomaly.EncodeValue(tc.feature, tc.in)
		if (err != nil) != tc.err || got != tc.want || missing != tc.missing {
			t.Fatalf("case %d: got %v missing=%v err=%v", i, got, missing, err)
		}
	}
}

// A two-tree forest small enough to score by hand.
const handArtifact = `{
 "format":"tree_ensemble","format_version":1,
 "model":{"family":"isolation_forest","objective":"isolation_path_length"},
 "feature_set":{"version_id":"7b0a3f5e-1c2d-4e5f-8a9b-0c1d2e3f4a5b","hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000",
   "inputs":[{"name":"a","impute":0.25,"allow_missing":true},{"name":"b","impute":0,"allow_missing":false}]},
 "isolation_forest":{"sample_size":4,"average_path_length_normalizer":1.8516559071392854},
 "trees":[
  {"feature":[0,-1,1,-1,-1],"threshold":[0.5,0,2,0,0],"left":[1,-1,3,-1,-1],"right":[2,-1,4,-1,-1],"leaf_value":[0,0,0,1,0],"samples":[0,1,0,2,1]},
  {"feature":[1,-1,-1],"threshold":[1,0,0],"left":[1,-1,-1],"right":[2,-1,-1],"leaf_value":[0,1.2073923575896231,0],"samples":[0,3,1]}
 ],
 "missing":{"max_missing_inputs":1},
 "calibration":{"method":"piecewise_linear","points":[[0,0],[0.5,50],[1,100]]},
 "parity":{"tolerance":{"raw":1e-12,"score":1e-9},"vectors":[{"inputs":[0.2,5],"raw":0.6875,"score":68.75}]},
 "training":{"trained_at":"2026-12-01T00:00:00Z","trainer":"hand","trainer_version":"1","rows_used":4,"rows_excluded":0,"approximate":false}
}`

func handRaw(meanPath float64) float64 { return math.Pow(2, -meanPath/1.8516559071392854) }

func withParity(t *testing.T, raw string, vectors string) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal([]byte(vectors), &v); err != nil {
		t.Fatal(err)
	}
	doc["parity"].(map[string]any)["vectors"] = v
	out, _ := json.Marshal(doc)
	return out
}

func TestHandComputedIsolationForest(t *testing.T) {
	// x=(0.2,5): tree 1 left leaf at depth 1 (samples 1, c=0) -> 1; tree 2
	// right leaf at depth 1 -> 1; mean 1. x=(0.9,1.5): tree 1 right, then
	// b<=2 left leaf at depth 2 with samples 2 (c=1) -> 3; tree 2 right -> 1;
	// mean 2. Missing a imputes 0.25 -> tree 1 left -> 1; b=0.5 -> tree 2
	// left leaf depth 1 + c(3) = 2.2073923575896231.
	r1, r2 := handRaw(1), handRaw(2)
	r3 := handRaw((1 + 2.2073923575896231) / 2)
	cal := func(r float64) float64 {
		if r <= 0.5 {
			return 100 * r
		}
		return 50 + (r-0.5)*100
	}
	raw := withParity(t, handArtifact, `[`+
		`{"inputs":[0.2,5],"raw":`+jsonNum(r1)+`,"score":`+jsonNum(cal(r1))+`},`+
		`{"inputs":[0.9,1.5],"raw":`+jsonNum(r2)+`,"score":`+jsonNum(cal(r2))+`},`+
		`{"inputs":[null,0.5],"raw":`+jsonNum(r3)+`,"score":`+jsonNum(cal(r3))+`}]`)
	_, m, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits())
	if err != nil {
		t.Fatalf("hand artifact refused: %v", err)
	}
	s := m.NewScratch()
	res, err := m.Score([]float64{0.9, 1.5}, []bool{false, false}, s, true)
	if err != nil || math.Abs(res.MeanPathLength-2) > 1e-12 || math.Abs(res.Raw-r2) > 1e-15 {
		t.Fatalf("score = %+v, %v", res, err)
	}
	// Path-shortening gains c(n_parent) - 1 - c(n_child), subtree counts from
	// the leaves. Tree 1 (root 4 samples): a=0.9 goes right to 3 samples,
	// then b=1.5 goes left to 2 samples. Tree 2 (root 4): b goes right to 1.
	c := anomaly.AveragePathLength
	wantA := (c(4) - 1 - c(3)) / 2
	wantB := ((c(3) - 1 - c(2)) + (c(4) - 1 - c(1))) / 2
	if math.Abs(m.Attribution(s, 0)-wantA) > 1e-12 || math.Abs(m.Attribution(s, 1)-wantB) > 1e-12 {
		t.Fatalf("attribution = %v, %v; want %v, %v", m.Attribution(s, 0), m.Attribution(s, 1), wantA, wantB)
	}
	// The attributions decompose c(psi) - E[h(x)] exactly.
	if sum := m.Attribution(s, 0) + m.Attribution(s, 1); math.Abs(sum-(c(4)-res.MeanPathLength)) > 1e-12 {
		t.Fatalf("attribution sum %v, want c(psi) - E[h] = %v", sum, c(4)-res.MeanPathLength)
	}
	// Only b shortened the paths on balance (a sent the point to the larger
	// side), so b has the whole positive share.
	top := m.TopContributions(s, []bool{false, false}, 5)
	if len(top) != 1 || top[0].Input != "b" || top[0].Share != 1 || top[0].Value != 1.5 {
		t.Fatalf("contributions = %+v", top)
	}
	if _, err := m.Score([]float64{0, 0}, []bool{false, true}, s, false); err == nil {
		t.Fatal("missing input with allow_missing=false scored")
	} else {
		var policy *anomaly.MissingPolicyError
		if !errors.As(err, &policy) || policy.Reason != anomaly.NullReasonMissingNotTolerated {
			t.Fatalf("missing policy error = %v", err)
		}
	}
	if got := m.Calibrate(-1); got != 0 {
		t.Fatalf("calibration below range = %v", got)
	}
	if got := m.Calibrate(2); got != 100 {
		t.Fatalf("calibration above range = %v", got)
	}
}

func jsonNum(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestParityRefusal(t *testing.T) {
	raw := withParity(t, handArtifact, `[{"inputs":[0.2,5],"raw":0.7,"score":70}]`)
	_, _, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits())
	var failure *anomaly.ParityFailure
	if !errors.As(err, &failure) || failure.Vector != 0 {
		t.Fatalf("expected a parity failure, got %v", err)
	}
	// A vector the model would refuse to score is a parity failure too.
	raw = withParity(t, handArtifact, `[{"inputs":[0.2,null],"raw":0.5,"score":50}]`)
	if _, _, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits()); !errors.As(err, &failure) || failure.Reason == "" {
		t.Fatalf("expected a refused-vector parity failure, got %v", err)
	}
}

func TestArtifactValidationRejectsMalformedAndOversizedArtifacts(t *testing.T) {
	mutate := func(edit func(doc map[string]any)) []byte {
		var doc map[string]any
		_ = json.Unmarshal([]byte(handArtifact), &doc)
		edit(doc)
		out, _ := json.Marshal(doc)
		return out
	}
	tree := func(doc map[string]any) map[string]any { return doc["trees"].([]any)[0].(map[string]any) }
	cases := map[string][]byte{
		"unknown field":      mutate(func(d map[string]any) { d["extra"] = 1 }),
		"wrong format":       mutate(func(d map[string]any) { d["format_version"] = 2 }),
		"wrong family":       mutate(func(d map[string]any) { d["model"].(map[string]any)["family"] = "gbdt" }),
		"bad normalizer":     mutate(func(d map[string]any) { d["isolation_forest"].(map[string]any)["average_path_length_normalizer"] = 2.0 }),
		"bad leaf value":     mutate(func(d map[string]any) { tree(d)["leaf_value"].([]any)[3] = 0.5 }),
		"cycle":              mutate(func(d map[string]any) { tree(d)["left"].([]any)[2] = 2 }),
		"unreachable node":   mutate(func(d map[string]any) { tree(d)["right"].([]any)[0] = 1 }),
		"input out of range": mutate(func(d map[string]any) { tree(d)["feature"].([]any)[0] = 5 }),
		"length mismatch":    mutate(func(d map[string]any) { tree(d)["samples"] = []any{1} }),
		"calibration order": mutate(func(d map[string]any) {
			d["calibration"].(map[string]any)["points"] = []any{[]any{0.5, 0}, []any{0.2, 10}}
		}),
		"calibration range": mutate(func(d map[string]any) {
			d["calibration"].(map[string]any)["points"] = []any{[]any{0, 0}, []any{1, 101}}
		}),
		"loose tolerance": mutate(func(d map[string]any) {
			d["parity"].(map[string]any)["tolerance"] = map[string]any{"raw": 0.1, "score": 1}
		}),
		"no parity": mutate(func(d map[string]any) { d["parity"].(map[string]any)["vectors"] = []any{} }),
		"parity width": mutate(func(d map[string]any) {
			d["parity"].(map[string]any)["vectors"] = []any{map[string]any{"inputs": []any{1}, "raw": 0.5, "score": 50}}
		}),
		"too many missing":  mutate(func(d map[string]any) { d["missing"] = map[string]any{"max_missing_inputs": 3} }),
		"two documents":     append([]byte(handArtifact), []byte(` {}`)...),
		"not json":          []byte(`{`),
		"bad hash":          mutate(func(d map[string]any) { d["feature_set"].(map[string]any)["hash"] = "md5:1" }),
		"missing isolation": mutate(func(d map[string]any) { delete(d, "isolation_forest") }),
	}
	for name, raw := range cases {
		if _, err := anomaly.ParseArtifact(raw, anomaly.DefaultLimits()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	limits := anomaly.DefaultLimits()
	limits.MaxTrees = 1
	if _, err := anomaly.ParseArtifact([]byte(handArtifact), limits); err == nil {
		t.Error("tree limit not enforced")
	}
	limits = anomaly.DefaultLimits()
	limits.MaxDepth = 1
	if _, err := anomaly.ParseArtifact([]byte(handArtifact), limits); err == nil {
		t.Error("depth limit not enforced")
	}
	limits = anomaly.DefaultLimits()
	limits.MaxBytes = 100
	if _, err := anomaly.ParseArtifact([]byte(handArtifact), limits); err == nil {
		t.Error("size limit not enforced")
	}
}

func TestCheckInputsMatch(t *testing.T) {
	features, _ := anomaly.NormalizeFeatures(sampleFeatures())
	hash, _ := anomaly.ContentHash("transactions", features)
	inputs := anomaly.Inputs(features)
	rows := anomalytest.GaussianRows(300, len(inputs), 1)
	_, a := anomalytest.Build("v1", hash, inputs, rows, anomalytest.Options{Trees: 10, Seed: 3})
	if err := a.CheckInputsMatch("v1", hash, features); err != nil {
		t.Fatal(err)
	}
	if err := a.CheckInputsMatch("v2", hash, features); err == nil {
		t.Fatal("version mismatch accepted")
	}
	if err := a.CheckInputsMatch("v1", strings.Replace(hash, "a", "b", 1)+"", features); err == nil && strings.Contains(hash, "a") {
		t.Fatal("hash mismatch accepted")
	}
	changed := append([]anomaly.Feature(nil), features...)
	changed[2].NullPolicy.Impute = 3
	if err := a.CheckInputsMatch("v1", hash, changed); err == nil {
		t.Fatal("impute mismatch accepted")
	}
}

// The compiled scorer and the recursive reference implementation agree on a
// realistic forest, including missing inputs, and the builder's parity
// vectors load.
func TestCompiledScorerMatchesReference(t *testing.T) {
	const dim = 30
	inputs := make([]anomaly.Input, dim)
	allow := map[int]bool{}
	for i := range inputs {
		inputs[i] = anomaly.Input{Name: fmt.Sprintf("f%d", i), Feature: i}
		allow[i] = i%3 == 0
	}
	rows := anomalytest.GaussianRows(2000, dim, 42)
	raw, a := anomalytest.Build("v", "sha256:"+strings.Repeat("ab", 32), inputs, rows, anomalytest.Options{Trees: 150, SampleSize: 256, Seed: 7, MaxMissingInputs: 3, AllowMissing: allow})
	_, m, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	s := m.NewScratch()
	missing := make([]bool, dim)
	for i, row := range rows[:200] {
		for j := range missing {
			missing[j] = i%4 == 0 && j%3 == 0 && j < 9
		}
		got, err := m.Score(row, missing, s, i%2 == 0)
		if err != nil {
			t.Fatal(err)
		}
		want := anomalytest.ReferenceRaw(a, row, missing)
		if math.Abs(got.Raw-want) > 1e-12 {
			t.Fatalf("row %d: compiled %v reference %v", i, got.Raw, want)
		}
	}
	// An outlier scores higher than a typical point.
	outlier := make([]float64, dim)
	for j := range outlier {
		outlier[j] = 8
	}
	o, _ := m.Score(outlier, make([]bool, dim), s, false)
	typical, _ := m.Score(make([]float64, dim), make([]bool, dim), s, false)
	if !(o.Raw > typical.Raw && o.Score >= typical.Score) {
		t.Fatalf("outlier %+v not above typical %+v", o, typical)
	}
}

// The committed fixture (testdata) is a valid artifact the engine loads.
func TestCommittedFixtureLoads(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "isolation_forest_fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, m, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits())
	if err != nil {
		t.Fatalf("fixture refused: %v", err)
	}
	if m.NumTrees() != len(a.Trees) || m.NumInputs() != 3 {
		t.Fatalf("fixture shape: %d trees, %d inputs", m.NumTrees(), m.NumInputs())
	}
}

// The JSON Schema is valid JSON, and every property it requires at the top
// level and in each object the fixture uses is present in the fixture.
func TestSchemaRequiredPropertiesPresentInFixture(t *testing.T) {
	schemaRaw, err := os.ReadFile(filepath.Join("schema", "tree_ensemble_v1.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "isolation_forest_fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	checkRequired(t, "$", schema, doc)
}

func checkRequired(t *testing.T, path string, schema map[string]any, doc any) {
	t.Helper()
	obj, ok := doc.(map[string]any)
	if !ok {
		if arr, isArr := doc.([]any); isArr {
			if items, ok := schema["items"].(map[string]any); ok {
				for _, item := range arr {
					checkRequired(t, path+"[]", items, item)
				}
			}
		}
		return
	}
	props, _ := schema["properties"].(map[string]any)
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if _, present := obj[r.(string)]; !present {
				t.Errorf("%s: required property %q missing", path, r)
			}
		}
	}
	if schema["additionalProperties"] == false {
		for k := range obj {
			if _, declared := props[k]; !declared {
				t.Errorf("%s: property %q not declared in the schema", path, k)
			}
		}
	}
	for k, v := range obj {
		if sub, ok := props[k].(map[string]any); ok {
			checkRequired(t, path+"."+k, sub, v)
		}
	}
}
