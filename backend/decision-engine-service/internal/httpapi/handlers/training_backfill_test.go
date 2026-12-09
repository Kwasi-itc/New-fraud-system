package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

func TestTrainingBackfillActiveConflictBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	TrainingExclusionHandler{}.failure(c, &service.ActiveBackfillError{Active: training.Backfill{ID: "b-1", Status: training.BackfillRunning}})
	var body struct {
		Error struct {
			Code    string            `json:"code"`
			Details map[string]string `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict || body.Error.Code != "training_exclusion_backfill_active" || body.Error.Details["backfill_id"] != "b-1" || body.Error.Details["status"] != "running" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestTrainingBackfillStartRequiresPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/t/:tenantId/backfills", TrainingExclusionHandler{}.StartBackfill)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/t/x/backfills", strings.NewReader(`{"operation_id":"7f6d7c2e-3b0e-4f53-9c1e-8f2b9a1d0c11"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/t/x/backfills", strings.NewReader(`{"operation_id":"x","extra":1}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", rec.Code, rec.Body.String())
	}
}
