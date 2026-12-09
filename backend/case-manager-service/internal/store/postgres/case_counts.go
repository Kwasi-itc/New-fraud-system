package postgres

import (
	"context"

	"github.com/google/uuid"
)

// CaseCountRepository counts open cases for the live dashboard.
type CaseCountRepository struct{ db queryable }

func NewCaseCountRepository(db queryable) CaseCountRepository { return CaseCountRepository{db: db} }

// OpenCaseCountsSQL: the permitted inboxes (as case analytics resolves
// them), then two counts, each reading at most $3 entries of the partial
// index cases_open_assignee_idx (tenant_id, inbox_id, assigned_to) WHERE
// status <> 'closed' (index-only; plan in documentation/case-counts-query-plan.txt).
const OpenCaseCountsSQL = `WITH permitted AS MATERIALIZED (
 SELECT i.id FROM case_manager.inboxes i
 WHERE i.tenant_id=$1
 AND ($2::text='' OR EXISTS(SELECT 1 FROM case_manager.inbox_users u WHERE u.tenant_id=i.tenant_id AND u.inbox_id=i.id AND u.user_id=$2))
)
SELECT
 (SELECT count(*) FROM (SELECT 1 FROM permitted p JOIN case_manager.cases c ON c.tenant_id=$1 AND c.inbox_id=p.id AND c.status<>'closed' LIMIT $3) o),
 (SELECT count(*) FROM (SELECT 1 FROM permitted p JOIN case_manager.cases c ON c.tenant_id=$1 AND c.inbox_id=p.id AND c.status<>'closed' AND c.assigned_to IS NULL LIMIT $3) u)`

func (r CaseCountRepository) OpenCaseCounts(ctx context.Context, tenant uuid.UUID, accessUserID string, limit int) (int64, int64, error) {
	var open, unassigned int64
	err := r.db.QueryRow(ctx, OpenCaseCountsSQL, tenant, accessUserID, limit).Scan(&open, &unassigned)
	return open, unassigned, err
}
