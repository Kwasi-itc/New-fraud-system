package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestOpenWorkspaceTenantSources(t *testing.T) {
	engine := gin.New()
	router := NewWorkspaceRouter(engine)
	first, second := uuid.New(), uuid.New()
	handler := func(c *gin.Context) {
		p := PrincipalFromContext(c)
		if p == nil || !p.Workspace || p.TenantID != first || p.SessionID != uuid.Nil {
			t.Fatalf("unexpected request scope %+v", p)
		}
		if err := CheckCapability(c.Request.Context(), nil, *p, "cases:read", true); err != nil {
			t.Fatal(err)
		}
		c.Status(204)
	}
	router.GET("/v1/tenants/:tenantId/cases", Policy{Capability: "cases:read"}, handler)
	router.GET("/v1/manual-screenings", Policy{Capability: "screening:search"}, handler)
	router.POST("/event", Policy{BodyTenant: true, PrincipalType: PrincipalService, Capability: "cases:events-write"}, handler)
	tenantPath := "/v1/tenants/" + first.String() + "/cases"
	payload := `{"tenant_id":"` + first.String() + `"}`
	for _, tc := range []struct {
		method, path, header, body string
		want                       int
	}{
		{"GET", tenantPath, "", "", 204},
		{"GET", tenantPath, second.String(), "", 400},
		{"GET", "/v1/tenants/oops/cases", "", "", 400},
		{"GET", "/v1/manual-screenings", first.String(), "", 204},
		{"GET", "/v1/manual-screenings", "", "", 400},
		{"POST", "/event", "", payload, 204},
		{"POST", "/event", second.String(), payload, 400},
		{"POST", "/event", "", "{}", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.header != "" {
			r.Header.Set("X-Tenant-ID", tc.header)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s got %d want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
}

func TestWorkspaceServiceCall(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v1/manual-screenings", nil)
	tenant := uuid.New()
	if err := AuthorizeServiceRequest(r, tenant, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get("X-Tenant-ID") != tenant.String() || r.Header.Get("Authorization") != "" {
		t.Fatal(r.Header)
	}
}
