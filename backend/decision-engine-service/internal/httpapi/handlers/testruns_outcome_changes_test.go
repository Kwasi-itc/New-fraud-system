package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

func TestOutcomeChangesRejectsInvalidQueries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewTestRunHandler(service.TestRunService{})
	router := gin.New()
	router.GET("/t/:tenantId/runs/:testRunId", h.OutcomeChanges)
	cursor := encodeOutcomeChangeCursor(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), uuid.NewString())
	for query, code := range map[string]string{
		"category=bogus":                     "invalid_outcome_change_category",
		"category=unchanged&limit=0":         "invalid_limit",
		"category=unchanged&limit=201":       "invalid_limit",
		"category=unchanged&cursor=!!!":      "invalid_cursor",
		"cursor=" + cursor:                   "invalid_cursor",
		"category=unchanged&cursor=bm9waXBl": "invalid_cursor",
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/t/x/runs/y?"+query, nil))
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusBadRequest || body.Error.Code != code {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body.String())
		}
	}
	created, id, err := decodeOutcomeChangeCursor(cursor)
	if err != nil || created.IsZero() || id == "" {
		t.Fatalf("cursor round trip: %v %v %v", created, id, err)
	}
}
