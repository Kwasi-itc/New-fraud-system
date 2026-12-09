package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// The retry schedule per failure class (README "Monitors", "Case delivery").
func TestMonitorDeliveryRetrySchedule(t *testing.T) {
	cfg := DefaultMonitorEngineConfig()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d := monitor.Delivery{CreatedAt: t0}

	// Transient: 10 s doubling, capped at 30 minutes, failed at the 20th
	// consecutive failure.
	now := t0
	var waits []time.Duration
	for i := 1; i <= cfg.DeliveryMaxAttempts; i++ {
		res := monitorDeliveryRetry(cfg, d, monitor.DeliveryFailureTransient, "503", now)
		if res.Class != monitor.DeliveryFailureTransient || res.ClassFailures != i {
			t.Fatalf("attempt %d: %+v", i, res)
		}
		if i == cfg.DeliveryMaxAttempts {
			if !res.Failed || !res.RetryAt.IsZero() {
				t.Fatalf("attempt %d not terminal: %+v", i, res)
			}
			break
		}
		if res.Failed {
			t.Fatalf("attempt %d terminal", i)
		}
		waits = append(waits, res.RetryAt.Sub(now))
		since := res.FailingSince
		d.FailureClass, d.ClassFailures, d.FailingSince = res.Class, res.ClassFailures, &since
		now = res.RetryAt
	}
	if waits[0] != 10*time.Second || waits[1] != 20*time.Second || waits[7] != 1280*time.Second || waits[8] != 30*time.Minute ||
		waits[len(waits)-1] != 30*time.Minute {
		t.Fatalf("transient waits = %v", waits)
	}

	// Configuration: 1 m, 5 m, 15 m, 30 m, 1 h, 2 h, 4 h, then 6 h, until
	// the window (72 h) after the streak's first failure. A class change
	// starts a new streak.
	d = monitor.Delivery{CreatedAt: t0, FailureClass: monitor.DeliveryFailureTransient, ClassFailures: 5, FailingSince: &t0}
	now = t0.Add(time.Hour)
	waits = nil
	attempts := 0
	for {
		res := monitorDeliveryRetry(cfg, d, monitor.DeliveryFailureConfiguration, "404", now)
		attempts++
		if attempts == 1 && (res.ClassFailures != 1 || !res.FailingSince.Equal(now)) {
			t.Fatalf("class change did not start a new streak: %+v", res)
		}
		if res.Failed {
			if now.Sub(t0.Add(time.Hour)) < cfg.DeliveryConfigRetryWindow {
				t.Fatalf("failed before the window: %s", now.Sub(t0))
			}
			break
		}
		waits = append(waits, res.RetryAt.Sub(now))
		since := res.FailingSince
		d.FailureClass, d.ClassFailures, d.FailingSince = res.Class, res.ClassFailures, &since
		now = res.RetryAt
	}
	want := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if waits[i] != w {
			t.Fatalf("configuration waits = %v", waits)
		}
	}
	if attempts < 15 || attempts > 20 {
		t.Fatalf("configuration attempts over the window = %d", attempts)
	}

	// Rejected: failed at once.
	if res := monitorDeliveryRetry(cfg, monitor.Delivery{CreatedAt: t0}, monitor.DeliveryFailureRejected, "400", t0); !res.Failed ||
		res.Class != monitor.DeliveryFailureRejected {
		t.Fatalf("rejected = %+v", res)
	}

	// Any class: automatic retries stop MonitorDeliveryMaxRetryAge after
	// creation, or after the latest re-drive.
	old := monitor.Delivery{CreatedAt: t0}
	late := t0.Add(MonitorDeliveryMaxRetryAge)
	if res := monitorDeliveryRetry(cfg, old, monitor.DeliveryFailureTransient, "503", late); !res.Failed {
		t.Fatalf("max age not applied: %+v", res)
	}
	redriven := late.Add(-time.Hour)
	old.RedrivenAt = &redriven
	if res := monitorDeliveryRetry(cfg, old, monitor.DeliveryFailureTransient, "503", late); res.Failed {
		t.Fatalf("a re-drive must restart the age: %+v", res)
	}
}

// The runtime-metrics monitors section carries the delivery class gauges.
func TestMonitorMetricsDeliveryClassGauges(t *testing.T) {
	reader := &fakeGaugeReader{g: ports.MonitorRuntimeGauges{
		PendingByClass: ports.MonitorDeliveryClassCounts{None: 4, Transient: 2, Configuration: 1},
		FailedByClass:  ports.MonitorDeliveryClassCounts{Rejected: 3, Configuration: 1, Capped: true},
	}}
	raw, err := json.Marshal(NewMonitorMetrics(reader).Snapshot(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Pending map[string]any `json:"case_deliveries_pending_by_class"`
		Failed  map[string]any `json:"case_deliveries_failed_by_class"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Pending["none"] != 4.0 || got.Pending["transient"] != 2.0 || got.Pending["configuration"] != 1.0 || got.Pending["rejected"] != 0.0 ||
		got.Pending["capped"] != false || got.Failed["rejected"] != 3.0 || got.Failed["capped"] != true {
		t.Fatalf("delivery class gauges = %s", raw)
	}
}
