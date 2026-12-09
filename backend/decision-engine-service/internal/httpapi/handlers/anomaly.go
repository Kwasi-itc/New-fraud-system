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

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// AnomalyHandler serves the anomaly model registry API.
type AnomalyHandler struct {
	Service service.AnomalyRegistryService
}

const anomalyMaxCommandBody = 256 << 10

// Trainer submission headers.
const (
	HeaderAnomalyChecksum            = "Anomaly-Artifact-Checksum"
	HeaderAnomalyFeatureSetVersionID = "Anomaly-Feature-Set-Version-Id"
	HeaderAnomalyTrainingRequestID   = "Anomaly-Training-Request-Id"
	// HeaderAnomalyLeaseToken carries the claim's lease token with a
	// submission for a training request (the body is the artifact, so the
	// token cannot travel in JSON as it does for heartbeat and complete). It
	// is a credential: never logged or echoed.
	HeaderAnomalyLeaseToken = "Anomaly-Lease-Token"
)

// anomalyConflictCodes are the domain error codes answered with 409.
var anomalyConflictCodes = map[string]bool{
	"conflict": true, anomaly.CodeLeaseLost: true, anomaly.CodeTrainingRequestFinished: true,
	anomaly.CodeSubmissionConflict: true, anomaly.CodeTrainingRequestHasModel: true,
	anomaly.CodeSubmissionNotFound: true, anomaly.CodeSubmissionRejected: true,
}

func (h AnomalyHandler) failure(c *gin.Context, err error) {
	var domainErr *anomaly.Error
	var authErr *auth.Error
	var sqlErr *pgconn.PgError
	var stateErr *service.SubmissionStateError
	var settingsErr *anomaly.SettingsConflictError
	switch {
	case errors.As(err, &settingsErr):
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": settingsErr.Err.Code, "message": settingsErr.Err.Message,
			"conflicts": settingsErr.Conflicts, "conflicts_truncated": settingsErr.Truncated}})
	case errors.As(err, &stateErr):
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": stateErr.Err.Code, "message": stateErr.Err.Message,
			"submission": adaptSubmission(stateErr.Submission)}})
	case errors.As(err, &domainErr):
		status := http.StatusBadRequest
		switch {
		case anomalyConflictCodes[domainErr.Code]:
			status = http.StatusConflict
		case domainErr.Code == "not_found":
			status = http.StatusNotFound
		case domainErr.Code == "checksum_mismatch":
			status = http.StatusUnprocessableEntity
		}
		body := gin.H{"code": domainErr.Code, "message": domainErr.Message}
		if len(domainErr.Details) > 0 {
			body["details"] = domainErr.Details
		}
		c.JSON(status, gin.H{"error": body})
	case errors.As(err, &authErr):
		c.JSON(authErr.Code, gin.H{"error": gin.H{"code": "authorization_denied", "message": authErr.Message}})
	case errors.Is(err, service.ErrAnomalyModelUnavailable):
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "anomaly_models"}, "data_model_unavailable", "The tenant data model could not be read to validate the command.", err)
	case errors.As(err, &sqlErr) && sqlErr.Code == "23505":
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": "conflict", "message": "A concurrent operation created the same object."}})
	case errors.As(err, &sqlErr) && sqlErr.Code == "42P01":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "anomaly_registry_unavailable", "message": "Anomaly registry storage is not installed. Apply the decision-engine migrations."}})
	default:
		writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "anomaly_models"}, "anomaly_registry_unavailable", "The anomaly registry is temporarily unavailable.", err)
	}
}

func decodeAnomalyCommand(c *gin.Context, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, anomalyMaxCommandBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return anomaly.Invalid("request body must be a single JSON object with only documented fields")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return anomaly.Invalid("request body must contain one JSON object")
	}
	return nil
}

func anomalyPage(c *gin.Context) (ports.AnomalyPage, error) {
	page := ports.AnomalyPage{After: c.Query("cursor")}
	if raw := c.Query("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			return page, anomaly.Invalid("limit must be an integer from 1 to 200")
		}
		page.Limit = limit
	}
	return page, nil
}

func nextCursor(next string) any {
	if next == "" {
		return nil
	}
	return next
}

// --- response shapes ---------------------------------------------------------

