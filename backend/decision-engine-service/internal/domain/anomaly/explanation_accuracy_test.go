package anomaly_test

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
)

// Attribution accuracy on synthetic data with planted anomalies.
//
// For each scenario a forest is grown (anomalytest.Build, fixed seeds) on
// normal rows; then fresh normal rows get exactly one input moved to an
// anomalous value and each attribution method ranks the inputs. A method
// succeeds on a row when the planted input is its strict top-1 (a tie for
// first place counts as a miss). The rates are logged (go test -v -run
// TestExplanationAttributionAccuracy) and the chosen method's rates are
// asserted with a margin below the observed values.
//
// Methods:
//   - path_shortening (the engine, Model.Attribution): per split
//     c(n_parent) - 1 - c(n_child), an exact decomposition of c(psi) - E[h].
//   - legacy_inverse_depth (the engine's previous top_features): every split
//     on a tree's path credits its input 1/(h*d).
//   - diffi_local: DIFFI-style local importance, the inverse path length
//     1/h of each tree summed per split occurrence and divided by the
//     number of occurrences.
//   - marginal_rarity: no forest; the input whose value is rarest against
//     its own training distribution summary (two-sided tail from the stored
//     quantiles, exact share for inputs with stored frequencies).
//   - combined_product: positive path-shortening attribution times
//     -log(marginal tail).
//   - engine_explanation: the order of Explainer.Explain (combined_product
//     with the engine's tail floor), i.e. what decisions show.

type plantScenario struct {
	name    string
	inputs  int
	normal  func(rng *rand.Rand) []float64
	plant   func(rng *rand.Rand, row []float64, j int)
	planted []int // inputs that get planted (round robin)
	// pair, when set, is a second input that also counts in the "pair" rate.
	pair map[int]int
}

func accuracyScenarios() []plantScenario {
	sign := func(rng *rand.Rand) float64 {
		if rng.Intn(2) == 0 {
			return -1
		}
		return 1
	}
	uniform := func(rng *rand.Rand, lo, hi float64) float64 { return lo + rng.Float64()*(hi-lo) }
	hourWeights := make([]float64, 24)
	for h := range hourWeights {
		switch {
		case h < 6:
			hourWeights[h] = 0.002
		case h < 8 || h > 20:
			hourWeights[h] = 0.02
		default:
			hourWeights[h] = 1
		}
	}
	pick := func(rng *rand.Rand, w []float64) float64 {
		total := 0.0
		for _, v := range w {
			total += v
		}
		u := rng.Float64() * total
		for i, v := range w {
			if u < v {
				return float64(i)
			}
			u -= v
		}
		return float64(len(w) - 1)
	}
	poisson := func(rng *rand.Rand, lambda float64) float64 {
		l, k, p := math.Exp(-lambda), 0.0, 1.0
		for {
			p *= rng.Float64()
			if p <= l {
				return k
			}
			k++
		}
	}
	return []plantScenario{
		{
			name: "independent_gaussian", inputs: 8,
			normal: func(rng *rand.Rand) []float64 {
				r := make([]float64, 8)
				for i := range r {
					r[i] = rng.NormFloat64()
				}
				return r
			},
			plant:   func(rng *rand.Rand, row []float64, j int) { row[j] = sign(rng) * uniform(rng, 4, 6) },
			planted: []int{0, 1, 2, 3, 4, 5, 6, 7},
		},
		{
			// amount (lognormal), count per hour (Poisson), hour of day
			// (numeric, few values), a common boolean, a categorical
			// channel, a z-score-like Gaussian, a uniform percentile and a
			// rare boolean.
			name: "mixed_kinds", inputs: 8,
			normal: func(rng *rand.Rand) []float64 {
				return []float64{
					math.Exp(4 + rng.NormFloat64()),
					poisson(rng, 2),
					pick(rng, hourWeights),
					map[bool]float64{true: 1, false: 0}[rng.Float64() < 0.3],
					pick(rng, []float64{0.6, 0.3, 0.09, 0.01}),
					rng.NormFloat64(),
					uniform(rng, 0, 100),
					map[bool]float64{true: 1, false: 0}[rng.Float64() < 0.002],
				}
			},
			plant: func(rng *rand.Rand, row []float64, j int) {
				switch j {
				case 0:
					row[0] = math.Exp(4) * uniform(rng, 30, 60)
				case 1:
					row[1] = float64(15 + rng.Intn(11))
				case 2:
					row[2] = float64(2 + rng.Intn(3))
				case 4:
					row[4] = 4 // a category never seen ("other")
				case 5:
					row[5] = sign(rng) * uniform(rng, 4, 6)
				case 7:
					row[7] = 1
				}
			},
			planted: []int{0, 1, 2, 4, 5, 7},
		},
		{
			// x1 follows x0 closely; the anomaly breaks the relation while
			// both values stay marginally ordinary (about 2 sd).
			name: "correlated_pair", inputs: 6,
			normal: func(rng *rand.Rand) []float64 {
				r := make([]float64, 6)
				for i := range r {
					r[i] = rng.NormFloat64()
				}
				r[1] = r[0] + 0.15*rng.NormFloat64()
				return r
			},
			plant: func(rng *rand.Rand, row []float64, j int) {
				row[0] = sign(rng) * uniform(rng, 1.5, 2.5)
				row[1] = -row[0]
			},
			planted: []int{1},
			pair:    map[int]int{1: 0},
		},
	}
}

