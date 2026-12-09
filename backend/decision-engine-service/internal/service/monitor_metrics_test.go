package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type fakeGaugeReader struct {
	calls atomic.Int32
	mu    sync.Mutex
	g     ports.MonitorRuntimeGauges
	err   error
	block chan struct{}
}

func (f *fakeGaugeReader) RuntimeGauges(ctx context.Context, overdueAfter time.Duration, limit int) (ports.MonitorRuntimeGauges, error) {
	f.calls.Add(1)
	if f.block != nil {
		<-f.block
	}
	if _, ok := ctx.Deadline(); !ok || overdueAfter != MonitorOverdueAfter || limit != MonitorGaugeLimit {
		return ports.MonitorRuntimeGauges{}, errors.New("unexpected arguments")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.g, f.err
}

func TestMonitorMetricsGaugesCachedAndCounters(t *testing.T) {
	reader := &fakeGaugeReader{g: ports.MonitorRuntimeGauges{MonitorsOverdue: 3, DeliveriesPending: 7, ReplayJobsQueued: 2}}
	m := NewMonitorMetrics(reader)
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	s := m.Snapshot(context.Background())
	if s.MonitorsOverdue != 3 || s.CaseDeliveriesPending != 7 || s.ReplayJobsQueued != 2 || s.GaugesAt == nil || !s.GaugesAt.Equal(now) ||
		s.GaugesError != "" || s.GaugeCountCap != MonitorGaugeLimit || s.OverdueAfterSeconds != 300 {
		t.Fatalf("first snapshot = %+v", s)
	}
	// Within the TTL the cached values are served.
	reader.mu.Lock()
	reader.g.MonitorsOverdue = 9
	reader.mu.Unlock()
	now = now.Add(MonitorGaugeTTL - time.Second)
	if s := m.Snapshot(context.Background()); s.MonitorsOverdue != 3 || reader.calls.Load() != 1 {
		t.Fatalf("cached snapshot = %+v after %d reads", s, reader.calls.Load())
	}
	// After the TTL a failed read keeps the last values and reports it; the
	// failure is not retried before the TTL.
	reader.mu.Lock()
	reader.err = errors.New("connection refused")
	reader.mu.Unlock()
	now = now.Add(2 * time.Second)
	failedAt := now
	s = m.Snapshot(context.Background())
	if s.MonitorsOverdue != 3 || s.GaugesError == "" || s.GaugesAt.Equal(failedAt) {
		t.Fatalf("snapshot after a failed read = %+v", s)
	}
	m.Snapshot(context.Background())
	if reader.calls.Load() != 2 {
		t.Fatalf("failed read retried within the TTL: %d reads", reader.calls.Load())
	}
	reader.mu.Lock()
	reader.err = nil
	reader.mu.Unlock()
	now = now.Add(MonitorGaugeTTL)
	if s := m.Snapshot(context.Background()); s.MonitorsOverdue != 9 || s.GaugesError != "" {
		t.Fatalf("snapshot after recovery = %+v", s)
	}

	m.replaySubmitted(replaySubmissionQueued)
	m.replaySubmitted(replaySubmissionQueued)
	m.replaySubmitted(replaySubmissionLimitRejected)
	m.replayCancelled()
	s = m.Snapshot(context.Background())
	if s.ReplaySubmissions[replaySubmissionQueued] != 2 || s.ReplaySubmissions[replaySubmissionLimitRejected] != 1 || s.ReplayCancelRequests != 1 {
		t.Fatalf("counters = %+v", s)
	}
	raw, _ := json.Marshal(s)
	var keys map[string]any
	_ = json.Unmarshal(raw, &keys)
	for _, k := range []string{"monitors_overdue", "case_deliveries_pending", "case_delivery_oldest_pending_seconds", "case_deliveries_failed_last_24h",
		"replay_jobs_queued", "replay_jobs_running", "decision_count_feed_backlog", "decision_counts_max_lag_seconds", "replay_submissions",
		"replay_cancel_requests", "gauges_at", "gauge_count_cap"} {
		if _, ok := keys[k]; !ok {
			t.Fatalf("section lacks %s: %s", k, raw)
		}
	}
}

// Concurrent snapshots do not queue behind a slow gauge read: one reads,
// the others return the cached values at once.
func TestMonitorMetricsConcurrentRefreshDoesNotQueue(t *testing.T) {
	reader := &fakeGaugeReader{block: make(chan struct{})}
	m := NewMonitorMetrics(reader)
	done := make(chan struct{})
	go func() {
		m.Snapshot(context.Background())
		close(done)
	}()
	for reader.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		if s := m.Snapshot(context.Background()); s.GaugesAt != nil {
			t.Fatalf("snapshot during a refresh = %+v", s)
		}
	}
	close(reader.block)
	<-done
	if reader.calls.Load() != 1 {
		t.Fatalf("%d concurrent reads", reader.calls.Load())
	}
	var nilMetrics *MonitorMetrics
	nilMetrics.replaySubmitted(replaySubmissionQueued)
	if nilMetrics.Snapshot(context.Background()) != nil {
		t.Fatal("nil metrics returned a section")
	}
}
