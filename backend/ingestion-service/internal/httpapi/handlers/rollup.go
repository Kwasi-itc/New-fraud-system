package handlers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/store/postgres"
)

const DefaultMaxRollupsPerTable = 4

type RollupHandler struct {
	repo        storepostgres.RollupRepository
	cache       *storepostgres.RollupDefinitionCache
	modelReader ports.DataModelReader
	maxPerTable int
}

func NewRollupHandler(
	repo storepostgres.RollupRepository,
	cache *storepostgres.RollupDefinitionCache,
	modelReader ports.DataModelReader,
	maxPerTable int,
) RollupHandler {
	if maxPerTable <= 0 {
		maxPerTable = DefaultMaxRollupsPerTable
	}
	return RollupHandler{
		repo:        repo,
		cache:       cache,
		modelReader: modelReader,
		maxPerTable: maxPerTable,
	}
}

type createRollupRequest struct {
	TableName  string `json:"table_name" binding:"required"`
	GroupField string `json:"group_field" binding:"required"`
	TimeField  string `json:"time_field" binding:"required"`
	ValueField string `json:"value_field" binding:"required"`
}

func (h RollupHandler) Create(c *gin.Context) {
	h.register(c, true)
}

func (h RollupHandler) Register(c *gin.Context) {
	h.register(c, false)
}

func (h RollupHandler) register(c *gin.Context, reactivate bool) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	var req createRollupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	model, err := h.modelReader.GetPublishedDataModel(c.Request.Context(), tenantID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	table, ok := model.Tables[req.TableName]
	if !ok || table.Archived {
		c.JSON(http.StatusBadRequest, gin.H{"error": "table_name not found in published model"})
		return
	}
	if _, ok := ingestion.ActiveField(table, req.GroupField); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "group_field not found on table"})
		return
	}
	timeField, ok := ingestion.ActiveField(table, req.TimeField)
	if !ok || !ingestion.IsTimestampType(timeField.DataType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "time_field must be TIMESTAMPTZ"})
		return
	}
	valueField, declared := table.Fields[req.ValueField]
	valueType, ok := ingestion.ResolveRollupValueType(model, table, req.ValueField)
	if !ok || (declared && valueField.Archived) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "value_field must be int, float, or record lookup field"})
		return
	}

	def, changed, err := h.repo.RegisterAggregateDefinition(c.Request.Context(), ingestion.RollupDefinition{
		TenantID:     tenantID.String(),
		ID:           uuid.NewString(),
		TableName:    table.Name,
		GroupField:   req.GroupField,
		TimeField:    req.TimeField,
		ValueField:   req.ValueField,
		ValueType:    valueType,
		ModelVersion: model.RevisionID,
		CreatedAt:    time.Now().UTC(),
	}, h.maxPerTable, reactivate)
	if errors.Is(err, storepostgres.ErrRollupTableCapExceeded) || errors.Is(err, storepostgres.ErrRollupDefinitionDisabled) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !changed {
		c.JSON(http.StatusOK, def)
		return
	}
	if h.cache != nil {
		h.cache.Invalidate(tenantID.String(), table.Name)
	}
	c.JSON(http.StatusCreated, def)
}

func (h RollupHandler) List(c *gin.Context) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	tableName := strings.TrimSpace(c.Query("table_name"))
	var defs []ingestion.RollupDefinition
	if tableName != "" {
		defs, err = h.repo.ListDefinitionsByTable(c.Request.Context(), tenantID.String(), tableName)
	} else {
		defs, err = h.repo.ListDefinitionsByTenant(c.Request.Context(), tenantID.String())
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if defs == nil {
		defs = []ingestion.RollupDefinition{}
	}
	c.JSON(http.StatusOK, gin.H{"definitions": defs})
}

func (h RollupHandler) Disable(c *gin.Context) {
	tenantID, err := uuid.Parse(c.Param("tenantId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return
	}
	defID := c.Param("definitionId")
	def, err := h.repo.GetDefinition(c.Request.Context(), tenantID.String(), defID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	if err := h.repo.UpdateDefinitionStatus(c.Request.Context(), tenantID.String(), defID, ingestion.RollupStatusDisabled, nil); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if h.cache != nil {
		h.cache.Invalidate(tenantID.String(), def.TableName)
	}
	c.JSON(http.StatusOK, gin.H{"status": "disabled"})
}

// Metrics returns the process-local rollup counters of the serving process
// and the database-backed pipeline snapshot (backlog, oldest pending delta
// age, dirty profile entities, marker backfill states). A failed database
// read is reported as 503 rather than as zeros.
func (h RollupHandler) Metrics(c *gin.Context) {
	ctx := c.Request.Context()
	snap := storepostgres.RollupMetricsSnapshot()
	pending, err := h.repo.CountPendingDeltas(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "read pending deltas: " + err.Error()})
		return
	}
	snap.RollupPendingDeltas = pending
	snap.RollupPendingDeltasCapped = pending >= storepostgres.PendingDeltasCountCap
	byStatus, err := h.repo.CountDefinitionsByStatus(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "read definition states: " + err.Error()})
		return
	}
	snap.RollupDefinitionsByStatus = byStatus
	pipeline, err := h.repo.PipelineMetrics(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "read pipeline metrics: " + err.Error()})
		return
	}
	snap.Pipeline = &pipeline
	c.JSON(http.StatusOK, gin.H{"rollup_metrics": snap})
}
