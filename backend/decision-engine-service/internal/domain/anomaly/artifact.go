package anomaly

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Tree ensemble v1 (schema/tree_ensemble_v1.schema.json). The engine
// understands the format, not individual models: any trainer that can write
// this JSON can ship a model without a code deploy.
const (
	ArtifactFormat        = "tree_ensemble"
	ArtifactFormatVersion = 1
	// ArtifactFormatTag is stored with each model row.
	ArtifactFormatTag = "tree_ensemble.v1"

	FamilyIsolationForest    = "isolation_forest"
	ObjectiveIsolationLength = "isolation_path_length"
	CalibrationPiecewise     = "piecewise_linear"
)

// Limits are validated before an artifact is compiled. They bound memory per
// loaded model and the scoring work per decision.
type Limits struct {
	MaxBytes         int
	MaxTrees         int
	MaxDepth         int
	MaxInputs        int
	MaxNodesPerTree  int
	MaxTotalNodes    int
	MaxParityVectors int
	MaxCalibration   int
	// Parity tolerances may not be looser than these.
	MaxRawTolerance   float64
	MaxScoreTolerance float64
}

// DefaultLimits fit isolation forests of up to 1000 trees of 256-sample
// subsamples (at most 511 nodes each, depth at most 255 by construction but
// limited here) comfortably.
func DefaultLimits() Limits {
	return Limits{
		MaxBytes:          16 << 20,
		MaxTrees:          1000,
		MaxDepth:          32,
		MaxInputs:         2 * MaxFeatures,
		MaxNodesPerTree:   8191,
		MaxTotalNodes:     1_000_000,
		MaxParityVectors:  1000,
		MaxCalibration:    1001,
		MaxRawTolerance:   1e-6,
		MaxScoreTolerance: 0.01,
	}
}

// Artifact is the decoded JSON document.
type Artifact struct {
	Format        string                `json:"format"`
	FormatVersion int                   `json:"format_version"`
	Model         ArtifactModel         `json:"model"`
	FeatureSet    ArtifactFeatureSet    `json:"feature_set"`
	Isolation     *IsolationParameters  `json:"isolation_forest"`
	Trees         []ArtifactTree        `json:"trees"`
	Missing       ArtifactMissing       `json:"missing"`
	Calibration   ArtifactCalibration   `json:"calibration"`
	Parity        ArtifactParity        `json:"parity"`
	Training      ArtifactTrainingBlock `json:"training"`
	// Explanation is the optional, additive section with per-input training
	// distribution summaries used to phrase per-decision explanations
	// (explanation.go). Artifacts without it keep scoring; their decisions
	// record that no explanation is available for the model version.
	Explanation *ArtifactExplanation `json:"explanation,omitempty"`
}

type ArtifactModel struct {
	Family    string `json:"family"`
	Objective string `json:"objective"`
}

// ArtifactFeatureSet binds the input order to one feature set version by its
// content hash.
type ArtifactFeatureSet struct {
	VersionID string          `json:"version_id"`
	Hash      string          `json:"hash"`
	Inputs    []ArtifactInput `json:"inputs"`
}

// ArtifactInput declares one model input in order. Impute must equal the
// feature's null policy (or 0 for a missing indicator). AllowMissing says
// whether the training data contained nulls for this input; a null for an
// input with AllowMissing=false makes the score null.
type ArtifactInput struct {
	Name         string  `json:"name"`
	Impute       float64 `json:"impute"`
	AllowMissing bool    `json:"allow_missing"`
}

// IsolationParameters: SampleSize is the per-tree subsample size psi; the
// normalizer is c(psi), the average path length of an unsuccessful binary
// search tree search over psi points.
type IsolationParameters struct {
	SampleSize                  int     `json:"sample_size"`
	AveragePathLengthNormalizer float64 `json:"average_path_length_normalizer"`
}

// ArtifactTree is one tree as parallel arrays indexed by node id; node 0 is
// the root. Internal nodes have Feature >= 0 and go Left when
// input[Feature] <= Threshold, else Right. Leaves have Feature = -1,
// Left = Right = -1, Samples = number of training samples in the leaf and
// LeafValue = c(Samples).
type ArtifactTree struct {
	Feature   []int     `json:"feature"`
	Threshold []float64 `json:"threshold"`
	Left      []int     `json:"left"`
	Right     []int     `json:"right"`
	LeafValue []float64 `json:"leaf_value"`
	Samples   []int     `json:"samples"`
}

