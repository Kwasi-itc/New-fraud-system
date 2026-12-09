package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/rulepacks"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
)

// RulePackHandler serves the starter rule-pack routes (README "Starter rule
// packs"). Errors use the AI Assist error envelope because imports are
// reviewed through the AI Assist setup commands.
type RulePackHandler struct {
	Service service.RulePackService
}

// maxRulePackBody bounds a preview or import body: role bindings, up to 25
// rule choices and their parameters.
const maxRulePackBody = 64 << 10

func (h RulePackHandler) failure(c *gin.Context, err error) {
	var e *a.Error
	var p *auth.Error
	var sql *pgconn.PgError
	switch {
	case errors.As(err, &e):
		body := gin.H{"code": e.Code, "message": e.Message}
		if e.Details != nil {
			body["details"] = e.Details
		}
		c.JSON(e.Status, gin.H{"error": body})
	case errors.As(err, &p):
		c.JSON(p.Code, gin.H{"error": gin.H{"code": "authorization_denied", "message": p.Message}})
	case errors.As(err, &sql) && sql.Code == "42703":
		c.JSON(503, gin.H{"error": gin.H{"code": "rule_packs_unavailable", "message": "Rule-pack storage is not installed. Apply the decision-service migrations."}})
	case errors.As(err, &sql) && sql.Code == "23505":
		c.JSON(409, gin.H{"error": gin.H{"code": "review_conflict", "message": "Another operation completed first. Refresh and try again."}})
	default:
		writeAPIError(c, apiErrorSpec{Status: 503, Category: "rule_packs"}, "rule_packs_unavailable", "Rule packs are temporarily unavailable.", err)
	}
}

func (h RulePackHandler) begin(c *gin.Context) (string, bool) {
	c.Header("Cache-Control", "private, no-store")
	tenant := c.Param("tenantId")
	p, ok := auth.FromContext(c.Request.Context())
	if !ok || !p.IsHuman() || p.TenantID.String() != tenant {
		h.failure(c, auth.Forbidden())
		return "", false
	}
	return tenant, true
}

// List is GET /tenants/:tenantId/rule-packs.
func (h RulePackHandler) List(c *gin.Context) {
	tenant, ok := h.begin(c)
	if !ok {
		return
	}
	packs, err := h.Service.Catalogue(c.Request.Context(), tenant)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": packs})
}

// Get is GET /tenants/:tenantId/rule-packs/:packId.
func (h RulePackHandler) Get(c *gin.Context) {
	tenant, ok := h.begin(c)
	if !ok {
		return
	}
	detail, err := h.Service.Pack(c.Request.Context(), tenant, c.Param("packId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

// Preview is POST /tenants/:tenantId/rule-packs/:packId/preview.
func (h RulePackHandler) Preview(c *gin.Context) {
	tenant, ok := h.begin(c)
	if !ok {
		return
	}
	var body *rulepacks.Selection
	if !decodeAdaptationCommand(c, maxRulePackBody, &body) || body == nil {
		h.failure(c, a.Invalid("Provide a JSON object with optional object_type, roles, parameters, rules and thresholds."))
		return
	}
	preview, err := h.Service.Preview(c.Request.Context(), tenant, c.Param("packId"), *body)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, preview)
}

// Import is POST /tenants/:tenantId/rule-packs/:packId/imports.
func (h RulePackHandler) Import(c *gin.Context) {
	tenant, ok := h.begin(c)
	if !ok {
		return
	}
	var body *service.RulePackImportCommand
	if !decodeAdaptationCommand(c, maxRulePackBody, &body) || body == nil {
		h.failure(c, a.Invalid("Provide pack_version, object_type, roles, rules and optional parameters and thresholds."))
		return
	}
	raw, created, err := h.Service.Import(c.Request.Context(), tenant, c.Param("packId"), c.GetHeader("Idempotency-Key"), *body)
	if err != nil {
		h.failure(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.Data(status, "application/json", raw)
}

// Imports is GET /tenants/:tenantId/rule-pack-imports.
func (h RulePackHandler) Imports(c *gin.Context) {
	tenant, ok := h.begin(c)
	if !ok {
		return
	}
	limit := 0
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			h.failure(c, a.Invalid("limit must be between 1 and 100."))
			return
		}
		limit = n
	}
	page, err := h.Service.ListImports(c.Request.Context(), tenant, c.Query("cursor"), limit)
	if err != nil {
		h.failure(c, err)
		return
	}
	raw, err := json.Marshal(page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}
