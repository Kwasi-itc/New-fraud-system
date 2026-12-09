package app

import (
	"fmt"
	"strings"
	"time"
)

// DashboardConfig configures the live dashboard's decision rollup job in the
// worker (README "Live dashboard"). Every setting is a DASHBOARD_ROLLUP_*
// environment variable.
type DashboardConfig struct {
	// Interval is how often the rollup job runs (DASHBOARD_ROLLUP_INTERVAL,
	// default 15s, 5s-5m). It bounds how far the dashboard's counts lag
	// committed decisions.
	Interval time.Duration
	// Batch is the decisions folded per transaction
	// (DASHBOARD_ROLLUP_BATCH, default 5000, 100-20000).
	Batch int
	// MaxBatches bounds the transactions per run
	// (DASHBOARD_ROLLUP_MAX_BATCHES, default 20, 1-200).
	MaxBatches int
	// PruneBatch bounds each retention delete (DASHBOARD_ROLLUP_PRUNE_BATCH,
	// default 5000, 100-50000); at most PruneMaxBatches per table per run.
	PruneBatch      int
	PruneMaxBatches int
	// QueueName is the job's River queue (DASHBOARD_ROLLUP_QUEUE_NAME,
	// default dashboard_rollup; one worker per process).
	QueueName string
}

func loadDashboardConfig() (DashboardConfig, error) {
	var c DashboardConfig
	interval, err := getEnvDuration("DASHBOARD_ROLLUP_INTERVAL", 15*time.Second)
	if err != nil {
		return c, err
	}
	if interval < 5*time.Second || interval > 5*time.Minute {
		return c, fmt.Errorf("DASHBOARD_ROLLUP_INTERVAL must be between 5s and 5m")
	}
	c.Interval = interval
	ints := []struct {
		key                string
		fallback, min, max int
		dst                *int
	}{
		{"DASHBOARD_ROLLUP_BATCH", 5000, 100, 20000, &c.Batch},
		{"DASHBOARD_ROLLUP_MAX_BATCHES", 20, 1, 200, &c.MaxBatches},
		{"DASHBOARD_ROLLUP_PRUNE_BATCH", 5000, 100, 50000, &c.PruneBatch},
		{"DASHBOARD_ROLLUP_PRUNE_MAX_BATCHES", 10, 1, 1000, &c.PruneMaxBatches},
	}
	for _, d := range ints {
		v, err := getEnvInt(d.key, d.fallback)
		if err != nil {
			return c, err
		}
		if v < d.min || v > d.max {
			return c, fmt.Errorf("%s must be between %d and %d", d.key, d.min, d.max)
		}
		*d.dst = v
	}
	c.QueueName = strings.TrimSpace(getEnv("DASHBOARD_ROLLUP_QUEUE_NAME", "dashboard_rollup"))
	if c.QueueName == "" {
		return c, fmt.Errorf("DASHBOARD_ROLLUP_QUEUE_NAME must not be empty")
	}
	return c, nil
}
