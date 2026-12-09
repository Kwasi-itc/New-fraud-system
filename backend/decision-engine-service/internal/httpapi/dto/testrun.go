package dto

import (
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

type CreateTestRunRequest struct {
	PhantomIterationID string    `json:"phantom_iteration_id"`
	ExpiresAt          time.Time `json:"expires_at"`
}

type TestRunResponse struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ScenarioID         string    `json:"scenario_id"`
	LiveIterationID    string    `json:"live_iteration_id"`
	PhantomIterationID string    `json:"phantom_iteration_id"`
	Status             string    `json:"status"`
	CreatedAt          time.Time `json:"created_at"`
	ExpiresAt          time.Time `json:"expires_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

func AdaptTestRun(t scenario.TestRun) TestRunResponse {
	return TestRunResponse{
		ID:                 t.ID,
		TenantID:           t.TenantID,
		ScenarioID:         t.ScenarioID,
		LiveIterationID:    t.LiveIterationID,
		PhantomIterationID: t.PhantomIterationID,
		Status:             string(t.Status),
		CreatedAt:          t.CreatedAt,
		ExpiresAt:          t.ExpiresAt,
		UpdatedAt:          t.UpdatedAt,
	}
}

type TestRunEvaluationResponse struct {
	Live    DecisionEvaluationResponse `json:"live"`
	Phantom DecisionEvaluationResponse `json:"phantom"`
	// SemanticsParity is additive: the draft under v1/v2/v3 and the
	// live-vs-draft comparison (live_vs_draft).
	SemanticsParity *service.TestRunSemanticsParity `json:"semantics_parity,omitempty"`
}

func AdaptTestRunEvaluation(result service.TestRunEvaluationResult) TestRunEvaluationResponse {
	return TestRunEvaluationResponse{
		Live:            AdaptDecisionEvaluation(result.Live),
		Phantom:         AdaptDecisionEvaluation(result.Phantom),
		SemanticsParity: result.SemanticsParity,
	}
}

// TestRunComparisonResponse is one test-run evaluation's live-vs-draft
// comparison.
type TestRunComparisonResponse struct {
	ID                string  `json:"id"`
	PhantomDecisionID *string `json:"phantom_decision_id"`
	ObjectID          string  `json:"object_id"`
	Category          string  `json:"category"`
	LiveSemantics     string  `json:"live_semantics"`
	DraftSemantics    string  `json:"draft_semantics"`
	LiveTriggered     bool    `json:"live_triggered"`
	DraftTriggered    bool    `json:"draft_triggered"`
	LiveOutcome       string  `json:"live_outcome,omitempty"`
	DraftOutcome      string  `json:"draft_outcome,omitempty"`
	LiveScore         int     `json:"live_score"`
	DraftScore        int     `json:"draft_score"`
	ChangedRuleCount  int     `json:"changed_rule_count"`
	// LiveOnlyRuleCount is the part of ChangedRuleCount without a phantom
	// rule execution; null for comparisons stored before it was recorded.
	LiveOnlyRuleCount *int      `json:"live_only_rule_count"`
	CreatedAt         time.Time `json:"created_at"`
}

func AdaptTestRunComparison(item decision.TestRunComparison) TestRunComparisonResponse {
	return TestRunComparisonResponse{
		ID: item.ID, PhantomDecisionID: item.PhantomDecisionID, ObjectID: item.ObjectID, Category: item.Category,
		LiveSemantics: item.LiveSemantics, DraftSemantics: item.DraftSemantics, LiveTriggered: item.LiveTriggered, DraftTriggered: item.DraftTriggered,
		LiveOutcome: item.LiveOutcome, DraftOutcome: item.DraftOutcome, LiveScore: item.LiveScore, DraftScore: item.DraftScore,
		ChangedRuleCount: item.ChangedRuleCount, LiveOnlyRuleCount: item.LiveOnlyRuleCount, CreatedAt: item.CreatedAt,
	}
}

// LiveOnlyRuleChangeResponse is a changed live rule with no draft
// counterpart (draft outcome "absent").
type LiveOnlyRuleChangeResponse struct {
	RuleName     string `json:"rule_name"`
	LiveRuleID   string `json:"live_rule_id"`
	StableRuleID string `json:"stable_rule_id,omitempty"`
	LiveOutcome  string `json:"live_outcome"`
	DraftOutcome string `json:"draft_outcome"`
}

func AdaptLiveOnlyRuleChange(item decision.LiveOnlyRuleChange) LiveOnlyRuleChangeResponse {
	return LiveOnlyRuleChangeResponse{RuleName: item.RuleName, LiveRuleID: item.LiveRuleID, StableRuleID: item.StableRuleID,
		LiveOutcome: item.LiveOutcome, DraftOutcome: service.RuleOutcomeAbsent}
}

// PhantomRuleExecutionResponse is a phantom rule execution with its stored
// evaluation tree (present only when its outcome differed from live).
type PhantomRuleExecutionResponse struct {
	ID                string                    `json:"id"`
	PhantomDecisionID string                    `json:"phantom_decision_id"`
	RuleID            string                    `json:"rule_id"`
	RuleName          string                    `json:"rule_name"`
	Outcome           string                    `json:"outcome"`
	LiveOutcome       string                    `json:"live_outcome,omitempty"`
	SkipReason        string                    `json:"skip_reason,omitempty"`
	ScoreModifier     int                       `json:"score_modifier"`
	Evaluation        *domainast.EvaluationNode `json:"evaluation,omitempty"`
	CreatedAt         time.Time                 `json:"created_at"`
}

func AdaptPhantomRuleExecution(item decision.PhantomRuleExecution) PhantomRuleExecutionResponse {
	return PhantomRuleExecutionResponse{
		ID: item.ID, PhantomDecisionID: item.PhantomDecisionID, RuleID: item.RuleID, RuleName: item.RuleName, Outcome: item.Outcome,
		LiveOutcome: item.LiveOutcome, SkipReason: item.SkipReason, ScoreModifier: item.ScoreModifier, Evaluation: item.Evaluation, CreatedAt: item.CreatedAt,
	}
}

type TestRunDecisionSummaryResponse struct {
	Outcome string `json:"outcome"`
	Score   int    `json:"score"`
	Count   int    `json:"count"`
}

func AdaptTestRunDecisionSummary(item service.TestRunDecisionSummary) TestRunDecisionSummaryResponse {
	return TestRunDecisionSummaryResponse{
		Outcome: item.Outcome,
		Score:   item.Score,
		Count:   item.Count,
	}
}

type TestRunRuleStatResponse struct {
	RuleID       string `json:"rule_id"`
	RuleName     string `json:"rule_name"`
	HitCount     int    `json:"hit_count"`
	NoHitCount   int    `json:"no_hit_count"`
	SnoozedCount int    `json:"snoozed_count"`
	SkippedCount int    `json:"skipped_count"`
	TotalCount   int    `json:"total_count"`
}

func AdaptTestRunRuleStat(item service.TestRunRuleStat) TestRunRuleStatResponse {
	return TestRunRuleStatResponse{
		RuleID:       item.RuleID,
		RuleName:     item.RuleName,
		HitCount:     item.HitCount,
		NoHitCount:   item.NoHitCount,
		SnoozedCount: item.SnoozedCount,
		SkippedCount: item.SkippedCount,
		TotalCount:   item.TotalCount,
	}
}

func AdaptPhantomDecision(item decision.PhantomDecision) DecisionResponse {
	return DecisionResponse{
		ID:                  item.ID,
		TenantID:            item.TenantID,
		ScenarioID:          item.ScenarioID,
		ScenarioIterationID: item.ScenarioIterationID,
		ObjectID:            item.ObjectID,
		ObjectType:          item.ObjectType,
		Outcome:             string(item.Outcome),
		Score:               item.Score,
		Triggered:           item.Triggered,
		CreatedAt:           item.CreatedAt,
	}
}
