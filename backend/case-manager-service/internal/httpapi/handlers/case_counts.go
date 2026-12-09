package handlers

import (
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/service"
	"github.com/gin-gonic/gin"
)

// CaseCountHandler serves GET /v1/tenants/{tenantId}/case-counts.
type CaseCountHandler struct {
	Service service.CaseCountService
}

func (h CaseCountHandler) OpenCaseCounts(c *gin.Context) {
	tenant, ok := tenantID(c)
	if !ok {
		return
	}
	result, err := h.Service.OpenCaseCounts(c.Request.Context(), tenant)
	if err != nil {
		presentError(c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(200, result)
}
