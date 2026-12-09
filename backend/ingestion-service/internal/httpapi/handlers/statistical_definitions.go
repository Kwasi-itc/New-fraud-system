package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/store/postgres"
)

// definitionNamePattern validates profile and seen-value set names. It is the
// source of truth that StatisticalDefinitionNameConstraints publishes, so
// authoring clients (and the decision engine's rule editor) need no copy.
var definitionNamePattern = ingestion.DefinitionNamePattern

// DefinitionNameConstraint is the validation of one kind of statistical
// definition name.
type DefinitionNameConstraint struct {
	// Pattern is the RE2 pattern the whole name must match.
	Pattern string `json:"pattern"`
}

// DefinitionNameConstraints lists the name rules of ingestion-owned
// statistical definitions referenced by decision-engine rule functions.
type DefinitionNameConstraints struct {
	Profile      DefinitionNameConstraint `json:"profile"`
	SeenValueSet DefinitionNameConstraint `json:"seen_value_set"`
}

// StatisticalDefinitionNameConstraints answers GET
// /v1/statistical-definitions/name-constraints from the validators' own
// pattern. It reads nothing and is the same for every tenant.
func StatisticalDefinitionNameConstraints(c *gin.Context) {
	c.JSON(http.StatusOK, DefinitionNameConstraints{
		Profile:      DefinitionNameConstraint{Pattern: definitionNamePattern.String()},
		SeenValueSet: DefinitionNameConstraint{Pattern: definitionNamePattern.String()},
	})
}

// ProfileStore is the persistence used by profile definition endpoints.
type ProfileStore interface {
	CreateProfile(ctx context.Context, in storepostgres.CreateProfileInput) ([]storepostgres.ProfileWithRollup, error)
	ListByTenantPage(ctx context.Context, tenantID string, after *storepostgres.ProfileListCursor, limit int) ([]storepostgres.ProfileWithRollup, *storepostgres.ProfileListCursor, error)
	DisableByName(ctx context.Context, tenantID, name string) (string, error)
	LookupIdempotency(ctx context.Context, tenantID string, claim storepostgres.DefinitionIdempotency) error
}

// SeenValueStore is the persistence used by seen-value set endpoints.
type SeenValueStore interface {
	CreateDefinition(ctx context.Context, d ingestion.SeenValueDefinition, idem *storepostgres.DefinitionIdempotency) (ingestion.SeenValueDefinition, error)
	ListDefinitionsByTenantPage(ctx context.Context, tenantID string, afterName *string, limit int) ([]ingestion.SeenValueDefinition, string, error)
	GetDefinition(ctx context.Context, tenantID, id string) (ingestion.SeenValueDefinition, error)
	DisableDefinition(ctx context.Context, tenantID, id string) error
	LookupIdempotency(ctx context.Context, tenantID string, claim storepostgres.DefinitionIdempotency) error
}

const (
	// DefaultDefinitionListLimit is the page size of the profile and
	// seen-value set lists when limit is omitted: large enough that a tenant
	// within the per-table caps gets every definition on one page.
	DefaultDefinitionListLimit = 500
	// MaxDefinitionListLimit bounds limit.
	MaxDefinitionListLimit = 1000
	// IdempotentReplayHeader marks a response replayed for an
	// Idempotency-Key.
	IdempotentReplayHeader = "Idempotent-Replayed"
)

// idempotencyClaim reads Idempotency-Key and hashes the parsed request. It
// writes 400 and returns ok=false for an invalid key; a missing key returns
// (nil, true).
func idempotencyClaim(c *gin.Context, scope string, request any) (*storepostgres.DefinitionIdempotency, bool) {
	key := c.GetHeader("Idempotency-Key")
	if key == "" {
		return nil, true
	}
	valid := len(key) <= storepostgres.MaxDefinitionIdempotencyKeyLength
	for _, r := range key {
		if r > unicode.MaxASCII || !unicode.IsPrint(r) {
			valid = false
			break
		}
	}
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Idempotency-Key must be 1-255 printable ASCII characters", "code": "invalid_idempotency_key"})
		return nil, false
	}
	hash, err := storepostgres.DefinitionRequestHash(scope, request)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return nil, false
	}
	return &storepostgres.DefinitionIdempotency{Scope: scope, Key: key, RequestHash: hash}, true
}