type ArtifactMissing struct {
	MaxMissingInputs int `json:"max_missing_inputs"`
}

// ArtifactCalibration maps the raw anomaly score (0..1) to the 0..100 score
// returned by anomaly_score: piecewise linear through Points ([raw, score]),
// strictly increasing raw, non-decreasing score, clamped outside the range.
type ArtifactCalibration struct {
	Method string       `json:"method"`
	Points [][2]float64 `json:"points"`
}

type ArtifactParity struct {
	Tolerance ParityTolerance `json:"tolerance"`
	Vectors   []ParityVector  `json:"vectors"`
}

type ParityTolerance struct {
	Raw   float64 `json:"raw"`
	Score float64 `json:"score"`
}

// ParityVector: Inputs has one entry per input, null for missing.
type ParityVector struct {
	Inputs []*float64 `json:"inputs"`
	Raw    float64    `json:"raw"`
	Score  float64    `json:"score"`
}

// ArtifactTrainingBlock is descriptive metadata stored with the model.
type ArtifactTrainingBlock struct {
	TrainedAt         time.Time      `json:"trained_at"`
	Trainer           string         `json:"trainer"`
	TrainerVersion    string         `json:"trainer_version"`
	TrainingRequestID string         `json:"training_request_id,omitempty"`
	WindowStart       *time.Time     `json:"window_start,omitempty"`
	WindowEnd         *time.Time     `json:"window_end,omitempty"`
	RowsUsed          int64          `json:"rows_used"`
	RowsExcluded      int64          `json:"rows_excluded"`
	RandomSeed        *int64         `json:"random_seed,omitempty"`
	Approximate       bool           `json:"approximate"`
	Parameters        map[string]any `json:"parameters,omitempty"`
}

// Checksum returns "sha256:<hex>" of the exact artifact bytes.
func Checksum(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// AveragePathLength is c(n): the average path length of an unsuccessful
// search in a binary search tree built from n points, as used by Isolation
// Forest (Liu, Ting and Zhou 2008; scikit-learn's _average_path_length):
// c(n) = 0 for n <= 1, 1 for n = 2, and 2*(ln(n-1) + gamma) - 2*(n-1)/n
// otherwise, with gamma the Euler-Mascheroni constant.
func AveragePathLength(n int) float64 {
	switch {
	case n <= 1:
		return 0
	case n == 2:
		return 1
	default:
		nf := float64(n)
		return 2*(math.Log(nf-1)+eulerGamma) - 2*(nf-1)/nf
	}
}

const eulerGamma = 0.5772156649015329

// ParseArtifact decodes and fully validates raw artifact bytes against the
// limits and the expected inputs of the bound feature set. It does not run
// the parity vectors; Compile followed by VerifyParity does.
func ParseArtifact(raw []byte, limits Limits) (Artifact, error) {
	if len(raw) == 0 || len(raw) > limits.MaxBytes {
		return Artifact{}, Invalid("artifact must be 1 to %d bytes", limits.MaxBytes)
	}
	var a Artifact
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&a); err != nil {
		return Artifact{}, Invalid("artifact is not valid tree_ensemble v1 JSON: %v", err)
	}
	if decoder.More() {
		return Artifact{}, Invalid("artifact must contain exactly one JSON document")
	}
	if err := a.Validate(limits); err != nil {
		return Artifact{}, err
	}
	return a, nil
}

