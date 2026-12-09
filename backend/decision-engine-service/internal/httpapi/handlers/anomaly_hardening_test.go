package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

// TestAnomalySettingsConflictResponse pins the 409 body of a training
// settings conflict: error.code, error.conflicts[] and conflicts_truncated.
func TestAnomalySettingsConflictResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	conflict := anomaly.NewSettingsConflict("feature_set", "8b0b5a52-8d4e-4d4b-9b7e-1f0f3c1c2a11", "payments",
		[]anomaly.SettingViolation{{Key: "training.max_rows", Message: "training.max_rows must be at least min_rows and at most 100000000"}})
	AnomalyHandler{}.failure(c, anomaly.SettingsConflicts([]anomaly.SettingsConflict{conflict}, false))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Truncated *bool  `json:"conflicts_truncated"`
			Conflicts []struct {
				Scope          string   `json:"scope"`
				FeatureSetID   string   `json:"feature_set_id"`
				FeatureSetName string   `json:"feature_set_name"`
				Keys           []string `json:"keys"`
				Message        string   `json:"message"`
			} `json:"conflicts"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	e := body.Error
	if e.Code != anomaly.CodeTrainingSettingsConflict || e.Message == "" || e.Truncated == nil || *e.Truncated || len(e.Conflicts) != 1 {
		t.Fatalf("body = %s", rec.Body.String())
	}
	got := e.Conflicts[0]
	if got.Scope != "feature_set" || got.FeatureSetID != conflict.FeatureSetID || got.FeatureSetName != "payments" ||
		len(got.Keys) != 1 || got.Keys[0] != "training.max_rows" || got.Message == "" {
		t.Fatalf("conflict = %+v", got)
	}
}

// TestAnomalyFeatureSetValidationResponse pins the 400 body of a feature-set
// validation failure: the historical code and message, plus error.details.
// Other domain errors carry no details key.
func TestAnomalyFeatureSetValidationResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	details := []anomaly.Detail{
		{Feature: "a", Code: anomaly.DetailCodeInvalidExpression, Message: "unknown field nope"},
		{Code: anomaly.DetailCodeInvalidReference, Message: `profile "p" does not exist`},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	AnomalyHandler{}.failure(c, anomaly.InvalidFeatureSet("feature set is invalid: ", details))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		Error struct {
			Code    string            `json:"code"`
			Message string            `json:"message"`
			Details []json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "invalid_request" || body.Error.Message != `feature set is invalid: feature "a": unknown field nope; profile "p" does not exist` || len(body.Error.Details) != 2 {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if string(body.Error.Details[0]) != `{"feature":"a","code":"invalid_expression","message":"unknown field nope"}` ||
		string(body.Error.Details[1]) != `{"code":"invalid_reference","message":"profile \"p\" does not exist"}` {
		t.Fatalf("details = %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	AnomalyHandler{}.failure(c, anomaly.Invalid("object_type is required"))
	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":{"code":"invalid_request","message":"object_type is required"}}` {
		t.Fatalf("plain validation error = %d %s", rec.Code, rec.Body.String())
	}
}
