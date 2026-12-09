package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// DashboardHandler serves the live dashboard's decision activity.
type DashboardHandler struct {
	Service service.DashboardService
}

// DecisionActivity serves GET /v1/tenants/{tenantId}/dashboard/decision-activity?window=15m|1h|24h.
func (h DashboardHandler) DecisionActivity(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	out, err := h.Service.DecisionActivity(c.Request.Context(), c.Param("tenantId"), c.Query("window"))
	if err != nil {
		var sqlErr *pgconn.PgError
		switch {
		case errors.Is(err, service.ErrDashboardInvalidWindow):
			writeBadRequestError(c, "invalid_window", "window must be one of 15m, 1h or 24h.", err)
		case errors.Is(err, storepostgres.ErrDashboardRollupMissing), errors.As(err, &sqlErr) && sqlErr.Code == "42P01":
			writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "dashboard"}, "dashboard_unavailable",
				"Dashboard storage is not installed. Apply the decision-engine migrations.", err)
		default:
			writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "dashboard"}, "dashboard_unavailable",
				"Dashboard data is temporarily unavailable.", err)
		}
		return
	}
	c.JSON(http.StatusOK, out)
}
