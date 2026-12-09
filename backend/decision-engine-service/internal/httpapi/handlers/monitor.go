package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// MonitorHandler serves the monitor API.
type MonitorHandler struct {
	Service service.MonitorService
}

const monitorMaxCommandBody = 128 << 10

func (h MonitorHandler) failure(c *gin.Context, err error) {
	var domainErr *monitor.Error
	var authErr *auth.Error
	var sqlErr *pgconn.PgError
	switch {
	case errors.As(err, &domainErr):
		status := http.StatusConflict
		switch domainErr.Code {
		case "invalid_request":
			status = http.StatusBadRequest
		case "not_found":
			status = http.StatusNotFound
		case "replay_limit":
			status = http.StatusTooManyRequests
		}
		c.JSON(status, monitorErrorBody(domainErr))
	case errors.As(err, &authErr):
		c.JSON(authErr.Code, gin.H{"error": gin.H{"code": "authorization_denied", "message": authErr.Message}})
	case errors.Is(err, ports.ErrMonitorCaseManagerUnavailable):
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "monitors"}, "case_manager_unavailable",
			"The case route cannot be validated because case-manager storage is not installed. Apply the case-manager migrations, or save the monitor without a case route.", err)
	case errors.Is(err, ports.ErrMonitorAllActivityUnavailable):
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "monitors"}, "monitors_unavailable",
			"Rollup sources need ingestion migration 000016 (all-activity totals). Apply the ingestion migrations.", err)
	case errors.As(err, &sqlErr) && sqlErr.Code == "23505":
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": "conflict", "message": "A concurrent change created the same object."}})
	case errors.As(err, &sqlErr) && sqlErr.Code == "42P01":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "monitors_unavailable",
			"message": "Monitor storage or its sources are not installed. Apply the decision-engine and ingestion migrations."}})
	default:
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "monitors"}, "monitors_unavailable",
			"Monitors are temporarily unavailable.", err)
	}
}

// monitorErrorBody renders a monitor error. Validation errors that locate a
// field carry error.details.fields[] = {path, code, message} and, for the
// existing frontend convention (DecisionEngineApiError), the same entries as
// top-level validation_errors[] = {field, code, message}. error.message is
// kept for clients that show only a message.
func monitorErrorBody(e *monitor.Error) gin.H {
	body := gin.H{"code": e.Code, "message": e.Message}
	if len(e.Fields) == 0 {
		return gin.H{"error": body}
	}
	legacy := make([]gin.H, len(e.Fields))
	for i, f := range e.Fields {
		legacy[i] = gin.H{"field": f.Path, "code": f.Code, "message": f.Message}
	}
	body["details"] = gin.H{"fields": e.Fields}
	return gin.H{"error": body, "validation_errors": legacy}
}

func decodeMonitorCommand(c *gin.Context, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, monitorMaxCommandBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return decodeFieldError(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return monitor.Invalid("request body must contain one JSON object")
	}
	return nil
}

// decodeFieldError maps a JSON decoding failure to a field error where the
// decoder names the field.
func decodeFieldError(err error) error {
	var typeErr *json.UnmarshalTypeError
	var maxErr *http.MaxBytesError
	var syntaxErr *json.SyntaxError
	var windowErr *monitor.WindowFieldError
	switch {
	case errors.As(err, &windowErr):
		// Every command carries its spec at "spec".
		path := "spec.window." + windowErr.Field
		return monitor.InvalidField(path, monitor.FieldMalformed, "%s must be a JSON %s, not %s", path, jsonKind(windowErr.Type), windowErr.Value)
	case errors.As(err, &maxErr):
		return monitor.Invalid("request body must be at most %d bytes", maxErr.Limit)
	case errors.As(err, &typeErr) && typeErr.Field != "":
		return monitor.InvalidField(typeErr.Field, monitor.FieldMalformed, "%s must be a JSON %s, not %s", typeErr.Field, jsonKind(typeErr.Type.Kind().String()),
			typeErr.Value)
	case errors.As(err, &syntaxErr):
		return monitor.Invalid("request body is not valid JSON: %s", err.Error())
	}
	msg := err.Error()
	if name, ok := strings.CutPrefix(msg, "json: unknown field "); ok {
		name = strings.Trim(name, `"`)
		return monitor.InvalidField(name, monitor.FieldUnknown, "%s is not a documented field", name)
	}
	var timeErr *time.ParseError
	if errors.As(err, &timeErr) {
		return monitor.Invalid("timestamps must be RFC 3339: %s", msg)
	}
	return monitor.Invalid("request body must be a single JSON object with only documented fields: %s", msg)
}

