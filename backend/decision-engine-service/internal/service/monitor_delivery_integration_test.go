package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Case-delivery recovery (README "Monitors", "Case delivery"): failure
// classes and their schedules, re-drive (single and monitor-wide), ordering,
// supersession, tenant isolation, authorisation, the case_delivery_failed
// self-resolution, runtime gauges and the 000053/000054 rollback. They need
// DECISION_ENGINE_TEST_DATABASE_URL (one disposable database per test).

// deliveryFixture creates a monitor with a case route in tenant whose groups
// fire in the window ending at t0+1h (opened, sequence 1) and, when hours is
// 2, again in the next window (updated, sequence 2). It returns the monitor.
func deliveryFixture(t *testing.T, env *monitorEnv, tenant string, t0 time.Time, hours int, groups ...string) MonitorView {
	t.Helper()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for _, g := range groups {
		for h := 0; h < hours; h++ {
			b.add(monitor.Resolution1h, g, "", t0.Add(time.Duration(h)*time.Hour), 200)
		}
	}
	env.seedBuckets(t, tenant, def, b)
	spec := countSpec(def, ">", 100)
	spec.Confirmation = monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 2, UpdateCooldownMinutes: 60}
	spec.Case = &monitor.CaseRouting{InboxID: uuid.NewString()}
	m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "delivery_probe", Severity: "high", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type deliveryRow struct {
	ID, SignalID, Status, Class string
	Sequence, ClassFailures     int
	AvailableAt                 time.Time
	Superseded                  bool
	RedriveCount                int
	RedrivenBy                  string
}

