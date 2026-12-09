package app

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

// MonitorConfig configures the monitor engine (Phase 6). Every setting is a
// MONITOR_* environment variable; see the README's Monitors section.
type MonitorConfig struct {
	// Enabled runs the monitor jobs in the worker process (MONITORS_ENABLED).
	Enabled bool

	ScheduleInterval      time.Duration
	DecisionCountInterval time.Duration
	DeliveryInterval      time.Duration
	RetentionInterval     time.Duration

	EvaluateQueueName     string
	EvaluateQueueWorkers  int
	MaintenanceQueueName  string
	DeliveryQueueName     string
	CaseIntakeURL         string
	ScheduleBatch         int
	Lease                 time.Duration
	MaxWindowsPerRun      int
	MaxCatchUp            time.Duration
	SourceWaitAlert       time.Duration
	RecheckInterval       time.Duration
	DecisionCountLag      time.Duration
	DecisionCountBatch    int
	DecisionCountBatches  int
	DecisionCountBackfill time.Duration
	DeliveryBatch         int
	DeliveryMaxAttempts   int
	// DeliveryConfigRetryWindow bounds automatic retries after
	// configuration failures (README "Monitors", "Case delivery").
	DeliveryConfigRetryWindow time.Duration

	EvaluationRetention    time.Duration
	ObservationRetention   time.Duration
	DeliveryRetention      time.Duration
	DecisionCountRetention time.Duration

	// Late data (README "Monitors", "Late data").
	LateGrace          time.Duration
	RollupChangeMargin time.Duration
	MaxRevisionsPerRun int

	// Replay jobs (README "Monitors", "Replay and dry run").
	ReplayQueueName           string
	ReplayQueueWorkers        int
	ReplayMaxActivePerTenant  int
	ReplayMaxRunningPerTenant int
	ReplayMaxAttempts         int
	ReplayRetention           time.Duration
	ReplayLease               time.Duration
}

