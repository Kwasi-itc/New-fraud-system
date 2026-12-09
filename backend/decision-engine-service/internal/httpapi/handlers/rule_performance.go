package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ruleperf"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// RulePerformanceHandler serves the rule performance API (README "Rule
// performance"; OpenAPI RulePerformance* schemas).
type RulePerformanceHandler struct {
	Service service.RulePerformanceService
}

type rulePerformanceWindow struct {
	Days        int        `json:"days"`
	From        time.Time  `json:"from"`
	To          time.Time  `json:"to"`
	RequestedAt time.Time  `json:"requested_at"`
	CoveredFrom *time.Time `json:"covered_from"`
	Complete    bool       `json:"complete"`
}

type rulePerformanceHitDecisions struct {
	Approve        int64 `json:"approve"`
	Review         int64 `json:"review"`
	BlockAndReview int64 `json:"block_and_review"`
	Decline        int64 `json:"decline"`
}

type rulePerformanceCaseOutcomes struct {
	DecisionsInCases     int64    `json:"decisions_in_cases"`
	Cases                int64    `json:"cases"`
	Open                 int64    `json:"open"`
	Closed               int64    `json:"closed"`
	ConfirmedRisk        int64    `json:"confirmed_risk"`
	FalsePositive        int64    `json:"false_positive"`
	ValuableAlert        int64    `json:"valuable_alert"`
	ClosedWithoutOutcome int64    `json:"closed_without_outcome"`
	Resolved             int64    `json:"resolved"`
	Precision            *float64 `json:"precision"`
	PrecisionStatus      string   `json:"precision_status"`
}

type rulePerformanceRule struct {
	RuleID           string                      `json:"rule_id"`
	Name             string                      `json:"name"`
	IterationID      string                      `json:"iteration_id,omitempty"`
	IterationVersion int                         `json:"iteration_version,omitempty"`
	StableRuleID     string                      `json:"stable_rule_id,omitempty"`
	Live             bool                        `json:"live"`
	Executions       int64                       `json:"executions"`
	Hits             int64                       `json:"hits"`
	Skipped          int64                       `json:"skipped"`
	Snoozed          int64                       `json:"snoozed"`
	HitDecisions     rulePerformanceHitDecisions `json:"hit_decisions"`
	Cases            rulePerformanceCaseOutcomes `json:"cases"`
}

type rulePerformanceBand struct {
	Alias     string                      `json:"alias"`
	Band      string                      `json:"band"`
	Decisions int64                       `json:"decisions"`
	Outcomes  rulePerformanceHitDecisions `json:"decision_outcomes"`
	Cases     rulePerformanceCaseOutcomes `json:"cases"`
}

type rulePerformanceDaily struct {
	Day        string `json:"day"`
	Executions int64  `json:"executions"`
	Hits       int64  `json:"hits"`
}

func adaptRulePerformanceWindow(w ruleperf.Window) rulePerformanceWindow {
	return rulePerformanceWindow{Days: w.Days, From: w.From, To: w.To, RequestedAt: w.RequestedAt, CoveredFrom: w.CoveredFrom, Complete: w.Complete()}
}

func adaptHitDecisions(c ruleperf.ExecutionCounts) rulePerformanceHitDecisions {
	return rulePerformanceHitDecisions{Approve: c.Approve, Review: c.Review, BlockAndReview: c.BlockAndReview, Decline: c.Decline}
}

func adaptCaseOutcomes(c ruleperf.CaseOutcomes) rulePerformanceCaseOutcomes {
	precision, status := c.Precision()
	return rulePerformanceCaseOutcomes{
		DecisionsInCases: c.DecisionsInCases, Cases: c.Cases, Open: c.Open, Closed: c.Closed(),
		ConfirmedRisk: c.ConfirmedRisk, FalsePositive: c.FalsePositive, ValuableAlert: c.ValuableAlert,
		ClosedWithoutOutcome: c.ClosedWithoutOutcome, Resolved: c.Resolved(), Precision: precision, PrecisionStatus: status,
	}
}

func adaptRulePerformanceRule(r service.RulePerformanceRule) rulePerformanceRule {
	return rulePerformanceRule{
		RuleID: r.Meta.RuleID, Name: r.Meta.Name, IterationID: r.Meta.IterationID, IterationVersion: r.Meta.IterationVersion,
		StableRuleID: r.Meta.StableRuleID, Live: r.Meta.Live,
		Executions: r.Counts.Executions, Hits: r.Counts.Hits, Skipped: r.Counts.Skipped, Snoozed: r.Counts.Snoozed,
		HitDecisions: adaptHitDecisions(r.Counts), Cases: adaptCaseOutcomes(r.Outcomes),
	}
}