func jsonKind(goKind string) string {
	switch goKind {
	case "int", "int32", "int64", "float64", "float32", "uint", "uint32", "uint64":
		return "number"
	case "slice", "array":
		return "array"
	case "struct", "map":
		return "object"
	case "bool":
		return "boolean"
	}
	return goKind
}

func monitorPage(c *gin.Context) (ports.MonitorPage, error) {
	page := ports.MonitorPage{After: c.Query("cursor")}
	if raw := c.Query("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			return page, monitor.InvalidField("limit", monitor.FieldOutOfRange, "limit must be an integer from 1 to 200")
		}
		page.Limit = limit
	}
	return page, nil
}

func (h MonitorHandler) List(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := monitorPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	includeArchived := c.Query("include_archived") == "true"
	items, next, err := h.Service.List(c.Request.Context(), c.Param("tenantId"), includeArchived, page)
	if err != nil {
		h.failure(c, err)
		return
	}
	if items == nil {
		items = []service.MonitorView{}
	}
	c.JSON(http.StatusOK, gin.H{"monitors": items, "next_cursor": nextCursor(next)})
}

func (h MonitorHandler) Create(c *gin.Context) {
	var cmd service.MonitorCommand
	if err := decodeMonitorCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	if cmd.ExpectedVersion != 0 {
		h.failure(c, monitor.InvalidField("expected_version", monitor.FieldNotAllowed, "expected_version is not accepted on create"))
		return
	}
	out, err := h.Service.Create(c.Request.Context(), c.Param("tenantId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusCreated, out)
}

func (h MonitorHandler) Get(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	out, err := h.Service.Get(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) Update(c *gin.Context) {
	var cmd service.MonitorCommand
	if err := decodeMonitorCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	if cmd.Enabled != nil {
		h.failure(c, monitor.InvalidField("enabled", monitor.FieldNotAllowed, "enabled is not accepted on update; use the enable and disable actions"))
		return
	}
	out, err := h.Service.Update(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) status(c *gin.Context, run func(cmd service.MonitorStatusCommand) (service.MonitorView, error)) {
	var cmd service.MonitorStatusCommand
	if err := decodeMonitorCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	out, err := run(cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) Enable(c *gin.Context) {
	h.status(c, func(cmd service.MonitorStatusCommand) (service.MonitorView, error) {
		return h.Service.Enable(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), cmd)
	})
}

func (h MonitorHandler) Disable(c *gin.Context) {
	h.status(c, func(cmd service.MonitorStatusCommand) (service.MonitorView, error) {
		return h.Service.Disable(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), cmd)
	})
}

func (h MonitorHandler) Archive(c *gin.Context) {
	h.status(c, func(cmd service.MonitorStatusCommand) (service.MonitorView, error) {
		return h.Service.Archive(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), cmd)
	})
}

// submitted writes a replay submission: 202 for a new job, 200 when the
// Idempotency-Key matched an earlier identical submission.
func (h MonitorHandler) submitted(c *gin.Context, out service.MonitorReplayJobView, created bool, err error) {
	if err != nil {
		h.failure(c, err)
		return
	}
	c.Header("Location", out.Links["self"])
	status := http.StatusAccepted
	if !created {
		status = http.StatusOK
	}
	c.JSON(status, out)
}

// DryRun queues a dry run of an unsaved spec (asynchronous).
func (h MonitorHandler) DryRun(c *gin.Context) {
	var cmd service.MonitorReplayCommand
	if err := decodeMonitorCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	out, created, err := h.Service.SubmitDryRun(c.Request.Context(), c.Param("tenantId"), cmd, c.GetHeader("Idempotency-Key"))
	h.submitted(c, out, created, err)
}

// Replay queues a replay of a saved monitor (asynchronous).
func (h MonitorHandler) Replay(c *gin.Context) {
	var cmd service.MonitorReplayCommand
	if err := decodeMonitorCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	out, created, err := h.Service.SubmitReplay(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), cmd, c.GetHeader("Idempotency-Key"))
	h.submitted(c, out, created, err)
}

func (h MonitorHandler) ListReplays(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := monitorPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListReplayJobs(c.Request.Context(), c.Param("tenantId"), c.Query("monitor_id"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"replays": items, "next_cursor": nextCursor(next)})
}

func (h MonitorHandler) GetReplay(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	out, err := h.Service.GetReplayJob(c.Request.Context(), c.Param("tenantId"), c.Param("jobId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) ListReplayEvents(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := monitorPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListReplayEvents(c.Request.Context(), c.Param("tenantId"), c.Param("jobId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": items, "next_cursor": nextCursor(next)})
}

func (h MonitorHandler) ListReplayWindows(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := monitorPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListReplayWindows(c.Request.Context(), c.Param("tenantId"), c.Param("jobId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"windows": items, "next_cursor": nextCursor(next)})
}

func (h MonitorHandler) CancelReplay(c *gin.Context) {
	out, err := h.Service.CancelReplayJob(c.Request.Context(), c.Param("tenantId"), c.Param("jobId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) ListEvaluations(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := monitorPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListEvaluations(c.Request.Context(), c.Param("tenantId"), c.Param("monitorId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	if items == nil {
		items = []monitor.Evaluation{}
	}
	c.JSON(http.StatusOK, gin.H{"evaluations": items, "next_cursor": nextCursor(next)})
}

func (h MonitorHandler) listSignals(c *gin.Context, monitorID string) {
	c.Header("Cache-Control", "private, no-store")
	page, err := monitorPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	filter := ports.MonitorSignalFilter{MonitorID: monitorID, State: c.Query("state"), Kind: c.Query("kind")}
	if monitorID == "" {
		// Tenant-wide: most recently updated first, optionally one monitor's.
		filter.MonitorID, filter.ByUpdated = c.Query("monitor_id"), true
	}
	items, next, err := h.Service.ListSignals(c.Request.Context(), c.Param("tenantId"), filter, page)
	if err != nil {
		h.failure(c, err)
		return
	}
	if items == nil {
		items = []monitor.Signal{}
	}
	c.JSON(http.StatusOK, gin.H{"signals": items, "next_cursor": nextCursor(next)})
}

// ListMonitorSignals lists one monitor's signals.
func (h MonitorHandler) ListMonitorSignals(c *gin.Context) { h.listSignals(c, c.Param("monitorId")) }

// ListTenantSignals lists the tenant's signals across monitors.
func (h MonitorHandler) ListTenantSignals(c *gin.Context) { h.listSignals(c, "") }

// SignalSummary serves the open-signal counts for navigation.
func (h MonitorHandler) SignalSummary(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	out, err := h.Service.SignalSummary(c.Request.Context(), c.Param("tenantId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) GetSignal(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	out, err := h.Service.GetSignal(c.Request.Context(), c.Param("tenantId"), c.Param("signalId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h MonitorHandler) Sources(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	out, err := h.Service.Sources(c.Request.Context(), c.Param("tenantId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// GetCaseSignalEvidence serves a monitor signal linked to a case, as it
// stood at as_of (default now): GET
// /v1/tenants/{tenantId}/cases/{caseId}/evidence/monitor-signals/{signalId}.
// Access is authorised by platformauth.CaseEvidence (owner "monitor").
func (h MonitorHandler) GetCaseSignalEvidence(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var asOf time.Time
	if raw := c.Query("as_of"); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			h.failure(c, monitor.InvalidField("as_of", monitor.FieldMalformed, "as_of must be an RFC 3339 timestamp"))
			return
		}
		asOf = t
	}
	out, err := h.Service.SignalAsOfForCase(c.Request.Context(), c.Param("tenantId"), c.Param("signalId"), asOf)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}