func loadMonitorConfig() (MonitorConfig, error) {
	var c MonitorConfig
	var err error
	if c.Enabled, err = getEnvBool("MONITORS_ENABLED", true); err != nil {
		return c, err
	}
	durations := []struct {
		key      string
		fallback time.Duration
		min, max time.Duration
		dst      *time.Duration
	}{
		{"MONITOR_SCHEDULE_INTERVAL", 30 * time.Second, 5 * time.Second, 15 * time.Minute, &c.ScheduleInterval},
		{"MONITOR_DECISION_COUNT_INTERVAL", time.Minute, 10 * time.Second, 15 * time.Minute, &c.DecisionCountInterval},
		{"MONITOR_DELIVERY_INTERVAL", 15 * time.Second, time.Second, 15 * time.Minute, &c.DeliveryInterval},
		{"MONITOR_RETENTION_INTERVAL", time.Hour, time.Minute, 24 * time.Hour, &c.RetentionInterval},
		// The evaluation job's timeout is the lease minus one minute and must
		// stay within the River cut-over's longest worker timeout (10m).
		{"MONITOR_LEASE", 10 * time.Minute, 2 * time.Minute, 10 * time.Minute, &c.Lease},
		{"MONITOR_MAX_CATCH_UP", 24 * time.Hour, time.Hour, 14 * 24 * time.Hour, &c.MaxCatchUp},
		{"MONITOR_SOURCE_WAIT_ALERT", 30 * time.Minute, time.Minute, 24 * time.Hour, &c.SourceWaitAlert},
		{"MONITOR_RECHECK_INTERVAL", time.Minute, 5 * time.Second, 15 * time.Minute, &c.RecheckInterval},
		{"MONITOR_DECISION_COUNT_LAG", 5 * time.Minute, time.Minute, time.Hour, &c.DecisionCountLag},
		{"MONITOR_DECISION_COUNT_BACKFILL", 14 * 24 * time.Hour, 0, 100 * 24 * time.Hour, &c.DecisionCountBackfill},
		{"MONITOR_EVALUATION_RETENTION", 90 * 24 * time.Hour, 7 * 24 * time.Hour, 3 * 365 * 24 * time.Hour, &c.EvaluationRetention},
		// Observations feed change-point baselines (up to 12 weeks).
		{"MONITOR_OBSERVATION_RETENTION", 100 * 24 * time.Hour, 85 * 24 * time.Hour, 3 * 365 * 24 * time.Hour, &c.ObservationRetention},
		{"MONITOR_DELIVERY_RETENTION", 30 * 24 * time.Hour, 24 * time.Hour, 365 * 24 * time.Hour, &c.DeliveryRetention},
		{"MONITOR_DELIVERY_CONFIG_RETRY_WINDOW", 72 * time.Hour, time.Hour, 7 * 24 * time.Hour, &c.DeliveryConfigRetryWindow},
		// Decision counts feed change-point baselines (up to 12 weeks).
		{"MONITOR_DECISION_COUNT_RETENTION", 100 * 24 * time.Hour, 85 * 24 * time.Hour, 3 * 365 * 24 * time.Hour, &c.DecisionCountRetention},
		{"MONITOR_LATE_GRACE", 2 * time.Hour, 15 * time.Minute, 24 * time.Hour, &c.LateGrace},
		{"MONITOR_ROLLUP_CHANGE_MARGIN", time.Minute, 10 * time.Second, 10 * time.Minute, &c.RollupChangeMargin},
		{"MONITOR_REPLAY_RETENTION", 24 * time.Hour, time.Hour, 7 * 24 * time.Hour, &c.ReplayRetention},
		// A run renews its lease at every checkpoint; the River attempt
		// timeout is 10 minutes.
		{"MONITOR_REPLAY_LEASE", 5 * time.Minute, time.Minute, 10 * time.Minute, &c.ReplayLease},
	}
	for _, d := range durations {
		v, err := getEnvDuration(d.key, d.fallback)
		if err != nil {
			return c, err
		}
		if v < d.min || v > d.max {
			return c, fmt.Errorf("%s must be between %s and %s", d.key, d.min, d.max)
		}
		*d.dst = v
	}
	ints := []struct {
		key           string
		fallback      int
		minimum, maxi int
		dst           *int
	}{
		{"MONITOR_QUEUE_WORKERS", 4, 1, 64, &c.EvaluateQueueWorkers},
		{"MONITOR_SCHEDULE_BATCH", 200, 1, 1000, &c.ScheduleBatch},
		{"MONITOR_MAX_WINDOWS_PER_RUN", 12, 1, 96, &c.MaxWindowsPerRun},
		{"MONITOR_DECISION_COUNT_BATCH", 5000, 100, 50000, &c.DecisionCountBatch},
		{"MONITOR_DECISION_COUNT_MAX_BATCHES", 20, 1, 1000, &c.DecisionCountBatches},
		{"MONITOR_DELIVERY_BATCH", 50, 1, 500, &c.DeliveryBatch},
		{"MONITOR_DELIVERY_MAX_ATTEMPTS", 20, 1, 100, &c.DeliveryMaxAttempts},
		// 0 turns late-data re-reads off.
		{"MONITOR_MAX_REVISIONS_PER_RUN", 4, 0, 96, &c.MaxRevisionsPerRun},
		{"MONITOR_REPLAY_QUEUE_WORKERS", 2, 1, 32, &c.ReplayQueueWorkers},
		{"MONITOR_REPLAY_MAX_ACTIVE_PER_TENANT", 4, 1, 100, &c.ReplayMaxActivePerTenant},
		{"MONITOR_REPLAY_MAX_RUNNING_PER_TENANT", 1, 1, 16, &c.ReplayMaxRunningPerTenant},
		{"MONITOR_REPLAY_MAX_ATTEMPTS", 3, 1, 10, &c.ReplayMaxAttempts},
	}
	for _, d := range ints {
		v, err := getEnvInt(d.key, d.fallback)
		if err != nil {
			return c, err
		}
		if v < d.minimum || v > d.maxi {
			return c, fmt.Errorf("%s must be between %d and %d", d.key, d.minimum, d.maxi)
		}
		*d.dst = v
	}
	c.EvaluateQueueName = strings.TrimSpace(getEnv("MONITOR_QUEUE_NAME", "monitors"))
	c.MaintenanceQueueName = strings.TrimSpace(getEnv("MONITOR_MAINTENANCE_QUEUE_NAME", "monitor_maintenance"))
	c.DeliveryQueueName = strings.TrimSpace(getEnv("MONITOR_DELIVERY_QUEUE_NAME", "monitor_delivery"))
	c.ReplayQueueName = strings.TrimSpace(getEnv("MONITOR_REPLAY_QUEUE_NAME", "monitor_replay"))
	if c.EvaluateQueueName == "" || c.MaintenanceQueueName == "" || c.DeliveryQueueName == "" || c.ReplayQueueName == "" {
		return c, fmt.Errorf("MONITOR_QUEUE_NAME, MONITOR_MAINTENANCE_QUEUE_NAME, MONITOR_DELIVERY_QUEUE_NAME and MONITOR_REPLAY_QUEUE_NAME must not be empty")
	}
	names := map[string]bool{}
	for _, n := range []string{c.EvaluateQueueName, c.MaintenanceQueueName, c.DeliveryQueueName, c.ReplayQueueName} {
		if names[n] {
			return c, fmt.Errorf("the monitor queue names must differ")
		}
		names[n] = true
	}
	if c.ReplayMaxRunningPerTenant > c.ReplayMaxActivePerTenant {
		return c, fmt.Errorf("MONITOR_REPLAY_MAX_RUNNING_PER_TENANT must not exceed MONITOR_REPLAY_MAX_ACTIVE_PER_TENANT")
	}
	c.CaseIntakeURL = strings.TrimRight(strings.TrimSpace(os.Getenv("MONITOR_CASE_INTAKE_URL")), "/")
	return c, nil
}

// ReplayConfig returns the replay job settings shared by the API (submission
// limits) and the worker (runner).
func (c MonitorConfig) ReplayConfig() service.MonitorReplayConfig {
	d := service.DefaultMonitorReplayConfig()
	return service.MonitorReplayConfig{MaxActivePerTenant: c.ReplayMaxActivePerTenant, MaxRunningPerTenant: c.ReplayMaxRunningPerTenant,
		Retention: c.ReplayRetention, Lease: c.ReplayLease, CheckpointWindows: d.CheckpointWindows, MaxAttempts: c.ReplayMaxAttempts}
}
