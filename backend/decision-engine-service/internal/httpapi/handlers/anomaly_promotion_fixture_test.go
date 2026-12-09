package handlers

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// TestTrainingClaimResponseFixture pins testdata/training_claim_response.json:
// the body of a 200 from POST /internal/anomaly/tenants/{tenantId}/
// training-requests/claim, built by the handler's own adapters from a
// request the scheduler would create with the default settings. The anomaly
// trainer's contract tests read the fixture. Regenerate with
//
//	ANOMALY_WRITE_FIXTURE=1 go test ./internal/httpapi/handlers -run TestTrainingClaimResponseFixture
//
// Without the variable the test fails when the adapters' output drifts
// from the committed file.
func TestTrainingClaimResponseFixture(t *testing.T) {
	payload := func(field string) domainast.Node {
		return domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: field}}}
	}
	features := []anomaly.Feature{
		{Name: "amount", Kind: anomaly.FeatureKindNumeric, Expression: payload("amount"), NullPolicy: anomaly.NullPolicy{Impute: 0, MissingIndicator: true}},
		{Name: "hour_of_day", Kind: anomaly.FeatureKindNumeric, Expression: payload("hour"), NullPolicy: anomaly.NullPolicy{Impute: 12}},
		{Name: "channel", Kind: anomaly.FeatureKindCategorical, Expression: payload("channel"), Categories: []string{"web", "app"}},
	}
	hash, err := anomaly.ContentHash("transactions", features)
	if err != nil {
		t.Fatal(err)
	}
	var inputNames []string
	for _, in := range anomaly.Inputs(features) {
		inputNames = append(inputNames, in.Name)
	}
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	version := anomaly.FeatureSetVersion{TenantID: "0b6f3f4e-2a51-4b8e-9f0c-1d2e3f405162", ID: "6a1f0c2e-3b4d-4c5e-9f60-718293a4b5c6",
		FeatureSetID: "4d8e2f10-7c3b-4a59-8e61-2b3c4d5e6f70", FeatureSetName: "payments", Version: 1, ObjectType: "transactions",
		ModelRevision: "rev-1", Features: features, InputNames: inputNames, ContentHash: hash, Status: anomaly.FeatureSetStatusServing,
		StatusChangedAt: created, StatusChangedBy: "analyst-1", CreatedAt: created, CreatedBy: "analyst-1",
		Bindings: []anomaly.Binding{{ModelRevision: "rev-1", Source: anomaly.BindingSourceAuthored, ValidatedAt: created, ValidatedBy: "analyst-1"}}}

	settings := anomaly.DefaultTrainingSettings()
	params, err := json.Marshal(anomaly.TrainingParameters{WindowDays: settings.Training.WindowDays, MinRows: settings.Training.MinRows,
		MaxRows: settings.Training.MaxRows, Algorithm: settings.Algorithm, LeaseSeconds: settings.Training.LeaseSeconds})
	if err != nil {
		t.Fatal(err)
	}
	requested := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	claimed := requested.Add(90 * time.Second)
	expires := claimed.Add(time.Duration(settings.Training.LeaseSeconds) * time.Second)
	request := anomaly.TrainingRequest{TenantID: version.TenantID, ID: "9c7d1e2f-3a4b-4c5d-8e6f-708192a3b4c5", FeatureSetVersionID: version.ID,
		AliasID: "2f3e4d5c-6b7a-4980-a1b2-c3d4e5f60718", Status: anomaly.TrainingRequestClaimed,
		WindowStart: requested.Add(-time.Duration(settings.Training.WindowDays) * 24 * time.Hour), WindowEnd: requested, RequestedAt: requested,
		RequestedBy: anomaly.SchedulerActor, Parameters: params, FirstModel: false, Approximate: false, Attempts: 1,
		MaxAttempts: settings.Training.MaxAttempts, ClaimedAt: &claimed, ClaimedBy: "anomaly-trainer-7f9c", ClaimToken: "5e6f7a8b-9c0d-4e1f-8a2b-3c4d5e6f7a8b",
		ClaimExpiresAt: &expires, HeartbeatAt: &claimed}
	body, err := json.Marshal(map[string]any{"training_request": adaptTrainingRequest(request, true), "feature_set_version": adaptVersion(version)})
	if err != nil {
		t.Fatal(err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, body, "", "  "); err != nil {
		t.Fatal(err)
	}
	pretty.WriteByte('\n')
	path := filepath.Join("testdata", "training_claim_response.json")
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
		t.Fatal("testdata/training_claim_response.json differs from the adapters' output; regenerate with ANOMALY_WRITE_FIXTURE=1")
	}
}
