package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
)

// TrainingExclusionRepository owns core.training_exclusions. Every query is
// tenant-qualified. change_seq is never written here: inserts leave it NULL
// and the guard trigger resets it on reversal; only
// core.assign_training_exclusion_sequence assigns it.
type TrainingExclusionRepository struct{ q queryable }

func NewTrainingExclusionRepository(q queryable) TrainingExclusionRepository {
	return TrainingExclusionRepository{q: q}
}

const trainingExclusionColumns = `tenant_id::text, id::text, scope, object_type, coalesce(object_id,''), coalesce(entity_field,''),
  coalesce(entity_value,''), coalesce(time_field,''), period_start, period_end, source, source_ref, reason_code,
  coalesce(note,''), coalesce(decision_id::text,''), coalesce(case_id::text,''), coalesce(actor_id,''), coalesce(request_hash,''),
  excluded_at, reversed_at, coalesce(reversed_by,''), coalesce(reversal_note,''), coalesce(reversal_operation_id::text,''),
  change_seq, changed_at`

func scanTrainingExclusion(row pgx.Row) (training.Exclusion, error) {
	var item training.Exclusion
	err := row.Scan(&item.TenantID, &item.ID, &item.Scope, &item.ObjectType, &item.ObjectID, &item.EntityField,
		&item.EntityValue, &item.TimeField, &item.PeriodStart, &item.PeriodEnd, &item.Source, &item.SourceRef, &item.ReasonCode,
		&item.Note, &item.DecisionID, &item.CaseID, &item.ActorID, &item.RequestHash,
		&item.ExcludedAt, &item.ReversedAt, &item.ReversedBy, &item.ReversalNote, &item.ReversalOperationID,
		&item.ChangeSeq, &item.ChangedAt)
	return item, err
}

func nullableText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// CreateMany inserts system-source exclusions in one statement. Rows are
// sorted by their idempotency key so concurrent writers touch unique-index
// entries in a consistent order. A replay inserts nothing.
func (r TrainingExclusionRepository) CreateMany(ctx context.Context, items []training.Exclusion) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	tenantID := items[0].TenantID
	sorted := slices.Clone(items)
	for _, item := range sorted {
		if item.TenantID != tenantID {
			return 0, fmt.Errorf("training exclusions in one write must belong to one tenant")
		}
		if item.Scope != training.ScopeRecord {
			return 0, fmt.Errorf("CreateMany writes record exclusions only")
		}
		if err := item.Validate(); err != nil {
			return 0, err
		}
	}
	slices.SortFunc(sorted, func(a, b training.Exclusion) int {
		if c := strings.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return strings.Compare(a.SourceRef, b.SourceRef)
	})
	n := len(sorted)
	var (
		ids, objectTypes, objectIDs, sources, refs, reasons = make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		decisionIDs, caseIDs, actors                        = make([]*string, n), make([]*string, n), make([]*string, n)
		excludedAt                                          = make([]time.Time, n)
	)
	for i, item := range sorted {
		ids[i], objectTypes[i], objectIDs[i] = item.ID, item.ObjectType, item.ObjectID
		sources[i], refs[i], reasons[i] = item.Source, item.SourceRef, item.ReasonCode
		decisionIDs[i], caseIDs[i], actors[i] = nullableText(item.DecisionID), nullableText(item.CaseID), nullableText(item.ActorID)
		excludedAt[i] = item.ExcludedAt
	}
	const stmt = `INSERT INTO core.training_exclusions
  (tenant_id, id, scope, object_type, object_id, source, source_ref, reason_code, decision_id, case_id, actor_id, excluded_at)
SELECT $1::uuid, input.id::uuid, 'record', input.object_type, input.object_id, input.source, input.source_ref, input.reason_code,
       input.decision_id::uuid, input.case_id::uuid, input.actor_id, input.excluded_at
FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::timestamptz[])
  WITH ORDINALITY AS input(id, object_type, object_id, source, source_ref, reason_code, decision_id, case_id, actor_id, excluded_at, position)
ORDER BY input.position
ON CONFLICT (tenant_id, source, source_ref) DO NOTHING`
	tag, err := r.q.Exec(ctx, stmt, tenantID, ids, objectTypes, objectIDs, sources, refs, reasons, decisionIDs, caseIDs, actors, excludedAt)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// Create inserts one exclusion of any scope. On an idempotency-key conflict it
