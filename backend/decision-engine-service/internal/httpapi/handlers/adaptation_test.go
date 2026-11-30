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
