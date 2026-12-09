package app

import (
	"testing"
	"time"
)

func TestDashboardConfigDefaultsAndBounds(t *testing.T) {
	c, err := loadDashboardConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Interval != 15*time.Second || c.Batch != 5000 || c.MaxBatches != 20 || c.PruneBatch != 5000 || c.PruneMaxBatches != 10 || c.QueueName != "dashboard_rollup" {
		t.Fatalf("defaults = %+v", c)
	}
	for key, value := range map[string]string{
		"DASHBOARD_ROLLUP_INTERVAL":    "1s",
		"DASHBOARD_ROLLUP_BATCH":       "50",
		"DASHBOARD_ROLLUP_MAX_BATCHES": "0",
		"DASHBOARD_ROLLUP_QUEUE_NAME":  " ",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := loadDashboardConfig(); err == nil {
				t.Errorf("%s=%q accepted", key, value)
			}
		})
	}
}
