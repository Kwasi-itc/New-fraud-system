package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

// WriteAnomalyFeatureLogForTest writes rows outside a decision transaction.
// It exists for partition-maintenance tests and measurements; the decision
// path uses WriteFeatureLog on the decision transaction.
func WriteAnomalyFeatureLogForTest(ctx context.Context, db *pgxpool.Pool, rows ...anomaly.LogRow) error {
	return WriteAnomalyFeatureLog(ctx, db, rows)
}
