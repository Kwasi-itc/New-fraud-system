package handlers

import (
	"encoding/json"
	"errors"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"io"
	"net/http"
	"strings"
)

type AdaptationHandler struct {
	Read     service.AdaptationService
	Review   service.AdaptationReviewService
	Runs     service.AdaptationRunService
	Setup    service.AdaptationSetupService
	Settings service.AdaptationSettingsService
}

// decodeAdaptationCommand reads exactly one JSON object with known fields only.
func decodeAdaptationCommand(c *gin.Context, limit int64, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil && decoder.Decode(new(any)) == io.EOF
}

func (h AdaptationHandler) writeCommand(c *gin.Context, raw json.RawMessage, created bool, err error) {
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

func (h AdaptationHandler) failure(c *gin.Context, err error) {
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
	case errors.As(err, &sql) && sql.Code == "42P01":
		c.JSON(503, gin.H{"error": gin.H{"code": "adaptation_unavailable", "message": "AI Assist storage is not installed. Apply the decision-service migrations."}})
	case errors.As(err, &sql) && sql.Code == "23505":
		c.JSON(409, gin.H{"error": gin.H{"code": "review_conflict", "message": "Another operation completed first. Refresh the proposal."}})
	default:
		writeAPIError(c, apiErrorSpec{Status: 503, Category: "adaptation"}, "adaptation_unavailable", "AI Assist is temporarily unavailable.", err)
	}
}
func (h AdaptationHandler) Handle(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	tenant := c.Param("tenantId")
	p, ok := auth.FromContext(c.Request.Context())
	if !ok || !p.IsHuman() || p.TenantID.String() != tenant {
		h.failure(c, auth.Forbidden())
		return
	}
	if v := c.Param("itemId"); v != "" && !a.ValidItemID(v) {
		h.failure(c, a.Invalid("Invalid setup item identifier."))
		return
	}
	for _, name := range []string{"runId", "proposalId", "requestId"} {
		if v := c.Param(name); v != "" {
			if id, e := uuid.Parse(v); e != nil || id == uuid.Nil {
				h.failure(c, a.Invalid("Invalid resource UUID."))
				return
			}
		}
	}
	path := c.FullPath()
	kind := ""
	list := false
	switch {
	case strings.HasSuffix(path, "/settings") && c.Request.Method == http.MethodPut:
		var body service.SettingsCommand
		if !decodeAdaptationCommand(c, 4096, &body) {
			h.failure(c, a.Invalid("Provide model_calls_enabled, expected_version and an optional reason."))
			return
		}
		raw, err := h.Settings.Put(c.Request.Context(), tenant, body)
		h.writeCommand(c, raw, false, err)
		return
	case strings.HasSuffix(path, "/settings"):
		raw, err := h.Settings.Get(c.Request.Context(), tenant)
		h.writeCommand(c, raw, false, err)
		return
	case strings.HasSuffix(path, "/settings/events"):
		raw, err := h.Settings.Events(c.Request.Context(), tenant, c.Request.URL.Query())
		h.writeCommand(c, raw, false, err)
		return
	case strings.HasSuffix(path, "/decision") && c.Request.Method == http.MethodPost:
		var body *a.SetupDecision
		if !decodeAdaptationCommand(c, 8192, &body) || body == nil {
			h.failure(c, a.Invalid("Invalid setup item decision."))
			return
		}
		raw, err := h.Setup.Decide(c.Request.Context(), tenant, c.Param("proposalId"), c.Param("itemId"), c.GetHeader("Idempotency-Key"), *body)
		h.writeCommand(c, raw, false, err)
		return
	case strings.HasSuffix(path, "/setup-apply") && c.Request.Method == http.MethodPost:
		var body *a.SetupApply
		if !decodeAdaptationCommand(c, 1024, &body) || body == nil {
			h.failure(c, a.Invalid("Invalid setup apply command."))
			return
		}
		raw, created, err := h.Setup.Apply(c.Request.Context(), tenant, c.Param("proposalId"), c.GetHeader("Idempotency-Key"), *body)
		h.writeCommand(c, raw, created, err)
		return
	case strings.HasSuffix(path, "/reference-options"):
		kind = "reference_options"
	case strings.HasSuffix(path, "/run-requests") && c.Request.Method == http.MethodPost:
		var body *a.RunRequestCommand
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 32768))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || body == nil || decoder.Decode(new(any)) != io.EOF {
			h.failure(c, a.Invalid("Provide an empty object, window_start and window_end RFC3339 timestamps, or mode setup with an optional description."))
			return
		}
		raw, err := h.Runs.Request(c.Request.Context(), tenant, c.GetHeader("Idempotency-Key"), *body)
		if err != nil {
			h.failure(c, err)
			return
		}
		c.Data(http.StatusAccepted, "application/json", raw)
		return
	case c.Param("requestId") != "":
		kind = "run_request"
	case strings.HasSuffix(path, "/run-requests"):
		kind = "run_requests"
		list = true
	case strings.HasSuffix(path, "/summary"):
		kind = "summary"
	case strings.HasSuffix(path, "/approve-draft"), c.Request.Method == http.MethodPost:
		approve := strings.HasSuffix(path, "/approve-draft")
		var body struct {
			Revision    *int   `json:"revision"`
			Expected    *int   `json:"expected_review_version"`
			Action      string `json:"action"`
			Reason      string `json:"reason_code"`
			Explanation string `json:"explanation"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 16384))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || body.Revision == nil || body.Expected == nil {
			h.failure(c, a.Invalid("Invalid review command."))
			return
		}
		cmd := a.Command{Revision: *body.Revision, ExpectedReviewVersion: *body.Expected, Action: body.Action, ReasonCode: body.Reason, Explanation: body.Explanation}
		raw, created, err := h.Review.Execute(c.Request.Context(), tenant, c.Param("proposalId"), c.GetHeader("Idempotency-Key"), cmd, approve)
		if err != nil {
			h.failure(c, err)
			return
		}
		status := 200
		if created {
			status = 201
		}
		c.Data(status, "application/json", raw)
		return
	case strings.HasSuffix(path, "/events"):
		kind = "events"
	case strings.HasSuffix(path, "/attempts"):
		kind = "attempts"
	case strings.HasSuffix(path, "/feedback"):
		kind = "feedback"
		list = true
	case c.Param("evidenceId") != "":
		kind = "evidence_record"
	case strings.HasSuffix(path, "/evidence"):
		kind = "evidence"
	case c.Param("observationId") != "":
		kind = "observation"
	case strings.HasSuffix(path, "/observations"):
		kind = "observations"
		list = true
	case c.Param("proposalId") != "":
		kind = "proposal"
	case strings.HasSuffix(path, "/proposals") && c.Param("runId") != "":
		kind = "run_proposals"
	case strings.HasSuffix(path, "/proposals"):
		kind = "proposals"
		list = true
	case c.Param("runId") != "":
		kind = "run"
	default:
		kind = "runs"
		list = true
	}
	f, err := a.ParseFilter(tenant, kind, c.Request.URL.Query())
	if err != nil {
		h.failure(c, err)
		return
	}
	f.RunID = c.Param("runId")
	if kind == "run_request" {
		f.RunID = c.Param("requestId")
	}
	f.ProposalID = c.Param("proposalId")
	f.ObservationID = c.Param("observationId")
	f.EvidenceID = c.Param("evidenceId")
	for _, key := range []string{"run_id", "scenario_id"} {
		if v := f.Values.Get(key); v != "" {
			if _, e := uuid.Parse(v); e != nil {
				h.failure(c, a.Invalid("Invalid filter UUID."))
				return
			}
		}
	}
	if list {
		page, e := h.Read.List(c.Request.Context(), tenant, f)
		if e != nil {
			h.failure(c, e)
			return
		}
		c.JSON(200, gin.H{kind: page.Items, "pagination": page.Pagination})
		return
	}
	raw, e := h.Read.Detail(c.Request.Context(), tenant, f)
	if e != nil {
		h.failure(c, e)
		return
	}
	c.Data(200, "application/json", raw)
}