// returns the existing row unchanged with created=false; the caller decides
// whether the replay matches.
func (r TrainingExclusionRepository) Create(ctx context.Context, item training.Exclusion) (training.Exclusion, bool, error) {
	if err := item.Validate(); err != nil {
		return training.Exclusion{}, false, err
	}
	stmt := `INSERT INTO core.training_exclusions
  (tenant_id, id, scope, object_type, object_id, entity_field, entity_value, time_field, period_start, period_end,
   source, source_ref, reason_code, note, decision_id, case_id, actor_id, request_hash, excluded_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::uuid, $16::uuid, $17, $18, $19)
ON CONFLICT (tenant_id, source, source_ref) DO NOTHING
RETURNING ` + trainingExclusionColumns
	stored, err := scanTrainingExclusion(r.q.QueryRow(ctx, stmt,
		item.TenantID, item.ID, item.Scope, item.ObjectType, nullableText(item.ObjectID), nullableText(item.EntityField),
		nullableText(item.EntityValue), nullableText(item.TimeField), item.PeriodStart, item.PeriodEnd,
		item.Source, item.SourceRef, item.ReasonCode, nullableText(item.Note), nullableText(item.DecisionID), nullableText(item.CaseID),
		nullableText(item.ActorID), nullableText(item.RequestHash), item.ExcludedAt))
	if err == nil {
		return stored, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return training.Exclusion{}, false, err
	}
	// Conflict: the row was committed before this statement's snapshot or by a
	// concurrent transaction this statement waited for; either way it is
	// visible to a new statement under READ COMMITTED.
	existing, err := scanTrainingExclusion(r.q.QueryRow(ctx,
		`SELECT `+trainingExclusionColumns+` FROM core.training_exclusions WHERE tenant_id = $1 AND source = $2 AND source_ref = $3`,
		item.TenantID, item.Source, item.SourceRef))
	if err != nil {
		return training.Exclusion{}, false, err
	}
	return existing, false, nil
}

