package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"slices"
	"strings"
	"time"
)

var ErrAuthoringDenied = errors.New("workflow access denied")
var ErrAuthoringConflict = errors.New("workflow changed or uses unsupported configuration; refresh before saving")

// Conflict codes of the workflow authoring API (error code of a 409). Each is
// an *AuthoringConflictError that also matches ErrAuthoringConflict.
const (
	// The rule changed since the client read it (updated_at differs).
	// Details: rule_id, current_updated_at.
	ConflictRuleVersionStale = "workflow_rule_version_stale"
	// An update (updated_at sent) names a rule that no longer exists in the
	// scenario. Details: rule_id.
	ConflictRuleNotFound = "workflow_rule_not_found"
	// A create uses a rule id that already exists (in any scenario, deleted
	// rules included). Details: rule_id.
	ConflictRuleIDInUse = "workflow_rule_id_in_use"
	// The scenario already has the maximum number of rules. Details: limit.
	ConflictRuleLimitReached = "workflow_rule_limit_reached"
	// New risk-signal ids are already used by workflow actions. Details:
	// risk_signal_ids (the ids in use, at most MaxAuthoringRiskSignals).
	ConflictRiskSignalIDInUse = "workflow_risk_signal_id_in_use"
	// The scenario's trigger object changed between validation of the
	// risk-signal subjects and the write. Details: expected_trigger_object_type,
	// current_trigger_object_type.
	ConflictTriggerChanged = "workflow_trigger_changed"
	// The scenario has active legacy workflows; structured rules cannot be
	// edited until they are deactivated. Details: scenario_id.
	ConflictLegacyWorkflows = "workflow_legacy_workflows_active"
	// The stored rule uses configuration this contract cannot represent.
	// Details: rule_id.
	ConflictRuleUnsupported = "workflow_rule_unsupported"
)

// MaxAuthoringRulesPerScenario bounds the structured rules of one scenario
// that the authoring API creates.
const MaxAuthoringRulesPerScenario = 500

// AuthoringConflictError is a 409 with a machine-readable reason. Details
// holds only values the caller may already see (ids, versions, the trigger
// object type).
type AuthoringConflictError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *AuthoringConflictError) Error() string { return e.Message }

// Is makes every conflict match ErrAuthoringConflict.
func (e *AuthoringConflictError) Is(target error) bool { return target == ErrAuthoringConflict }

// NewAuthoringConflict builds a conflict error.
func NewAuthoringConflict(code, message string, details map[string]any) *AuthoringConflictError {
	if details == nil {
		details = map[string]any{}
	}
	return &AuthoringConflictError{Code: code, Message: message, Details: details}
}

// ErrAuthoringRuleNotFound is returned when a delete names a rule that does
// not exist in the scenario (404).
var ErrAuthoringRuleNotFound = errors.New("workflow rule not found")

// ErrAuthoringInvalid marks a request that is well-formed JSON but cannot be
// applied to the stored rule (for example changing a case rule into a
// risk-signal rule). The handler maps it to 400.
var ErrAuthoringInvalid = errors.New("invalid workflow change")

// MaxAuthoringSubjectExpressionBytes bounds one risk signal's
// subject_expression (compact JSON) in an authoring request. Realistic
// subjects are a field read or a short transform (under 300 bytes); the bound
// keeps the largest valid request, and so the request body cap, finite. It
// applies to requests only: stored rules written through the v1 API are read
// unchanged.
const MaxAuthoringSubjectExpressionBytes = 4096

// MaxAuthoringRequestBytes caps an authoring request body (PUT and DELETE).
// It is derived from the largest request validation accepts (see
// TestAuthoringBodyCapCoversLargestValidRule): a 64-node condition tree whose
// 63 payload leaves carry the longest field names and values (escaped to
// their longest JSON form), 10 risk signals with subject expressions at
// MaxAuthoringSubjectExpressionBytes, 25 tags and maximal names, plus a 25%
// margin for whitespace, rounded up to 64 KiB. Measured: 252,798 bytes, so
// 315,998 with the margin and 320 KiB rounded. A realistic large rule (10
// signals with short expression subjects, a 40-leaf condition) is about 8 KB.
const MaxAuthoringRequestBytes = 320 << 10

// MaxAuthoringRiskSignals bounds the set_risk_signal actions of one authored
// rule. Each signal is one indexed insert in the decision transaction.
const MaxAuthoringRiskSignals = 10

// Actor is supplied only by the authenticated, private browser gateway.
type AuthoringActor struct {
	UserID, SessionID string
	Version           int64
}

// AuthoringRiskSignal is one set_risk_signal action of an authored rule. ID is
// the workflow action id: client-generated (like the rule id) for a new signal
// and echoed back unchanged to keep a signal across edits. Risk signals record
// it as their source action, and it keys their per-decision idempotency.
type AuthoringRiskSignal struct {
	ID string `json:"id"`
	RiskSignalActionConfig
}

