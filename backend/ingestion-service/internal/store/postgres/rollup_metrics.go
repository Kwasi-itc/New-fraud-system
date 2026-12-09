package postgres

import (
	"sync"
	"sync/atomic"
	"time"
)

type RollupMetrics struct {
	AggregateSQLTotalNanosByPath map[string]int64  `json:"aggregate_sql_total_nanos_by_path"`
	AggregateSQLCountByPath      map[string]uint64 `json:"aggregate_sql_count_by_path"`
	RollupFallbackReasons        map[string]uint64 `json:"rollup_fallback_reasons"`
	RollupShadowMismatchTotal    uint64            `json:"rollup_shadow_mismatch_total"`
	RollupReconcileMismatchTotal uint64            `json:"rollup_reconcile_mismatch_total"`
	// RollupAllActivityMismatchTotal counts reconcile runs that found the
	// all-activity totals of a profile-purpose definition wrong where they
	// were claimed complete (all_activity_from was advanced; the definition
	// stays ready).
	RollupAllActivityMismatchTotal uint64  `json:"rollup_all_activity_mismatch_total"`
	RollupApplierLagSeconds        float64 `json:"rollup_applier_lag_seconds"`
	RollupPendingDeltas            int64   `json:"rollup_pending_deltas"`
	// RollupPendingDeltasCapped: RollupPendingDeltas reached
	// PendingDeltasCountCap (the count stops there).
	RollupPendingDeltasCapped  bool           `json:"rollup_pending_deltas_capped"`
	RollupDefinitionsByStatus  map[string]int `json:"rollup_definitions_by_status"`
	ProfileRefreshFailureTotal uint64         `json:"profile_refresh_failure_total"`
	ProfileLastRefreshUnix     int64          `json:"profile_last_refresh_unix"`
	// Pipeline is read from the database by the metrics endpoint.
	Pipeline *RollupPipelineMetrics `json:"pipeline,omitempty"`
}

var (
	rollupMetricsMu            sync.Mutex
	rollupSQLTotalNanosByPath  = map[string]int64{}
	rollupSQLCountByPath       = map[string]uint64{}
	rollupFallbackReasonCounts = map[string]uint64{}

	rollupShadowMismatchTotal    atomic.Uint64
	rollupReconcileMismatchTotal atomic.Uint64
	rollupAllActivityMismatches  atomic.Uint64
	rollupApplierLagMillis       atomic.Int64
	profileRefreshFailureTotal   atomic.Uint64
	profileLastRefreshUnix       atomic.Int64
)

func recordProfileRefreshFailure() {
	profileRefreshFailureTotal.Add(1)
}

// RecordProfileRefreshCompleted stores the completion time of the last
// successful refresh pass in this process (refresh-lag signal).
func RecordProfileRefreshCompleted(t time.Time) {
	profileLastRefreshUnix.Store(t.Unix())
}

func recordAggregateSQLDuration(path string, d time.Duration) {
	rollupMetricsMu.Lock()
	rollupSQLTotalNanosByPath[path] += d.Nanoseconds()
	rollupSQLCountByPath[path]++
	rollupMetricsMu.Unlock()
}

func recordRollupPathFallback(reason string) {
	if reason == "" {
		return
	}
	rollupMetricsMu.Lock()
	rollupFallbackReasonCounts[reason]++
	rollupMetricsMu.Unlock()
}

func recordRollupShadowMismatch() {
	rollupShadowMismatchTotal.Add(1)
}

func recordRollupReconcileMismatch() {
	rollupReconcileMismatchTotal.Add(1)
}

func recordRollupAllActivityMismatch() {
	rollupAllActivityMismatches.Add(1)
}

// RecordRollupApplyPass records an apply pass in this process's metrics
// (rollup_applier_lag_seconds is the duration of the last pass that applied
// anything). Database-wide backlog and lag are read from the database by the
// metrics endpoint (RollupPipelineMetrics).
func RecordRollupApplyPass(stats RollupApplyPassStats) {
	if stats.Batches > 0 {
		RecordRollupApplierLag(stats.Duration)
	}
}

func RecordRollupApplierLag(lag time.Duration) {
	if lag < 0 {
		lag = 0
	}
	rollupApplierLagMillis.Store(lag.Milliseconds())
}

func RollupMetricsSnapshot() RollupMetrics {
	rollupMetricsMu.Lock()
	nanos := make(map[string]int64, len(rollupSQLTotalNanosByPath))
	for k, v := range rollupSQLTotalNanosByPath {
		nanos[k] = v
	}
	counts := make(map[string]uint64, len(rollupSQLCountByPath))
	for k, v := range rollupSQLCountByPath {
		counts[k] = v
	}
	reasons := make(map[string]uint64, len(rollupFallbackReasonCounts))
	for k, v := range rollupFallbackReasonCounts {
		reasons[k] = v
	}
	rollupMetricsMu.Unlock()

	return RollupMetrics{
		AggregateSQLTotalNanosByPath:   nanos,
		AggregateSQLCountByPath:        counts,
		RollupFallbackReasons:          reasons,
		RollupShadowMismatchTotal:      rollupShadowMismatchTotal.Load(),
		RollupReconcileMismatchTotal:   rollupReconcileMismatchTotal.Load(),
		RollupAllActivityMismatchTotal: rollupAllActivityMismatches.Load(),
		RollupApplierLagSeconds:        float64(rollupApplierLagMillis.Load()) / 1000.0,
		ProfileRefreshFailureTotal:     profileRefreshFailureTotal.Load(),
		ProfileLastRefreshUnix:         profileLastRefreshUnix.Load(),
	}
}
