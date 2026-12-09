package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// TrainingExclusionHandler serves the analyst training-exclusion API.
type TrainingExclusionHandler struct {
	Service   service.TrainingExclusionService
	Backfills service.TrainingExclusionBackfillService
}

const trainingExclusionMaxBody = 8 << 10

type trainingExclusionResponse struct {
	ID                  string     `json:"id"`
	TenantID            string     `json:"tenant_id"`
	Scope               string     `json:"scope"`
	ObjectType          string     `json:"object_type"`
	ObjectID            string     `json:"object_id,omitempty"`
	EntityField         string     `json:"entity_field,omitempty"`
	EntityValue         string     `json:"entity_value,omitempty"`
	TimeField           string     `json:"time_field,omitempty"`
	PeriodStart         *time.Time `json:"period_start,omitempty"`
	PeriodEnd           *time.Time `json:"period_end,omitempty"`
	Source              string     `json:"source"`
	SourceRef           string     `json:"source_ref"`
	ReasonCode          string     `json:"reason_code"`
	Note                string     `json:"note,omitempty"`
	DecisionID          string     `json:"decision_id,omitempty"`
	CaseID              string     `json:"case_id,omitempty"`
	ActorID             string     `json:"actor_id,omitempty"`
	ExcludedAt          time.Time  `json:"excluded_at"`
	Active              bool       `json:"active"`
	Reversible          bool       `json:"reversible"`
	ReversedAt          *time.Time `json:"reversed_at,omitempty"`
	ReversedBy          string     `json:"reversed_by,omitempty"`
	ReversalNote        string     `json:"reversal_note,omitempty"`
	ReversalOperationID string     `json:"reversal_operation_id,omitempty"`
	ChangeSeq           *int64     `json:"change_seq"`
}

func adaptTrainingExclusion(item training.Exclusion) trainingExclusionResponse {
	return trainingExclusionResponse{
		ID: item.ID, TenantID: item.TenantID, Scope: item.Scope, ObjectType: item.ObjectType, ObjectID: item.ObjectID,
		EntityField: item.EntityField, EntityValue: item.EntityValue, TimeField: item.TimeField,
		PeriodStart: item.PeriodStart, PeriodEnd: item.PeriodEnd, Source: item.Source, SourceRef: item.SourceRef,
		ReasonCode: item.ReasonCode, Note: item.Note, DecisionID: item.DecisionID, CaseID: item.CaseID, ActorID: item.ActorID,
		ExcludedAt: item.ExcludedAt, Active: item.Active(), Reversible: training.Reversible(item.Source),
		ReversedAt: item.ReversedAt, ReversedBy: item.ReversedBy, ReversalNote: item.ReversalNote,
		ReversalOperationID: item.ReversalOperationID, ChangeSeq: item.ChangeSeq,
	}
}

func (h TrainingExclusionHandler) failure(c *gin.Context, err error) {
	var domainErr *training.Error
	var authErr *auth.Error
	var sqlErr *pgconn.PgError
	var activeBackfill *service.ActiveBackfillError
	switch {
	case errors.As(err, &domainErr):
		c.JSON(domainErr.Status, gin.H{"error": gin.H{"code": domainErr.Code, "message": domainErr.Message}})
	case errors.As(err, &authErr):
		c.JSON(authErr.Code, gin.H{"error": gin.H{"code": "authorization_denied", "message": authErr.Message}})
	case errors.As(err, &activeBackfill):
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": "training_exclusion_backfill_active",
			"message": "A training exclusion backfill is already queued or running for the tenant.",
			"details": gin.H{"backfill_id": activeBackfill.Active.ID, "status": activeBackfill.Active.Status}}})
	case errors.Is(err, service.ErrTrainingExclusionModelUnavailable):
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "training_exclusions"}, "data_model_unavailable", "The tenant data model could not be read to validate the exclusion.", err)
	case errors.As(err, &sqlErr) && sqlErr.Code == "23505":
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": "conflict", "message": "A concurrent operation used the same identifier."}})
	case errors.As(err, &sqlErr) && sqlErr.Code == "42P01":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "training_exclusions_unavailable", "message": "Training exclusion storage is not installed. Apply the decision-engine migrations."}})
	default:
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "training_exclusions"}, "training_exclusions_unavailable", "Training exclusions are temporarily unavailable.", err)
	}
}

func decodeStrict(c *gin.Context, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, trainingExclusionMaxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return training.Invalid("Request body must be a single JSON object with only documented fields.")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return training.Invalid("Request body must contain one JSON object.")
	}
	return nil
}