// CaseRule is the authoring contract of one structured workflow rule: one
// condition (outcomes or a condition tree) and its actions.
//
// action_type is the rule's kind:
//   - create_case / add_to_case_if_possible: open or extend a case in inbox_id,
//     plus optional risk_signals; the rule stops evaluation when it matches.
//   - do_nothing: a matching exception that stops evaluation with no effect.
//   - set_risk_signal: only risk_signals (one or more), no case configuration.
//     continue_evaluation (default true) keeps later rules evaluated.
//
// risk_signals and continue_evaluation are optional on input. When absent on
// an update, the stored values are kept, so clients that predate these fields
// can edit a rule without dropping its risk signals.
type CaseRule struct {
	ID                 string                 `json:"id"`
	Name               string                 `json:"name"`
	Enabled            bool                   `json:"enabled"`
	Outcomes           []string               `json:"outcomes"`
	Condition          *ConditionTree         `json:"condition,omitempty"`
	ActionType         ActionType             `json:"action_type"`
	InboxID            string                 `json:"inbox_id"`
	Title              string                 `json:"title"`
	TitleMode          string                 `json:"title_mode,omitempty"`
	TagIDs             []string               `json:"tag_ids"`
	RiskSignals        *[]AuthoringRiskSignal `json:"risk_signals,omitempty"`
	ContinueEvaluation *bool                  `json:"continue_evaluation,omitempty"`
	UpdatedAt          *time.Time             `json:"updated_at"`
}

// HasCaseDestination reports whether the rule routes to an inbox.
func (r CaseRule) HasCaseDestination() bool {
	return r.ActionType == ActionTypeCreateCase || r.ActionType == ActionTypeAddToCaseIfPossible
}

// Signals returns the rule's risk signals (none when the field is absent).
func (r CaseRule) Signals() []AuthoringRiskSignal {
	if r.RiskSignals == nil {
		return nil
	}
	return *r.RiskSignals
}

// Continues reports whether later rules are still evaluated after this one
// matches (structured rule fallthrough).
func (r CaseRule) Continues() bool {
	return r.ContinueEvaluation != nil && *r.ContinueEvaluation
}

// WithDefaults resolves the optional fields: values absent on input are taken
// from current (the stored rule) when there is one, otherwise defaulted (no
// risk signals; risk-signal rules continue evaluation, other rules stop).
func (r CaseRule) WithDefaults(current *CaseRule) CaseRule {
	if r.RiskSignals == nil {
		signals := []AuthoringRiskSignal{}
		if current != nil {
			signals = append(signals, current.Signals()...)
		}
		r.RiskSignals = &signals
	}
	if r.ContinueEvaluation == nil {
		continues := r.ActionType == ActionTypeSetRiskSignal
		if current != nil && current.ActionType == r.ActionType {
			continues = current.Continues()
		}
		r.ContinueEvaluation = &continues
	}
	if r.Condition != nil {
		r.Outcomes = []string{}
		if r.Condition.NullSemantics == "" {
			// Omitted on an update: keep the stored tree's semantics, so an
			// older client never changes how a live rule treats null. A newly
			// authored tree (no stored tree) is three-valued.
			semantics := NullSemanticsThreeValued
			if current != nil && current.Condition != nil {
				semantics = current.Condition.NullSemantics
				if semantics == "" {
					semantics = NullSemanticsTwoValued
				}
			}
			tree := r.Condition.WithNullSemantics(semantics)
			r.Condition = &tree
		}
	}
	if r.TagIDs == nil {
		r.TagIDs = []string{}
	}
	return r
}

