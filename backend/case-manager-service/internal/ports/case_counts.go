package ports

import (
	"context"

	"github.com/google/uuid"
)

// CaseCountRepository counts open cases. accessUserID "" counts every inbox
// of the tenant; otherwise only inboxes the user is a member of. Each count
// stops after limit cases.
type CaseCountRepository interface {
	OpenCaseCounts(ctx context.Context, tenant uuid.UUID, accessUserID string, limit int) (open, unassigned int64, err error)
}