type attributionMethod struct {
	name  string
	score func(a anomaly.Artifact, m *anomaly.Model, s *anomaly.Scratch, x []float64) []float64
}

func attributionMethods() []attributionMethod {
	engine := func(a anomaly.Artifact, m *anomaly.Model, s *anomaly.Scratch, x []float64) []float64 {
		if _, err := m.Score(x, make([]bool, len(x)), s, true); err != nil {
			panic(err)
		}
		out := make([]float64, len(x))
		for i := range out {
			out[i] = m.Attribution(s, i)
		}
		return out
	}
	explained := func(a anomaly.Artifact, m *anomaly.Model, s *anomaly.Scratch, x []float64) []float64 {
		features := make([]anomaly.Feature, len(x))
		for i := range features {
			features[i] = anomaly.Feature{Name: a.FeatureSet.Inputs[i].Name, Kind: anomaly.FeatureKindNumeric}
		}
		missing := make([]bool, len(x))
		if _, err := m.Score(x, missing, s, true); err != nil {
			panic(err)
		}
		out := make([]float64, len(x))
		for _, f := range anomaly.NewExplainer(a, m, features).Explain(s, missing).Features {
			out[strings.TrimPrefix(f.Feature, "x")[0]-'0'] = f.Weight
		}
		return out
	}
	return []attributionMethod{
		{"engine_explanation", explained},
		{"path_shortening", engine},
		{"legacy_inverse_depth", func(a anomaly.Artifact, _ *anomaly.Model, _ *anomaly.Scratch, x []float64) []float64 {
			out := make([]float64, len(x))
			for _, t := range a.Trees {
				path, leaf := treePath(t, x)
				if len(path) == 0 {
					continue
				}
				h := float64(len(path)) + anomaly.AveragePathLength(t.Samples[leaf])
				for _, node := range path {
					out[t.Feature[node]] += 1 / (h * float64(len(path)))
				}
			}
			return out
		}},
		{"diffi_local", func(a anomaly.Artifact, _ *anomaly.Model, _ *anomaly.Scratch, x []float64) []float64 {
			sum, count := make([]float64, len(x)), make([]float64, len(x))
			for _, t := range a.Trees {
				path, leaf := treePath(t, x)
				h := float64(len(path)) + anomaly.AveragePathLength(t.Samples[leaf])
				for _, node := range path {
					sum[t.Feature[node]] += 1 / h
					count[t.Feature[node]]++
				}
			}
			for i := range sum {
				if count[i] > 0 {
					sum[i] /= count[i]
				}
			}
			return sum
		}},
		{"marginal_rarity", func(a anomaly.Artifact, _ *anomaly.Model, _ *anomaly.Scratch, x []float64) []float64 {
			out := make([]float64, len(x))
			for i := range x {
				out[i] = -math.Log(math.Max(marginalTail(a.Explanation.Inputs[i], x[i]), 1e-9))
			}
			return out
		}},
		{"combined_product", func(a anomaly.Artifact, m *anomaly.Model, s *anomaly.Scratch, x []float64) []float64 {
			out := engine(a, m, s, x)
			for i := range out {
				out[i] = math.Max(out[i], 0) * -math.Log(math.Max(marginalTail(a.Explanation.Inputs[i], x[i]), 1e-9))
			}
			return out
		}},
	}
}

