package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestIntegrationMonitorSignalSummary: open detection and operational
// signals are counted per tenant, resolved signals are not, counts above the
// cap are reported as the cap with capped=true, and the read needs
// monitors:read on the caller's own tenant.
func TestIntegrationMonitorSignalSummary(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, now)
	ctx := context.Background()
	a, b := uuid.NewString(), uuid.NewString()
	seed := func(tenant string, detection, operational, resolved int) {
		t.Helper()
		monitorID := uuid.NewString()
		execOrFatal(t, env.pool, `INSERT INTO core.monitors (tenant_id, id, name, status, kind, severity, source_type, rollup_definition_id, spec, version,
				created_at, created_by, updated_at, updated_by)
			VALUES ($1, $2, 'summary_fixture', 'enabled', 'threshold', 'medium', 'rollup', gen_random_uuid(), '{}'::jsonb, 1, $3, 'fixture', $3, 'fixture')`,
			tenant, monitorID, now)
		execOrFatal(t, env.pool, `INSERT INTO core.monitor_signals (tenant_id, id, monitor_id, kind, code, group_key, state, severity, spec_version,
				opened_at, updated_at, resolved_at, resolution, delivery_sequence)
			SELECT $1, gen_random_uuid(), $2,
			       CASE WHEN k <= $3::int THEN 'detection' WHEN k <= $3::int + $4::int THEN 'operational' ELSE 'detection' END,
			       'fired', 'g' || k, CASE WHEN k <= $3::int + $4::int THEN 'open' ELSE 'resolved' END, 'medium', 1, $6::timestamptz, $6::timestamptz,
			       CASE WHEN k <= $3::int + $4::int THEN NULL ELSE $6::timestamptz END, CASE WHEN k <= $3::int + $4::int THEN '' ELSE 'returned_to_normal' END, 0
			FROM generate_series(1, $3::int + $4::int + $5::int) k`, tenant, monitorID, detection, operational, resolved, now)
	}
	seed(a, 7, 3, 20)
	seed(b, 12, 0, 0)

	got, err := env.svc.SignalSummary(monitorReader(a), a)
	if err != nil || got.OpenDetection != 7 || got.OpenOperational != 3 || got.Capped || got.Cap != MonitorOpenSignalSummaryCap {
		t.Fatalf("tenant a summary = %+v, %v", got, err)
	}
	got, err = env.svc.SignalSummary(monitorReader(b), b)
	if err != nil || got.OpenDetection != 12 || got.OpenOperational != 0 || got.Capped {
		t.Fatalf("tenant b summary = %+v, %v", got, err)
	}
	// A tenant without signals.
	empty := uuid.NewString()
	if got, err := env.svc.SignalSummary(monitorReader(empty), empty); err != nil || got.OpenDetection != 0 || got.OpenOperational != 0 || got.Capped {
		t.Fatalf("empty tenant summary = %+v, %v", got, err)
	}
	// Authorisation: monitors:read on the caller's tenant.
	if _, err := env.svc.SignalSummary(monitorReader(a), b); !isForbidden(err) {
		t.Fatalf("cross-tenant summary = %v", err)
	}
	if _, err := env.svc.SignalSummary(humanCtx(a, "nobody", CapabilityAnomalyModelsRead), a); !isForbidden(err) {
		t.Fatalf("summary without monitors:read = %v", err)
	}
	// The cap: each kind reads at most cap+1 entries; above the cap the count
	// is the cap and capped is set.
	capped, err := env.store.OpenSignalSummary(ctx, a, 5)
	if err != nil || capped.OpenDetection != 5 || capped.OpenOperational != 3 || !capped.Capped || capped.Cap != 5 {
		t.Fatalf("capped summary = %+v, %v", capped, err)
	}
	exact, err := env.store.OpenSignalSummary(ctx, a, 7)
	if err != nil || exact.OpenDetection != 7 || exact.Capped {
		t.Fatalf("summary at exactly the cap = %+v, %v", exact, err)
	}
}