func rulePerformanceCounting() gin.H {
	return gin.H{
		"min_resolved_for_precision": ruleperf.MinResolvedForPrecision,
		"max_window_days":            ruleperf.MaxWindowDays,
		"attribution":                "case_once_per_rule",
	}
}

func (h RulePerformanceHandler) params(c *gin.Context, withRule bool) (tenant, scenario, rule string, days int, ok bool) {
	tenant, scenario = c.Param("tenantId"), c.Param("scenarioId")
	if _, err := uuid.Parse(scenario); err != nil {
		h.fail(c, http.StatusBadRequest, "invalid_scenario_id", "scenarioId must be a UUID")
		return
	}
	if withRule {
		rule = c.Param("ruleId")
		if _, err := uuid.Parse(rule); err != nil {
			h.fail(c, http.StatusBadRequest, "invalid_rule_id", "ruleId must be a UUID")
			return
		}
	}
	days, err := ruleperf.ParseWindowDays(c.Query("window_days"))
	if err != nil {
		h.fail(c, http.StatusBadRequest, "invalid_window_days", err.Error())
		return
	}
	return tenant, scenario, rule, days, true
}

func (h RulePerformanceHandler) fail(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"error": gin.H{"code": code, "message": message}})
}

func (h RulePerformanceHandler) failure(c *gin.Context, err error) {
	var authErr *auth.Error
	switch {
	case errors.As(err, &authErr):
		h.fail(c, authErr.Code, "authorization_denied", authErr.Message)
	case errors.Is(err, service.ErrRulePerformanceNotFound):
		h.fail(c, http.StatusNotFound, "not_found", err.Error())
	default:
		slog.Default().Error("rule performance read failed", "event", "rule_performance.read_failed", "error", err)
		h.fail(c, http.StatusInternalServerError, "rule_performance_failed", "rule performance could not be read")
	}
}

// Scenario serves GET /v1/tenants/:tenantId/scenarios/:scenarioId/rule-performance.
func (h RulePerformanceHandler) Scenario(c *gin.Context) {
	tenant, scenario, _, days, ok := h.params(c, false)
	if !ok {
		return
	}
	result, err := h.Service.Scenario(c.Request.Context(), tenant, scenario, days)
	if err != nil {
		h.failure(c, err)
		return
	}
	rules := make([]rulePerformanceRule, len(result.Rules))
	for i, r := range result.Rules {
		rules[i] = adaptRulePerformanceRule(r)
	}
	bands := make([]rulePerformanceBand, len(result.Anomaly))
	for i, b := range result.Anomaly {
		bands[i] = rulePerformanceBand{Alias: b.Alias, Band: b.Band, Decisions: b.Counts.Executions,
			Outcomes: adaptHitDecisions(b.Counts), Cases: adaptCaseOutcomes(b.Outcomes)}
	}
	c.JSON(http.StatusOK, gin.H{
		"scenario_id": result.ScenarioID, "window": adaptRulePerformanceWindow(result.Window), "counting": rulePerformanceCounting(),
		"rules": rules, "rules_truncated": result.RulesTruncated, "anomaly_bands": bands, "totals": adaptCaseOutcomes(result.Totals),
	})
}

// Rule serves GET /v1/tenants/:tenantId/scenarios/:scenarioId/rule-performance/:ruleId.
func (h RulePerformanceHandler) Rule(c *gin.Context) {
	tenant, scenario, rule, days, ok := h.params(c, true)
	if !ok {
		return
	}
	result, err := h.Service.Rule(c.Request.Context(), tenant, scenario, rule, days)
	if err != nil {
		h.failure(c, err)
		return
	}
	daily := make([]rulePerformanceDaily, len(result.Daily))
	for i, d := range result.Daily {
		daily[i] = rulePerformanceDaily{Day: d.Day.UTC().Format("2006-01-02"), Executions: d.Executions, Hits: d.Hits}
	}
	c.JSON(http.StatusOK, gin.H{
		"scenario_id": result.ScenarioID, "window": adaptRulePerformanceWindow(result.Window), "counting": rulePerformanceCounting(),
		"rule": adaptRulePerformanceRule(result.Rule), "daily": daily,
	})
}
