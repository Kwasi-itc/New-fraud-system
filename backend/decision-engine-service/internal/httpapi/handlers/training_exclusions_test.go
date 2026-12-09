package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

func trainingExclusionTestEngine(withPrincipal bool, tenant uuid.UUID) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		if withPrincipal {
			p := auth.Principal{Type: auth.PrincipalUser, Subject: "analyst", TenantID: tenant, SessionID: uuid.New(), AuthzVersion: 1,
				Capabilities: map[string]bool{service.CapabilityTrainingExclusionsRead: true, service.CapabilityTrainingExclusionsWrite: true}}
			c.Request = c.Request.WithContext(auth.WithPrincipal(c.Request.Context(), p))
		}
		c.Next()
	})
	h := TrainingExclusionHandler{Service: service.TrainingExclusionService{}}
	engine.GET("/v1/tenants/:tenantId/training-exclusions", h.List)
	engine.POST("/v1/tenants/:tenantId/training-exclusions", h.ExcludeRecord)
	engine.POST("/v1/tenants/:tenantId/training-exclusions/account-periods", h.ExcludeAccountPeriod)
	engine.POST("/v1/tenants/:tenantId/training-exclusions/:exclusionId/reverse", h.Reverse)
	return engine
}

func TestTrainingExclusionHandlerRejectsMalformedRequestsBeforeStorage(t *testing.T) {
	tenant := uuid.New()
	engine := trainingExclusionTestEngine(true, tenant)
	base := "/v1/tenants/" + tenant.String() + "/training-exclusions"
	for name, tc := range map[string]struct{ method, path, body string }{
		"unknown field":      {"POST", base, `{"operation_id":"` + uuid.NewString() + `","object_type":"t","object_id":"x","reason_code":"other","note":"n","actor_id":"forged"}`},
		"two objects":        {"POST", base, `{} {}`},
		"bad operation":      {"POST", base, `{"operation_id":"x","object_type":"t","object_id":"x","reason_code":"other","note":"n"}`},
		"bad reason":         {"POST", base, `{"operation_id":"` + uuid.NewString() + `","object_type":"t","object_id":"x","reason_code":"account_takeover","note":"n"}`},
		"period missing end": {"POST", base + "/account-periods", `{"operation_id":"` + uuid.NewString() + `","object_type":"t","entity_field":"a","entity_value":"b","time_field":"c","period_start":"2026-11-28T00:00:00Z","reason_code":"account_takeover","note":"n"}`},
		"reverse bad id":     {"POST", base + "/not-a-uuid/reverse", `{"operation_id":"` + uuid.NewString() + `","note":"n"}`},
		"reverse no note":    {"POST", base + "/" + uuid.NewString() + "/reverse", `{"operation_id":"` + uuid.NewString() + `"}`},
		"list bad limit":     {"GET", base + "?limit=0", ""},
		"list limit too big": {"GET", base + "?limit=500", ""},
		"list bad active":    {"GET", base + "?active=maybe", ""},
		"list bad cursor":    {"GET", base + "?cursor=not!base64", ""},
		"list id w/o type":   {"GET", base + "?object_id=x", ""},
		"list bad source":    {"GET", base + "?source=nope", ""},
	} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d body %s", name, w.Code, w.Body)
		}
	}
	anonymous := trainingExclusionTestEngine(false, tenant)
	w := httptest.NewRecorder()
	anonymous.ServeHTTP(w, httptest.NewRequest("GET", base, nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("anonymous list: %d", w.Code)
	}
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest("GET", "/v1/tenants/"+uuid.NewString()+"/training-exclusions", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("tenant mismatch: %d", w.Code)
	}
}

func TestTrainingExclusionCursorRoundTripAndFailureMapping(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 11, 12, 123456000, time.UTC)
	id := uuid.NewString()
	got, err := decodeTrainingExclusionCursor(encodeTrainingExclusionCursor(training.ListCursor{ExcludedAt: at, ID: id}))
	if err != nil || !got.ExcludedAt.Equal(at) || got.ID != id {
		t.Fatalf("cursor round trip = %#v, %v", got, err)
	}
	gin.SetMode(gin.TestMode)
	for err, want := range map[error]int{
		training.Conflict("x"):                       http.StatusConflict,
		training.NotFound("x"):                       http.StatusNotFound,
		auth.Forbidden():                             http.StatusForbidden,
		service.ErrTrainingExclusionModelUnavailable: http.StatusServiceUnavailable,
		errors.New("database down"):                  http.StatusServiceUnavailable,
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/", nil).WithContext(context.Background())
		TrainingExclusionHandler{}.failure(c, err)
		if w.Code != want {
			t.Errorf("%v: status %d, want %d", err, w.Code, want)
		}
	}
}
