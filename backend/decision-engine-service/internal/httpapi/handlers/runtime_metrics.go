package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

type RuntimeMetricsHandler struct {
	decisionService service.DecisionService
	monitors        *service.MonitorMetrics
}

func NewRuntimeMetricsHandler(decisionService service.DecisionService) RuntimeMetricsHandler {
	return RuntimeMetricsHandler{decisionService: decisionService}
}

// WithMonitorMetrics adds the "monitors" section.
func (h RuntimeMetricsHandler) WithMonitorMetrics(m *service.MonitorMetrics) RuntimeMetricsHandler {
	h.monitors = m
	return h
}

func (h RuntimeMetricsHandler) Get(c *gin.Context) {
	metrics := h.decisionService.RuntimeMetrics()
	metrics.Monitors = h.monitors.Snapshot(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{
		"runtime_metrics": metrics,
	})
}
