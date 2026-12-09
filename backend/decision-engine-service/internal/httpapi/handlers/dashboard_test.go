package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/dashboard"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

type fakeDashboardReader struct {
	snap dashboard.Snapshot
	err  error
}

func (f fakeDashboardReader) DecisionActivity(context.Context, string, time.Time, time.Time, time.Duration, int) (dashboard.Snapshot, error) {
	return f.snap, f.err
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func TestDashboardDecisionActivityHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenant := uuid.New()
	serve := func(reader fakeDashboardReader, caps map[string]bool, query string) (int, map[string]any) {
		engine := gin.New()
		engine.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(auth.WithPrincipal(c.Request.Context(), auth.Principal{Type: auth.PrincipalUser, Subject: "u",
				TenantID: tenant, SessionID: uuid.New(), AuthzVersion: 1, Capabilities: caps}))
		})
		h := DashboardHandler{Service: service.DashboardService{Reader: reader, Clock: fixedClock{time.Date(2027, 1, 5, 10, 7, 30, 0, time.UTC)}}}
		engine.GET("/v1/tenants/:tenantId/dashboard/decision-activity", h.DecisionActivity)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/tenants/"+tenant.String()+"/dashboard/decision-activity"+query, nil))
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Header().Get("Cache-Control") != "private, no-store" {
			t.Errorf("Cache-Control = %q", w.Header().Get("Cache-Control"))
		}
		return w.Code, body
	}
	read := map[string]bool{"decisions:read": true}
	code, body := serve(fakeDashboardReader{}, read, "?window=24h")
	if code != http.StatusOK || body["window"] != "24h" || len(body["buckets"].([]any)) != 48 || body["latency_recorded"] != false || body["last_decision_at"] != nil {
		t.Fatalf("200 = %d %v", code, body)
	}
	for _, key := range []string{"totals", "top_rules", "anomaly_scores", "coverage_from", "drained_through", "bucket_seconds", "window_start", "window_end", "as_of", "top_rules_limit"} {
		if _, ok := body[key]; !ok {
			t.Errorf("response lacks %s", key)
		}
	}
	if code, body := serve(fakeDashboardReader{}, read, "?window=7d"); code != http.StatusBadRequest || body["error"].(map[string]any)["code"] != "invalid_window" {
		t.Fatalf("invalid window = %d %v", code, body)
	}
	if code, _ := serve(fakeDashboardReader{}, map[string]bool{"monitors:read": true}, ""); code != http.StatusForbidden {
		t.Fatalf("without decisions:read = %d", code)
	}
	if code, body := serve(fakeDashboardReader{err: &pgconn.PgError{Code: "42P01"}}, read, ""); code != http.StatusServiceUnavailable || body["error"].(map[string]any)["code"] != "dashboard_unavailable" {
		t.Fatalf("missing tables = %d %v", code, body)
	}
}
