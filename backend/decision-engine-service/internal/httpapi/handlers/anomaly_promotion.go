package handlers

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

// Phase 5 routes: training settings, training requests (reads for people,
// claim / heartbeat / complete for the trainer), candidate evaluations and
// comparisons, approvals, and the approximate backfill.

type anomalyTrainingRequestResponse struct {
	ID                  string          `json:"id"`
	FeatureSetVersionID string          `json:"feature_set_version_id"`
	AliasID             *string         `json:"alias_id"`
	Status              string          `json:"status"`
	WindowStart         time.Time       `json:"window_start"`
	WindowEnd           time.Time       `json:"window_end"`
	RequestedAt         time.Time       `json:"requested_at"`
	RequestedBy         string          `json:"requested_by"`
	Parameters          json.RawMessage `json:"parameters"`
	FirstModel          bool            `json:"first_model"`
	Approximate         bool            `json:"approximate"`
	Attempts            int             `json:"attempts"`
	MaxAttempts         int             `json:"max_attempts"`
	ClaimedAt           *time.Time      `json:"claimed_at"`
	ClaimedBy           *string         `json:"claimed_by"`
	// LeaseToken is returned to the trainer only (claim, heartbeat,
	// complete); people's reads never see it.
	LeaseToken     string     `json:"lease_token,omitempty"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at"`
	HeartbeatAt    *time.Time `json:"heartbeat_at"`
	FinishedAt     *time.Time `json:"finished_at"`
	ResultModelID  *string    `json:"result_model_id"`
	OutcomeCode    *string    `json:"outcome_code"`
	OutcomeDetail  *string    `json:"outcome_detail"`
	RowsUsed       *int64     `json:"rows_used"`
	RowsExcluded   *int64     `json:"rows_excluded"`
	// ShadowState (additive, people's reads of a completed request): the
	// result model's shadow_state; "not_shadowing" means the request
	// succeeded but its model never entered shadow (ShadowStateReason).
	ShadowState       string `json:"shadow_state,omitempty"`
	ShadowStateReason string `json:"shadow_state_reason,omitempty"`
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func adaptTrainingRequest(r anomaly.TrainingRequest, withToken bool) anomalyTrainingRequestResponse {
	out := anomalyTrainingRequestResponse{ID: r.ID, FeatureSetVersionID: r.FeatureSetVersionID, AliasID: optional(r.AliasID), Status: r.Status,
		WindowStart: r.WindowStart, WindowEnd: r.WindowEnd, RequestedAt: r.RequestedAt, RequestedBy: r.RequestedBy, Parameters: r.Parameters,
		FirstModel: r.FirstModel, Approximate: r.Approximate, Attempts: r.Attempts, MaxAttempts: r.MaxAttempts, ClaimedAt: r.ClaimedAt,
		ClaimedBy: optional(r.ClaimedBy), LeaseExpiresAt: r.ClaimExpiresAt, HeartbeatAt: r.HeartbeatAt, FinishedAt: r.FinishedAt,
		ResultModelID: optional(r.ResultModelID), OutcomeCode: optional(r.OutcomeCode), OutcomeDetail: optional(r.OutcomeDetail),
		RowsUsed: r.RowsUsed, RowsExcluded: r.RowsExcluded, ShadowState: r.ResultShadowState, ShadowStateReason: r.ResultShadowReason}
	if len(out.Parameters) == 0 {
		out.Parameters = json.RawMessage(`{}`)
	}
	if withToken {
		out.LeaseToken = r.ClaimToken
	}
	return out
}

type anomalyEvaluationResponse struct {
	ModelID             string     `json:"model_id"`
	AliasID             string     `json:"alias_id"`
	FeatureSetVersionID string     `json:"feature_set_version_id"`
	Status              string     `json:"status"`
	ShadowStartedAt     time.Time  `json:"shadow_started_at"`
	EvaluatedAt         *time.Time `json:"evaluated_at"`
	OutcomeReason       *string    `json:"outcome_reason"`
	ApprovalID          *string    `json:"approval_id"`
	ComparedModelID     *string    `json:"compared_model_id"`
	SampleSize          *int       `json:"sample_size"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

func adaptEvaluation(e anomaly.CandidateEvaluation) anomalyEvaluationResponse {
	return anomalyEvaluationResponse{ModelID: e.ModelID, AliasID: e.AliasID, FeatureSetVersionID: e.FeatureSetVersionID, Status: e.Status,
		ShadowStartedAt: e.ShadowStartedAt, EvaluatedAt: e.EvaluatedAt, OutcomeReason: optional(e.OutcomeReason),
		ApprovalID: optional(e.ApprovalID), ComparedModelID: optional(e.ComparedModelID), SampleSize: e.SampleSize, UpdatedAt: e.UpdatedAt}
}

type anomalyBackfillResponse struct {
	ID                  string           `json:"id"`
	FeatureSetVersionID string           `json:"feature_set_version_id"`
	Status              string           `json:"status"`
	WindowStart         time.Time        `json:"window_start"`
	WindowEnd           time.Time        `json:"window_end"`
	CursorCreatedAt     *time.Time       `json:"cursor_created_at"`
	DecisionsScanned    int64            `json:"decisions_scanned"`
	RowsWritten         int64            `json:"rows_written"`
	RowsSkipped         map[string]int64 `json:"rows_skipped"`
	RequestedAt         time.Time        `json:"requested_at"`
	RequestedBy         string           `json:"requested_by"`
	StartedAt           *time.Time       `json:"started_at"`
	FinishedAt          *time.Time       `json:"finished_at"`
	Error               *string          `json:"error"`
	UpdatedAt           time.Time        `json:"updated_at"`
}

func adaptBackfill(b anomaly.Backfill) anomalyBackfillResponse {
	skipped := b.RowsSkipped
	if skipped == nil {
		skipped = map[string]int64{}
	}
	return anomalyBackfillResponse{ID: b.ID, FeatureSetVersionID: b.FeatureSetVersionID, Status: b.Status, WindowStart: b.WindowStart,
		WindowEnd: b.WindowEnd, CursorCreatedAt: b.CursorCreatedAt, DecisionsScanned: b.DecisionsScanned, RowsWritten: b.RowsWritten,
		RowsSkipped: skipped, RequestedAt: b.RequestedAt, RequestedBy: b.RequestedBy, StartedAt: b.StartedAt, FinishedAt: b.FinishedAt,
		Error: optional(b.Error), UpdatedAt: b.UpdatedAt}
}

// --- settings -----------------------------------------------------------------------

func (h AnomalyHandler) GetTenantTrainingSettings(c *gin.Context) { h.getSettings(c, "") }

func (h AnomalyHandler) PutTenantTrainingSettings(c *gin.Context) { h.putSettings(c, "") }

func (h AnomalyHandler) GetFeatureSetTrainingSettings(c *gin.Context) {
	h.getSettings(c, c.Param("featureSetId"))
}

func (h AnomalyHandler) PutFeatureSetTrainingSettings(c *gin.Context) {
	h.putSettings(c, c.Param("featureSetId"))
}

func (h AnomalyHandler) getSettings(c *gin.Context, featureSetID string) {
	c.Header("Cache-Control", "private, no-store")
	view, err := h.Service.GetTrainingSettings(c.Request.Context(), c.Param("tenantId"), featureSetID)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_settings": view})
}

func (h AnomalyHandler) putSettings(c *gin.Context, featureSetID string) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.PutTrainingSettingsCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	view, err := h.Service.PutTrainingSettings(c.Request.Context(), c.Param("tenantId"), featureSetID, cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_settings": view})
}

func (h AnomalyHandler) SetAliasTrainingSource(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.AliasTrainingSourceCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	a, err := h.Service.SetAliasTrainingSource(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"alias": adaptAlias(a)})
}

// --- training requests (people) -------------------------------------------------------

func (h AnomalyHandler) ListTrainingRequests(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListTrainingRequests(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	out := make([]anomalyTrainingRequestResponse, 0, len(items))
	for _, r := range items {
		out = append(out, adaptTrainingRequest(r, false))
	}
	c.JSON(http.StatusOK, gin.H{"training_requests": out, "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetTrainingRequest(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	r, err := h.Service.GetTrainingRequest(c.Request.Context(), c.Param("tenantId"), c.Param("requestId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_request": adaptTrainingRequest(r, false)})
}

// --- trainer protocol -------------------------------------------------------------------

// ClaimTrainingRequest answers 200 with the claimed request and its feature
// set version, or 204 when nothing is pending for the tenant.
func (h AnomalyHandler) ClaimTrainingRequest(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.ClaimTrainingCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	assignment, found, err := h.Service.ClaimTrainingRequest(c.Request.Context(), c.Param("tenantId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	if !found {
		c.Status(http.StatusNoContent)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_request": adaptTrainingRequest(assignment.Request, true),
		"feature_set_version": adaptVersion(assignment.Version)})
}

func (h AnomalyHandler) HeartbeatTrainingRequest(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.HeartbeatCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	r, err := h.Service.HeartbeatTrainingRequest(c.Request.Context(), c.Param("tenantId"), c.Param("requestId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_request": adaptTrainingRequest(r, true)})
}

func (h AnomalyHandler) CompleteTrainingRequest(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.CompleteTrainingCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	r, err := h.Service.CompleteTrainingRequest(c.Request.Context(), c.Param("tenantId"), c.Param("requestId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_request": adaptTrainingRequest(r, true)})
}

// --- candidates and approvals -------------------------------------------------------------

func (h AnomalyHandler) ListAliasCandidates(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListAliasCandidates(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"candidates": mapSlice(items, adaptEvaluation), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetCandidateComparison(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	result, err := h.Service.GetCandidateComparison(c.Request.Context(), c.Param("tenantId"), c.Param("modelId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	var comparison any
	if len(result.Comparison) > 0 {
		comparison = result.Comparison
	}
	c.JSON(http.StatusOK, gin.H{"evaluation": adaptEvaluation(result.Evaluation), "comparison": comparison, "provisional": result.Provisional})
}

func (h AnomalyHandler) ListComparisonDisagreements(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListComparisonDisagreements(c.Request.Context(), c.Param("tenantId"), c.Param("modelId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"disagreements": items, "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) ListOpenApprovals(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	items, err := h.Service.ListOpenApprovals(c.Request.Context(), c.Param("tenantId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	out := make([]anomalyApprovalResponse, 0, len(items))
	for _, a := range items {
		out = append(out, adaptApproval(a, false))
	}
	c.JSON(http.StatusOK, gin.H{"approvals": out})
}

func (h AnomalyHandler) ListAliasApprovals(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListAliasApprovals(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	out := make([]anomalyApprovalResponse, 0, len(items))
	for _, a := range items {
		out = append(out, adaptApproval(a, false))
	}
	c.JSON(http.StatusOK, gin.H{"approvals": out, "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetApproval(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	a, err := h.Service.GetApproval(c.Request.Context(), c.Param("tenantId"), c.Param("approvalId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"approval": adaptApproval(a, true)})
}

func (h AnomalyHandler) ApproveCandidate(c *gin.Context) {
	h.aliasChange(c, func(cmd service.AliasChangeCommand) (service.AliasChangeResult, error) {
		if cmd.ModelID != "" {
			return service.AliasChangeResult{}, anomaly.Invalid("model_id is not accepted: the approval names the model")
		}
		return h.Service.ApproveCandidate(c.Request.Context(), c.Param("tenantId"), c.Param("approvalId"),
			service.ApproveCandidateCommand{Note: cmd.Note, ExpectedRevision: cmd.ExpectedRevision})
	})
}

func (h AnomalyHandler) RejectCandidate(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.RejectCandidateCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	a, err := h.Service.RejectCandidate(c.Request.Context(), c.Param("tenantId"), c.Param("approvalId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"approval": adaptApproval(a, false)})
}

// --- backfills ------------------------------------------------------------------------------

func (h AnomalyHandler) CreateBackfill(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var body struct{}
	if c.Request.ContentLength != 0 {
		if err := decodeAnomalyCommand(c, &body); err != nil {
			h.failure(c, err)
			return
		}
	}
	b, err := h.Service.CreateBackfill(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"backfill": adaptBackfill(b)})
}

func (h AnomalyHandler) ListBackfills(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListBackfills(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"backfills": mapSlice(items, adaptBackfill), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetBackfill(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	b, err := h.Service.GetBackfill(c.Request.Context(), c.Param("tenantId"), c.Param("backfillId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"backfill": adaptBackfill(b)})
}
