package anomaly_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
)

// Regenerates testdata/isolation_forest_fixture.json (a small artifact for
// documentation and for Phase 5's Python contract tests):
//
//	ANOMALY_WRITE_FIXTURE=1 go test ./internal/domain/anomaly -run TestWriteFixture
//
// Without the variable it checks the committed fixture is what the generator
// produces, so the fixture cannot drift from the builder silently.
func TestWriteFixture(t *testing.T) {
	inputs := []anomaly.Input{{Name: "amount", Impute: 0}, {Name: "amount__missing", Feature: 0, Indicator: true}, {Name: "hour_of_day", Feature: 1, Impute: 12}}
	rows := anomalytest.GaussianRows(64, 3, 11)
	for _, r := range rows {
		r[1] = 0
		if r[0] < -1.5 {
			r[1] = 1
		}
	}
	raw, _ := anomalytest.Build("6a1f0c2e-3b4d-4c5e-9f60-718293a4b5c6", "sha256:9d2b5c1e0f3a4b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e4",
		inputs, rows, anomalytest.Options{Trees: 5, SampleSize: 16, Seed: 5, ParityVectors: 6, CalibrationSteps: 4, MaxMissingInputs: 1, AllowMissing: map[int]bool{2: true}, Explanation: true})
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", " "); err != nil {
		t.Fatal(err)
	}
	pretty.WriteByte('\n')
	path := filepath.Join("testdata", "isolation_forest_fixture.json")
	if os.Getenv("ANOMALY_WRITE_FIXTURE") == "1" {
		if err := os.WriteFile(path, pretty.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	committed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, pretty.Bytes()) {
		t.Fatal("testdata/isolation_forest_fixture.json differs from the generator; regenerate with ANOMALY_WRITE_FIXTURE=1")
	}
}