func deliveryRows(t *testing.T, env *monitorEnv, tenant, monitorID string) []deliveryRow {
	t.Helper()
	rows, err := env.pool.Query(context.Background(), `SELECT id::text, signal_id::text, status, COALESCE(failure_class, ''), sequence, class_failures,
			available_at, superseded_at IS NOT NULL, redrive_count, COALESCE(redriven_by, '')
		FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND monitor_id = $2 ORDER BY signal_id, sequence`, tenant, monitorID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []deliveryRow
	for rows.Next() {
		var r deliveryRow
		if err := rows.Scan(&r.ID, &r.SignalID, &r.Status, &r.Class, &r.Sequence, &r.ClassFailures, &r.AvailableAt, &r.Superseded,
			&r.RedriveCount, &r.RedrivenBy); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (e *monitorEnv) setIntakeErr(err error) {
	e.intake.mu.Lock()
	e.intake.err = err
	e.intake.mu.Unlock()
}

func intakeErr(class string, status int) error {
	return &ports.MonitorCaseIntakeError{Class: class, Status: status, Message: "intake refused"}
}

func caseDeliveryFailedDetail(t *testing.T, env *monitorEnv, tenant, monitorID string) map[string]any {
	t.Helper()
	for _, s := range env.signals(t, tenant, monitorID, monitor.SignalKindOperational) {
		if s.Code == monitor.SignalCodeCaseDeliveryFailed && s.State == monitor.SignalStateOpen {
			var d map[string]any
			if err := json.Unmarshal(s.Detail, &d); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	return nil
}

func TestIntegrationMonitorDeliveryFailureClassesAndSelfResolution(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	m := deliveryFixture(t, env, tenant, t0, 1, "g1", "g2")
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	if rows := deliveryRows(t, env, tenant, m.ID); len(rows) != 2 {
		t.Fatalf("deliveries = %+v", rows)
	}

	// Transient: retried with back-off; no operational signal.
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureTransient, 503))
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		if r.Status != monitor.DeliveryPending || r.Class != monitor.DeliveryFailureTransient || r.ClassFailures != 1 ||
			!r.AvailableAt.Equal(env.clock.Now().Add(10*time.Second)) {
			t.Fatalf("after a transient failure: %+v", r)
		}
	}
	if env.openOperational(t, tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("a transient failure raised case_delivery_failed")
	}

	// Configuration: a new streak on the slower schedule, still pending,
	// and case_delivery_failed opens at once (an operator must fix it).
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureConfiguration, 404))
	env.clock.Set(env.clock.Now().Add(time.Minute))
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		if r.Status != monitor.DeliveryPending || r.Class != monitor.DeliveryFailureConfiguration || r.ClassFailures != 1 ||
			!r.AvailableAt.Equal(env.clock.Now().Add(time.Minute)) {
			t.Fatalf("after a configuration failure: %+v", r)
		}
	}
	detail := caseDeliveryFailedDetail(t, env, tenant, m.ID)
	if detail == nil || detail["failure_class"] != monitor.DeliveryFailureConfiguration || detail["retrying"] != true || detail["next_attempt_at"] == nil {
		t.Fatalf("case_delivery_failed detail = %v", detail)
	}
	// Not due before the schedule.
	if n, _ := env.engine.DeliverCaseSignals(ctx); n != 0 {
		t.Fatal("delivered before the configuration back-off")
	}
	env.clock.Set(env.clock.Now().Add(time.Minute))
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		if r.ClassFailures != 2 || !r.AvailableAt.Equal(env.clock.Now().Add(5*time.Minute)) {
			t.Fatalf("second configuration failure: %+v", r)
		}
	}
	gauges, err := env.store.RuntimeGauges(ctx, MonitorOverdueAfter, MonitorGaugeLimit)
	if err != nil || gauges.PendingByClass.Configuration != 2 || gauges.FailedByClass.Configuration != 0 || gauges.PendingByClass.Capped {
		t.Fatalf("gauges = %+v, %v", gauges, err)
	}

	// The configuration is fixed: the next scheduled attempt delivers and
	// case_delivery_failed resolves itself.
	env.setIntakeErr(nil)
	env.clock.Set(env.clock.Now().Add(5 * time.Minute))
	if n, err := env.engine.DeliverCaseSignals(ctx); err != nil || n != 2 {
		t.Fatalf("delivery after the fix = %d, %v", n, err)
	}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		if r.Status != monitor.DeliveryDelivered || r.Class != "" || r.ClassFailures != 0 {
			t.Fatalf("after delivery: %+v", r)
		}
	}
	if env.openOperational(t, tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("case_delivery_failed did not resolve after the deliveries succeeded")
	}

	// A configuration streak beyond the window fails the row; rejected
	// fails at once. The signal stays open while a failed row remains.
	// Each case below runs on its own disposable database.
	env = newMonitorEnv(t, t0)
	tenant2 := uuid.NewString()
	m2 := deliveryFixture(t, env, tenant2, t0, 1, "g1", "g2")
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.engine.Config.DeliveryConfigRetryWindow = 10 * time.Minute
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureConfiguration, 401))
	for i := 0; i < 6; i++ {
		if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
			t.Fatal(err)
		}
		env.clock.Set(env.clock.Now().Add(15 * time.Minute))
	}
	rows := deliveryRows(t, env, tenant2, m2.ID)
	if len(rows) != 2 {
		t.Fatalf("deliveries = %+v", rows)
	}
	for _, r := range rows {
		if r.Status != monitor.DeliveryFailed || r.Class != monitor.DeliveryFailureConfiguration {
			t.Fatalf("configuration beyond the window: %+v", r)
		}
	}
	if d := caseDeliveryFailedDetail(t, env, tenant2, m2.ID); d == nil || d["retrying"] != false {
		t.Fatalf("detail after the window = %v", d)
	}
	gauges, err = env.store.RuntimeGauges(ctx, MonitorOverdueAfter, MonitorGaugeLimit)
	if err != nil || gauges.FailedByClass.Configuration != 2 {
		t.Fatalf("failed gauges = %+v, %v", gauges.FailedByClass, err)
	}

	env = newMonitorEnv(t, t0)
	tenant3 := uuid.NewString()
	m3 := deliveryFixture(t, env, tenant3, t0, 1, "g1")
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureRejected, 422))
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	if rows := deliveryRows(t, env, tenant3, m3.ID); len(rows) != 1 || rows[0].Status != monitor.DeliveryFailed ||
		rows[0].Class != monitor.DeliveryFailureRejected || rows[0].ClassFailures != 1 {
		t.Fatalf("rejected = %+v", rows)
	}
	// An unconfigured intake (nil) is a configuration failure.
	env = newMonitorEnv(t, t0)
	env.engine.Intake = nil
	tenant4 := uuid.NewString()
	m4 := deliveryFixture(t, env, tenant4, t0, 1, "g1")
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	if rows := deliveryRows(t, env, tenant4, m4.ID); len(rows) != 1 || rows[0].Status != monitor.DeliveryPending ||
		rows[0].Class != monitor.DeliveryFailureConfiguration {
		t.Fatalf("unconfigured intake = %+v", rows)
	}
	// The signal detail shows the class and the next attempt.
	detailView, err := env.svc.GetSignal(monitorAuthor(tenant4), tenant4, deliveryRows(t, env, tenant4, m4.ID)[0].SignalID)
	if err != nil || len(detailView.Deliveries) != 1 || detailView.Deliveries[0].FailureClass != monitor.DeliveryFailureConfiguration ||
		detailView.Deliveries[0].NextAttemptAt == nil || !detailView.Deliveries[0].Redrivable {
		t.Fatalf("signal detail deliveries = %+v, %v", detailView.Deliveries, err)
	}
}