// treePath returns the internal nodes on x's path and the leaf reached.
func treePath(t anomaly.ArtifactTree, x []float64) ([]int, int) {
	var path []int
	node := 0
	for t.Feature[node] >= 0 {
		path = append(path, node)
		if x[t.Feature[node]] <= t.Threshold[node] {
			node = t.Left[node]
		} else {
			node = t.Right[node]
		}
	}
	return path, node
}

// marginalTail is the two-sided tail probability of v under one input's
// stored summary: the exact share for inputs with frequencies, otherwise
// 2*min(F, 1-F) with F interpolated from the quantiles (0 outside the range).
func marginalTail(d anomaly.ArtifactInputDistribution, v float64) float64 {
	if len(d.Frequencies) > 0 {
		for _, f := range d.Frequencies {
			if f[0] == v {
				return f[1]
			}
		}
		return 0
	}
	q := d.Quantiles
	if v < q[0][1] || v > q[len(q)-1][1] {
		return 0
	}
	f := 1.0
	for k := 1; k < len(q); k++ {
		if v <= q[k][1] {
			f = q[k-1][0]
			if q[k][1] > q[k-1][1] {
				f += (q[k][0] - q[k-1][0]) * (v - q[k-1][1]) / (q[k][1] - q[k-1][1])
			}
			break
		}
	}
	return 2 * math.Min(f, 1-f)
}

// strictTop returns the index of the strict maximum, or -1 on a tie.
func strictTop(v []float64) int {
	best, tie := 0, false
	for i := 1; i < len(v); i++ {
		switch {
		case v[i] > v[best]:
			best, tie = i, false
		case v[i] == v[best]:
			tie = true
		}
	}
	if tie {
		return -1
	}
	return best
}

type accuracyResult struct {
	top1, pair, top3 float64
}

func runAccuracy(t testing.TB, sc plantScenario, planted int) map[string]accuracyResult {
	return runAccuracyWith(t, sc, planted, attributionMethods())
}

func runAccuracyWith(t testing.TB, sc plantScenario, planted int, methods []attributionMethod) map[string]accuracyResult {
	inputs := make([]anomaly.Input, sc.inputs)
	for i := range inputs {
		inputs[i] = anomaly.Input{Name: fmt.Sprintf("x%d", i), Feature: i}
	}
	rng := rand.New(rand.NewSource(20261208))
	rows := make([][]float64, 4096)
	for i := range rows {
		rows[i] = sc.normal(rng)
	}
	_, a := anomalytest.Build("v", "sha256:"+strings.Repeat("ab", 32), inputs, rows,
		anomalytest.Options{Trees: 100, SampleSize: 256, Seed: 7, ParityVectors: 4, Explanation: true})
	m, err := anomaly.Compile(a)
	if err != nil {
		t.Fatal(err)
	}
	s := m.NewScratch()
	hits := map[string]*[3]int{}
	for _, mt := range methods {
		hits[mt.name] = &[3]int{}
	}
	for k := 0; k < planted; k++ {
		j := sc.planted[k%len(sc.planted)]
		x := sc.normal(rng)
		sc.plant(rng, x, j)
		for _, mt := range methods {
			v := mt.score(a, m, s, x)
			top := strictTop(v)
			h := hits[mt.name]
			if top == j {
				h[0]++
			}
			if other, ok := sc.pair[j]; top == j || (ok && top == other) {
				h[1]++
			}
			if inTop3(v, j) {
				h[2]++
			}
		}
	}
	out := map[string]accuracyResult{}
	for name, h := range hits {
		out[name] = accuracyResult{float64(h[0]) / float64(planted), float64(h[1]) / float64(planted), float64(h[2]) / float64(planted)}
	}
	return out
}

