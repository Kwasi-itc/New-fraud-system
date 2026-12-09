package anomaly

import (
	"fmt"
	"math"
	"sort"
)

// Model is a compiled, immutable, concurrency-safe tree ensemble v1 isolation
// forest. Trees are flattened into shared arrays so scoring is a tight loop
// over contiguous memory with no per-call allocation beyond the caller's
// scratch buffer.
type Model struct {
	inputs     []ArtifactInput
	maxMissing int
	roots      []int32
	feature    []int32 // -1 for leaves
	threshold  []float64
	left       []int32
	right      []int32
	leafValue  []float64
	// gain[i] is the path-shortening credit of entering node i from its
	// parent: c(n_parent) - 1 - c(n_i), with n the training samples under
	// the node (derived from the leaf counts at compile time). 0 for roots.
	gain       []float64
	normalizer float64
	calibRaw   []float64
	calibScore []float64
	nodes      int
}

// Compile builds a Model from a validated artifact.
func Compile(a Artifact) (*Model, error) {
	total := 0
	for _, t := range a.Trees {
		total += len(t.Feature)
	}
	if total > math.MaxInt32 {
		return nil, fmt.Errorf("artifact too large to compile")
	}
	m := &Model{
		inputs:     append([]ArtifactInput(nil), a.FeatureSet.Inputs...),
		maxMissing: a.Missing.MaxMissingInputs,
		roots:      make([]int32, len(a.Trees)),
		feature:    make([]int32, 0, total),
		threshold:  make([]float64, 0, total),
		left:       make([]int32, 0, total),
		right:      make([]int32, 0, total),
		leafValue:  make([]float64, 0, total),
		gain:       make([]float64, 0, total),
		normalizer: a.Isolation.AveragePathLengthNormalizer,
		nodes:      total,
	}
	for t, tree := range a.Trees {
		base := int32(len(m.feature))
		m.roots[t] = base
		m.gain = appendPathGains(m.gain, tree)
		for i := range tree.Feature {
			m.feature = append(m.feature, int32(tree.Feature[i]))
			m.threshold = append(m.threshold, tree.Threshold[i])
			if tree.Feature[i] < 0 {
				m.left = append(m.left, -1)
				m.right = append(m.right, -1)
			} else {
				m.left = append(m.left, base+int32(tree.Left[i]))
				m.right = append(m.right, base+int32(tree.Right[i]))
			}
			m.leafValue = append(m.leafValue, tree.LeafValue[i])
		}
	}
	m.calibRaw = make([]float64, len(a.Calibration.Points))
	m.calibScore = make([]float64, len(a.Calibration.Points))
	for i, p := range a.Calibration.Points {
		m.calibRaw[i], m.calibScore[i] = p[0], p[1]
	}
	return m, nil
}

// NumInputs is the number of model inputs.
func (m *Model) NumInputs() int { return len(m.inputs) }

// NumTrees is the number of trees.
func (m *Model) NumTrees() int { return len(m.roots) }

// NumNodes is the total node count.
func (m *Model) NumNodes() int { return m.nodes }

// Inputs returns the declared inputs (do not modify).
func (m *Model) Inputs() []ArtifactInput { return m.inputs }

// Result is one score. Raw is the isolation forest anomaly score
// s = 2^(-E[h(x)] / c(psi)) in (0, 1]; higher is more anomalous. Score is the
// calibrated 0..100 value. MeanPathLength is E[h(x)].
type Result struct {
	Raw            float64
	Score          float64
	MeanPathLength float64
	MissingInputs  int
}

// Scratch is a reusable per-call buffer; one per goroutine (or take one from
// a sync.Pool). It holds the imputed input vector and the contribution
// accumulator.
type Scratch struct {
	x       []float64
	contrib []float64
}

// NewScratch allocates a scratch buffer for the model.
func (m *Model) NewScratch() *Scratch {
	return &Scratch{x: make([]float64, len(m.inputs)), contrib: make([]float64, len(m.inputs))}
}

// MissingPolicyError explains why a vector cannot be scored under the model's
// declared missing-value tolerance.
type MissingPolicyError struct {
	Reason string
	Input  string
	Count  int
}

func (e *MissingPolicyError) Error() string {
	if e.Input != "" {
		return fmt.Sprintf("%s: input %q", e.Reason, e.Input)
	}
	return fmt.Sprintf("%s: %d inputs missing", e.Reason, e.Count)
}