func TestIntegrationMonitorDeliveryRedrive(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	m := deliveryFixture(t, env, tenant, t0, 2, "g1", "g2")
	mo := deliveryFixture(t, env, other, t0, 1, "o1")

	// Both windows fire while case-manager rejects: g1 and g2 each get a
	// failed opened (1) and a failed updated (2); the other tenant one
	// failed opened.
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureRejected, 400))
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	env.clock.Set(t0.Add(2*time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	rows := deliveryRows(t, env, tenant, m.ID)
	if len(rows) != 4 {
		t.Fatalf("deliveries = %+v", rows)
	}
	for _, r := range rows {
		if r.Status != monitor.DeliveryFailed || r.Class != monitor.DeliveryFailureRejected {
			t.Fatalf("before re-drive: %+v", r)
		}
	}
	if !env.openOperational(t, tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("no case_delivery_failed")
	}
	sigG1 := rows[0].SignalID

	// Authorisation: monitors:write, a human of the same tenant; another
	// tenant's signal or monitor is not found.
	reader := humanCtx(tenant, "analyst-2", CapabilityMonitorsRead)
	if _, err := env.svc.RedriveSignalDeliveries(reader, tenant, sigG1); !isForbidden(err) {
		t.Fatalf("re-drive without monitors:write = %v", err)
	}
	if _, err := env.svc.RedriveMonitorDeliveries(reader, tenant, m.ID, MonitorRedriveCommand{}); !isForbidden(err) {
		t.Fatalf("bulk re-drive without monitors:write = %v", err)
	}
	if _, err := env.svc.RedriveSignalDeliveries(monitorAuthor(other), tenant, sigG1); !isForbidden(err) {
		t.Fatalf("re-drive by another tenant's principal = %v", err)
	}
	if _, err := env.svc.RedriveSignalDeliveries(monitorAuthor(other), other, sigG1); monitorCode(err) != "not_found" {
		t.Fatalf("re-drive of another tenant's signal = %v", err)
	}
	if _, err := env.svc.RedriveMonitorDeliveries(monitorAuthor(other), other, m.ID, MonitorRedriveCommand{}); monitorCode(err) != "not_found" {
		t.Fatalf("bulk re-drive of another tenant's monitor = %v", err)
	}
	bad := 0
	if _, err := env.svc.RedriveMonitorDeliveries(monitorAuthor(tenant), tenant, m.ID, MonitorRedriveCommand{Limit: &bad}); monitorCode(err) != "invalid_request" {
		t.Fatalf("limit 0 = %v", err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_delivery_redrives`); n != 0 {
		t.Fatalf("refused re-drives were audited: %d", n)
	}

	// Single-signal re-drive: both rows of g1 are re-queued; the claim
	// delivers opened before updated.
	env.setIntakeErr(nil)
	res, err := env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sigG1)
	if err != nil || res.Requeued != 2 || res.Scope != ports.MonitorRedriveSignal || res.SignalID != sigG1 || res.Truncated ||
		res.RequestedBy != "analyst-1" || len(res.Deliveries) != 2 || res.Deliveries[0].Sequence != 1 || res.Deliveries[1].Sequence != 2 ||
		res.Deliveries[0].PreviousStatus != monitor.DeliveryFailed || res.Deliveries[0].FailureClass != monitor.DeliveryFailureRejected {
		t.Fatalf("single re-drive = %+v, %v", res, err)
	}
	var auditBy, auditScope string
	var auditRequeued int
	var auditIDs []string
	if err := env.pool.QueryRow(ctx, `SELECT requested_by, scope, requeued, delivery_ids::text[] FROM core.monitor_delivery_redrives
		WHERE tenant_id = $1 AND id = $2 AND signal_id = $3 AND monitor_id = $4`, tenant, res.RedriveID, sigG1, m.ID).
		Scan(&auditBy, &auditScope, &auditRequeued, &auditIDs); err != nil || auditBy != "analyst-1" || auditScope != "signal" ||
		auditRequeued != 2 || len(auditIDs) != 2 {
		t.Fatalf("audit = %s %s %d %v, %v", auditBy, auditScope, auditRequeued, auditIDs, err)
	}
	before := len(env.intake.received())
	env.deliverAll(t)
	got := env.intake.received()[before:]
	if len(got) != 2 || got[0].Signal.ID != sigG1 || got[0].Sequence != 1 || got[0].Event != monitor.DeliveryOpened || got[1].Sequence != 2 {
		t.Fatalf("re-driven order = %+v", got)
	}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		if r.SignalID == sigG1 && (r.Status != monitor.DeliveryDelivered || r.RedriveCount != 1 || r.RedrivenBy != "analyst-1") {
			t.Fatalf("g1 after re-drive: %+v", r)
		}
	}
	// g2 still failed: the signal stays open.
	if !env.openOperational(t, tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("case_delivery_failed resolved while g2 deliveries are failed")
	}
	// Re-driving g1 again changes nothing (nothing needs attention).
	if res, err := env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sigG1); err != nil || res.Requeued != 0 {
		t.Fatalf("second re-drive = %+v, %v", res, err)
	}

	// Monitor-wide re-drive, capped: limit 1 re-queues g2's oldest row and
	// reports truncated; the other tenant's failed row is untouched.
	one := 1
	res, err = env.svc.RedriveMonitorDeliveries(monitorAuthor(tenant), tenant, m.ID, MonitorRedriveCommand{Limit: &one})
	if err != nil || res.Requeued != 1 || !res.Truncated || res.Limit != 1 || res.Scope != ports.MonitorRedriveMonitor || res.Deliveries[0].Sequence != 1 {
		t.Fatalf("capped bulk re-drive = %+v, %v", res, err)
	}
	res, err = env.svc.RedriveMonitorDeliveries(monitorAuthor(tenant), tenant, m.ID, MonitorRedriveCommand{})
	if err != nil || res.Requeued != 1 || res.Truncated || res.Limit != MonitorRedriveMaxLimit {
		t.Fatalf("bulk re-drive = %+v, %v", res, err)
	}
	if rows := deliveryRows(t, env, other, mo.ID); len(rows) != 1 || rows[0].Status != monitor.DeliveryFailed || rows[0].RedriveCount != 0 {
		t.Fatalf("other tenant's delivery = %+v", rows)
	}
	env.deliverAll(t)
	if env.openOperational(t, tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("case_delivery_failed did not resolve after every re-driven delivery succeeded")
	}
	if !env.openOperational(t, other, mo.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("the other tenant's case_delivery_failed changed")
	}
}

// Supersession and in-flight protection keep a re-drive from sending an
// event older than one case-manager already has or is receiving.
func TestIntegrationMonitorDeliveryRedriveOrderingGuards(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	m := deliveryFixture(t, env, tenant, t0, 2, "g1")

	// Opened is rejected; the updated event is then delivered and
	// supersedes it.
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureRejected, 400))
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	env.setIntakeErr(nil)
	env.clock.Set(t0.Add(2*time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	rows := deliveryRows(t, env, tenant, m.ID)
	if len(rows) != 2 || rows[0].Status != monitor.DeliveryFailed || !rows[0].Superseded || rows[1].Status != monitor.DeliveryDelivered {
		t.Fatalf("supersession = %+v", rows)
	}
	if env.openOperational(t, tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("case_delivery_failed stayed open with only a superseded failure")
	}
	sig := rows[0].SignalID
	if res, err := env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sig); err != nil || res.Requeued != 0 {
		t.Fatalf("re-drive of a superseded row = %+v, %v", res, err)
	}
	// A failed row not yet marked (written before migration 000053) is
	// marked superseded by the re-drive instead of being re-sent.
	execOrFatal(t, env.pool, `UPDATE core.monitor_case_deliveries SET superseded_at = NULL WHERE tenant_id = $1 AND id = $2`, tenant, rows[0].ID)
	if res, err := env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sig); err != nil || res.Requeued != 0 || res.Skipped.Superseded != 1 {
		t.Fatalf("re-drive of an unmarked superseded row = %+v, %v", res, err)
	}
	if rows := deliveryRows(t, env, tenant, m.ID); !rows[0].Superseded || rows[0].Status != monitor.DeliveryFailed {
		t.Fatalf("unmarked row after re-drive = %+v", rows[0])
	}

	// In flight: a later event of the signal is being posted (leased): the
	// earlier failed row is skipped, not re-queued behind its back.
	execOrFatal(t, env.pool, `UPDATE core.monitor_case_deliveries SET superseded_at = NULL WHERE tenant_id = $1 AND id = $2`, tenant, rows[0].ID)
	execOrFatal(t, env.pool, `UPDATE core.monitor_case_deliveries SET status = 'pending', delivered_at = NULL, lease_until = $3
		WHERE tenant_id = $1 AND id = $2`, tenant, rows[1].ID, env.clock.Now().Add(time.Minute))
	if res, err := env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sig); err != nil || res.Requeued != 0 || res.Skipped.InFlight != 1 {
		t.Fatalf("re-drive behind an in-flight event = %+v, %v", res, err)
	}
	// Once the lease has expired the later row is pending again and the
	// earlier one may be re-queued: the claim delivers it first.
	env.clock.Set(env.clock.Now().Add(2 * time.Minute))
	res, err := env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sig)
	if err != nil || res.Requeued != 1 {
		t.Fatalf("re-drive after the lease = %+v, %v", res, err)
	}
	claimed, err := env.store.ClaimDeliveries(ctx, env.clock.Now(), time.Minute, 10)
	if err != nil || len(claimed) != 1 || claimed[0].Sequence != 1 {
		t.Fatalf("claim after re-drive = %+v, %v", claimed, err)
	}
}

// Concurrent re-drives of one monitor re-queue each row once.
func TestIntegrationMonitorDeliveryRedriveConcurrent(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	tenant := uuid.NewString()
	m := deliveryFixture(t, env, tenant, t0, 1, "g1", "g2", "g3", "g4", "g5", "g6")
	env.setIntakeErr(intakeErr(monitor.DeliveryFailureRejected, 400))
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	var wg sync.WaitGroup
	results := make([]ports.MonitorRedriveResult, 8)
	errs := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				results[i], errs[i] = env.svc.RedriveMonitorDeliveries(monitorAuthor(tenant), tenant, m.ID, MonitorRedriveCommand{})
				return
			}
			sigs := env.signals(t, tenant, m.ID, monitor.SignalKindDetection)
			results[i], errs[i] = env.svc.RedriveSignalDeliveries(monitorAuthor(tenant), tenant, sigs[i%len(sigs)].ID)
		}(i)
	}
	wg.Wait()
	total := 0
	for i, r := range results {
		if errs[i] != nil {
			t.Fatalf("concurrent re-drive %d: %v", i, errs[i])
		}
		total += r.Requeued
	}
	if total != 6 {
		t.Fatalf("rows re-queued by concurrent re-drives = %d, want 6", total)
	}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		if r.Status != monitor.DeliveryPending || r.RedriveCount != 1 {
			t.Fatalf("after concurrent re-drives: %+v", r)
		}
	}
}

// TestIntegrationMonitorDeliveryRecoveryMigrationRollback reverts 000054 and
// 000053 on a database with deliveries and applies them again, including
// the backfill of rows that failed before 000053.
func TestIntegrationMonitorDeliveryRecoveryMigrationRollback(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	m := deliveryFixture(t, env, tenant, t0, 2, "g1", "g2")
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.clock.Set(t0.Add(2*time.Hour + 5*time.Minute))
	env.runDue(t)
	if _, err := env.svc.RedriveMonitorDeliveries(monitorAuthor(tenant), tenant, m.ID, MonitorRedriveCommand{}); err != nil {
		t.Fatal(err)
	}
	rows := deliveryRows(t, env, tenant, m.ID)
	if len(rows) != 4 {
		t.Fatalf("deliveries = %+v", rows)
	}

	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "migrations", "metadata")
	apply := func(name string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		execOrFatal(t, env.pool, string(raw))
	}
	recoveryColumns := func() int {
		return countMonitorRows(t, env.pool, `SELECT count(*)::int FROM information_schema.columns WHERE table_schema = 'core'
			AND table_name = 'monitor_case_deliveries' AND column_name IN ('failure_class', 'class_failures', 'failing_since', 'superseded_at',
			'redrive_count', 'redriven_at', 'redriven_by')`)
	}
	apply("000054_monitor_delivery_attention_idx.down.sql")
	apply("000053_monitor_delivery_recovery.down.sql")
	if n := recoveryColumns(); n != 0 {
		t.Fatalf("recovery columns after down: %d", n)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM pg_class WHERE relname IN ('monitor_delivery_redrives', 'monitor_case_deliveries_attention_idx')`); n != 0 {
		t.Fatalf("objects after down: %d", n)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_case_deliveries WHERE tenant_id = $1`, tenant); n != 4 {
		t.Fatalf("down lost deliveries: %d", n)
	}
	// Rows as the previous worker left them: g1's opened failed with a
	// 404 and its updated delivered (superseded); g2's opened failed with
	// a 400 and its updated after the transient budget.
	byKey := map[string]deliveryRow{}
	for _, r := range rows {
		byKey[r.SignalID+string(rune('0'+r.Sequence))] = r
	}
	g1, g2 := rows[0].SignalID, rows[2].SignalID
	legacy := []struct {
		id, status, lastError string
	}{
		{byKey[g1+"1"].ID, "failed", "monitor intake returned status 404"},
		{byKey[g1+"2"].ID, "delivered", ""},
		{byKey[g2+"1"].ID, "failed", "monitor intake returned status 400: invalid_request bad"},
		{byKey[g2+"2"].ID, "failed", "monitor intake transport failed"},
	}
	for _, l := range legacy {
		execOrFatal(t, env.pool, `UPDATE core.monitor_case_deliveries SET status = $3, last_error = $4, lease_until = NULL,
			delivered_at = CASE WHEN $3 = 'delivered' THEN now() END WHERE tenant_id = $1 AND id = $2`, tenant, l.id, l.status, l.lastError)
	}

	apply("000053_monitor_delivery_recovery.up.sql")
	apply("000054_monitor_delivery_attention_idx.up.sql")
	apply("000053_monitor_delivery_recovery.up.sql") // idempotent
	apply("000054_monitor_delivery_attention_idx.up.sql")
	if n := recoveryColumns(); n != 7 {
		t.Fatalf("recovery columns after up: %d", n)
	}
	after := map[string]deliveryRow{}
	for _, r := range deliveryRows(t, env, tenant, m.ID) {
		after[r.ID] = r
	}
	for id, want := range map[string]struct {
		class      string
		superseded bool
	}{
		byKey[g1+"1"].ID: {monitor.DeliveryFailureConfiguration, true},
		byKey[g1+"2"].ID: {"", false},
		byKey[g2+"1"].ID: {monitor.DeliveryFailureRejected, false},
		byKey[g2+"2"].ID: {monitor.DeliveryFailureTransient, false},
	} {
		if got := after[id]; got.Class != want.class || got.Superseded != want.superseded || got.RedriveCount != 0 {
			t.Fatalf("backfilled %s = %+v, want %+v", id, got, want)
		}
	}
	// The re-drive works on the backfilled rows (g2 only: g1's failure is
	// superseded).
	res, err := env.svc.RedriveMonitorDeliveries(monitorAuthor(tenant), tenant, m.ID, MonitorRedriveCommand{})
	if err != nil || res.Requeued != 2 {
		t.Fatalf("re-drive after re-apply = %+v, %v", res, err)
	}
	_ = ctx
}