func inTop3(v []float64, j int) bool {
	above := 0
	for i := range v {
		if i != j && v[i] >= v[j] {
			above++
		}
	}
	return above < 3
}

func TestExplanationAttributionAccuracy(t *testing.T) {
	const planted = 600
	// Floors for the order decisions show (engine_explanation), a margin
	// below the observed rates: independent_gaussian top1 0.998,
	// mixed_kinds top1 0.980, correlated_pair top1-or-pair 0.805 (see the
	// README section "Explanations").
	floors := map[string]accuracyResult{
		"independent_gaussian": {top1: 0.97},
		"mixed_kinds":          {top1: 0.95},
		"correlated_pair":      {pair: 0.75},
	}
	for _, sc := range accuracyScenarios() {
		res := runAccuracy(t, sc, planted)
		for _, mt := range attributionMethods() {
			r := res[mt.name]
			t.Logf("%-21s %-21s top1 %.3f  top1-or-pair %.3f  top3 %.3f", sc.name, mt.name, r.top1, r.pair, r.top3)
		}
		got, floor := res["engine_explanation"], floors[sc.name]
		if got.top1 < floor.top1 || got.pair < floor.pair {
			t.Errorf("%s: engine_explanation top1 %.3f / pair %.3f below floor %.3f / %.3f", sc.name, got.top1, got.pair, floor.top1, floor.pair)
		}
	}
}

// The engine's compiled attribution equals an independent recursive
// computation over the artifact (subtree counts from the leaves).
func TestPathShorteningMatchesReference(t *testing.T) {
	inputs := []anomaly.Input{{Name: "a"}, {Name: "b", Feature: 1}, {Name: "c", Feature: 2}}
	rows := anomalytest.GaussianRows(512, 3, 3)
	_, a := anomalytest.Build("v", "sha256:"+strings.Repeat("ab", 32), inputs, rows, anomalytest.Options{Trees: 25, SampleSize: 64, Seed: 2, ParityVectors: 2})
	m, err := anomaly.Compile(a)
	if err != nil {
		t.Fatal(err)
	}
	s := m.NewScratch()
	var count func(t anomaly.ArtifactTree, n int) int
	count = func(t anomaly.ArtifactTree, n int) int {
		if t.Feature[n] < 0 {
			return t.Samples[n]
		}
		return count(t, t.Left[n]) + count(t, t.Right[n])
	}
	c := anomaly.AveragePathLength
	for _, x := range anomalytest.GaussianRows(50, 3, 4) {
		res, err := m.Score(x, make([]bool, 3), s, true)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]float64, 3)
		for _, tree := range a.Trees {
			node := 0
			for tree.Feature[node] >= 0 {
				next := tree.Right[node]
				if x[tree.Feature[node]] <= tree.Threshold[node] {
					next = tree.Left[node]
				}
				want[tree.Feature[node]] += c(count(tree, node)) - 1 - c(count(tree, next))
				node = next
			}
		}
		sum := 0.0
		for i := range want {
			want[i] /= float64(len(a.Trees))
			sum += m.Attribution(s, i)
			if math.Abs(m.Attribution(s, i)-want[i]) > 1e-9 {
				t.Fatalf("input %d attribution %v, want %v", i, m.Attribution(s, i), want[i])
			}
		}
		if math.Abs(sum-(c(a.Isolation.SampleSize)-res.MeanPathLength)) > 1e-9 {
			t.Fatalf("attributions sum to %v, want c(psi) - E[h] = %v", sum, c(a.Isolation.SampleSize)-res.MeanPathLength)
		}
	}
}
