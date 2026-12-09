package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// MonitorInboxReader validates a monitor's case route against case-manager's
// inboxes at save time. It uses the same documented read of
// case_manager.inboxes and case_manager.inbox_users that workflow authoring
// performs (workflowInbox; case-manager README "Workflow authoring inbox
// reads"): a primary-key probe of each table, tenant-qualified.
type MonitorInboxReader struct {
	db *pgxpool.Pool
}

// NewMonitorInboxReader returns the reader.
func NewMonitorInboxReader(db *pgxpool.Pool) MonitorInboxReader { return MonitorInboxReader{db: db} }

// MonitorInboxSQL reads an inbox's status and the actor's membership.
const MonitorInboxSQL = `SELECT i.status = 'active',
		EXISTS (SELECT 1 FROM case_manager.inbox_users u WHERE u.tenant_id = i.tenant_id AND u.inbox_id = i.id AND u.user_id = $3)
	FROM case_manager.inboxes i WHERE i.tenant_id = $1 AND i.id = $2`

// ErrMonitorInboxReadUnavailable is returned when case-manager's schema or
// tables are not present (its migrations have not run).
var ErrMonitorInboxReadUnavailable = ports.ErrMonitorCaseManagerUnavailable

func (r MonitorInboxReader) Inbox(ctx context.Context, tenantID, inboxID, userID string) (ports.MonitorInbox, error) {
	var out ports.MonitorInbox
	err := r.db.QueryRow(ctx, MonitorInboxSQL, tenantID, inboxID, userID).Scan(&out.Active, &out.Member)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	var pgErr *pgconn.PgError
	// 42P01 undefined_table, 3F000 invalid_schema_name.
	if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000") {
		return out, fmt.Errorf("%w: %s", ErrMonitorInboxReadUnavailable, pgErr.Message)
	}
	if err != nil {
		return out, err
	}
	out.Found = true
	return out, nil
}