type anomalyFeatureSetResponse struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	ObjectType    string    `json:"object_type"`
	Description   string    `json:"description,omitempty"`
	LatestVersion int       `json:"latest_version"`
	CreatedAt     time.Time `json:"created_at"`
	CreatedBy     string    `json:"created_by"`
	// Additive: optimistic-concurrency revision of the set's name and
	// description, and the last metadata update.
	Revision  int64      `json:"revision"`
	UpdatedAt *time.Time `json:"updated_at"`
	UpdatedBy string     `json:"updated_by,omitempty"`
}

type anomalyFeatureSetEventResponse struct {
	Revision            int64     `json:"revision"`
	Action              string    `json:"action"`
	PreviousName        string    `json:"previous_name"`
	Name                string    `json:"name"`
	PreviousDescription string    `json:"previous_description,omitempty"`
	Description         string    `json:"description,omitempty"`
	ActorType           string    `json:"actor_type"`
	ActorID             string    `json:"actor_id"`
	Reason              string    `json:"reason,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
}

func adaptFeatureSetEvent(e anomaly.FeatureSetEvent) anomalyFeatureSetEventResponse {
	return anomalyFeatureSetEventResponse{Revision: e.Revision, Action: e.Action, PreviousName: e.PreviousName, Name: e.Name,
		PreviousDescription: e.PreviousDescription, Description: e.Description, ActorType: e.ActorType, ActorID: e.ActorID,
		Reason: e.Reason, CreatedAt: e.CreatedAt}
}

type anomalyBindingResponse struct {
	ModelRevision string    `json:"model_revision"`
	Source        string    `json:"source"`
	ValidatedAt   time.Time `json:"validated_at"`
	ValidatedBy   string    `json:"validated_by"`
}

type anomalyVersionResponse struct {
	ID             string            `json:"id"`
	FeatureSetID   string            `json:"feature_set_id"`
	FeatureSetName string            `json:"feature_set_name"`
	Version        int               `json:"version"`
	ObjectType     string            `json:"object_type"`
	ModelRevision  string            `json:"model_revision"`
	Features       []anomaly.Feature `json:"features"`
	InputNames     []string          `json:"input_names"`
	ContentHash    string            `json:"content_hash"`
	// Additive: the version's own description (immutable, not hashed).
	Description     string                   `json:"description,omitempty"`
	Status          string                   `json:"status"`
	StatusReason    string                   `json:"status_reason,omitempty"`
	StatusChangedAt time.Time                `json:"status_changed_at"`
	StatusChangedBy string                   `json:"status_changed_by"`
	Bindings        []anomalyBindingResponse `json:"bindings"`
	CreatedAt       time.Time                `json:"created_at"`
	CreatedBy       string                   `json:"created_by"`
}

type anomalyAliasResponse struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	ObjectType    string    `json:"object_type"`
	Description   string    `json:"description,omitempty"`
	ActiveModelID *string   `json:"active_model_id"`
	FeatureSetID  *string   `json:"feature_set_id"`
	Revision      int64     `json:"revision"`
	CreatedAt     time.Time `json:"created_at"`
	CreatedBy     string    `json:"created_by"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type anomalyEventResponse struct {
	ID          string    `json:"id"`
	Revision    int64     `json:"revision"`
	Action      string    `json:"action"`
	FromModelID string    `json:"from_model_id,omitempty"`
	ToModelID   string    `json:"to_model_id,omitempty"`
	ApprovalID  string    `json:"approval_id,omitempty"`
	ActorType   string    `json:"actor_type"`
	ActorID     string    `json:"actor_id"`
	Reason      string    `json:"reason,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

type anomalyApprovalResponse struct {
	ID              string     `json:"id"`
	AliasID         string     `json:"alias_id"`
	ModelID         string     `json:"model_id"`
	PreviousModelID string     `json:"previous_model_id,omitempty"`
	Reason          string     `json:"reason"`
	Status          string     `json:"status"`
	RequestedAt     time.Time  `json:"requested_at"`
	RequestedBy     string     `json:"requested_by"`
	DecidedAt       *time.Time `json:"decided_at,omitempty"`
	DecidedBy       string     `json:"decided_by,omitempty"`
	DecisionNote    string     `json:"decision_note,omitempty"`
	DecisionReason  string     `json:"decision_reason,omitempty"`
	// Names for the reviewer (additive; present on the approval reads:
	// inbox, alias approvals, single approval).
	AliasName           string `json:"alias_name,omitempty"`
	ObjectType          string `json:"object_type,omitempty"`
	FeatureSetID        string `json:"feature_set_id,omitempty"`
	FeatureSetName      string `json:"feature_set_name,omitempty"`
	FeatureSetVersionID string `json:"feature_set_version_id,omitempty"`
	FeatureSetVersion   int    `json:"feature_set_version,omitempty"`
	// Comparison is the gate record (only on the single-approval read).
	Comparison json.RawMessage `json:"comparison,omitempty"`
}

func adaptApproval(a anomaly.Approval, withComparison bool) anomalyApprovalResponse {
	out := anomalyApprovalResponse{ID: a.ID, AliasID: a.AliasID, ModelID: a.ModelID, PreviousModelID: a.PreviousModelID, Reason: a.Reason,
		Status: a.Status, RequestedAt: a.RequestedAt, RequestedBy: a.RequestedBy, DecidedAt: a.DecidedAt, DecidedBy: a.DecidedBy,
		DecisionNote: a.DecisionNote, DecisionReason: a.DecisionReason, AliasName: a.AliasName, ObjectType: a.ObjectType,
		FeatureSetID: a.FeatureSetID, FeatureSetName: a.FeatureSetName, FeatureSetVersionID: a.FeatureSetVersionID,
		FeatureSetVersion: a.FeatureSetVersion}
	if withComparison && len(a.Comparison) > 0 {
		out.Comparison = a.Comparison
	}
	return out
}

type anomalyModelResponse struct {
	ID                  string          `json:"id"`
	FeatureSetVersionID string          `json:"feature_set_version_id"`
	Family              string          `json:"family"`
	Format              string          `json:"format"`
	ArtifactBytes       int             `json:"artifact_bytes"`
	Checksum            string          `json:"checksum"`
	SubmissionID        string          `json:"submission_id"`
	TrainingRequestID   string          `json:"training_request_id,omitempty"`
	TrainingMetadata    json.RawMessage `json:"training_metadata"`
	NumTrees            int             `json:"num_trees"`
	NumInputs           int             `json:"num_inputs"`
	NumNodes            int             `json:"num_nodes"`
	ParityVectors       int             `json:"parity_vectors"`
	ParityResult        json.RawMessage `json:"parity_result"`
	Status              string          `json:"status"`
	StatusReason        string          `json:"status_reason,omitempty"`
	ShadowAliasID       string          `json:"shadow_alias_id,omitempty"`
	Approximate         bool            `json:"approximate"`
	SubmittedAt         time.Time       `json:"submitted_at"`
	SubmittedBy         string          `json:"submitted_by"`
	StatusChangedAt     time.Time       `json:"status_changed_at"`
	StatusChangedBy     string          `json:"status_changed_by"`
	// ShadowState (additive): "shadowing" while the model is a shadow
	// candidate; "not_shadowing" when it was accepted but stored trained
	// without entering shadow (ShadowStateReason says why: no alias trains
	// its feature set, the alias scores another object type, or its version
	// was not active; "not_recorded" for models stored before the reason was
	// kept), so no gate will judge it. Omitted otherwise.
	ShadowState       string `json:"shadow_state,omitempty"`
	ShadowStateReason string `json:"shadow_state_reason,omitempty"`
}

type anomalySignalResponse struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	SubjectType   string          `json:"subject_type"`
	SubjectID     string          `json:"subject_id"`
	ModelRevision string          `json:"model_revision,omitempty"`
	Detail        json.RawMessage `json:"detail"`
	FirstSeenAt   time.Time       `json:"first_seen_at"`
	LastSeenAt    time.Time       `json:"last_seen_at"`
	Occurrences   int64           `json:"occurrences"`
	ResolvedAt    *time.Time      `json:"resolved_at,omitempty"`
	ResolvedBy    string          `json:"resolved_by,omitempty"`
}

func adaptFeatureSet(s anomaly.FeatureSet) anomalyFeatureSetResponse {
	return anomalyFeatureSetResponse{ID: s.ID, Name: s.Name, ObjectType: s.ObjectType, Description: s.Description,
		LatestVersion: s.LatestVersion, CreatedAt: s.CreatedAt, CreatedBy: s.CreatedBy, Revision: s.Revision, UpdatedAt: s.UpdatedAt,
		UpdatedBy: s.UpdatedBy}
}

func adaptVersion(v anomaly.FeatureSetVersion) anomalyVersionResponse {
	bindings := make([]anomalyBindingResponse, 0, len(v.Bindings))
	for _, b := range v.Bindings {
		bindings = append(bindings, anomalyBindingResponse{ModelRevision: b.ModelRevision, Source: b.Source, ValidatedAt: b.ValidatedAt, ValidatedBy: b.ValidatedBy})
	}
	return anomalyVersionResponse{ID: v.ID, FeatureSetID: v.FeatureSetID, FeatureSetName: v.FeatureSetName, Version: v.Version,
		ObjectType: v.ObjectType, ModelRevision: v.ModelRevision, Features: v.Features, InputNames: v.InputNames,
		ContentHash: v.ContentHash, Description: v.Description, Status: v.Status, StatusReason: v.StatusReason, StatusChangedAt: v.StatusChangedAt,
		StatusChangedBy: v.StatusChangedBy, Bindings: bindings, CreatedAt: v.CreatedAt, CreatedBy: v.CreatedBy}
}

func adaptAlias(a anomaly.Alias) anomalyAliasResponse {
	var active, featureSet *string
	if a.ActiveModelID != "" {
		id := a.ActiveModelID
		active = &id
	}
	if a.FeatureSetID != "" {
		id := a.FeatureSetID
		featureSet = &id
	}
	return anomalyAliasResponse{ID: a.ID, Name: a.Name, ObjectType: a.ObjectType, Description: a.Description,
		ActiveModelID: active, FeatureSetID: featureSet, Revision: a.Revision, CreatedAt: a.CreatedAt, CreatedBy: a.CreatedBy, UpdatedAt: a.UpdatedAt}
}

func adaptEvent(e anomaly.AliasEvent) anomalyEventResponse {
	return anomalyEventResponse{ID: e.ID, Revision: e.Revision, Action: e.Action, FromModelID: e.FromModelID, ToModelID: e.ToModelID,
		ApprovalID: e.ApprovalID, ActorType: e.ActorType, ActorID: e.ActorID, Reason: e.Reason, CreatedAt: e.CreatedAt}
}

func adaptModel(m anomaly.ModelRecord) anomalyModelResponse {
	out := anomalyModelResponse{ID: m.ID, FeatureSetVersionID: m.FeatureSetVersionID, Family: m.Family, Format: m.Format,
		ArtifactBytes: m.ArtifactBytes, Checksum: m.Checksum, SubmissionID: m.SubmissionID, TrainingRequestID: m.TrainingRequestID,
		TrainingMetadata: m.TrainingMetadata, NumTrees: m.NumTrees, NumInputs: m.NumInputs, NumNodes: m.NumNodes,
		ParityVectors: m.ParityVectors, ParityResult: m.ParityResult, Status: m.Status, StatusReason: m.StatusReason,
		ShadowAliasID: m.ShadowAliasID, Approximate: m.Approximate, SubmittedAt: m.SubmittedAt, SubmittedBy: m.SubmittedBy, StatusChangedAt: m.StatusChangedAt, StatusChangedBy: m.StatusChangedBy}
	out.ShadowState, out.ShadowStateReason = m.ShadowState()
	return out
}

func adaptSignal(s anomaly.Signal) anomalySignalResponse {
	return anomalySignalResponse{ID: s.ID, Kind: s.Kind, SubjectType: s.SubjectType, SubjectID: s.SubjectID, ModelRevision: s.ModelRevision,
		Detail: s.Detail, FirstSeenAt: s.FirstSeenAt, LastSeenAt: s.LastSeenAt, Occurrences: s.Occurrences, ResolvedAt: s.ResolvedAt, ResolvedBy: s.ResolvedBy}
}

func mapSlice[T, R any](items []T, f func(T) R) []R {
	out := make([]R, 0, len(items))
	for _, item := range items {
		out = append(out, f(item))
	}
	return out
}

// --- feature sets -----------------------------------------------------------

func (h AnomalyHandler) CreateFeatureSetVersion(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.CreateFeatureSetVersionCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	v, created, err := h.Service.CreateFeatureSetVersion(c.Request.Context(), c.Param("tenantId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{"feature_set_version": adaptVersion(v), "created": created})
}

func (h AnomalyHandler) ListFeatureSets(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListFeatureSets(c.Request.Context(), c.Param("tenantId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_sets": mapSlice(items, adaptFeatureSet), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetFeatureSet(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	s, err := h.Service.GetFeatureSet(c.Request.Context(), c.Param("tenantId"), c.Param("featureSetId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_set": adaptFeatureSet(s)})
}

func (h AnomalyHandler) UpdateFeatureSet(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.UpdateFeatureSetCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	s, err := h.Service.UpdateFeatureSet(c.Request.Context(), c.Param("tenantId"), c.Param("featureSetId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_set": adaptFeatureSet(s)})
}

func (h AnomalyHandler) ListFeatureSetEvents(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListFeatureSetEvents(c.Request.Context(), c.Param("tenantId"), c.Param("featureSetId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": mapSlice(items, adaptFeatureSetEvent), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) ListFeatureSetVersions(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListFeatureSetVersions(c.Request.Context(), c.Param("tenantId"), c.Param("featureSetId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_set_versions": mapSlice(items, adaptVersion), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetFeatureSetVersion(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	v, err := h.Service.GetFeatureSetVersion(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_set_version": adaptVersion(v)})
}

func (h AnomalyHandler) SetFeatureSetVersionStatus(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.SetFeatureSetVersionStatusCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	v, err := h.Service.SetFeatureSetVersionStatus(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_set_version": adaptVersion(v)})
}

func (h AnomalyHandler) BindFeatureSetVersion(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	v, err := h.Service.BindFeatureSetVersion(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"feature_set_version": adaptVersion(v)})
}

func (h AnomalyHandler) ListModels(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListModels(c.Request.Context(), c.Param("tenantId"), c.Param("versionId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"models": mapSlice(items, adaptModel), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetModel(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	m, err := h.Service.GetModel(c.Request.Context(), c.Param("tenantId"), c.Param("modelId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"model": adaptModel(m)})
}

func (h AnomalyHandler) SetModelStatus(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.ModelStatusCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	m, err := h.Service.SetModelStatus(c.Request.Context(), c.Param("tenantId"), c.Param("modelId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"model": adaptModel(m)})
}

// --- aliases ------------------------------------------------------------------

func (h AnomalyHandler) CreateAlias(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.CreateAliasCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	a, err := h.Service.CreateAlias(c.Request.Context(), c.Param("tenantId"), cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"alias": adaptAlias(a)})
}

func (h AnomalyHandler) ListAliases(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListAliases(c.Request.Context(), c.Param("tenantId"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"aliases": mapSlice(items, adaptAlias), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) GetAlias(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	a, err := h.Service.GetAlias(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"alias": adaptAlias(a)})
}

func (h AnomalyHandler) ListAliasEvents(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	items, next, err := h.Service.ListAliasEvents(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": mapSlice(items, adaptEvent), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) aliasChange(c *gin.Context, run func(service.AliasChangeCommand) (service.AliasChangeResult, error)) {
	c.Header("Cache-Control", "private, no-store")
	var cmd service.AliasChangeCommand
	if err := decodeAnomalyCommand(c, &cmd); err != nil {
		h.failure(c, err)
		return
	}
	result, err := run(cmd)
	if err != nil {
		h.failure(c, err)
		return
	}
	body := gin.H{"alias": adaptAlias(result.Alias), "event": adaptEvent(result.Event)}
	if result.Approval != nil {
		body["approval"] = adaptApproval(*result.Approval, false)
	}
	c.JSON(http.StatusOK, body)
}

func (h AnomalyHandler) ActivateAlias(c *gin.Context) {
	h.aliasChange(c, func(cmd service.AliasChangeCommand) (service.AliasChangeResult, error) {
		return h.Service.ActivateAlias(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), cmd)
	})
}

func (h AnomalyHandler) RollbackAlias(c *gin.Context) {
	h.aliasChange(c, func(cmd service.AliasChangeCommand) (service.AliasChangeResult, error) {
		return h.Service.RollbackAlias(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), cmd)
	})
}

func (h AnomalyHandler) DeactivateAlias(c *gin.Context) {
	h.aliasChange(c, func(cmd service.AliasChangeCommand) (service.AliasChangeResult, error) {
		return h.Service.DeactivateAlias(c.Request.Context(), c.Param("tenantId"), c.Param("aliasName"), cmd)
	})
}

// --- signals --------------------------------------------------------------------

func (h AnomalyHandler) ListSignals(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	page, err := anomalyPage(c)
	if err != nil {
		h.failure(c, err)
		return
	}
	openOnly := true
	if raw := c.Query("open"); raw != "" {
		if openOnly, err = strconv.ParseBool(raw); err != nil {
			h.failure(c, anomaly.Invalid("open must be true or false"))
			return
		}
	}
	items, next, err := h.Service.ListSignals(c.Request.Context(), c.Param("tenantId"), openOnly, page)
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"signals": mapSlice(items, adaptSignal), "next_cursor": nextCursor(next)})
}

func (h AnomalyHandler) ResolveSignal(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if err := h.Service.ResolveSignal(c.Request.Context(), c.Param("tenantId"), c.Param("signalId")); err != nil {
		h.failure(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// --- trainer submission ---------------------------------------------------------

// SubmitModel receives an artifact: the request body is the exact artifact
// bytes (application/json); the checksum and the feature set version travel
// in headers so the bytes are hashed exactly as stored. The submission id in
// the path makes the PUT idempotent.
func (h AnomalyHandler) SubmitModel(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	limit := anomaly.DefaultLimits().MaxBytes
	if h.Service.Limits.MaxBytes > 0 {
		limit = h.Service.Limits.MaxBytes
	}
	if ct := c.GetHeader("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": gin.H{"code": "unsupported_media_type", "message": "artifact must be sent as application/json"}})
		return
	}
	if c.Request.ContentLength > int64(limit) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{"code": "artifact_too_large", "message": "artifact exceeds " + strconv.Itoa(limit) + " bytes"}})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, int64(limit)))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{"code": "artifact_too_large", "message": "artifact exceeds " + strconv.Itoa(limit) + " bytes"}})
			return
		}
		h.failure(c, anomaly.Invalid("artifact body could not be read"))
		return
	}
	result, err := h.Service.SubmitModel(c.Request.Context(), c.Param("tenantId"), service.SubmitModelCommand{
		SubmissionID:        c.Param("submissionId"),
		FeatureSetVersionID: strings.TrimSpace(c.GetHeader(HeaderAnomalyFeatureSetVersionID)),
		Checksum:            strings.TrimSpace(c.GetHeader(HeaderAnomalyChecksum)),
		TrainingRequestID:   strings.TrimSpace(c.GetHeader(HeaderAnomalyTrainingRequestID)),
		LeaseToken:          strings.TrimSpace(c.GetHeader(HeaderAnomalyLeaseToken)),
		Artifact:            raw,
	})
	if err != nil {
		h.failure(c, err)
		return
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{"model": adaptModel(result.Model), "created": result.Created, "accepted": result.Model.Accepted()})
}

// anomalySubmissionResponse is the trainer's view of one submission: the
// status read and the submission named by submission_conflict and
// training_request_has_model.
type anomalySubmissionResponse struct {
	SubmissionID        string    `json:"submission_id"`
	ModelID             string    `json:"model_id"`
	FeatureSetVersionID string    `json:"feature_set_version_id"`
	TrainingRequestID   *string   `json:"training_request_id"`
	Checksum            string    `json:"checksum"`
	Accepted            bool      `json:"accepted"`
	Status              string    `json:"status"`
	SubmittedAt         time.Time `json:"submitted_at"`
}

func adaptSubmission(m anomaly.ModelRecord) anomalySubmissionResponse {
	return anomalySubmissionResponse{SubmissionID: m.SubmissionID, ModelID: m.ID, FeatureSetVersionID: m.FeatureSetVersionID,
		TrainingRequestID: optional(m.TrainingRequestID), Checksum: m.Checksum, Accepted: m.Accepted(), Status: m.Status,
		SubmittedAt: m.SubmittedAt}
}

// GetSubmission is the trainer's status read of a submission id.
func (h AnomalyHandler) GetSubmission(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	m, err := h.Service.GetSubmission(c.Request.Context(), c.Param("tenantId"), c.Param("submissionId"))
	if err != nil {
		h.failure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"submission": adaptSubmission(m)})
}