// writeIdempotencyOutcome writes the response for a claimed key: the stored
// created value with 200 (via replay), or 409 idempotency_key_reused. It
// returns false when err is neither.
func writeIdempotencyOutcome(c *gin.Context, err error, replay func(json.RawMessage) (any, error)) bool {
	var r *storepostgres.DefinitionIdempotentReplay
	switch {
	case errors.As(err, &r):
		body, decodeErr := replay(r.Response)
		if decodeErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": decodeErr.Error()})
			return true
		}
		c.Header(IdempotentReplayHeader, "true")
		c.JSON(http.StatusOK, body)
		return true
	case errors.Is(err, storepostgres.ErrDefinitionIdempotencyKeyReused):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "idempotency_key_reused"})
		return true
	}
	return false
}

func replayProfiles(raw json.RawMessage) (any, error) {
	var defs []storepostgres.ProfileWithRollup
	if err := json.Unmarshal(raw, &defs); err != nil {
		return nil, err
	}
	return gin.H{"definitions": defs}, nil
}

func replaySeenValueSet(raw json.RawMessage) (any, error) {
	var def ingestion.SeenValueDefinition
	if err := json.Unmarshal(raw, &def); err != nil {
		return nil, err
	}
	return def, nil
}

// listPage parses limit and cursor; it writes 400 and returns ok=false on
// invalid values. cursor decodes into dst.
func listPage(c *gin.Context, dst any) (limit int, hasCursor, ok bool) {
	limit = DefaultDefinitionListLimit
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > MaxDefinitionListLimit {
			c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be an integer between 1 and 1000", "code": "invalid_limit"})
			return 0, false, false
		}
		limit = n
	}
	if raw := c.Query("cursor"); raw != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(decoded, dst) != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cursor is not a cursor returned by this endpoint", "code": "invalid_cursor"})
			return 0, false, false
		}
		hasCursor = true
	}
	return limit, hasCursor, true
}

func encodeCursor(v any) *string {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	out := base64.RawURLEncoding.EncodeToString(raw)
	return &out
}

type seenValueSetCursor struct {
	Name string `json:"n"`
}

// StatisticalDefinitionsHandler serves profile and seen-value set definitions.
// It follows RollupHandler: definitions are validated against the tenant's
// published data model, stamped with its revision, and the write-path caches
// are invalidated on change.
type StatisticalDefinitionsHandler struct {
	profiles    ProfileStore
	seen        SeenValueStore
	rollupCache *storepostgres.RollupDefinitionCache
	seenCache   *storepostgres.SeenValueDefinitionCache
	modelReader ports.DataModelReader
	maxPerTable int
}

func NewStatisticalDefinitionsHandler(
	profiles ProfileStore,
	seen SeenValueStore,
	rollupCache *storepostgres.RollupDefinitionCache,
	seenCache *storepostgres.SeenValueDefinitionCache,
	modelReader ports.DataModelReader,
	maxPerTable int,
) StatisticalDefinitionsHandler {
	if maxPerTable <= 0 {
		maxPerTable = DefaultMaxRollupsPerTable
	}
	return StatisticalDefinitionsHandler{
		profiles: profiles, seen: seen, rollupCache: rollupCache, seenCache: seenCache,
		modelReader: modelReader, maxPerTable: maxPerTable,
	}
}

type createProfileRequest struct {
	Name                  string   `json:"name" binding:"required"`
	TableName             string   `json:"table_name" binding:"required"`
	EntityField           string   `json:"entity_field" binding:"required"`
	TimeField             string   `json:"time_field" binding:"required"`
	ValueField            string   `json:"value_field" binding:"required"`
	PartitionField        string   `json:"partition_field"`
	SegmentField          string   `json:"segment_field"`
	ValueWindowDays       *int     `json:"value_window_days"`
	HourlyWindowDays      *int     `json:"hourly_window_days"`
	CapQuantile           *float64 `json:"cap_quantile"`
	MinSamples            *int     `json:"min_samples"`
	ExpectedModelRevision string   `json:"expected_model_revision"`
}