func (r TrainingExclusionRepository) Get(ctx context.Context, tenantID, id string) (training.Exclusion, error) {
	item, err := scanTrainingExclusion(r.q.QueryRow(ctx,
		`SELECT `+trainingExclusionColumns+` FROM core.training_exclusions WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return training.Exclusion{}, training.NotFound("Training exclusion not found.")
	}
	return item, err
}

func (r TrainingExclusionRepository) GetForUpdate(ctx context.Context, tenantID, id string) (training.Exclusion, error) {
	item, err := scanTrainingExclusion(r.q.QueryRow(ctx,
		`SELECT `+trainingExclusionColumns+` FROM core.training_exclusions WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return training.Exclusion{}, training.NotFound("Training exclusion not found.")
	}
	return item, err
}

// Reverse marks one active, reversible exclusion reversed. The guard trigger
// resets change_seq so the reversal re-enters the change feed.
func (r TrainingExclusionRepository) Reverse(ctx context.Context, tenantID, id, actorID, note, operationID string, at time.Time) (training.Exclusion, error) {
	item, err := scanTrainingExclusion(r.q.QueryRow(ctx, `UPDATE core.training_exclusions
SET reversed_at = $3, reversed_by = $4, reversal_note = $5, reversal_operation_id = $6
WHERE tenant_id = $1 AND id = $2 AND reversed_at IS NULL AND source IN ('manual', 'account_period')
RETURNING `+trainingExclusionColumns, tenantID, id, at, actorID, note, operationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return training.Exclusion{}, training.Conflict("The exclusion is missing, already reversed or not reversible.")
	}
	return item, err
}

// List returns one keyset page, newest first, using
// training_exclusions_tenant_excluded_idx (or the record index when filtered
// by object).
func (r TrainingExclusionRepository) List(ctx context.Context, tenantID string, filter training.ListFilter) (training.Page, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = training.DefaultListLimit
	}
	if limit > training.MaxListLimit {
		limit = training.MaxListLimit
	}
	args := []any{tenantID}
	where := []string{"tenant_id = $1"}
	add := func(clause string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	if filter.ObjectType != "" {
		add("object_type = $%d", filter.ObjectType)
	}
	if filter.ObjectID != "" {
		add("object_id = $%d", filter.ObjectID)
		where = append(where, "scope = 'record'")
	}
	if filter.Source != "" {
		add("source = $%d", filter.Source)
	}
	if filter.Active != nil {
		if *filter.Active {
			where = append(where, "reversed_at IS NULL")
		} else {
			where = append(where, "reversed_at IS NOT NULL")
		}
	}
	if filter.Cursor != nil {
		args = append(args, filter.Cursor.ExcludedAt, filter.Cursor.ID)
		where = append(where, fmt.Sprintf("(excluded_at, id) < ($%d, $%d::uuid)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	stmt := `SELECT ` + trainingExclusionColumns + ` FROM core.training_exclusions WHERE ` + strings.Join(where, " AND ") +
		fmt.Sprintf(` ORDER BY excluded_at DESC, id DESC LIMIT $%d`, len(args))
	rows, err := r.q.Query(ctx, stmt, args...)
	if err != nil {
		return training.Page{}, err
	}
	defer rows.Close()
	var page training.Page
	for rows.Next() {
		item, err := scanTrainingExclusion(rows)
		if err != nil {
			return training.Page{}, err
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return training.Page{}, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = &training.ListCursor{ExcludedAt: last.ExcludedAt, ID: last.ID}
	}
	return page, nil
}

// RecordInvestigatorReviewExclusion writes the exclusion for an investigator
// review in the review's own transaction, keyed by the review operation id. It
// resolves the trigger record from the reviewed decision in one statement and
// returns the number of rows inserted (0 on replay).
func RecordInvestigatorReviewExclusion(ctx context.Context, q queryable, tenantID, decisionID, operationID, actorID, exclusionID string, at time.Time) (int, error) {
	tag, err := q.Exec(ctx, `INSERT INTO core.training_exclusions
  (tenant_id, id, scope, object_type, object_id, source, source_ref, reason_code, decision_id, actor_id, excluded_at)
SELECT d.tenant_id, $4::uuid, 'record', d.object_type, d.object_id, 'investigator_review', $3, $6, d.id, $5, $7
FROM core.decisions d
WHERE d.tenant_id = $1::uuid AND d.id = $2::uuid
ON CONFLICT (tenant_id, source, source_ref) DO NOTHING`,
		tenantID, decisionID, operationID, exclusionID, actorID, training.ReasonInvestigatorDecline, at)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// TrainingExclusionSequencer runs core.assign_training_exclusion_sequence as
// one autocommit statement, so its advisory lock is released at the commit
// that publishes the numbers it drew.
type TrainingExclusionSequencer struct{ q queryable }

func NewTrainingExclusionSequencer(q queryable) TrainingExclusionSequencer {
	return TrainingExclusionSequencer{q: q}
}

func (s TrainingExclusionSequencer) AssignChangeSequence(ctx context.Context, limit int) (int, bool, error) {
	if limit < 1 || limit > 10000 {
		return 0, false, fmt.Errorf("sequence batch limit must be between 1 and 10000")
	}
	var assigned int
	if err := s.q.QueryRow(ctx, `SELECT core.assign_training_exclusion_sequence($1)`, limit).Scan(&assigned); err != nil {
		return 0, false, err
	}
	if assigned < 0 {
		return 0, false, nil
	}
	return assigned, true, nil
}
