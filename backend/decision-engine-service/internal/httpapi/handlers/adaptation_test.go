package handlers

import (
	"context"
	"encoding/json"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"net/http/httptest"
	"strings"
	"testing"
)

type assistHandlerReader struct{}

func (assistHandlerReader) List(context.Context, string, a.Filter) (a.Page, error) {
	return a.Page{Items: []json.RawMessage{json.RawMessage(`{"id":"safe-run"}`)}}, nil
}
func (assistHandlerReader) Detail(context.Context, string, a.Filter) (json.RawMessage, error) {
	return json.RawMessage(`{"status":"completed"}`), nil
}
func TestAdaptationHandlerTenantAndCommandContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenant := uuid.New()
	p := auth.Principal{Type: auth.PrincipalUser, Subject: uuid.NewString(), TenantID: tenant, Capabilities: map[string]bool{"adaptation:read": true}}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(auth.WithPrincipal(c.Request.Context(), p)) })
	h := AdaptationHandler{Read: service.AdaptationService{Reader: assistHandlerReader{}}}
	router.GET("/v1/tenants/:tenantId/adaptation/runs", h.Handle)
	router.POST("/v1/tenants/:tenantId/adaptation/proposals/:proposalId/feedback", h.Handle)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
	if w := request("GET", "/v1/tenants/"+tenant.String()+"/adaptation/runs", ""); w.Code != 200 || strings.Contains(w.Body.String(), "request_body") {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	if w := request("GET", "/v1/tenants/"+uuid.NewString()+"/adaptation/runs", ""); w.Code != 403 {
		t.Fatal("handler trusted foreign tenant")
	}
	path := "/v1/tenants/" + tenant.String() + "/adaptation/proposals/" + uuid.NewString() + "/feedback"
	for _, body := range []string{`{"revision":1}`, `{"revision":1,"expected_review_version":0,"actor_id":"forged"}`, `{} {}`} {
		if w := request("POST", path, body); w.Code != 400 {
			t.Fatalf("invalid command accepted: %d %s", w.Code, w.Body)
		}
	}
}

func TestAdaptationSetupCommandParsing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenant := uuid.New()
	p := auth.Principal{Type: auth.PrincipalUser, Subject: uuid.NewString(), TenantID: tenant, Capabilities: map[string]bool{"adaptation:read": true, "adaptation:review": true, "adaptation:approve": true, "adaptation:run": true}}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(auth.WithPrincipal(c.Request.Context(), p)) })
	h := AdaptationHandler{Read: service.AdaptationService{Reader: assistHandlerReader{}}}
	base := "/v1/tenants/:tenantId/adaptation"
	router.POST(base+"/proposals/:proposalId/setup-items/:itemId/decision", h.Handle)
	router.POST(base+"/proposals/:proposalId/setup-apply", h.Handle)
	router.PUT(base+"/settings", h.Handle)
	router.GET(base+"/settings/events", h.Handle)
	router.POST(base+"/run-requests", h.Handle)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/v1/tenants/"+tenant.String()+"/adaptation"+path, strings.NewReader(body))
		r.Header.Set("Idempotency-Key", uuid.NewString())
		router.ServeHTTP(w, r)
		return w
	}
	proposal := "/proposals/" + uuid.NewString()
	for _, tc := range []struct{ method, path, body string }{
		{"POST", proposal + "/setup-items/def-1/decision", `{"revision":1,"decision":"accept","expected_version":0,"actor_id":"forged"}`},
		{"POST", proposal + "/setup-items/def-1/decision", `{"revision":1,"decision":"maybe","expected_version":0}`},
		{"POST", proposal + "/setup-items/Bad%20Item/decision", `{"revision":1,"decision":"accept","expected_version":0}`},
		{"POST", proposal + "/setup-apply", `{"revision":1,"section":"everything"}`},
		{"POST", proposal + "/setup-apply", `{"revision":1,"section":"scenario"} {}`},
		{"PUT", "/settings", `{"model_calls_enabled":false}`},
		{"PUT", "/settings", `{"model_calls_enabled":false,"expected_version":0,"provider":"x"}`},
		{"POST", "/run-requests", `{"mode":"setup","window_start":"2026-12-01T00:00:00Z","window_end":"2026-12-01T01:00:00Z"}`},
		{"POST", "/run-requests", `{"mode":"setup","description":"` + strings.Repeat("x", 4001) + `"}`},
		{"POST", "/run-requests", `{"mode":"replay"}`},
		{"GET", "/settings/events?limit=0", ""},
		{"GET", "/settings/events?limit=101", ""},
		{"GET", "/settings/events?status=enabled", ""},
		{"GET", "/settings/events?cursor=not-a-cursor", ""},
	} {
		if w := request(tc.method, tc.path, tc.body); w.Code != 400 {
			t.Fatalf("%s %s %s: %d %s", tc.method, tc.path, tc.body[:min(len(tc.body), 60)], w.Code, w.Body)
		}
	}
}
