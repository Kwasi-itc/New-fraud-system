package app

import "testing"

func TestTrainingStateConfiguration(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/fraud")
	t.Setenv("TRAINING_STATE_DECISION_ENGINE_URL", "")
	t.Setenv("TRAINING_STATE_BATCH_SIZE", "")
	cfg, err := LoadConfig()
	if err != nil || cfg.TrainingStateURL != "" || cfg.TrainingStateBatch != 20 {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	t.Setenv("TRAINING_STATE_DECISION_ENGINE_URL", "http://decision-engine-service:8082/")
	t.Setenv("TRAINING_STATE_BATCH_SIZE", "50")
	if cfg, err = LoadConfig(); err != nil || cfg.TrainingStateURL != "http://decision-engine-service:8082" || cfg.TrainingStateBatch != 50 {
		t.Fatalf("configured: %+v %v", cfg, err)
	}
	for _, bad := range []string{"0", "101", "x"} {
		t.Setenv("TRAINING_STATE_BATCH_SIZE", bad)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("batch %q accepted", bad)
		}
	}
}
