package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
)

// TrainingExclusionBackfillStore reads and writes
// core.training_exclusion_backfills (migration 000046) and reads the
// decisions a backfill covers. Use it on a transaction for writes.
type TrainingExclusionBackfillStore struct{ q queryable }

func NewTrainingExclusionBackfillStore(q queryable) TrainingExclusionBackfillStore {
	return TrainingExclusionBackfillStore{q: q}
}

// ErrBackfillActive is returned by Insert when the tenant already has a
// queued or running backfill; Active carries it.
type ErrBackfillActive struct{ Active training.Backfill }

// ActiveBackfill returns the tenant's active backfill.
func (e *ErrBackfillActive) ActiveBackfill() training.Backfill { return e.Active }

func (e *ErrBackfillActive) Error() string {
	return "a training exclusion backfill is already active for the tenant"
}

const trainingBackfillColumns = `tenant_id, id, operation_id, status, requested_by, upper_bound, coalesce(cursor_outcome, ''), cursor_created_at,
	coalesce(cursor_decision_id::text, ''), scanned_count, inserted_count, batches, attempts, coalesce(last_error, ''),
	created_at, updated_at, started_at, completed_at`

func scanTrainingBackfill(row pgx.Row) (training.Backfill, error) {
	var b training.Backfill
	err := row.Scan(&b.TenantID, &b.ID, &b.OperationID, &b.Status, &b.RequestedBy, &b.UpperBound, &b.CursorOutcome, &b.CursorCreatedAt,
		&b.CursorDecisionID, &b.ScannedCount, &b.InsertedCount, &b.Batches, &b.Attempts, &b.LastError,
		&b.CreatedAt, &b.UpdatedAt, &b.StartedAt, &b.CompletedAt)
	return b, err
}

