package anomaly_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

// TestExternalArtifactScores is the cross-language parity hook for trainers
// written in other languages (tools/anomaly-trainer). It is skipped unless
// ANOMALY_EXTERNAL_ARTIFACT names an artifact file. The artifact must pass
// LoadArtifact with the default limits (validation, compile and its own
// parity vectors), exactly as the engine loads a submission. When
// ANOMALY_EXTERNAL_VECTORS names a JSON array of input vectors (null for a
// missing input), each is scored with the compiled model and the results are
// written to ANOMALY_EXTERNAL_SCORES as a JSON array of
// {"raw","score","mean_path_length","missing_inputs"} or {"error"}.
func TestExternalArtifactScores(t *testing.T) {
	path := os.Getenv("ANOMALY_EXTERNAL_ARTIFACT")
	if path == "" {
		t.Skip("ANOMALY_EXTERNAL_ARTIFACT not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, model, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits())
	if err != nil {
		t.Fatalf("engine refuses the artifact: %v", err)
	}
	vectorsPath, outPath := os.Getenv("ANOMALY_EXTERNAL_VECTORS"), os.Getenv("ANOMALY_EXTERNAL_SCORES")
	if vectorsPath == "" {
		return
	}
	if outPath == "" {
		t.Fatal("ANOMALY_EXTERNAL_SCORES is required with ANOMALY_EXTERNAL_VECTORS")
	}
	data, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var vectors [][]*float64
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	type scored struct {
		Raw            *float64 `json:"raw,omitempty"`
		Score          *float64 `json:"score,omitempty"`
		MeanPathLength *float64 `json:"mean_path_length,omitempty"`
		MissingInputs  int      `json:"missing_inputs"`
		Error          string   `json:"error,omitempty"`
	}
	scratch := model.NewScratch()
	out := make([]scored, len(vectors))
	values := make([]float64, model.NumInputs())
	missing := make([]bool, model.NumInputs())
	for i, v := range vectors {
		if len(v) != model.NumInputs() {
			t.Fatalf("vector %d has %d inputs, want %d", i, len(v), model.NumInputs())
		}
		for j, x := range v {
			missing[j], values[j] = x == nil, 0
			if x != nil {
				values[j] = *x
			}
		}
		r, err := model.Score(values, missing, scratch, false)
		if err != nil {
			out[i] = scored{Error: err.Error()}
			continue
		}
		out[i] = scored{Raw: &r.Raw, Score: &r.Score, MeanPathLength: &r.MeanPathLength, MissingInputs: r.MissingInputs}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}
