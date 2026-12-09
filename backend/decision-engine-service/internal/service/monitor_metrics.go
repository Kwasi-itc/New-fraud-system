package service

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Monitor section of GET /v1/admin/runtime-metrics ("monitors"). The service
// has no Prometheus registry; this follows the endpoint's conventions (JSON,
// never labelled by tenant). Two kinds of values:
//
//   - Database gauges, shared by every process: the scheduler backlog, the
//     case-delivery outbox, replay jobs and decision-count lag. The engine
//     runs in the worker, which serves no HTTP endpoint, so these gauges are
//     how its progress is visible here. They are read at most once per
//     MonitorGaugeTTL (a bounded, indexed query) and cached; a failed read
//     keeps the last values and reports gauges_error.
//   - Counters of this API process (cumulative since start): replay
//     submissions by outcome and cancellations.

// MonitorGaugeTTL is how long database gauges are cached.
const MonitorGaugeTTL = 15 * time.Second

// MonitorGaugeLimit caps each database count (reported as gauge_count_cap).
const MonitorGaugeLimit = 10000

// MonitorOverdueAfter: an enabled monitor whose next_due_at is further in the
// past than this is counted as overdue (the scheduler runs every few seconds).
const MonitorOverdueAfter = 5 * time.Minute

const monitorGaugeTimeout = 2 * time.Second

// Replay submission outcomes counted by MonitorMetrics.
const (
	replaySubmissionQueued              = "queued"
	replaySubmissionIdempotentRepeat    = "idempotent_repeat"
	replaySubmissionLimitRejected       = "replay_limit"
	replaySubmissionIdempotencyConflict = "idempotency_conflict"
)

// MonitorRuntimeMetrics is the "monitors" section.
type MonitorRuntimeMetrics struct {
	// GaugesAt is when the database gauges were read (absent before the
	// first successful read).
	GaugesAt    *time.Time `json:"gauges_at,omitempty"`
	GaugesError string     `json:"gauges_error,omitempty"`
	// GaugeCountCap: counts stop at this value.
	GaugeCountCap int `json:"gauge_count_cap"`
	// Enabled monitors more than overdue_after_seconds past their due time,
	// and how far past due the most overdue enabled monitor is.
	MonitorsOverdue      int     `json:"monitors_overdue"`
	OverdueAfterSeconds  int     `json:"overdue_after_seconds"`
	OldestOverdueSeconds float64 `json:"oldest_overdue_seconds"`
	// Case-delivery outbox: pending rows, the age of the oldest pending row
	// and rows that failed permanently in the last 24 hours.
	CaseDeliveriesPending         int     `json:"case_deliveries_pending"`
	CaseDeliveryOldestPendingSecs float64 `json:"case_delivery_oldest_pending_seconds"`
	CaseDeliveriesFailedLast24h   int     `json:"case_deliveries_failed_last_24h"`
	// Pending deliveries by the class of their latest failed attempt
	// ("none": not failed yet), and failed deliveries that still need
	// attention (not superseded; re-drivable) by class. Each read stops at
	// gauge_count_cap rows (capped).
	CaseDeliveriesPendingByClass ports.MonitorDeliveryClassCounts `json:"case_deliveries_pending_by_class"`
	CaseDeliveriesFailedByClass  ports.MonitorDeliveryClassCounts `json:"case_deliveries_failed_by_class"`
	ReplayJobsQueued             int                              `json:"replay_jobs_queued"`
	ReplayJobsRunning            int                              `json:"replay_jobs_running"`
	DecisionCountFeedBacklog     int                              `json:"decision_count_feed_backlog"`
	DecisionCountsMaxLagSeconds  float64                          `json:"decision_counts_max_lag_seconds"`
	ReplaySubmissions            map[string]uint64                `json:"replay_submissions"`
	// ReplayCancelRequests counts accepted cancel requests (including
	// requests for already finished jobs, which change nothing).
	ReplayCancelRequests uint64 `json:"replay_cancel_requests"`
}

// MonitorMetrics holds the API process's monitor counters and the cached
// database gauges. Safe for concurrent use; nil-safe.
type MonitorMetrics struct {
	reader ports.MonitorGaugeReader
	now    func() time.Time
	ttl    time.Duration

	submissions labelCounters
	cancels     atomic.Uint64

	refresh sync.Mutex // held while reading gauges (one reader at a time)
	mu      sync.Mutex // guards the fields below
	gauges  ports.MonitorRuntimeGauges
	readAt  time.Time
	tried   time.Time
	lastErr string
}

// NewMonitorMetrics returns metrics reading gauges through reader (nil: no
// gauges).
func NewMonitorMetrics(reader ports.MonitorGaugeReader) *MonitorMetrics {
	return &MonitorMetrics{reader: reader, now: time.Now, ttl: MonitorGaugeTTL}
}

func (m *MonitorMetrics) replaySubmitted(outcome string) {
	if m != nil {
		m.submissions.add(outcome, 1)
	}
}

func (m *MonitorMetrics) replayCancelled() {
	if m != nil {
		m.cancels.Add(1)
	}
}

// Snapshot returns the section, reading the database gauges first when the
// cached values are older than the TTL. Concurrent callers do not queue on
// the read: while one refreshes, others get the cached values.
func (m *MonitorMetrics) Snapshot(ctx context.Context) *MonitorRuntimeMetrics {
	if m == nil {
		return nil
	}
	m.maybeRefresh(ctx)
	m.mu.Lock()
	g, readAt, lastErr := m.gauges, m.readAt, m.lastErr
	m.mu.Unlock()
	out := &MonitorRuntimeMetrics{
		GaugesError: lastErr, GaugeCountCap: MonitorGaugeLimit,
		MonitorsOverdue: g.MonitorsOverdue, OverdueAfterSeconds: int(MonitorOverdueAfter.Seconds()), OldestOverdueSeconds: g.OldestDueAgeSeconds,
		CaseDeliveriesPending: g.DeliveriesPending, CaseDeliveryOldestPendingSecs: g.OldestPendingAgeSeconds,
		CaseDeliveriesFailedLast24h: g.DeliveriesFailed24h, CaseDeliveriesPendingByClass: g.PendingByClass, CaseDeliveriesFailedByClass: g.FailedByClass, ReplayJobsQueued: g.ReplayJobsQueued, ReplayJobsRunning: g.ReplayJobsRunning,
		DecisionCountFeedBacklog: g.DecisionFeedBacklog, DecisionCountsMaxLagSeconds: g.DecisionCountsMaxLagSecs,
		ReplaySubmissions: m.submissions.snapshot(), ReplayCancelRequests: m.cancels.Load(),
	}
	if !readAt.IsZero() {
		at := readAt.UTC()
		out.GaugesAt = &at
	}
	return out
}

func (m *MonitorMetrics) maybeRefresh(ctx context.Context) {
	if m.reader == nil {
		return
	}
	m.mu.Lock()
	fresh := !m.tried.IsZero() && m.now().Sub(m.tried) < m.ttl
	m.mu.Unlock()
	if fresh || !m.refresh.TryLock() {
		return
	}
	defer m.refresh.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, monitorGaugeTimeout)
	defer cancel()
	g, err := m.reader.RuntimeGauges(readCtx, MonitorOverdueAfter, MonitorGaugeLimit)
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	// A failed read is retried after the TTL too (no read per request
	// against a struggling database).
	m.tried = now
	if err != nil {
		m.lastErr = "gauge read failed"
		slog.Default().Warn("monitor runtime gauges read failed", "error", err)
		return
	}
	m.gauges, m.readAt, m.lastErr = g, now, ""
}
