// Package anomalytest builds valid tree ensemble v1 isolation-forest
// artifacts for tests and benchmarks, without Python. Trees are grown with a
// seeded generator exactly as Isolation Forest grows them (random input,
// uniform random threshold between the sample's min and max, until one sample
// is left, all samples are equal, or the height limit ceil(log2(psi)) is
// reached). Parity vectors are computed with an independent recursive
// reference implementation, not with the engine's compiled scorer, so a
// parity check against them is a real comparison of two implementations.
package anomalytest

import (
	"encoding/json"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

// Options controls the forest.
type Options struct {
	Trees      int
	SampleSize int
	// MaxDepth limits tree height; 0 means ceil(log2(SampleSize)) as in the
	// original algorithm.
	MaxDepth         int
	Seed             int64
	ParityVectors    int
	CalibrationSteps int
	MaxMissingInputs int
	// AllowMissing marks inputs (by index) that may be missing at scoring.
	AllowMissing map[int]bool
	// Explanation adds the optional distribution section (Distributions over
	// rows) used to phrase explanations.
	Explanation bool
}

// Build grows an isolation forest on rows (each row one value per input) and
// returns the artifact JSON bytes. inputs must be the feature set's expanded
// inputs (anomaly.Inputs), versionID and hash identify the version.
func Build(versionID, hash string, inputs []anomaly.Input, rows [][]float64, opt Options) ([]byte, anomaly.Artifact) {
	if opt.Trees <= 0 {
		opt.Trees = 100
	}
	if opt.SampleSize <= 1 || opt.SampleSize > len(rows) {
		opt.SampleSize = min(256, len(rows))
	}
	if opt.MaxDepth <= 0 {
		opt.MaxDepth = int(math.Ceil(math.Log2(float64(opt.SampleSize))))
	}
	if opt.ParityVectors <= 0 {
		opt.ParityVectors = 32
	}
	if opt.CalibrationSteps <= 0 {
		opt.CalibrationSteps = 20
	}
	rng := rand.New(rand.NewSource(opt.Seed))
	a := anomaly.Artifact{
		Format:        anomaly.ArtifactFormat,
		FormatVersion: anomaly.ArtifactFormatVersion,
		Model:         anomaly.ArtifactModel{Family: anomaly.FamilyIsolationForest, Objective: anomaly.ObjectiveIsolationLength},
		Isolation: &anomaly.IsolationParameters{
			SampleSize:                  opt.SampleSize,
			AveragePathLengthNormalizer: anomaly.AveragePathLength(opt.SampleSize),
		},
		Missing: anomaly.ArtifactMissing{MaxMissingInputs: opt.MaxMissingInputs},
	}
	a.FeatureSet.VersionID, a.FeatureSet.Hash = versionID, hash
	for i, in := range inputs {
		a.FeatureSet.Inputs = append(a.FeatureSet.Inputs, anomaly.ArtifactInput{Name: in.Name, Impute: in.Impute, AllowMissing: opt.AllowMissing[i] && !in.Indicator})
	}
	for t := 0; t < opt.Trees; t++ {
		perm := rng.Perm(len(rows))[:opt.SampleSize]
		sample := make([][]float64, len(perm))
		for i, p := range perm {
			sample[i] = rows[p]
		}
		var tree anomaly.ArtifactTree
		grow(&tree, sample, 0, opt.MaxDepth, len(inputs), rng)
		a.Trees = append(a.Trees, tree)
	}
	// Calibration: score = percentile rank of raw among the training rows.
	raws := make([]float64, len(rows))
	for i, r := range rows {
		raws[i] = ReferenceRaw(a, r, nil)
	}
	sort.Float64s(raws)
	var points [][2]float64
	for step := 0; step <= opt.CalibrationSteps; step++ {
		q := float64(step) / float64(opt.CalibrationSteps)
		raw := raws[int(math.Round(q*float64(len(raws)-1)))]
		score := 100 * q
		if n := len(points); n > 0 {
			if raw <= points[n-1][0] {
				points[n-1][1] = score
				continue
			}
		}
		points = append(points, [2]float64{raw, score})
	}
	if len(points) == 1 {
		points = append(points, [2]float64{math.Min(1, points[0][0]+1e-9), 100})
	}
	if points[0][0] > 0 {
		points = append([][2]float64{{0, 0}}, points...)
	}
	a.Calibration = anomaly.ArtifactCalibration{Method: anomaly.CalibrationPiecewise, Points: points}
	a.Parity.Tolerance = anomaly.ParityTolerance{Raw: 1e-12, Score: 1e-9}
	for i := 0; i < opt.ParityVectors; i++ {
		row := rows[rng.Intn(len(rows))]
		in := make([]*float64, len(row))
		var missing []bool
		for j := range row {
			v := row[j]
			if i%5 == 4 && a.FeatureSet.Inputs[j].AllowMissing && j%2 == 0 && countMissing(missing) < opt.MaxMissingInputs {
				if missing == nil {
					missing = make([]bool, len(row))
				}
				missing[j] = true
				continue
			}
			in[j] = &v
		}
		raw := ReferenceRaw(a, row, missing)
		a.Parity.Vectors = append(a.Parity.Vectors, anomaly.ParityVector{Inputs: in, Raw: raw, Score: ReferenceCalibrate(points, raw)})
	}
	if opt.Explanation {
		a.Explanation = Distributions(a.FeatureSet.Inputs, rows, nil)
	}
	seed := opt.Seed
	a.Training = anomaly.ArtifactTrainingBlock{
		TrainedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Trainer: "anomalytest", TrainerVersion: "1",
		RowsUsed: int64(len(rows)), RandomSeed: &seed,
		Parameters: map[string]any{"n_estimators": opt.Trees, "max_samples": opt.SampleSize},
	}
	raw, err := json.Marshal(a)
	if err != nil {
		panic(err)
	}
	return raw, a
}

func countMissing(m []bool) int {
	n := 0
	for _, v := range m {
		if v {
			n++
		}
	}
	return n
}

// grow appends the subtree for sample at the next node id and returns its id.
func grow(tree *anomaly.ArtifactTree, sample [][]float64, depth, maxDepth, nInputs int, rng *rand.Rand) int {
	id := len(tree.Feature)
	tree.Feature = append(tree.Feature, -1)
	tree.Threshold = append(tree.Threshold, 0)
	tree.Left = append(tree.Left, -1)
	tree.Right = append(tree.Right, -1)
	tree.LeafValue = append(tree.LeafValue, anomaly.AveragePathLength(len(sample)))
	tree.Samples = append(tree.Samples, len(sample))
	if len(sample) <= 1 || depth >= maxDepth {
		return id
	}
	// Choose a random input with spread; give up (leaf) if all are constant.
	order := rng.Perm(nInputs)
	for _, f := range order {
		lo, hi := sample[0][f], sample[0][f]
		for _, r := range sample[1:] {
			lo, hi = math.Min(lo, r[f]), math.Max(hi, r[f])
		}
		if hi <= lo {
			continue
		}
		thr := lo + rng.Float64()*(hi-lo)
		if thr >= hi {
			thr = lo
		}
		var left, right [][]float64
		for _, r := range sample {
			if r[f] <= thr {
				left = append(left, r)
			} else {
				right = append(right, r)
			}
		}
		if len(left) == 0 || len(right) == 0 {
			continue
		}
		tree.Feature[id] = f
		tree.Threshold[id] = thr
		tree.LeafValue[id] = 0
		tree.Samples[id] = 0
		l := grow(tree, left, depth+1, maxDepth, nInputs, rng)
		r := grow(tree, right, depth+1, maxDepth, nInputs, rng)
		tree.Left[id], tree.Right[id] = l, r
		return id
	}
	return id
}

// ReferenceRaw is a straightforward recursive scorer over the artifact
// structure (no flattening, no shared buffers), used to produce expected
// parity outputs. missing (optional) marks inputs replaced by their impute.
func ReferenceRaw(a anomaly.Artifact, row []float64, missing []bool) float64 {
	x := make([]float64, len(row))
	copy(x, row)
	for i := range x {
		if missing != nil && missing[i] {
			x[i] = a.FeatureSet.Inputs[i].Impute
		}
	}
	var total float64
	for _, t := range a.Trees {
		total += pathLength(t, 0, x, 0)
	}
	mean := total / float64(len(a.Trees))
	return math.Pow(2, -mean/anomaly.AveragePathLength(a.Isolation.SampleSize))
}

func pathLength(t anomaly.ArtifactTree, node int, x []float64, depth int) float64 {
	if t.Feature[node] < 0 {
		return float64(depth) + anomaly.AveragePathLength(t.Samples[node])
	}
	if x[t.Feature[node]] <= t.Threshold[node] {
		return pathLength(t, t.Left[node], x, depth+1)
	}
	return pathLength(t, t.Right[node], x, depth+1)
}

// ReferenceCalibrate is the piecewise-linear calibration written directly.
func ReferenceCalibrate(points [][2]float64, raw float64) float64 {
	if raw <= points[0][0] {
		return points[0][1]
	}
	last := points[len(points)-1]
	if raw >= last[0] {
		return last[1]
	}
	for i := 1; i < len(points); i++ {
		if raw <= points[i][0] {
			x0, y0, x1, y1 := points[i-1][0], points[i-1][1], points[i][0], points[i][1]
			return y0 + (y1-y0)*(raw-x0)/(x1-x0)
		}
	}
	return last[1]
}

// GaussianRows returns n rows of dim independent standard normal values.
func GaussianRows(n, dim int, seed int64) [][]float64 {
	rng := rand.New(rand.NewSource(seed))
	rows := make([][]float64, n)
	for i := range rows {
		rows[i] = make([]float64, dim)
		for j := range rows[i] {
			rows[i][j] = rng.NormFloat64()
		}
	}
	return rows
}

// QuantileGrid is the probability grid of the distribution summaries, the
// same as the Python trainer's (anomaly_trainer/artifact.py).
var QuantileGrid = []float64{0, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.975, 0.99, 0.995, 0.999, 1}

// Distributions summarises each input over rows the way the trainer does:
// quantiles on QuantileGrid (linear interpolation between order
// statistics, numpy's default), and exact frequencies when an input has at
// most anomaly.MaxExplanationFrequencies distinct values. missing (optional,
// per row and input) excludes missing values from the summaries.
func Distributions(inputs []anomaly.ArtifactInput, rows [][]float64, missing [][]bool) *anomaly.ArtifactExplanation {
	out := &anomaly.ArtifactExplanation{Method: anomaly.ExplanationDistributionMethod}
	for j, in := range inputs {
		var present []float64
		for i, r := range rows {
			if missing != nil && missing[i][j] {
				continue
			}
			present = append(present, r[j])
		}
		d := anomaly.ArtifactInputDistribution{Name: in.Name, Rows: int64(len(present)), Quantiles: [][2]float64{}}
		if len(rows) > 0 {
			d.MissingShare = float64(len(rows)-len(present)) / float64(len(rows))
		}
		if len(present) > 0 {
			sort.Float64s(present)
			last := -1.0
			for k, p := range QuantileGrid {
				pos := p * float64(len(present)-1)
				lo := int(math.Floor(pos))
				hi := min(lo+1, len(present)-1)
				frac := pos - float64(lo)
				v := present[lo]
				if frac > 0 {
					v = present[lo] + (present[hi]-present[lo])*frac
					if math.IsInf(v, 0) || math.IsNaN(v) { // span overflows near the float range
						v = present[lo]*(1-frac) + present[hi]*frac
					}
				}
				if k > 0 && v < last {
					v = last
				}
				last = v
				d.Quantiles = append(d.Quantiles, [2]float64{p, v})
			}
			var freq [][2]float64
			for k := 0; k < len(present); {
				e := k
				for e < len(present) && present[e] == present[k] {
					e++
				}
				freq = append(freq, [2]float64{present[k], float64(e-k) / float64(len(present))})
				if len(freq) > anomaly.MaxExplanationFrequencies {
					freq = nil
					break
				}
				k = e
			}
			d.Frequencies = freq
		}
		out.Inputs = append(out.Inputs, d)
	}
	return out
}
