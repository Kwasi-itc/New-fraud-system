package app

import (
	"testing"
	"time"
)

func TestStatisticalPipelineConfiguration(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://unused/test")
	t.Setenv("SERVICE_AUTH_MODE", "disabled")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RollupApplyQueueName != "rollup_apply" || cfg.RollupApplyQueueWorkers != 1 ||
		cfg.RollupApplyInterval != 5*time.Second || cfg.ProfileUrgentRefreshInterval != 10*time.Second ||
		cfg.SeenMarkerBackfillInterval != time.Minute || cfg.SeenMarkerBackfillBatchSize != 1000 {
		t.Fatalf("defaults: %+v", cfg)
	}
	for _, bad := range []struct{ key, value string }{
		{"ROLLUP_APPLY_QUEUE_NAME", "rollups"},
		{"ROLLUP_APPLY_QUEUE_NAME", " "},
		{"ROLLUP_APPLY_QUEUE_WORKERS", "0"},
		{"PROFILE_URGENT_REFRESH_INTERVAL", "100ms"},
		{"SEEN_MARKER_BACKFILL_INTERVAL", "0s"},
		{"SEEN_MARKER_BACKFILL_BATCH_SIZE", "99"},
		{"SEEN_MARKER_BACKFILL_BATCH_SIZE", "10001"},
	} {
		t.Run(bad.key+"="+bad.value, func(t *testing.T) {
			t.Setenv(bad.key, bad.value)
			if _, err := LoadConfig(); err == nil {
				t.Fatalf("%s=%s accepted", bad.key, bad.value)
			}
		})
	}
}