func (r CaseRule) Validate() error {
	if r.TitleMode != "" && r.TitleMode != "template" {
		return fmt.Errorf("invalid title mode")
	}
	caseless := r.ActionType == ActionTypeDoNothing || r.ActionType == ActionTypeSetRiskSignal
	if r.TitleMode == "template" {
		if caseless {
			return fmt.Errorf("%s cannot have a title template", r.ActionType)
		}
		if _, err := ExpandTitle(r.Title, nil); err != nil {
			return err
		}
	}
	ids := append([]string{r.ID}, r.TagIDs...)
	if !caseless {
		ids = append(ids, r.InboxID)
	}
	for _, id := range ids {
		if v, e := uuid.Parse(id); e != nil || v == uuid.Nil {
			return fmt.Errorf("invalid resource ID")
		}
	}
	if strings.TrimSpace(r.Name) == "" || len(r.Name) > 200 || (!caseless && (strings.TrimSpace(r.Title) == "" || len(r.Title) > 200)) {
		return fmt.Errorf("rule name and literal case title are required (maximum 200 bytes)")
	}
	if !r.HasCaseDestination() && r.ActionType != ActionTypeDoNothing && r.ActionType != ActionTypeSetRiskSignal {
		return fmt.Errorf("unsupported case action")
	}
	if r.ActionType == ActionTypeDoNothing && (r.Condition == nil || r.InboxID != "" || r.Title != "" || len(r.TagIDs) != 0) {
		return fmt.Errorf("do nothing requires conditions and no case configuration")
	}
	if r.ActionType == ActionTypeSetRiskSignal && (r.InboxID != "" || r.Title != "" || len(r.TagIDs) != 0) {
		return fmt.Errorf("set_risk_signal rules have no case configuration")
	}
	if err := r.validateRiskSignals(); err != nil {
		return err
	}
	if r.Condition != nil {
		if err := r.Condition.Validate(); err != nil {
			return err
		}
		if len(r.Outcomes) != 0 {
			return fmt.Errorf("use either condition or outcomes")
		}
	}
	if (r.Condition == nil && len(r.Outcomes) == 0) || len(r.Outcomes) > 4 || len(r.TagIDs) > 25 {
		return fmt.Errorf("select outcomes and at most 25 tags")
	}
	seen := map[string]bool{}
	for _, v := range r.Outcomes {
		if !slices.Contains([]string{"approve", "review", "block_and_review", "decline"}, v) || seen[v] {
			return fmt.Errorf("invalid or duplicate outcome")
		}
		seen[v] = true
	}
	seen = map[string]bool{}
	for _, v := range r.TagIDs {
		if seen[v] {
			return fmt.Errorf("duplicate tag")
		}
		seen[v] = true
	}
	return nil
}

// ValidateInput is Validate plus the bounds that apply to requests only.
func (r CaseRule) ValidateInput() error {
	if err := r.Validate(); err != nil {
		return err
	}
	for _, signal := range r.Signals() {
		expression := bytes.TrimSpace(signal.SubjectExpression)
		if len(expression) == 0 || bytes.Equal(expression, []byte("null")) {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, expression); err != nil {
			return fmt.Errorf("set_risk_signal subject_expression must be a rule expression object")
		}
		if compact.Len() > MaxAuthoringSubjectExpressionBytes {
			return fmt.Errorf("set_risk_signal subject_expression must be at most %d bytes of compact JSON", MaxAuthoringSubjectExpressionBytes)
		}
	}
	return nil
}

func (r CaseRule) validateRiskSignals() error {
	signals := r.Signals()
	switch r.ActionType {
	case ActionTypeSetRiskSignal:
		if len(signals) == 0 {
			return fmt.Errorf("set_risk_signal rules require at least one risk signal")
		}
	case ActionTypeDoNothing:
		if len(signals) != 0 {
			return fmt.Errorf("do nothing cannot set risk signals; use a set_risk_signal rule")
		}
	}
	if r.Continues() && r.ActionType != ActionTypeSetRiskSignal {
		return fmt.Errorf("only set_risk_signal rules can continue evaluation")
	}
	if len(signals) > MaxAuthoringRiskSignals {
		return fmt.Errorf("a rule allows at most %d risk signals", MaxAuthoringRiskSignals)
	}
	seen := map[string]bool{r.ID: true}
	for _, signal := range signals {
		id, err := uuid.Parse(signal.ID)
		if err != nil || id == uuid.Nil || id.String() != signal.ID {
			return fmt.Errorf("risk signal id must be a lowercase UUID")
		}
		if seen[signal.ID] {
			return fmt.Errorf("duplicate risk signal id")
		}
		seen[signal.ID] = true
		// The same validation, limits and messages as the v1 workflow-rule API.
		if err := signal.RiskSignalActionConfig.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ActionConfig encodes a signal as the set_risk_signal action_config. It is
// re-parsed with the strict v1 parser, so both APIs accept exactly the same
// configurations.
func (s AuthoringRiskSignal) ActionConfig() (json.RawMessage, error) {
	raw, err := json.Marshal(s.RiskSignalActionConfig)
	if err != nil {
		return nil, err
	}
	if _, err := ParseRiskSignalActionConfig(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// SameAuthoredRule compares two rules for an idempotent replay, ignoring the
// version and normalizing JSON (stored JSONB reorders keys and whitespace in
// subject expressions and condition values).
func SameAuthoredRule(a, b CaseRule) bool {
	a.UpdatedAt, b.UpdatedAt = nil, nil
	canonical := func(r CaseRule) []byte {
		raw, err := json.Marshal(r)
		if err != nil {
			return nil
		}
		var value any
		if json.Unmarshal(raw, &value) != nil {
			return nil
		}
		out, _ := json.Marshal(value)
		return out
	}
	left, right := canonical(a), canonical(b)
	return left != nil && bytes.Equal(left, right)
}

type AuthoringPage struct {
	ScenarioName string     `json:"scenario_name"`
	Rules        []CaseRule `json:"rules"`
	// OtherRules counts active structured rules this contract cannot
	// represent (for example created through the v1 API with several
	// conditions or other action types). They are kept and still evaluated.
	OtherRules      int  `json:"other_rules"`
	LegacyWorkflows bool `json:"legacy_workflows"`
}
