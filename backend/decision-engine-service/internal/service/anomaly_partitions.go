package service

import (
	"context"
	"log/slog"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// AnomalyPartitionService runs feature-log partition maintenance.
type AnomalyPartitionService struct {
	Maintainer    ports.AnomalyPartitionMaintainer
	Clock         ports.Clock
	PremakeDays   int
	RetentionDays int
	// ShadowRetentionDays is the retention of core.anomaly_shadow_scores
	// (0 means 30 days).
	ShadowRetentionDays int
}

// RunAnomalyFeatureLogPartitions creates partitions through today +
// PremakeDays and drops those older than RetentionDays. A failure is
// returned so River retries; decisions keep logging into the partitions
// already created (14 days ahead by default), and the engine skips logging
// and raises feature_log_partition_missing past the horizon.
func (s AnomalyPartitionService) RunAnomalyFeatureLogPartitions(ctx context.Context) error {
	report, err := s.Maintainer.EnsureFeatureLogPartitions(ctx, s.Clock.Now(), s.PremakeDays, s.RetentionDays)
	if err != nil {
		slog.Default().Error("anomaly feature-log partition maintenance failed", "error", err, "created", report.Created, "dropped", report.Dropped)
		return err
	}
	slog.Default().Info("anomaly feature-log partitions maintained", "created", report.Created, "dropped", report.Dropped, "horizon", report.Horizon)
	shadowRetention := s.ShadowRetentionDays
	if shadowRetention <= 0 {
		shadowRetention = 30
	}
	shadow, err := s.Maintainer.EnsureShadowScorePartitions(ctx, s.Clock.Now(), s.PremakeDays, shadowRetention)
	if err != nil {
		slog.Default().Error("anomaly shadow-score partition maintenance failed", "error", err, "created", shadow.Created, "dropped", shadow.Dropped)
		return err
	}
	slog.Default().Info("anomaly shadow-score partitions maintained", "created", shadow.Created, "dropped", shadow.Dropped, "horizon", shadow.Horizon)
	return nil
}
