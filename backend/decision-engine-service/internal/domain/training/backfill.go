package training

import (
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
)

// Backfill statuses (core.training_exclusion_backfills, migration 000046).
const (
	BackfillQueued    = "queued"
	BackfillRunning   = "running"
	BackfillCompleted = "completed"
	BackfillFailed    = "failed"
)

// BackfillOutcomes are the decision outcomes that record a decision_outcome
// exclusion (ForDecisionOutcome), in the order a backfill walks them.
var BackfillOutcomes = []decision.Outcome{decision.OutcomeBlockAndReview, decision.OutcomeDecline}

// Backfill is the progress record of one tenant's training-exclusion
// backfill. The cursor is the last decision processed within CursorOutcome.
type Backfill struct {
	TenantID         string
	ID               string
	OperationID      string
	Status           string
	RequestedBy      string
	UpperBound       time.Time
	CursorOutcome    string
	CursorCreatedAt  *time.Time
	CursorDecisionID string
	ScannedCount     int64
	InsertedCount    int64
	Batches          int
	Attempts         int
	LastError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	StartedAt        *time.Time
	CompletedAt      *time.Time
}

// Finished reports whether the backfill will not run again.
func (b Backfill) Finished() bool { return b.Status == BackfillCompleted || b.Status == BackfillFailed }

// BackfillCommand starts a backfill. OperationID makes the request
// idempotent.
type BackfillCommand struct {
	OperationID string `json:"operation_id"`
}

// MaxBackfillList bounds the backfill list.
const MaxBackfillList = 50