// Score scores one vector. values[i] is used when missing[i] is false; a
// missing input takes its declared impute value. When contributions is true,
// the scratch afterwards holds the path-shortening attribution read by
// Attribution, TopContributions and Explainer.Explain. It returns a *MissingPolicyError when the vector has more
// missing inputs than the model tolerates or a missing input the model never
// saw missing in training.
func (m *Model) Score(values []float64, missing []bool, s *Scratch, contributions bool) (Result, error) {
	if len(values) != len(m.inputs) || len(missing) != len(m.inputs) {
		return Result{}, fmt.Errorf("vector has %d values for %d inputs", len(values), len(m.inputs))
	}
	if s == nil || len(s.x) != len(m.inputs) {
		s = m.NewScratch()
	}
	nMissing := 0
	for i, in := range m.inputs {
		if missing[i] {
			if !in.AllowMissing {
				return Result{}, &MissingPolicyError{Reason: NullReasonMissingNotTolerated, Input: in.Name}
			}
			nMissing++
			s.x[i] = in.Impute
		} else {
			s.x[i] = values[i]
		}
	}
	if nMissing > m.maxMissing {
		return Result{}, &MissingPolicyError{Reason: NullReasonTooManyMissing, Count: nMissing}
	}
	if contributions {
		for i := range s.contrib {
			s.contrib[i] = 0
		}
	}
	x := s.x
	var sum float64
	for _, root := range m.roots {
		idx := root
		depth := 0
		if contributions {
			// Each step credits the split's input with the path-shortening
			// gain of the child taken (see TopContributions).
			for m.feature[idx] >= 0 {
				f := m.feature[idx]
				if x[f] <= m.threshold[idx] {
					idx = m.left[idx]
				} else {
					idx = m.right[idx]
				}
				s.contrib[f] += m.gain[idx]
				depth++
			}
			sum += float64(depth) + m.leafValue[idx]
			continue
		}
		for m.feature[idx] >= 0 {
			if x[m.feature[idx]] <= m.threshold[idx] {
				idx = m.left[idx]
			} else {
				idx = m.right[idx]
			}
			depth++
		}
		sum += float64(depth) + m.leafValue[idx]
	}
	mean := sum / float64(len(m.roots))
	raw := math.Exp2(-mean / m.normalizer)
	return Result{Raw: raw, Score: m.Calibrate(raw), MeanPathLength: mean, MissingInputs: nMissing}, nil
}

// Calibrate maps a raw score to 0..100 through the piecewise-linear table,
// clamped at both ends.
func (m *Model) Calibrate(raw float64) float64 {
	n := len(m.calibRaw)
	if raw <= m.calibRaw[0] {
		return m.calibScore[0]
	}
	if raw >= m.calibRaw[n-1] {
		return m.calibScore[n-1]
	}
	i := sort.SearchFloat64s(m.calibRaw, raw) // first index with calibRaw[i] >= raw, 1..n-1
	if m.calibRaw[i] == raw {
		return m.calibScore[i]
	}
	x0, x1 := m.calibRaw[i-1], m.calibRaw[i]
	y0, y1 := m.calibScore[i-1], m.calibScore[i]
	return y0 + (y1-y0)*(raw-x0)/(x1-x0)
}

// MaxTopContributions bounds the k of TopContributions.
const MaxTopContributions = 16

// Contribution is one input's share of the path-based attribution.
type Contribution struct {
	Input string  `json:"input"`
	Share float64 `json:"share"`
	Value float64 `json:"value"`
	// Imputed is true when the input was missing and the impute value was used.
	Imputed bool `json:"imputed,omitempty"`
}

// appendPathGains appends, for every node of tree in id order, the
// path-shortening gain of entering it from its parent (0 for the root). The
// sample count of an internal node is the sum of its leaves' counts; the
// artifact records counts on leaves only.
func appendPathGains(dst []float64, tree ArtifactTree) []float64 {
	n := len(tree.Feature)
	counts := make([]int, n)
	var count func(i int) int
	count = func(i int) int {
		if tree.Feature[i] < 0 {
			counts[i] = tree.Samples[i]
		} else {
			counts[i] = count(tree.Left[i]) + count(tree.Right[i])
		}
		return counts[i]
	}
	count(0) // validated: depth <= MaxDepth, every node reached once
	gains := make([]float64, n)
	for i := 0; i < n; i++ {
		if tree.Feature[i] < 0 {
			continue
		}
		parent := AveragePathLength(counts[i]) - 1
		gains[tree.Left[i]] = parent - AveragePathLength(counts[tree.Left[i]])
		gains[tree.Right[i]] = parent - AveragePathLength(counts[tree.Right[i]])
	}
	return append(dst, gains...)
}

// Attribution returns the path-shortening attribution of input i from the
// last Score call on s with contributions=true: the mean, over trees, of the
// gains its splits on the point's path contributed (see TopContributions).
func (m *Model) Attribution(s *Scratch, i int) float64 {
	return s.contrib[i] / float64(len(m.roots))
}

