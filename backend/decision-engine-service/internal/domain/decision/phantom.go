package decision

import (
	"encoding/json"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

type PhantomDecision struct {
	ID                  string
	TestRunID           string
	TenantID            string
	ScenarioID          string
	ScenarioIterationID string
	ObjectID            string
	ObjectType          string
	Outcome             Outcome
	Score               int
	Triggered           bool
	CreatedAt           time.Time
}

type PhantomRuleExecution struct {
	ID                string
	PhantomDecisionID string
	RuleID            string
	RuleName          string
	Outcome           string
	SkipReason        string
	ScoreModifier     int
	// LiveOutcome is the outcome of the matching live rule in the same test
	// run evaluation ("" when the live iteration did not trigger or has no
	// matching rule). Recorded only when it differs from Outcome.
	LiveOutcome string
	// Evaluation is the bounded evaluation tree, stored only for executions
	// whose outcome differs from live (BoundPhantomEvaluation).
	Evaluation *domainast.EvaluationNode
	CreatedAt  time.Time
}

// Bounds on the evaluation trees stored for phantom rule executions whose
// outcome differs from live. A tree is the same evidence the live decision
// returns; realistic rule trees measured 0.2-2.2 KiB of JSON
// (TestPhantomEvaluationTreeSizes: threshold, three conditions, a 50-value
// list, nine nested comparisons), so 16 KiB keeps every realistic tree
// whole while bounding pathological ones (large list constants, deep
// generated formulas). At most MaxPhantomEvaluationsPerDecision trees are
// stored per phantom decision, so one test-run evaluation adds at most
// 16 x 16 KiB = 256 KiB.
const (
	MaxPhantomEvaluationBytes        = 16 << 10
	MaxPhantomEvaluationsPerDecision = 16

	PhantomEvaluationOmittedTooLarge      = "too_large"
	PhantomEvaluationOmittedDecisionLimit = "decision_limit"
)

// BoundPhantomEvaluation returns the tree to store for a differing phantom
// execution: the tree itself when it fits MaxPhantomEvaluationBytes, or a
// root-only stub whose details say why the tree was omitted. stored is the
// number of trees already kept for the phantom decision.
func BoundPhantomEvaluation(tree *domainast.EvaluationNode, stored int) *domainast.EvaluationNode {
	if tree == nil {
		return nil
	}
	if stored >= MaxPhantomEvaluationsPerDecision {
		return omittedEvaluation(tree, PhantomEvaluationOmittedDecisionLimit, 0)
	}
	raw, err := json.Marshal(tree)
	if err != nil {
		return omittedEvaluation(tree, "unencodable", 0)
	}
	if len(raw) > MaxPhantomEvaluationBytes {
		return omittedEvaluation(tree, PhantomEvaluationOmittedTooLarge, len(raw))
	}
	return tree
}

func omittedEvaluation(tree *domainast.EvaluationNode, reason string, size int) *domainast.EvaluationNode {
	details := map[string]any{"evaluation_omitted": reason, "limit_bytes": MaxPhantomEvaluationBytes}
	if size > 0 {
		details["evaluation_bytes"] = size
	}
	if reason == PhantomEvaluationOmittedDecisionLimit {
		details["limit_per_decision"] = MaxPhantomEvaluationsPerDecision
	}
	stub := &domainast.EvaluationNode{Function: tree.Function, Details: details}
	switch tree.ReturnValue.(type) {
	case nil, bool, string, float64, int, int64:
		stub.ReturnValue = tree.ReturnValue
	}
	return stub
}

// Outcome-change categories of a test-run evaluation, comparing the draft
// (phantom) iteration with the live iteration on the same object. Ordered
// from the largest change to none; an evaluation is counted in the first
// category that applies.
const (
	OutcomeChangeTrigger      = "trigger_changed"
	OutcomeChangeOutcome      = "outcome_changed"
	OutcomeChangeScore        = "score_changed"
	OutcomeChangeRuleOutcomes = "rule_outcomes_changed"
	OutcomeChangeNone         = "unchanged"
)

// OutcomeChangeCategories lists every category, largest change first.
func OutcomeChangeCategories() []string {
	return []string{OutcomeChangeTrigger, OutcomeChangeOutcome, OutcomeChangeScore, OutcomeChangeRuleOutcomes, OutcomeChangeNone}
}

// ValidOutcomeChange reports whether value is a known category.
func ValidOutcomeChange(value string) bool {
	for _, item := range OutcomeChangeCategories() {
		if item == value {
			return true
		}
	}
	return false
}

// TestRunComparison records one test-run evaluation's live-vs-draft
// comparison. PhantomDecisionID is nil when the draft did not trigger (no
// phantom decision is stored then).
type TestRunComparison struct {
	ID                string
	TenantID          string
	TestRunID         string
	PhantomDecisionID *string
	ObjectID          string
	Category          string
	LiveSemantics     string
	DraftSemantics    string
	LiveTriggered     bool
	DraftTriggered    bool
	LiveOutcome       string
	DraftOutcome      string
	LiveScore         int
	DraftScore        int
	// ChangedRuleCount counts every rule whose outcome differs between the
	// sides: draft rules (stored as phantom rule executions with a
	// LiveOutcome) plus live-only rules (LiveOnlyRuleCount).
	ChangedRuleCount int
	// LiveOnlyRuleCount counts changed live rules with no matching draft
	// rule. They have no phantom rule execution. Nil on rows written before
	// migration 000051.
	LiveOnlyRuleCount *int
	// LiveOnlyRules lists the first MaxStoredLiveOnlyRuleChanges of them, in
	// live rule order; read only with a phantom decision's rule executions.
	LiveOnlyRules []LiveOnlyRuleChange
	CreatedAt     time.Time
}

// MaxStoredLiveOnlyRuleChanges bounds the live-only rule changes stored per
// test-run comparison (about 200 bytes each). LiveOnlyRuleCount stays exact.
const MaxStoredLiveOnlyRuleChanges = 64

// LiveOnlyRuleChange is a live rule that has no matching draft rule in one
// test-run evaluation; its draft outcome is "absent". It is the only record
// of such a change: phantom rule executions exist only for draft rules.
type LiveOnlyRuleChange struct {
	RuleName     string `json:"rule_name"`
	LiveRuleID   string `json:"live_rule_id"`
	StableRuleID string `json:"stable_rule_id,omitempty"`
	LiveOutcome  string `json:"live_outcome"`
}

// LiveOnlyRuleChanges is the stored live-only part of one comparison.
type LiveOnlyRuleChanges struct {
	// Count is nil for comparisons written before migration 000051.
	Count *int
	Rules []LiveOnlyRuleChange
}
