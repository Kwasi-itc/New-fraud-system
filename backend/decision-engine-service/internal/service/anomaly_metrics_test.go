package service

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func TestLatencyHistogramIsCumulative(t *testing.T) {
	h := newLatencyHistogram([]time.Duration{10 * time.Microsecond, 100 * time.Microsecond})
	for _, d := range []time.Duration{3 * time.Microsecond, 10 * time.Microsecond, 50 * time.Microsecond, time.Millisecond} {
		h.observe(d)
	}
	s := h.snapshot()
	if s.Count != 4 || s.SumMicros != 1063 {
		t.Fatalf("count/sum = %d/%d", s.Count, s.SumMicros)
	}
	want := []HistogramBucket{{LeMicros: 10, Count: 2}, {LeMicros: 100, Count: 3}, {LeMicros: -1, Count: 4}}
	if len(s.Buckets) != len(want) {
		t.Fatalf("buckets = %+v", s.Buckets)
	}
	for i := range want {
		if s.Buckets[i] != want[i] {
			t.Fatalf("bucket %d = %+v, want %+v", i, s.Buckets[i], want[i])
		}
	}
}

func TestLabelCountersConcurrent(t *testing.T) {
	var c labelCounters
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				c.add([]string{"a", "b"}[i%2], 1)
			}
			c.add("zero", 0) // never creates a label
		}(g)
	}
	wg.Wait()
	s := c.snapshot()
	if len(s) != 2 || s["a"] != 4000 || s["b"] != 4000 {
		t.Fatalf("snapshot = %v", s)
	}
}

// TestAnomalyRuntimeMetricsShape pins the additive JSON field names of the
// runtime-metrics "anomaly" section (a frontend and operators read them).
func TestAnomalyRuntimeMetricsShape(t *testing.T) {
	var nilRuntime *AnomalyRuntime
	nilRuntime.countTraining("completed", "succeeded", 1) // nil-safe

	r := NewAnomalyRuntime(nil, nil, AnomalyRuntimeConfig{}, nil)
	r.countTraining("scheduled", "inserted", 2)
	r.countTraining("completed", "succeeded", 1)
	r.countTraining("reclaim", "returned_to_pending", 1)
	r.countTraining("gate", "approval_requested", 1)
	r.countTraining("not_shadowing", "no_alias_trains_feature_set", 1)
	r.countTraining("parity", "submission", 1)
	m := r.Metrics()
	if m.Training.Scheduled["inserted"] != 2 || m.Training.Completed["succeeded"] != 1 || m.Training.LeaseReclaims["returned_to_pending"] != 1 ||
		m.Training.GateOutcomes["approval_requested"] != 1 || m.Training.ModelsNotShadowing["no_alias_trains_feature_set"] != 1 ||
		m.ParityRefusals["submission"] != 1 || m.Training.OpenApprovals != nil {
		t.Fatalf("metrics = %+v", m)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"snapshot_loads", "scores", "score_latency", "feature_log_rows_written", "feature_log_rows_failed",
		"feature_log_rows_skipped", "shadow_scores_dropped_by_reason", "shadow_queue_depth", "shadow_queue_capacity", "signal_queue_depth",
		"parity_refusals", "training"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("anomaly metrics lack %q: %s", key, raw)
		}
	}
	training, _ := doc["training"].(map[string]any)
	for _, key := range []string{"requests_scheduled", "requests_completed", "lease_reclaims", "gate_outcomes", "models_not_shadowing", "open_approvals"} {
		if _, ok := training[key]; !ok {
			t.Errorf("training metrics lack %q: %s", key, raw)
		}
	}
}
