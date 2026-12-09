package handlers

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/dto"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

type TestRunHandler struct {
	testRunService service.TestRunService
}

func NewTestRunHandler(testRunService service.TestRunService) TestRunHandler {
	return TestRunHandler{testRunService: testRunService}
}

func (h TestRunHandler) Create(c *gin.Context) {
	var req dto.CreateTestRunRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "details": err.Error()})
		return
	}
	tenantID := c.Param("tenantId")
	scenarioID := c.Param("scenarioId")
	item, err := h.testRunService.Create(c.Request.Context(), tenantID, scenarioID, req.PhantomIterationID, req.ExpiresAt)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "create_test_run_failed", "details": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"test_run": dto.AdaptTestRun(item)})
}

func (h TestRunHandler) Get(c *gin.Context) {
	tenantID := c.Param("tenantId")
	testRunID := c.Param("testRunId")
	item, err := h.testRunService.GetByID(c.Request.Context(), tenantID, testRunID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "get_test_run_failed", "details": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"test_run": dto.AdaptTestRun(item)})
}

func (h TestRunHandler) ListByScenario(c *gin.Context) {
	tenantID := c.Param("tenantId")
	scenarioID := c.Param("scenarioId")
	items, err := h.testRunService.ListByScenario(c.Request.Context(), tenantID, scenarioID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list_test_runs_failed", "details": err.Error()})
		return
	}
	out := make([]dto.TestRunResponse, len(items))
	for i, item := range items {
		out[i] = dto.AdaptTestRun(item)
	}
	c.JSON(http.StatusOK, gin.H{"test_runs": out})
}

func (h TestRunHandler) Cancel(c *gin.Context) {
	tenantID := c.Param("tenantId")
	testRunID := c.Param("testRunId")
	item, err := h.testRunService.Cancel(c.Request.Context(), tenantID, testRunID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cancel_test_run_failed", "details": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"test_run": dto.AdaptTestRun(item)})
}

func (h TestRunHandler) Evaluate(c *gin.Context) {
	var req dto.EvaluateDecisionRequest
	if err := bindEvaluationJSON(c, &req); err != nil {
		writeBadRequestError(c, "invalid_request", "test run request is invalid", err)
		return
	}
	tenantID := c.Param("tenantId")
	testRunID := c.Param("testRunId")
	result, err := h.testRunService.Evaluate(c.Request.Context(), tenantID, testRunID, service.DecisionEvaluationRequest{
		ObjectID:   req.ObjectID,
		ObjectType: req.ObjectType,
		Fields:     req.Fields,
	})
	if err != nil {
		writeDecisionEvaluationError(c, "evaluate_test_run_failed", "test run evaluation failed", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"result": dto.AdaptTestRunEvaluation(result)})
}

func (h TestRunHandler) DecisionSummaries(c *gin.Context) {
	tenantID := c.Param("tenantId")
	testRunID := c.Param("testRunId")
	items, err := h.testRunService.DecisionSummaries(c.Request.Context(), tenantID, testRunID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list_test_run_decision_summaries_failed", "details": err.Error()})
		return
	}
	out := make([]dto.TestRunDecisionSummaryResponse, len(items))
	for i, item := range items {
		out[i] = dto.AdaptTestRunDecisionSummary(item)
	}
	c.JSON(http.StatusOK, gin.H{"decisions": out})
}

func (h TestRunHandler) RuleStats(c *gin.Context) {
	tenantID := c.Param("tenantId")
	testRunID := c.Param("testRunId")
	items, err := h.testRunService.RuleStats(c.Request.Context(), tenantID, testRunID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list_test_run_rule_stats_failed", "details": err.Error()})
		return
	}
	out := make([]dto.TestRunRuleStatResponse, len(items))
	for i, item := range items {
		out[i] = dto.AdaptTestRunRuleStat(item)
	}
	c.JSON(http.StatusOK, gin.H{"rules": out})
}

const (
	defaultOutcomeChangePage = 50
	maxOutcomeChangePage     = 200
)

// OutcomeChanges serves GET .../test-runs/:testRunId/outcome-changes: the
// count of the test run's evaluations per outcome-change category and, with
// ?category=, one keyset page of that category (newest first; ?limit=1-200,
// default 50; ?cursor= from next_cursor).
func (h TestRunHandler) OutcomeChanges(c *gin.Context) {
	tenantID := c.Param("tenantId")
	testRunID := c.Param("testRunId")
	filter := ports.TestRunComparisonListFilter{Category: c.Query("category"), Limit: defaultOutcomeChangePage}
	if filter.Category != "" && !decision.ValidOutcomeChange(filter.Category) {
		writeBadRequestError(c, "invalid_outcome_change_category", "category must be one of "+strings.Join(decision.OutcomeChangeCategories(), ", "), nil)
		return
	}
	if raw := c.Query("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maxOutcomeChangePage {
			writeBadRequestError(c, "invalid_limit", fmt.Sprintf("limit must be an integer from 1 to %d", maxOutcomeChangePage), err)
			return
		}
		filter.Limit = limit
	}
	if raw := c.Query("cursor"); raw != "" {
		createdAt, id, err := decodeOutcomeChangeCursor(raw)
		if err != nil || filter.Category == "" {
			writeBadRequestError(c, "invalid_cursor", "cursor is invalid or used without category", err)
			return
		}
		filter.BeforeCreatedAt, filter.BeforeID = &createdAt, id
	}
	result, err := h.testRunService.OutcomeChanges(c.Request.Context(), tenantID, testRunID, filter)
	if errors.Is(err, pgx.ErrNoRows) {
		writeAPIError(c, apiErrorSpec{Status: http.StatusNotFound, Category: "not_found"}, "test_run_not_found", "test run not found", err)
		return
	}
	if err != nil {
		writeAPIError(c, apiErrorSpec{Status: http.StatusInternalServerError, Category: "internal"}, "list_test_run_outcome_changes_failed", "test run outcome changes could not be read", err)
		return
	}
	body := gin.H{"counts": result.Counts, "total": result.Total}
	if filter.Category != "" {
		items := make([]dto.TestRunComparisonResponse, len(result.Items))
		for i, item := range result.Items {
			items[i] = dto.AdaptTestRunComparison(item)
		}
		body["items"] = items
		if result.NextCursor != nil {
			body["next_cursor"] = encodeOutcomeChangeCursor(*result.NextCursor.BeforeCreatedAt, result.NextCursor.BeforeID)
		}
	}
	c.JSON(http.StatusOK, body)
}

