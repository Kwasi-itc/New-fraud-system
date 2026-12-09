package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

// monitorRedriveMaxBody bounds a re-drive request body ({} or {"limit": n}).
const monitorRedriveMaxBody = 4 << 10

// decodeOptionalMonitorCommand decodes an optional JSON object body: an
// empty body leaves target unchanged.
func decodeOptionalMonitorCommand(c *gin.Context, target any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, monitorRedriveMaxBody))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return monitor.Invalid("request body is too large")
		}
		return monitor.Invalid("request body could not be read")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return decodeFieldError(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return monitor.Invalid("request body must contain one JSON object")
	}
	return nil
}

// RedriveSignalDeliveries serves POST
// /v1/tenants/{tenantId}/monitor-signals/{signalId}/deliveries/redrive.
func (h MonitorHandler) RedriveSignalDeliveries(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var empty struct{}
	if err := decodeOptionalMonitorCommand(c, &empty); err != nil {
		h.failure(c, err)
		return
	}
	out, err := h.Service.RedriveSignalDeliveries(c.Request.Context(), c.Param("tenantId"), c.Param("signalId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// RedriveMonitorDeliveries serves POST
// /v1/tenants/{tenantId}/monitors/{monitorId}/deliveries/redrive.
func (h MonitorHandler) RedriveMonitorDeliveries(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.MonitorRedriveCommand
	if err := decodeOptionalMonitorCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	out, err := h.Service.RedriveMonitorDeliveries(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}