// TopContributions returns the k inputs with the largest positive
// path-shortening attribution of the last Score call on s (with
// contributions=true), as shares of the total positive attribution, largest
// first (ties by input order).
//
// Meaning: a point that reaches a node holding n training samples expects
// c(n) more steps before isolation (c is AveragePathLength). A split that
// sends it to a child holding n' samples changes that expectation from
// c(n) to 1 + c(n'), so the split shortened the expected path by
// gain = c(n) - 1 - c(n'): large when the point is cut off from most of the
// node's samples, negative when it stays with the majority. Along a path the
// gains telescope to c(psi) - h(x), so over the forest the per-input sums
// decompose exactly c(psi) - E[h(x)], the quantity the raw score
// 2^(-E[h(x)]/c(psi)) is monotone in. Each input is credited with the gains
// of the splits that tested it. This says which inputs shortened the
// isolation paths; it is an exact additive decomposition of the path-length
// shortening but not a Shapley value of the score and not a causal statement.
func (m *Model) TopContributions(s *Scratch, missing []bool, k int) []Contribution {
	var total float64
	for _, c := range s.contrib {
		if c > 0 {
			total += c
		}
	}
	if total <= 0 || k <= 0 {
		return nil
	}
	if k > len(s.contrib) {
		k = len(s.contrib)
	}
	if k > MaxTopContributions {
		k = MaxTopContributions
	}
	top := topPositive(s.contrib, k)
	out := make([]Contribution, len(top))
	for j, i := range top {
		out[j] = Contribution{Input: m.inputs[i].Name, Share: s.contrib[i] / total, Value: s.x[i], Imputed: missing != nil && missing[i]}
	}
	return out
}

// topPositive returns the indices of the at most k (<= MaxTopContributions)
// largest positive values, largest first, ties by index: insertion into a
// fixed list, O(n*k) with k small.
func topPositive(values []float64, k int) []int {
	var top [MaxTopContributions]int
	n := 0
	for i, c := range values {
		if c <= 0 {
			continue
		}
		pos := n
		for pos > 0 && values[top[pos-1]] < c {
			pos--
		}
		if pos >= k {
			continue
		}
		if n < k {
			n++
		}
		copy(top[pos+1:n], top[pos:n-1])
		top[pos] = i
	}
	return append([]int(nil), top[:n]...)
}

// ParityFailure describes the first parity vector the compiled model does not
// reproduce within tolerance.
type ParityFailure struct {
	Vector        int     `json:"vector"`
	ExpectedRaw   float64 `json:"expected_raw"`
	ActualRaw     float64 `json:"actual_raw"`
	ExpectedScore float64 `json:"expected_score"`
	ActualScore   float64 `json:"actual_score"`
	Reason        string  `json:"reason,omitempty"`
}

func (f *ParityFailure) Error() string {
	if f.Reason != "" {
		return fmt.Sprintf("parity vector %d: %s", f.Vector, f.Reason)
	}
	return fmt.Sprintf("parity vector %d: raw %.17g (want %.17g), score %.17g (want %.17g)", f.Vector, f.ActualRaw, f.ExpectedRaw, f.ActualScore, f.ExpectedScore)
}

// VerifyParity scores every parity vector of the artifact with the compiled
// model and returns a *ParityFailure for the first one outside tolerance. A
// vector the model refuses under its own missing-value policy is a failure
// too: the trainer embedded an input the engine would never score.
func VerifyParity(m *Model, p ArtifactParity) error {
	s := m.NewScratch()
	values := make([]float64, m.NumInputs())
	missing := make([]bool, m.NumInputs())
	for i, v := range p.Vectors {
		for j, x := range v.Inputs {
			if x == nil {
				missing[j], values[j] = true, 0
			} else {
				missing[j], values[j] = false, *x
			}
		}
		r, err := m.Score(values, missing, s, false)
		if err != nil {
			return &ParityFailure{Vector: i, ExpectedRaw: v.Raw, ExpectedScore: v.Score, Reason: err.Error()}
		}
		if math.Abs(r.Raw-v.Raw) > p.Tolerance.Raw || math.Abs(r.Score-v.Score) > p.Tolerance.Score {
			return &ParityFailure{Vector: i, ExpectedRaw: v.Raw, ActualRaw: r.Raw, ExpectedScore: v.Score, ActualScore: r.Score}
		}
	}
	return nil
}

// LoadArtifact parses, validates, compiles and parity-checks raw artifact
// bytes. Every engine process runs it before a model may score; any error
// means the model must not be used.
func LoadArtifact(raw []byte, limits Limits) (Artifact, *Model, error) {
	a, err := ParseArtifact(raw, limits)
	if err != nil {
		return Artifact{}, nil, err
	}
	m, err := Compile(a)
	if err != nil {
		return Artifact{}, nil, err
	}
	if err := VerifyParity(m, a.Parity); err != nil {
		return a, nil, err
	}
	return a, m, nil
}
