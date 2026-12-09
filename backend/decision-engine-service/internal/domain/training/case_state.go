package training

import (
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Case training-state callback (case-manager-service TRAINING_STATE_CONTRACT.md,
// schema version 1). Each event is a full snapshot of one decision's case
// state; the receiver applies only the newest event per (tenant, decision),
// ordered by Sequence.
const CaseTrainingStateSchemaVersion = 1

// Case events as sent by case-manager. Event is informational: the exclusion
// effect is derived from CaseStatus and Outcome, so an event name added later
// with a consistent snapshot still applies.
const (
	CaseEventLinked   = "linked"
	CaseEventUnlinked = "unlinked"
	CaseEventClosed   = "closed"
	CaseEventReopened = "reopened"
)

// Case status values in the callback (null means the decision is unlinked).
const (
	CaseStatusOpen   = "open"
	CaseStatusClosed = "closed"
)

// Case outcomes known today (case_manager.cases.outcome).
const (
	CaseOutcomeFalsePositive = "false_positive"
	CaseOutcomeConfirmedRisk = "confirmed_risk"
	CaseOutcomeValuableAlert = "valuable_alert"
	CaseOutcomeUnset         = "unset"
)

// CaseReversingOutcomes are the closing outcomes that reverse an open-case
// exclusion: the investigation cleared the activity, so the decision's record
// returns to baselines and training. Every other outcome keeps the exclusion,
// including outcomes this service does not recognise (fail safe, as the
// contract requires).
//
// valuable_alert keeps the exclusion. That is a product default awaiting
// confirmation by the decision-engine owner: investigators found the alert
// worthwhile and did not clear the activity as normal, so the conservative
// choice is to keep it out of training. Changing it is a one-line edit here,
// but only affects events applied afterwards.
var CaseReversingOutcomes = [...]string{CaseOutcomeFalsePositive}

// Limits for free-text fields of the callback. They bound storage only; the
// contract allows any outcome string, and unknown ones keep the exclusion.
const (
	MaxCaseEventBytes   = 32
	MaxCaseOutcomeBytes = 64
)

// CaseExclusionEffect is the state of the open-case exclusion that the newest
// event for a decision requires.
type CaseExclusionEffect string

const (
	// CaseEffectNone: the decision is not linked to any case; no active
	// exclusion from this source.
	CaseEffectNone CaseExclusionEffect = "none"
	// CaseEffectActive: under investigation, or closed with an outcome that
	// keeps the exclusion.
	CaseEffectActive CaseExclusionEffect = "active"
	// CaseEffectReversed: closed with a reversing outcome.
	CaseEffectReversed CaseExclusionEffect = "reversed"
)

// Excludes reports whether the effect requires an active exclusion.
func (e CaseExclusionEffect) Excludes() bool { return e == CaseEffectActive }

// CaseTrainingEvent is one decoded callback body.
type CaseTrainingEvent struct {
	SchemaVersion int       `json:"schema_version"`
	EventID       string    `json:"event_id"`
	TenantID      string    `json:"tenant_id"`
	CaseID        string    `json:"case_id"`
	DecisionID    string    `json:"decision_id"`
	Sequence      int64     `json:"sequence"`
	Event         string    `json:"event"`
	CaseStatus    *string   `json:"case_status"`
	Outcome       *string   `json:"outcome"`
	OccurredAt    time.Time `json:"occurred_at"`
}

// ErrUnsupportedCaseSchema marks a well-formed event of a schema version this
// service does not implement. It is not applied and not recorded.
type ErrUnsupportedCaseSchema struct{ Version int }

func (e ErrUnsupportedCaseSchema) Error() string {
	return fmt.Sprintf("case training-state schema_version %d is not supported (supported: %d)", e.Version, CaseTrainingStateSchemaVersion)
}

func parseNonzeroUUID(name, value string) (string, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return "", Invalid(name + " must be a nonzero UUID.")
	}
	return id.String(), nil
}

// Normalize canonicalizes identifiers. Validate must pass first.
func (e CaseTrainingEvent) Normalize() CaseTrainingEvent {
	for _, field := range []*string{&e.EventID, &e.TenantID, &e.CaseID, &e.DecisionID} {
		if id, err := uuid.Parse(*field); err == nil {
			*field = id.String()
		}
	}
	e.OccurredAt = e.OccurredAt.UTC()
	return e
}

// Validate rejects malformed events (HTTP 400) and reports an unsupported
// schema version separately. It enforces the contract's allowed combinations
// of case_status and outcome, and the event names whose meaning is fixed.
func (e CaseTrainingEvent) Validate() error {
	if e.SchemaVersion < 1 {
		return Invalid("schema_version is required.")
	}
	if e.SchemaVersion != CaseTrainingStateSchemaVersion {
		return ErrUnsupportedCaseSchema{Version: e.SchemaVersion}
	}
	for name, value := range map[string]string{"event_id": e.EventID, "tenant_id": e.TenantID, "case_id": e.CaseID, "decision_id": e.DecisionID} {
		if _, err := parseNonzeroUUID(name, value); err != nil {
			return err
		}
	}
	if e.Sequence < 1 {
		return Invalid("sequence must be a positive integer.")
	}
	if e.Event == "" || len(e.Event) > MaxCaseEventBytes || !utf8.ValidString(e.Event) {
		return Invalid(fmt.Sprintf("event must be 1-%d bytes of text.", MaxCaseEventBytes))
	}
	if e.OccurredAt.IsZero() {
		return Invalid("occurred_at is required.")
	}
	if e.Outcome != nil && (*e.Outcome == "" || len(*e.Outcome) > MaxCaseOutcomeBytes || !utf8.ValidString(*e.Outcome)) {
		return Invalid(fmt.Sprintf("outcome must be null or 1-%d bytes of text.", MaxCaseOutcomeBytes))
	}
	switch {
	case e.CaseStatus == nil:
		if e.Outcome != nil {
			return Invalid("outcome must be null when case_status is null.")
		}
	case *e.CaseStatus == CaseStatusOpen:
		if e.Outcome != nil {
			return Invalid("outcome must be null while the case is open.")
		}
	case *e.CaseStatus == CaseStatusClosed:
		if e.Outcome == nil {
			return Invalid("outcome is required when the case is closed.")
		}
	default:
		return Invalid("case_status must be open, closed or null.")
	}
	status := ""
	if e.CaseStatus != nil {
		status = *e.CaseStatus
	}
	allowed := map[string][]string{
		CaseEventLinked:   {CaseStatusOpen, CaseStatusClosed},
		CaseEventUnlinked: {""},
		CaseEventClosed:   {CaseStatusClosed},
		CaseEventReopened: {CaseStatusOpen},
	}
	if statuses, known := allowed[e.Event]; known {
		ok := false
		for _, s := range statuses {
			ok = ok || s == status
		}
		if !ok {
			return Invalid("event " + e.Event + " does not allow this case_status.")
		}
	}
	return nil
}

// Effect derives the open-case exclusion state from the event's snapshot.
func (e CaseTrainingEvent) Effect() CaseExclusionEffect {
	switch {
	case e.CaseStatus == nil:
		return CaseEffectNone
	case *e.CaseStatus == CaseStatusOpen:
		return CaseEffectActive
	}
	outcome := ""
	if e.Outcome != nil {
		outcome = *e.Outcome
	}
	for _, reversing := range CaseReversingOutcomes {
		if outcome == reversing {
			return CaseEffectReversed
		}
	}
	return CaseEffectActive
}

// CaseTrainingResult reports what applying one event did.
type CaseTrainingResult struct {
	// Applied is false for a stale or duplicate event (sequence not newer than
	// the stored state); nothing was changed.
	Applied bool
	// Effect is the exclusion state the event requires (empty when stale).
	Effect CaseExclusionEffect
	// DecisionFound is false when the decision does not exist in the tenant.
	// The state is recorded, but no exclusion can be inserted.
	DecisionFound bool
	// Change describes the exclusion row change: "inserted", "reversed" or
	// "unchanged".
	Change string
	// ExclusionID is the open-case exclusion row inserted or reversed, if any.
	ExclusionID string
}

const (
	CaseChangeInserted  = "inserted"
	CaseChangeReversed  = "reversed"
	CaseChangeUnchanged = "unchanged"
)

// OpenCaseSourceRef is the idempotency key of the open-case exclusion row an
// event activates. Sequences are unique per decision, so each activation has
// its own row.
func OpenCaseSourceRef(decisionID string, sequence int64) string {
	return fmt.Sprintf("%s:%d", decisionID, sequence)
}

// OpenCaseReversalNote is the audit note on a system reversal.
func OpenCaseReversalNote(e CaseTrainingEvent) string {
	if e.CaseStatus == nil {
		return "decision unlinked from case " + e.CaseID
	}
	return "case " + e.CaseID + " closed as " + *e.Outcome
}