// Validate checks the structural rules of the format.
func (a Artifact) Validate(limits Limits) error {
	if a.Format != ArtifactFormat || a.FormatVersion != ArtifactFormatVersion {
		return Invalid("artifact format must be %q version %d", ArtifactFormat, ArtifactFormatVersion)
	}
	if a.Model.Family != FamilyIsolationForest || a.Model.Objective != ObjectiveIsolationLength {
		return Invalid("this engine scores model family %q with objective %q only", FamilyIsolationForest, ObjectiveIsolationLength)
	}
	if !strings.HasPrefix(a.FeatureSet.Hash, "sha256:") || len(a.FeatureSet.Hash) != len("sha256:")+64 {
		return Invalid("feature_set.hash must be a sha256 content hash")
	}
	if a.FeatureSet.VersionID == "" {
		return Invalid("feature_set.version_id is required")
	}
	nInputs := len(a.FeatureSet.Inputs)
	if nInputs == 0 || nInputs > limits.MaxInputs {
		return Invalid("artifact must declare 1 to %d inputs", limits.MaxInputs)
	}
	for i, in := range a.FeatureSet.Inputs {
		if in.Name == "" || math.IsNaN(in.Impute) || math.IsInf(in.Impute, 0) {
			return Invalid("input %d needs a name and a finite impute value", i)
		}
	}
	if a.Missing.MaxMissingInputs < 0 || a.Missing.MaxMissingInputs > nInputs {
		return Invalid("missing.max_missing_inputs must be between 0 and the number of inputs")
	}
	if a.Isolation == nil || a.Isolation.SampleSize < 2 {
		return Invalid("isolation_forest.sample_size must be at least 2")
	}
	want := AveragePathLength(a.Isolation.SampleSize)
	if math.Abs(a.Isolation.AveragePathLengthNormalizer-want) > 1e-9*math.Max(1, want) {
		return Invalid("isolation_forest.average_path_length_normalizer must be c(sample_size) = %.12g", want)
	}
	if len(a.Trees) == 0 || len(a.Trees) > limits.MaxTrees {
		return Invalid("artifact must contain 1 to %d trees", limits.MaxTrees)
	}
	total := 0
	for t, tree := range a.Trees {
		n, err := validateTree(t, tree, nInputs, a.Isolation.SampleSize, limits)
		if err != nil {
			return err
		}
		total += n
		if total > limits.MaxTotalNodes {
			return Invalid("artifact has more than %d nodes in total", limits.MaxTotalNodes)
		}
	}
	if err := validateCalibration(a.Calibration, limits); err != nil {
		return err
	}
	tol := a.Parity.Tolerance
	if !(tol.Raw >= 0 && tol.Raw <= limits.MaxRawTolerance) || !(tol.Score >= 0 && tol.Score <= limits.MaxScoreTolerance) {
		return Invalid("parity tolerance must be within raw <= %g and score <= %g", limits.MaxRawTolerance, limits.MaxScoreTolerance)
	}
	if len(a.Parity.Vectors) == 0 || len(a.Parity.Vectors) > limits.MaxParityVectors {
		return Invalid("artifact must carry 1 to %d parity vectors", limits.MaxParityVectors)
	}
	for i, v := range a.Parity.Vectors {
		if len(v.Inputs) != nInputs {
			return Invalid("parity vector %d has %d inputs, want %d", i, len(v.Inputs), nInputs)
		}
		for _, x := range v.Inputs {
			if x != nil && (math.IsNaN(*x) || math.IsInf(*x, 0)) {
				return Invalid("parity vector %d has a non-finite input", i)
			}
		}
		if !finite(v.Raw) || !finite(v.Score) {
			return Invalid("parity vector %d has a non-finite expected output", i)
		}
	}
	if a.Training.RowsUsed < 0 || a.Training.RowsExcluded < 0 {
		return Invalid("training row counts must not be negative")
	}
	if a.Explanation != nil {
		if err := a.Explanation.validate(a.FeatureSet.Inputs); err != nil {
			return err
		}
	}
	return nil
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// validateTree checks one tree: array lengths, index bounds, that node ids
// form a tree rooted at 0 (every node reached exactly once), depth, leaf
// values, and thresholds. It returns the node count.
func validateTree(t int, tree ArtifactTree, nInputs, sampleSize int, limits Limits) (int, error) {
	n := len(tree.Feature)
	if n == 0 || n > limits.MaxNodesPerTree {
		return 0, Invalid("tree %d must have 1 to %d nodes", t, limits.MaxNodesPerTree)
	}
	if len(tree.Threshold) != n || len(tree.Left) != n || len(tree.Right) != n || len(tree.LeafValue) != n || len(tree.Samples) != n {
		return 0, Invalid("tree %d: feature, threshold, left, right, leaf_value and samples must have equal lengths", t)
	}
	reached := make([]bool, n)
	type item struct{ node, depth int }
	stack := []item{{0, 0}}
	visited := 0
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if reached[it.node] {
			return 0, Invalid("tree %d: node %d is reachable twice", t, it.node)
		}
		reached[it.node] = true
		visited++
		if it.depth > limits.MaxDepth {
			return 0, Invalid("tree %d is deeper than %d", t, limits.MaxDepth)
		}
		i := it.node
		if tree.Feature[i] == -1 {
			if tree.Left[i] != -1 || tree.Right[i] != -1 {
				return 0, Invalid("tree %d: leaf %d must have left = right = -1", t, i)
			}
			if tree.Samples[i] < 1 || tree.Samples[i] > sampleSize {
				return 0, Invalid("tree %d: leaf %d samples must be between 1 and sample_size", t, i)
			}
			want := AveragePathLength(tree.Samples[i])
			if math.Abs(tree.LeafValue[i]-want) > 1e-9*math.Max(1, want) {
				return 0, Invalid("tree %d: leaf %d leaf_value must be c(samples) = %.12g", t, i, want)
			}
			continue
		}
		if tree.Feature[i] < 0 || tree.Feature[i] >= nInputs {
			return 0, Invalid("tree %d: node %d splits on input %d, outside 0..%d", t, i, tree.Feature[i], nInputs-1)
		}
		if !finite(tree.Threshold[i]) {
			return 0, Invalid("tree %d: node %d has a non-finite threshold", t, i)
		}
		l, r := tree.Left[i], tree.Right[i]
		if l <= 0 || l >= n || r <= 0 || r >= n || l == r {
			return 0, Invalid("tree %d: node %d has invalid children", t, i)
		}
		stack = append(stack, item{l, it.depth + 1}, item{r, it.depth + 1})
	}
	if visited != n {
		return 0, Invalid("tree %d: %d nodes are not reachable from the root", t, n-visited)
	}
	return n, nil
}