func (h TrainingExclusionHandler) ExcludeRecord(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd training.RecordCommand
	if err := decodeStrict(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	item, created, err := h.Service.ExcludeRecord(c.Request.Context(), c.Param("tenantId"), cmd)
	h.respondCreate(c, item, created, err)
}

func (h TrainingExclusionHandler) ExcludeAccountPeriod(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd training.AccountPeriodCommand
	if err := decodeStrict(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	item, created, err := h.Service.ExcludeAccountPeriod(c.Request.Context(), c.Param("tenantId"), cmd)
	h.respondCreate(c, item, created, err)
}

func (h TrainingExclusionHandler) respondCreate(c *gin.Context, item training.Exclusion, created bool, err error) {
	if err != nil {
		h.failure(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{"training_exclusion": adaptTrainingExclusion(item), "replayed": !created})
}

func (h TrainingExclusionHandler) Reverse(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd training.ReverseCommand
	if err := decodeStrict(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	item, replayed, err := h.Service.Reverse(c.Request.Context(), c.Param("tenantId"), c.Param("exclusionId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_exclusion": adaptTrainingExclusion(item), "replayed": replayed})
}

func (h TrainingExclusionHandler) Get(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	item, err := h.Service.Get(c.Request.Context(), c.Param("tenantId"), c.Param("exclusionId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"training_exclusion": adaptTrainingExclusion(item)})
}

func (h TrainingExclusionHandler) List(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	filter := training.ListFilter{
		ObjectType: strings.TrimSpace(c.Query("object_type")),
		ObjectID:   strings.TrimSpace(c.Query("object_id")),
		Source:     strings.TrimSpace(c.Query("source")),
	}
	if raw := c.Query("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 {
			h.failure(c, training.Invalid("limit must be a positive integer."))
			return
		}
		filter.Limit = limit
	}
	if raw := c.Query("active"); raw != "" {
		active, err := strconv.ParseBool(raw)
		if err != nil {
			h.failure(c, training.Invalid("active must be true or false."))
			return
		}
		filter.Active = &active
	}
	if raw := c.Query("cursor"); raw != "" {
		cursor, err := decodeTrainingExclusionCursor(raw)
		if err != nil {
			h.failure(c, err)
			return
		}
		filter.Cursor = cursor
	}
	page, err := h.Service.List(c.Request.Context(), c.Param("tenantId"), filter)
	if err != nil {
		h.failure(c, err)
		return
	}
	items := make([]trainingExclusionResponse, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, adaptTrainingExclusion(item))
	}
	body := gin.H{"training_exclusions": items, "next_cursor": nil}
	if page.NextCursor != nil {
		body["next_cursor"] = encodeTrainingExclusionCursor(*page.NextCursor)
	}
	c.JSON(http.StatusOK, body)
}

func encodeTrainingExclusionCursor(cursor training.ListCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(cursor.ExcludedAt.UTC().Format(time.RFC3339Nano) + "|" + cursor.ID))
}

func decodeTrainingExclusionCursor(raw string) (*training.ListCursor, error) {
	invalid := training.Invalid("cursor is invalid.")
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, invalid
	}
	at, id, ok := strings.Cut(string(decoded), "|")
	if !ok {
		return nil, invalid
	}
	excludedAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, invalid
	}
	if parsed, err := uuid.Parse(id); err != nil || parsed == uuid.Nil {
		return nil, invalid
	}
	return &training.ListCursor{ExcludedAt: excludedAt, ID: id}, nil
}

type trainingExclusionBackfillResponse struct {
	ID              string     `json:"id"`
	TenantID        string     `json:"tenant_id"`
	OperationID     string     `json:"operation_id"`
	Status          string     `json:"status"`
	RequestedBy     string     `json:"requested_by"`
	UpperBound      time.Time  `json:"upper_bound"`
	CursorOutcome   string     `json:"cursor_outcome,omitempty"`
	CursorCreatedAt *time.Time `json:"cursor_created_at,omitempty"`
	ScannedCount    int64      `json:"scanned_count"`
	InsertedCount   int64      `json:"inserted_count"`
	Batches         int        `json:"batches"`
	FailedAttempts  int        `json:"failed_attempts"`
	LastError       string     `json:"last_error,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

func adaptTrainingExclusionBackfill(b training.Backfill) trainingExclusionBackfillResponse {
	return trainingExclusionBackfillResponse{ID: b.ID, TenantID: b.TenantID, OperationID: b.OperationID, Status: b.Status,
		RequestedBy: b.RequestedBy, UpperBound: b.UpperBound, CursorOutcome: b.CursorOutcome, CursorCreatedAt: b.CursorCreatedAt,
		ScannedCount: b.ScannedCount, InsertedCount: b.InsertedCount, Batches: b.Batches, FailedAttempts: b.Attempts,
		LastError: b.LastError, CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt, StartedAt: b.StartedAt, CompletedAt: b.CompletedAt}
}

// StartBackfill serves POST .../training-exclusions/backfills: 202 with the
// queued backfill, 200 for a replay of the same operation_id, 409
// training_exclusion_backfill_active when another backfill is active.
func (h TrainingExclusionHandler) StartBackfill(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd training.BackfillCommand
	if err := decodeStrict(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	item, created, err := h.Backfills.Start(c.Request.Context(), c.Param("tenantId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
	}
	c.JSON(status, gin.H{"backfill": adaptTrainingExclusionBackfill(item), "replayed": !created})
}

func (h TrainingExclusionHandler) GetBackfill(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	item, err := h.Backfills.Get(c.Request.Context(), c.Param("tenantId"), c.Param("backfillId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"backfill": adaptTrainingExclusionBackfill(item)})
}

// ListBackfills returns the tenant's most recent backfills (at most 50).
func (h TrainingExclusionHandler) ListBackfills(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	items, err := h.Backfills.List(c.Request.Context(), c.Param("tenantId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	out := make([]trainingExclusionBackfillResponse, len(items))
	for i, item := range items {
		out[i] = adaptTrainingExclusionBackfill(item)
	}
	c.JSON(http.StatusOK, gin.H{"backfills": out})
}