func (h StatisticalDefinitionsHandler) loadModel(c *gin.Context, expectedRevision string) (uuid.UUID, ingestion.PublishedDataModel, bool) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return uuid.Nil, ingestion.PublishedDataModel{}, false
	}
	model, err := h.modelReader.GetPublishedDataModel(c.Request.Context(), tenantID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return uuid.Nil, ingestion.PublishedDataModel{}, false
	}
	if model.TenantID != uuid.Nil && model.TenantID != tenantID {
		c.JSON(http.StatusBadGateway, gin.H{"error": "published model belongs to a different tenant"})
		return uuid.Nil, ingestion.PublishedDataModel{}, false
	}
	model.TenantID = tenantID
	if expectedRevision != "" && expectedRevision != model.RevisionID {
		c.JSON(http.StatusConflict, gin.H{
			"error":                   "published model revision changed",
			"current_model_revision":  model.RevisionID,
			"expected_model_revision": expectedRevision,
		})
		return uuid.Nil, ingestion.PublishedDataModel{}, false
	}
	return tenantID, model, true
}

func activeField(table ingestion.ObjectSchema, name string) (ingestion.FieldSchema, bool) {
	return ingestion.ActiveField(table, name)
}

func (h StatisticalDefinitionsHandler) CreateProfile(c *gin.Context) {
	var req createProfileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !definitionNamePattern.MatchString(req.Name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name must match " + definitionNamePattern.String()})
		return
	}
	idem, ok := idempotencyClaim(c, storepostgres.DefinitionIdempotencyScopeProfile, req)
	if !ok {
		return
	}
	if idem != nil && !h.checkClaim(c, h.profiles.LookupIdempotency, idem, replayProfiles) {
		return
	}
	tenantID, model, ok := h.loadModel(c, req.ExpectedModelRevision)
	if !ok {
		return
	}
	validated, err := ingestion.ValidateProfileRequest(model, ingestion.ProfileRequest{
		Name: req.Name, TableName: req.TableName, EntityField: req.EntityField, TimeField: req.TimeField,
		ValueField: req.ValueField, PartitionField: req.PartitionField, SegmentField: req.SegmentField,
		ValueWindowDays: req.ValueWindowDays, HourlyWindowDays: req.HourlyWindowDays,
		CapQuantile: req.CapQuantile, MinSamples: req.MinSamples,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	settings, table, valueType := validated.Settings, validated.Table, validated.ValueType

	created, err := h.profiles.CreateProfile(c.Request.Context(), storepostgres.CreateProfileInput{
		Settings: settings,
		Entity: ingestion.RollupDefinition{
			TenantID:       tenantID.String(),
			ID:             uuid.NewString(),
			TableName:      table.Name,
			GroupField:     req.EntityField,
			TimeField:      req.TimeField,
			ValueField:     req.ValueField,
			ValueType:      valueType,
			PartitionField: req.PartitionField,
			ModelVersion:   model.RevisionID,
		},
		MaxPerTable: h.maxPerTable,
		Now:         time.Now().UTC(),
		Idempotency: idem,
	})
	if writeIdempotencyOutcome(c, err, replayProfiles) {
		return
	}
	switch {
	case errors.Is(err, storepostgres.ErrDefinitionNameTaken), errors.Is(err, storepostgres.ErrEquivalentDefinitionExists),
		errors.Is(err, storepostgres.ErrRollupTableCapExceeded):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if h.rollupCache != nil {
		h.rollupCache.Invalidate(tenantID.String(), table.Name)
	}
	c.JSON(http.StatusCreated, gin.H{"definitions": created})
}

// checkClaim is the fast path for a claimed key before validation: it writes
// the replay or the conflict and returns false, or returns true to continue
// (the create's transaction checks the key again under lock).
func (h StatisticalDefinitionsHandler) checkClaim(c *gin.Context, lookup func(context.Context, string, storepostgres.DefinitionIdempotency) error,
	idem *storepostgres.DefinitionIdempotency, replay func(json.RawMessage) (any, error)) bool {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return false
	}
	err = lookup(c.Request.Context(), tenantID.String(), *idem)
	if err == nil {
		return true
	}
	if !writeIdempotencyOutcome(c, err, replay) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
	return false
}

// ListProfiles returns one keyset page of the tenant's profiles in (name,
// scope) order: limit (default 500, max 1000) and the next_cursor of the
// previous page.
func (h StatisticalDefinitionsHandler) ListProfiles(c *gin.Context) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	var cursor storepostgres.ProfileListCursor
	limit, hasCursor, ok := listPage(c, &cursor)
	if !ok {
		return
	}
	var after *storepostgres.ProfileListCursor
	if hasCursor {
		after = &cursor
	}
	defs, next, err := h.profiles.ListByTenantPage(c.Request.Context(), tenantID.String(), after, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if defs == nil {
		defs = []storepostgres.ProfileWithRollup{}
	}
	var nextCursor *string
	if next != nil {
		nextCursor = encodeCursor(next)
	}
	c.JSON(http.StatusOK, gin.H{"definitions": defs, "next_cursor": nextCursor})
}

func (h StatisticalDefinitionsHandler) DisableProfile(c *gin.Context) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	table, err := h.profiles.DisableByName(c.Request.Context(), tenantID.String(), c.Param("profileName"))
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "profile not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if h.rollupCache != nil {
		h.rollupCache.Invalidate(tenantID.String(), table)
	}
	c.JSON(http.StatusOK, gin.H{"status": "disabled"})
}