// PhantomRuleExecutions serves GET
// .../test-runs/:testRunId/phantom-decisions/:phantomDecisionId/rule-executions.
func (h TestRunHandler) PhantomRuleExecutions(c *gin.Context) {
	items, found, err := h.testRunService.PhantomRuleExecutions(c.Request.Context(), c.Param("tenantId"), c.Param("testRunId"), c.Param("phantomDecisionId"))
	if err != nil {
		writeAPIError(c, apiErrorSpec{Status: http.StatusInternalServerError, Category: "internal"}, "list_phantom_rule_executions_failed", "phantom rule executions could not be read", err)
		return
	}
	if !found {
		writeAPIError(c, apiErrorSpec{Status: http.StatusNotFound, Category: "not_found"}, "phantom_decision_not_found", "phantom decision not found in this test run", nil)
		return
	}
	liveOnly, _, err := h.testRunService.LiveOnlyRuleChanges(c.Request.Context(), c.Param("tenantId"), c.Param("testRunId"), c.Param("phantomDecisionId"))
	if err != nil {
		writeAPIError(c, apiErrorSpec{Status: http.StatusInternalServerError, Category: "internal"}, "list_phantom_rule_executions_failed", "phantom rule executions could not be read", err)
		return
	}
	out := make([]dto.PhantomRuleExecutionResponse, len(items))
	for i, item := range items {
		out[i] = dto.AdaptPhantomRuleExecution(item)
	}
	liveOnlyOut := make([]dto.LiveOnlyRuleChangeResponse, len(liveOnly.Rules))
	for i, item := range liveOnly.Rules {
		liveOnlyOut[i] = dto.AdaptLiveOnlyRuleChange(item)
	}
	c.JSON(http.StatusOK, gin.H{"rule_executions": out, "live_only_rule_changes": liveOnlyOut, "live_only_rule_count": liveOnly.Count})
}

func encodeOutcomeChangeCursor(createdAt time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(createdAt.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func decodeOutcomeChangeCursor(raw string) (time.Time, string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, "", err
	}
	stamp, id, ok := strings.Cut(string(decoded), "|")
	if !ok {
		return time.Time{}, "", fmt.Errorf("malformed cursor")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return time.Time{}, "", err
	}
	if _, err := uuid.Parse(id); err != nil {
		return time.Time{}, "", err
	}
	return createdAt, id, nil
}
