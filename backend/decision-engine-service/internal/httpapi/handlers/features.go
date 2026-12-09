package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// TenantFeatures are the deployment features an end user's rule editor may
// rely on. Only booleans: no URLs, modes or other internals (those stay in
// the service-scoped /v1/service-info). The keys match the catalogue's
// requires_feature values.
type TenantFeatures struct {
	StatisticalFunctions bool `json:"statistical_functions"`
	AnomalyScoring       bool `json:"anomaly_scoring"`
	NetworkOwnerLookup   bool `json:"network_owner_lookup"`
	GeoIP                bool `json:"geoip"`
	Monitors             bool `json:"monitors"`
}

// FeaturesHandler serves GET /v1/tenants/{tenantId}/features. The values are
// process-wide configuration; the route is tenant-scoped so that the platform
// policy checks the caller's tenant and capability like every editor read.
type FeaturesHandler struct {
	Features TenantFeatures
}

func (h FeaturesHandler) Get(c *gin.Context) {
	c.Header("Cache-Control", "private, max-age=60")
	c.JSON(http.StatusOK, gin.H{"features": h.Features})
}
