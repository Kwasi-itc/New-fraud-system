package service

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Process counters of the anomaly runtime and the training protocol,
// exposed through the service's existing runtime-metrics endpoint
// (GET /v1/admin/runtime-metrics, section "anomaly"). The service has no
// Prometheus registry; these follow the endpoint's conventions: per-process,
// cumulative since start, JSON, and never labelled by tenant. Every label is
// a member of a small fixed set (outcomes, null reasons, skip reasons).

// labelCounters is a counter per label. Labels come from fixed code sets,
// so the map stays small.
type labelCounters struct {
	mu sync.RWMutex
	m  map[string]*atomic.Uint64
}

func (c *labelCounters) add(label string, n uint64) {
	if n == 0 {
		return
	}
	c.mu.RLock()
	v, ok := c.m[label]
	c.mu.RUnlock()
	if !ok {
		c.mu.Lock()
		if c.m == nil {
			c.m = map[string]*atomic.Uint64{}
		}
		if v, ok = c.m[label]; !ok {
			v = &atomic.Uint64{}
			c.m[label] = v
		}
		c.mu.Unlock()
	}
	v.Add(n)
}

func (c *labelCounters) snapshot() map[string]uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]uint64, len(c.m))
	for k, v := range c.m {
		out[k] = v.Load()
	}
	return out
}

// anomalyScoreLatencyBounds are the histogram bucket upper bounds of one
// in-memory scoring (the 200-tree production model scores in about 10 µs).
var anomalyScoreLatencyBounds = []time.Duration{
	5 * time.Microsecond, 10 * time.Microsecond, 25 * time.Microsecond, 50 * time.Microsecond, 100 * time.Microsecond,
	250 * time.Microsecond, 500 * time.Microsecond, time.Millisecond, 5 * time.Millisecond,
}

// latencyHistogram is a fixed-bucket histogram (lock-free).
type latencyHistogram struct {
	bounds []time.Duration
	counts []atomic.Uint64 // len(bounds)+1; the last is +Inf
	sumNs  atomic.Int64
	total  atomic.Uint64
}

func newLatencyHistogram(bounds []time.Duration) *latencyHistogram {
	return &latencyHistogram{bounds: bounds, counts: make([]atomic.Uint64, len(bounds)+1)}
}

func (h *latencyHistogram) observe(d time.Duration) {
	i := sort.Search(len(h.bounds), func(i int) bool { return d <= h.bounds[i] })
	h.counts[i].Add(1)
	h.sumNs.Add(int64(d))
	h.total.Add(1)
}

// LatencyHistogramSnapshot is cumulative: Buckets[i].Count counts
// observations <= LeMicros (the last bucket, LeMicros -1, is +Inf).
type LatencyHistogramSnapshot struct {
	Count     uint64            `json:"count"`
	SumMicros int64             `json:"sum_micros"`
	Buckets   []HistogramBucket `json:"buckets"`
}

type HistogramBucket struct {
	LeMicros int64  `json:"le_micros"`
	Count    uint64 `json:"count"`
}

func (h *latencyHistogram) snapshot() LatencyHistogramSnapshot {
	out := LatencyHistogramSnapshot{Count: h.total.Load(), SumMicros: h.sumNs.Load() / 1000}
	var cumulative uint64
	for i := range h.counts {
		cumulative += h.counts[i].Load()
		le := int64(-1)
		if i < len(h.bounds) {
			le = h.bounds[i].Microseconds()
		}
		out.Buckets = append(out.Buckets, HistogramBucket{LeMicros: le, Count: cumulative})
	}
	return out
}

// anomalyMetrics are the runtime's counters (one per process).
type anomalyMetrics struct {
	snapshotLoads atomic.Uint64
	// scores counts anomaly_score resolutions: "scored" or the null reason.
	scores       labelCounters
	scoreLatency *latencyHistogram
	// Feature log: rows durable with their decision, rows whose insert
	// failed (rolled back, decision committed), vectors not logged by reason.
	featureLogWritten atomic.Uint64
	featureLogFailed  atomic.Uint64
	featureLogSkipped labelCounters
	// shadowDropped by reason (queue_full, partition_horizon,
	// feature_log_write_failed, write_failed).
	shadowDropped labelCounters
	// parityRefusals by stage (load: the runtime refused a stored model;
	// submission: a submitted artifact failed parity and was stored rejected).
	parityRefusals labelCounters
	// Training protocol (this process's share): requests scheduled or
	// skipped by reason, completions by outcome, lease reclaims by result,
	// gate outcomes.
	trainingScheduled labelCounters
	trainingCompleted labelCounters
	leaseReclaims     labelCounters
	gateOutcomes      labelCounters
	modelsNotShadow   labelCounters

	// openApprovals is a gauge refreshed with the partition horizon (at most
	// once per HorizonRefresh), -1 until first read.
	openApprovals   atomic.Int64
	openApprovalsAt atomic.Int64
}

func newAnomalyMetrics() *anomalyMetrics {
	m := &anomalyMetrics{scoreLatency: newLatencyHistogram(anomalyScoreLatencyBounds)}
	m.openApprovals.Store(-1)
	return m
}

// AnomalyTrainingMetrics are the training-protocol counters of this process.
type AnomalyTrainingMetrics struct {
	// Scheduled counts scheduler decisions: "inserted" or the skip reason.
	Scheduled map[string]uint64 `json:"requests_scheduled"`
	// Completed counts trainer completions by outcome.
	Completed map[string]uint64 `json:"requests_completed"`
	// LeaseReclaims counts expired leases: "returned_to_pending" or
	// "failed_lease_expired".
	LeaseReclaims map[string]uint64 `json:"lease_reclaims"`
	// GateOutcomes counts gate results by outcome ("waiting" included).
	GateOutcomes map[string]uint64 `json:"gate_outcomes"`
	// ModelsNotShadowing counts accepted models stored without entering
	// shadow, by reason.
	ModelsNotShadowing map[string]uint64 `json:"models_not_shadowing"`
	// OpenApprovals is the number of open approval requests (all tenants,
	// read at most once per minute); null until first read.
	OpenApprovals       *int64     `json:"open_approvals"`
	OpenApprovalsReadAt *time.Time `json:"open_approvals_read_at,omitempty"`
}
