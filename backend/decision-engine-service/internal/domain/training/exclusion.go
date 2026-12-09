// Package training holds the decision-engine owned training-exclusion model
// (STATISTICAL_INTELLIGENCE_PLAN.md section 3.6). An exclusion marks tenant
// records that must not feed behavioural baselines or anomaly-model training.
package training

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
)

// Scopes. A record exclusion covers one (object_type, object_id). An
// entity-period exclusion covers every record of object_type whose
// entity_field equals entity_value and whose time_field lies in
// [period_start, period_end).
const (
	ScopeRecord       = "record"
	ScopeEntityPeriod = "entity_period"
)

// Sources, matching the core.training_exclusions source check constraint.
const (
	SourceDecisionOutcome    = "decision_outcome"
	SourceInvestigatorReview = "investigator_review"
	SourceScreening          = "screening"
	SourceManual             = "manual"
	SourceAccountPeriod      = "account_period"
	// SourceOpenCase rows are written and reversed by the case training-state
	// callback (case_state.go). One row per activation: a reactivation after a
	// reversal inserts a new row, so every row keeps a one-way lifecycle.
	SourceOpenCase = "open_case"
)

// Sources lists every source value, in the order of the check constraint.
var Sources = [...]string{SourceDecisionOutcome, SourceInvestigatorReview, SourceScreening, SourceManual, SourceAccountPeriod, SourceOpenCase}

// Reason codes written by the system sources.
const (
	ReasonDecisionDecline         = "decision_decline"
	ReasonDecisionBlockAndReview  = "decision_block_and_review"
	ReasonInvestigatorDecline     = "investigator_decline"
	ReasonScreeningConfirmedMatch = "screening_confirmed_match"
	ReasonCaseInvestigation       = "case_investigation"
)

// InvestigatorExcludingAction is the investigator review value that records an
// exclusion. core.investigator_reviews.status allows only "approve" and
// "decline"; there is no separate "confirmed fraud" or "suspicious" value. An
// investigator "decline" is the human judgement that the reviewed transaction
// must not proceed, i.e. confirmed or suspected fraud. "approve" clears it and
// records nothing.
const InvestigatorExcludingAction = "decline"

// Limits, mirrored by database check constraints.
const (
	MaxObjectTypeBytes = 128
	MaxObjectIDBytes   = 1024
	MaxFieldNameBytes  = 128
	MaxEntityValueByte = 512
	MaxNoteBytes       = 2000
	// MaxAccountPeriod bounds one entity-period exclusion so that a consumer
	// expanding it touches a bounded time range.
	MaxAccountPeriod = 366 * 24 * time.Hour
	MaxListLimit     = 200
	DefaultListLimit = 50
)