// Insert creates a queued backfill. A replay of the same operation id
// returns the stored row with created=false; another active backfill of the
// tenant fails with *ErrBackfillActive. ON CONFLICT DO NOTHING (no target)
// absorbs both unique constraints without aborting the caller's transaction.
func (s TrainingExclusionBackfillStore) Insert(ctx context.Context, b training.Backfill) (training.Backfill, bool, error) {
	stored, err := scanTrainingBackfill(s.q.QueryRow(ctx, `
		INSERT INTO core.training_exclusion_backfills (tenant_id, id, operation_id, status, requested_by, upper_bound, created_at, updated_at)
		VALUES ($1, $2, $3, 'queued', $4, $5, $6, $6)
		ON CONFLICT DO NOTHING
		RETURNING `+trainingBackfillColumns, b.TenantID, b.ID, b.OperationID, b.RequestedBy, b.UpperBound, b.CreatedAt))
	if err == nil {
		return stored, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return training.Backfill{}, false, err
	}
	stored, err = scanTrainingBackfill(s.q.QueryRow(ctx, `SELECT `+trainingBackfillColumns+` FROM core.training_exclusion_backfills
		WHERE tenant_id = $1 AND operation_id = $2`, b.TenantID, b.OperationID))
	if err == nil {
		return stored, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return training.Backfill{}, false, err
	}
	active, err := scanTrainingBackfill(s.q.QueryRow(ctx, `SELECT `+trainingBackfillColumns+` FROM core.training_exclusion_backfills
		WHERE tenant_id = $1 AND status IN ('queued', 'running')`, b.TenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		// The conflicting row finished between the insert and this read.
		return training.Backfill{}, false, training.Conflict("A concurrent backfill request conflicted; retry.")
	}
	if err != nil {
		return training.Backfill{}, false, err
	}
	return training.Backfill{}, false, &ErrBackfillActive{Active: active}
}

func (s TrainingExclusionBackfillStore) Get(ctx context.Context, tenantID, id string) (training.Backfill, error) {
	b, err := scanTrainingBackfill(s.q.QueryRow(ctx, `SELECT `+trainingBackfillColumns+` FROM core.training_exclusion_backfills WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return training.Backfill{}, training.NotFound("Backfill not found.")
	}
	return b, err
}

// LockForRun locks the backfill row for one batch.
func (s TrainingExclusionBackfillStore) LockForRun(ctx context.Context, tenantID, id string) (training.Backfill, error) {
	b, err := scanTrainingBackfill(s.q.QueryRow(ctx, `SELECT `+trainingBackfillColumns+` FROM core.training_exclusion_backfills WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return training.Backfill{}, training.NotFound("Backfill not found.")
	}
	return b, err
}

// List returns the tenant's most recent backfills, newest first.
func (s TrainingExclusionBackfillStore) List(ctx context.Context, tenantID string, limit int) ([]training.Backfill, error) {
	if limit <= 0 || limit > training.MaxBackfillList {
		limit = training.MaxBackfillList
	}
	rows, err := s.q.Query(ctx, `SELECT `+trainingBackfillColumns+` FROM core.training_exclusion_backfills
		WHERE tenant_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []training.Backfill{}
	for rows.Next() {
		b, err := scanTrainingBackfill(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Save writes a locked backfill's status, cursor and counters.
func (s TrainingExclusionBackfillStore) Save(ctx context.Context, b training.Backfill) error {
	var cursorOutcome, cursorDecision any
	if b.CursorOutcome != "" {
		cursorOutcome = b.CursorOutcome
	}
	if b.CursorDecisionID != "" {
		cursorDecision = b.CursorDecisionID
	}
	var lastError any
	if b.LastError != "" {
		lastError = truncateUTF8(b.LastError, 2000)
	}
	_, err := s.q.Exec(ctx, `
		UPDATE core.training_exclusion_backfills SET status = $3, cursor_outcome = $4, cursor_created_at = $5, cursor_decision_id = $6::uuid,
			scanned_count = $7, inserted_count = $8, batches = $9, attempts = $10, last_error = $11, updated_at = $12,
			started_at = $13, completed_at = $14
		WHERE tenant_id = $1 AND id = $2`,
		b.TenantID, b.ID, b.Status, cursorOutcome, b.CursorCreatedAt, cursorDecision, b.ScannedCount, b.InsertedCount, b.Batches,
		b.Attempts, lastError, b.UpdatedAt, b.StartedAt, b.CompletedAt)
	return err
}

// backfillDecisionsSQL is a keyset range read of
// decisions_tenant_outcome_created_idx (tenant_id, outcome, created_at DESC,
// id DESC), scanned backward for ascending order.
const backfillDecisionsSQL = `
	SELECT id, tenant_id, object_type, object_id, outcome, created_at
	FROM core.decisions
	WHERE tenant_id = $1 AND outcome = $2 AND created_at < $3
	  AND ($4::timestamptz IS NULL OR (created_at, id) > ($4::timestamptz, $5::uuid))
	ORDER BY created_at, id
	LIMIT $6`

// BackfillDecisionsSQLForTests exposes the decision read for plan tests.
const BackfillDecisionsSQLForTests = backfillDecisionsSQL

// NextDecisions returns up to limit decisions of outcome created before
// upper, after the cursor.
func (s TrainingExclusionBackfillStore) NextDecisions(ctx context.Context, tenantID string, outcome decision.Outcome, upper time.Time, afterCreatedAt *time.Time, afterID string, limit int) ([]decision.Decision, error) {
	var cursorID any
	if afterCreatedAt != nil {
		cursorID = afterID
	}
	rows, err := s.q.Query(ctx, backfillDecisionsSQL, tenantID, string(outcome), upper, afterCreatedAt, cursorID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]decision.Decision, 0, limit)
	for rows.Next() {
		var d decision.Decision
		var o string
		if err := rows.Scan(&d.ID, &d.TenantID, &d.ObjectType, &d.ObjectID, &o, &d.CreatedAt); err != nil {
			return nil, err
		}
		d.Outcome = decision.Outcome(o)
		out = append(out, d)
	}
	return out, rows.Err()
}

// truncateUTF8 cuts value to at most maxBytes without splitting a rune.
func truncateUTF8(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	return strings.ToValidUTF8(value[:maxBytes], "")
}
