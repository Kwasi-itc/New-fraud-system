package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// NewWorkspaceRouter is the explicit entry point for the open application.
// A missing key or failed verifier on a legacy router never selects this mode.
func NewWorkspaceRouter(engine *gin.Engine) *Router {
	return &Router{engine: engine, workspace: true, policies: map[string]Policy{}}
}

// WorkspaceActor supplies a stable attribution key for tables that require an
// actor UUID. Route type distinguishes callbacks from interactive operations.
func WorkspaceActor(tenant uuid.UUID, kind PrincipalType) Principal {
	if kind == "" {
		kind = PrincipalUser
	}
	id := uuid.NewSHA1(tenant, []byte("open-workspace/"+string(kind)))
	return Principal{Type: kind, TenantID: tenant, Subject: id.String(), Workspace: true}
}

func (p Policy) workspaceContext() gin.HandlerFunc {
	return func(c *gin.Context) {
		var tenant uuid.UUID
		bind := func(value string) bool {
			id, err := uuid.Parse(value)
			if err != nil || id == uuid.Nil || (tenant != uuid.Nil && tenant != id) {
				c.AbortWithStatusJSON(400, gin.H{"error": "invalid_or_conflicting_tenant"})
				return false
			}
			tenant = id
			return true
		}
		if id := c.Param("tenantId"); id != "" && !bind(id) {
			return
		}
		for _, value := range c.Request.Header.Values("X-Tenant-ID") {
			if !bind(value) {
				return
			}
		}
		if p.BodyTenant {
			body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
			if err != nil {
				c.AbortWithStatusJSON(413, gin.H{"error": "request_too_large"})
				return
			}
			var data struct {
				TenantID string `json:"tenant_id"`
			}
			if json.Unmarshal(body, &data) != nil {
				c.AbortWithStatusJSON(400, gin.H{"error": "invalid_json"})
				return
			}
			if !bind(data.TenantID) {
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
		}
		if tenant == uuid.Nil && (strings.HasPrefix(c.FullPath(), "/v1/manual-screenings") || strings.HasPrefix(c.FullPath(), "/v1/private-")) {
			c.AbortWithStatusJSON(400, gin.H{"error": "tenant_id_required"})
			return
		}
		ctx := context.WithValue(c.Request.Context(), requiredCapabilityKey{}, p.Capability)
		c.Request = c.Request.WithContext(WithPrincipal(ctx, WorkspaceActor(tenant, p.PrincipalType)))
		c.Next()
	}
}