// ManualReasonCodes are the reason codes an analyst may give for a manual
// record exclusion; AccountPeriodReasonCodes for an account-period exclusion.
var (
	ManualReasonCodes        = []string{"confirmed_fraud", "suspected_fraud", "test_traffic", "data_quality", "other"}
	AccountPeriodReasonCodes = []string{"account_takeover", "confirmed_fraud", "other"}
	reasonCodePattern        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// Exclusion is one row of core.training_exclusions.
type Exclusion struct {
	ID          string
	TenantID    string
	Scope       string
	ObjectType  string
	ObjectID    string
	EntityField string
	EntityValue string
	TimeField   string
	PeriodStart *time.Time
	PeriodEnd   *time.Time
	Source      string
	SourceRef   string
	ReasonCode  string
	Note        string
	DecisionID  string
	CaseID      string
	ActorID     string
	RequestHash string
	ExcludedAt  time.Time

	ReversedAt          *time.Time
	ReversedBy          string
	ReversalNote        string
	ReversalOperationID string

	// ChangeSeq is nil until the sequencer assigns it.
	ChangeSeq *int64
	ChangedAt time.Time
}

func (e Exclusion) Active() bool { return e.ReversedAt == nil }

// Reversible reports whether an analyst may reverse an exclusion from source.
// Decision-outcome, investigator-review and screening exclusions are final by
// plan section 3.6. Open-case exclusions are reversed only by the system, from
// case-manager's training-state events, never through the analyst API.
func Reversible(source string) bool {
	return source == SourceManual || source == SourceAccountPeriod
}

// Validate checks a new (unreversed) exclusion before it is written. The
// database enforces the same shape.
func (e Exclusion) Validate() error {
	if strings.TrimSpace(e.ID) == "" || strings.TrimSpace(e.TenantID) == "" {
		return Invalid("Exclusion id and tenant are required.")
	}
	if err := validateBounded("object_type", e.ObjectType, MaxObjectTypeBytes); err != nil {
		return err
	}
	if err := validateBounded("source_ref", e.SourceRef, 128); err != nil {
		return err
	}
	if !reasonCodePattern.MatchString(e.ReasonCode) {
		return Invalid("reason_code must match " + reasonCodePattern.String() + ".")
	}
	switch e.Source {
	case SourceDecisionOutcome, SourceInvestigatorReview, SourceScreening, SourceManual, SourceOpenCase:
		if e.Scope != ScopeRecord {
			return Invalid("Only account-period exclusions cover an entity period.")
		}
	case SourceAccountPeriod:
		if e.Scope != ScopeEntityPeriod {
			return Invalid("Account-period exclusions cover an entity period.")
		}
	default:
		return Invalid("Unknown exclusion source.")
	}
	switch e.Scope {
	case ScopeRecord:
		if err := validateBounded("object_id", e.ObjectID, MaxObjectIDBytes); err != nil {
			return err
		}
		if e.EntityField != "" || e.EntityValue != "" || e.TimeField != "" || e.PeriodStart != nil || e.PeriodEnd != nil {
			return Invalid("A record exclusion has no entity or period.")
		}
	case ScopeEntityPeriod:
		if e.ObjectID != "" {
			return Invalid("An entity-period exclusion has no object_id.")
		}
		if err := validateBounded("entity_field", e.EntityField, MaxFieldNameBytes); err != nil {
			return err
		}
		if err := validateBounded("entity_value", e.EntityValue, MaxEntityValueByte); err != nil {
			return err
		}
		if err := validateBounded("time_field", e.TimeField, MaxFieldNameBytes); err != nil {
			return err
		}
		if e.PeriodStart == nil || e.PeriodEnd == nil || !e.PeriodEnd.After(*e.PeriodStart) {
			return Invalid("period_end must be after period_start.")
		}
		if e.PeriodEnd.Sub(*e.PeriodStart) > MaxAccountPeriod {
			return Invalid(fmt.Sprintf("An account period may span at most %d days.", int(MaxAccountPeriod.Hours()/24)))
		}
	default:
		return Invalid("Unknown exclusion scope.")
	}
	if e.Note != "" {
		if err := validateBounded("note", e.Note, MaxNoteBytes); err != nil {
			return err
		}
	}
	if Reversible(e.Source) && (strings.TrimSpace(e.ActorID) == "" || strings.TrimSpace(e.Note) == "" || e.RequestHash == "") {
		return Invalid("Analyst exclusions require an actor, a note and a request digest.")
	}
	if e.Source == SourceOpenCase && (strings.TrimSpace(e.DecisionID) == "" || strings.TrimSpace(e.CaseID) == "") {
		return Invalid("Open-case exclusions require a decision and a case.")
	}
	if e.ReversedAt != nil {
		return Invalid("A new exclusion cannot already be reversed.")
	}
	return nil
}

func validateBounded(name, value string, maxBytes int) error {
	if strings.TrimSpace(value) == "" || len(value) > maxBytes || !utf8.ValidString(value) {
		return Invalid(fmt.Sprintf("%s must be 1-%d bytes of text.", name, maxBytes))
	}
	return nil
}

// ForDecisionOutcome returns the exclusion a persisted decision records, if
// any: decline and block_and_review exclude the decision's trigger record.
// The decision id is the idempotency key, so replaying the same decision
// persistence writes nothing new.
func ForDecisionOutcome(item decision.Decision, id string, at time.Time) (Exclusion, bool) {
	var reason string
	switch item.Outcome {
	case decision.OutcomeDecline:
		reason = ReasonDecisionDecline
	case decision.OutcomeBlockAndReview:
		reason = ReasonDecisionBlockAndReview
	default:
		return Exclusion{}, false
	}
	return Exclusion{
		ID:         id,
		TenantID:   item.TenantID,
		Scope:      ScopeRecord,
		ObjectType: item.ObjectType,
		ObjectID:   item.ObjectID,
		Source:     SourceDecisionOutcome,
		SourceRef:  item.ID,
		ReasonCode: reason,
		DecisionID: item.ID,
		ExcludedAt: at,
	}, true
}

// RecordCommand is an analyst's manual record exclusion.
type RecordCommand struct {
	OperationID string `json:"operation_id"`
	ObjectType  string `json:"object_type"`
	ObjectID    string `json:"object_id"`
	ReasonCode  string `json:"reason_code"`
	Note        string `json:"note"`
	CaseID      string `json:"case_id,omitempty"`
}

// AccountPeriodCommand is an analyst's entity-period exclusion, typically after
// a case confirms account takeover.
type AccountPeriodCommand struct {
	OperationID string    `json:"operation_id"`
	ObjectType  string    `json:"object_type"`
	EntityField string    `json:"entity_field"`
	EntityValue string    `json:"entity_value"`
	TimeField   string    `json:"time_field"`
	PeriodStart time.Time `json:"period_start"`
	PeriodEnd   time.Time `json:"period_end"`
	ReasonCode  string    `json:"reason_code"`
	Note        string    `json:"note"`
	CaseID      string    `json:"case_id,omitempty"`
}

// ReverseCommand reverses an analyst exclusion.
type ReverseCommand struct {
	OperationID string `json:"operation_id"`
	Note        string `json:"note"`
}

// Normalize trims free text and canonicalizes times; Hash is computed over the
// normalized command so a replay with cosmetic whitespace differences matches.
func (c RecordCommand) Normalize() RecordCommand {
	c.OperationID = strings.ToLower(strings.TrimSpace(c.OperationID))
	c.ObjectType = strings.TrimSpace(c.ObjectType)
	c.ObjectID = strings.TrimSpace(c.ObjectID)
	c.ReasonCode = strings.TrimSpace(c.ReasonCode)
	c.Note = strings.TrimSpace(c.Note)
	c.CaseID = strings.ToLower(strings.TrimSpace(c.CaseID))
	return c
}

func (c AccountPeriodCommand) Normalize() AccountPeriodCommand {
	c.OperationID = strings.ToLower(strings.TrimSpace(c.OperationID))
	c.ObjectType = strings.TrimSpace(c.ObjectType)
	c.EntityField = strings.TrimSpace(c.EntityField)
	c.EntityValue = strings.TrimSpace(c.EntityValue)
	c.TimeField = strings.TrimSpace(c.TimeField)
	c.PeriodStart = c.PeriodStart.UTC()
	c.PeriodEnd = c.PeriodEnd.UTC()
	c.ReasonCode = strings.TrimSpace(c.ReasonCode)
	c.Note = strings.TrimSpace(c.Note)
	c.CaseID = strings.ToLower(strings.TrimSpace(c.CaseID))
	return c
}

func (c ReverseCommand) Normalize() ReverseCommand {
	c.OperationID = strings.ToLower(strings.TrimSpace(c.OperationID))
	c.Note = strings.TrimSpace(c.Note)
	return c
}

// CheckReasonCode validates an analyst reason code against the allowed set.
func CheckReasonCode(code string, allowed []string) error {
	if !slices.Contains(allowed, code) {
		return Invalid("reason_code must be one of: " + strings.Join(allowed, ", ") + ".")
	}
	return nil
}

// HashCommand returns the digest stored with an analyst exclusion. A replay
// with the same operation id must carry the same digest.
func HashCommand(kind string, command any) (string, error) {
	raw, err := json.Marshal(struct {
		Kind    string `json:"kind"`
		Command any    `json:"command"`
	}{kind, command})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ListFilter selects exclusions for the analyst list. Cursor is the opaque
// keyset position returned by the previous page.
type ListFilter struct {
	ObjectType string
	ObjectID   string
	Source     string
	Active     *bool
	Limit      int
	Cursor     *ListCursor
}

type ListCursor struct {
	ExcludedAt time.Time
	ID         string
}

type Page struct {
	Items      []Exclusion
	NextCursor *ListCursor
}

// Error is a typed failure mapped to an HTTP status by the handler.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func Invalid(message string) error  { return &Error{400, "invalid_request", message} }
func NotFound(message string) error { return &Error{404, "not_found", message} }
func Conflict(message string) error { return &Error{409, "conflict", message} }