func validateCalibration(c ArtifactCalibration, limits Limits) error {
	if c.Method != CalibrationPiecewise {
		return Invalid("calibration.method must be %q", CalibrationPiecewise)
	}
	if len(c.Points) < 2 || len(c.Points) > limits.MaxCalibration {
		return Invalid("calibration needs 2 to %d points", limits.MaxCalibration)
	}
	if !sort.SliceIsSorted(c.Points, func(i, j int) bool { return c.Points[i][0] < c.Points[j][0] }) {
		return Invalid("calibration points must be sorted by raw score")
	}
	for i, p := range c.Points {
		if !finite(p[0]) || !finite(p[1]) || p[0] < 0 || p[0] > 1 || p[1] < 0 || p[1] > 100 {
			return Invalid("calibration point %d must have raw in [0,1] and score in [0,100]", i)
		}
		if i > 0 && (p[0] <= c.Points[i-1][0] || p[1] < c.Points[i-1][1]) {
			return Invalid("calibration raw scores must be strictly increasing and scores non-decreasing")
		}
	}
	return nil
}

// CheckInputsMatch verifies that the artifact's inputs are exactly the
// expanded inputs of the feature set version it names: same names, order and
// impute values. hash is the version's content hash.
func (a Artifact) CheckInputsMatch(versionID, hash string, features []Feature) error {
	if a.FeatureSet.VersionID != versionID {
		return Invalid("artifact feature_set.version_id %q does not match %q", a.FeatureSet.VersionID, versionID)
	}
	if a.FeatureSet.Hash != hash {
		return Invalid("artifact feature_set.hash does not match the feature set version's content hash")
	}
	want := Inputs(features)
	if len(want) != len(a.FeatureSet.Inputs) {
		return Invalid("artifact declares %d inputs; the feature set has %d", len(a.FeatureSet.Inputs), len(want))
	}
	for i, in := range want {
		got := a.FeatureSet.Inputs[i]
		if got.Name != in.Name {
			return Invalid("artifact input %d is %q; the feature set has %q", i, got.Name, in.Name)
		}
		if got.Impute != in.Impute {
			return Invalid("artifact input %q imputes %v; the feature set's null policy imputes %v", in.Name, got.Impute, in.Impute)
		}
		if in.Indicator && got.AllowMissing {
			return Invalid("artifact input %q is a missing indicator and can never be missing", in.Name)
		}
	}
	return nil
}

// TrainingMetadataJSON returns the training block for storage.
func (a Artifact) TrainingMetadataJSON() (json.RawMessage, error) {
	raw, err := json.Marshal(a.Training)
	if err != nil {
		return nil, fmt.Errorf("encode training metadata: %w", err)
	}
	return raw, nil
}
