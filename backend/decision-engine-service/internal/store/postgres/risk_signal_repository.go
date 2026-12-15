package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
)

// RiskSignalRepository owns core.risk_signals. Reads and writes are
// tenant-qualified; see RiskStatePruneRepository for the cross-tenant
// maintenance delete.
type RiskSignalRepository struct{ q queryable }

func NewRiskSignalRepository(q queryable) RiskSignalRepository { return RiskSignalRepository{q: q} }

// CreateMany inserts all rows in one statement. Rows are sorted by their
// idempotency key so concurrent transactions touch unique-index entries in a
// consistent order. Conflicting rows (a replay of the same decision and
// workflow action) are skipped, never updated.
func (r RiskSignalRepository) CreateMany(ctx context.Context, items []platform.RiskSignal) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	tenantID := items[0].TenantID
	sorted := slices.Clone(items)
	for _, item := range sorted {
		if item.TenantID != tenantID {
			return 0, fmt.Errorf("risk signals in one write must belong to one tenant")
		}
		if err := item.Validate(); err != nil {
			return 0, err
		}
	}
	slices.SortFunc(sorted, func(a, b platform.RiskSignal) int {
		if c := strings.Compare(a.SourceDecisionID, b.SourceDecisionID); c != 0 {
			return c
		}
		return strings.Compare(a.SourceWorkflowActionID, b.SourceWorkflowActionID)
	})
	var (
		tenantIDs   = make([]string, len(sorted))
		ids         = make([]string, len(sorted))
		types       = make([]string, len(sorted))
		values      = make([]string, len(sorted))
		names       = make([]string, len(sorted))
		weights     = make([]int32, len(sorted))
		decisionIDs = make([]string, len(sorted))
		actionIDs   = make([]string, len(sorted))
		createdAt   = make([]time.Time, len(sorted))
		expiresAt   = make([]time.Time, len(sorted))
	)
	for i, item := range sorted {
		tenantIDs[i] = item.TenantID
		ids[i] = item.ID
		types[i] = item.SubjectType
		values[i] = item.SubjectValue
		names[i] = item.SignalName
		weights[i] = int32(item.Weight)
		decisionIDs[i] = item.SourceDecisionID
		actionIDs[i] = item.SourceWorkflowActionID
		createdAt[i] = item.CreatedAt
		expiresAt[i] = item.ExpiresAt
	}
	const stmt = `INSERT INTO core.risk_signals
  (tenant_id, id, subject_type, subject_value, signal_name, weight, source_decision_id, source_workflow_action_id, created_at, expires_at)
SELECT input.tenant_id::uuid, input.id::uuid, input.subject_type, input.subject_value, input.signal_name, input.weight,
       input.source_decision_id::uuid, input.source_workflow_action_id::uuid, input.created_at, input.expires_at
FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::int4[], $7::text[], $8::text[], $9::timestamptz[], $10::timestamptz[])
  WITH ORDINALITY AS input(tenant_id, id, subject_type, subject_value, signal_name, weight, source_decision_id, source_workflow_action_id, created_at, expires_at, position)
ORDER BY input.position
ON CONFLICT (tenant_id, source_decision_id, source_workflow_action_id) DO NOTHING`
	tag, err := r.q.Exec(ctx, stmt, tenantIDs, ids, types, values, names, weights, decisionIDs, actionIDs, createdAt, expiresAt)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (r RiskSignalRepository) HasActiveSignal(ctx context.Context, tenantID, subjectType, subjectValue, signal string, asOf time.Time) (bool, error) {
	const stmt = `SELECT EXISTS (
  SELECT 1 FROM core.risk_signals
  WHERE tenant_id = $1 AND subject_type = $2 AND subject_value = $3
    AND signal_name = $4 AND expires_at > $5
)`
	var found bool
	err := r.q.QueryRow(ctx, stmt, tenantID, subjectType, subjectValue, signal, asOf).Scan(&found)
	return found, err
}

func (r RiskSignalRepository) ActiveSummary(ctx context.Context, tenantID, subjectType, subjectValue string, asOf time.Time) (platform.RiskSignalSummary, error) {
	const stmt = `SELECT signal_name, sum(weight)::bigint, count(*)::bigint
FROM core.risk_signals
WHERE tenant_id = $1 AND subject_type = $2 AND subject_value = $3 AND expires_at > $4
GROUP BY signal_name
ORDER BY signal_name
LIMIT $5`
	rows, err := r.q.Query(ctx, stmt, tenantID, subjectType, subjectValue, asOf, platform.MaxActiveRiskSignalNames+1)
	if err != nil {
		return platform.RiskSignalSummary{}, err
	}
	defer rows.Close()
	var summary platform.RiskSignalSummary
	for rows.Next() {
		var item platform.RiskSignalAggregate
		if err := rows.Scan(&item.Name, &item.TotalWeight, &item.Count); err != nil {
			return platform.RiskSignalSummary{}, err
		}
		summary.Signals = append(summary.Signals, item)
	}
	if err := rows.Err(); err != nil {
		return platform.RiskSignalSummary{}, err
	}
	if len(summary.Signals) > platform.MaxActiveRiskSignalNames {
		return platform.RiskSignalSummary{}, fmt.Errorf("subject has more than %d distinct active risk signal names", platform.MaxActiveRiskSignalNames)
	}
	return summary, nil
}

// RiskStatePruneRepository deletes expired carried state across all tenants
// in bounded batches. It is maintenance owned by the decision engine for its
// own tables; it never reads tenant data. Each call is one short statement;
// SKIP LOCKED keeps concurrent prune runs from waiting on each other.
type RiskStatePruneRepository struct{ q queryable }

func NewRiskStatePruneRepository(q queryable) RiskStatePruneRepository {
	return RiskStatePruneRepository{q: q}
}

func (r RiskStatePruneRepository) PruneExpiredRiskSignals(ctx context.Context, expiredBefore time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("prune limit must be positive")
	}
	const stmt = `WITH doomed AS (
  SELECT tenant_id, id FROM core.risk_signals
  WHERE expires_at <= $1
  ORDER BY expires_at
  LIMIT $2
  FOR UPDATE SKIP LOCKED
)
DELETE FROM core.risk_signals target
USING doomed
WHERE target.tenant_id = doomed.tenant_id AND target.id = doomed.id`
	tag, err := r.q.Exec(ctx, stmt, expiredBefore, limit)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (r RiskStatePruneRepository) PruneExpiredCustomListEntries(ctx context.Context, expiredBefore time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("prune limit must be positive")
	}
	const stmt = `WITH doomed AS (
  SELECT id FROM core.custom_list_entries
  WHERE expires_at IS NOT NULL AND expires_at <= $1
  ORDER BY expires_at
  LIMIT $2
  FOR UPDATE SKIP LOCKED
)
DELETE FROM core.custom_list_entries target
USING doomed
WHERE target.id = doomed.id`
	tag, err := r.q.Exec(ctx, stmt, expiredBefore, limit)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}
