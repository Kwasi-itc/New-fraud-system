package app

import (
	"testing"
	"time"
)

func TestTrainingExclusionConsumerConfiguration(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://unused/test")
	t.Setenv("SERVICE_AUTH_MODE", "disabled")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrainingExclusionInterval != 5*time.Second || cfg.TrainingExclusionFeedBatchSize != 500 ||
		cfg.TrainingExclusionExpansionBatch != 500 || cfg.TrainingExclusionChunkScanRows != 10000 ||
		cfg.TrainingExclusionMaxBatches != 200 {
		t.Fatalf("defaults: %+v", cfg)
	}
	for _, bad := range []struct{ key, value string }{
		{"TRAINING_EXCLUSION_CONSUME_INTERVAL", "500ms"},
		{"TRAINING_EXCLUSION_FEED_BATCH_SIZE", "0"},
		{"TRAINING_EXCLUSION_FEED_BATCH_SIZE", "10001"},
		{"TRAINING_EXCLUSION_EXPANSION_BATCH_SIZE", "5001"},
		{"TRAINING_EXCLUSION_CHUNK_SCAN_ROWS", "99"},
		{"TRAINING_EXCLUSION_MAX_BATCHES_PER_RUN", "0"},
	} {
		t.Run(bad.key+"="+bad.value, func(t *testing.T) {
			t.Setenv(bad.key, bad.value)
			if _, err := LoadConfig(); err == nil {
				t.Fatalf("%s=%s accepted", bad.key, bad.value)
			}
		})
	}
}