type createSeenValueSetRequest struct {
	Name                  string `json:"name" binding:"required"`
	TableName             string `json:"table_name" binding:"required"`
	EntityField           string `json:"entity_field" binding:"required"`
	ValueField            string `json:"value_field" binding:"required"`
	CardinalityCap        *int   `json:"cardinality_cap"`
	RetentionDays         *int   `json:"retention_days"`
	ExpectedModelRevision string `json:"expected_model_revision"`
}

func (h StatisticalDefinitionsHandler) CreateSeenValueSet(c *gin.Context) {
	var req createSeenValueSetRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !definitionNamePattern.MatchString(req.Name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name must match " + definitionNamePattern.String()})
		return
	}
	idem, ok := idempotencyClaim(c, storepostgres.DefinitionIdempotencyScopeSeenValueSet, req)
	if !ok {
		return
	}
	if idem != nil && !h.checkClaim(c, h.seen.LookupIdempotency, idem, replaySeenValueSet) {
		return
	}
	tenantID, model, ok := h.loadModel(c, req.ExpectedModelRevision)
	if !ok {
		return
	}
	def, table, err := ingestion.ValidateSeenValueSetRequest(model, ingestion.SeenValueSetRequest{
		Name: req.Name, TableName: req.TableName, EntityField: req.EntityField, ValueField: req.ValueField,
		CardinalityCap: req.CardinalityCap, RetentionDays: req.RetentionDays,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	def.TenantID = tenantID.String()
	def.ID = uuid.NewString()
	def.TableName = table.Name
	def.ModelVersion = model.RevisionID
	def.CreatedAt = time.Now().UTC()
	created, err := h.seen.CreateDefinition(c.Request.Context(), def, idem)
	if writeIdempotencyOutcome(c, err, replaySeenValueSet) {
		return
	}
	if errors.Is(err, storepostgres.ErrDefinitionNameTaken) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if h.seenCache != nil {
		h.seenCache.Invalidate(tenantID.String(), table.Name)
	}
	c.JSON(http.StatusCreated, created)
}

func (h StatisticalDefinitionsHandler) ListSeenValueSets(c *gin.Context) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	var cursor seenValueSetCursor
	limit, hasCursor, ok := listPage(c, &cursor)
	if !ok {
		return
	}
	var after *string
	if hasCursor {
		after = &cursor.Name
	}
	defs, last, err := h.seen.ListDefinitionsByTenantPage(c.Request.Context(), tenantID.String(), after, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if defs == nil {
		defs = []ingestion.SeenValueDefinition{}
	}
	var nextCursor *string
	if last != "" {
		nextCursor = encodeCursor(seenValueSetCursor{Name: last})
	}
	c.JSON(http.StatusOK, gin.H{"definitions": defs, "next_cursor": nextCursor})
}

func (h StatisticalDefinitionsHandler) DisableSeenValueSet(c *gin.Context) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	defID := c.Param("definitionId")
	if _, err := uuid.Parse(defID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid definitionId"})
		return
	}
	def, err := h.seen.GetDefinition(c.Request.Context(), tenantID.String(), defID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "seen-value set not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := h.seen.DisableDefinition(c.Request.Context(), tenantID.String(), defID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if h.seenCache != nil {
		h.seenCache.Invalidate(tenantID.String(), def.TableName)
	}
	c.JSON(http.StatusOK, gin.H{"status": "disabled"})
}

func intOr(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}
