package service

import (
	"context"
	"os"
	"testing"
	"time"

	dispatchclient "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/dispatch"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

// TestIntegrationMonitorDeliveryRecoveryAcrossServices drives the real
// delivery worker and re-drive against the real case-manager API process
// (CASE_MANAGER_INTEGRATION_BINARY) on one shared database:
//
//   - an intake that does not trust the worker's key answers 401: a
//     configuration failure, retried on the slow schedule, which opens
//     case_delivery_failed; once the trust is fixed the scheduled retry
//     delivers and the signal resolves itself;
//   - re-driving a delivery case-manager already applied (its answer was
//     lost), and re-driving twice, never creates a second case: the delivery
//     id and payload are unchanged, so case-manager's receipt
//     (monitor_signal_receipts, keyed by tenant and delivery id with the
//     body hash) answers with the recorded case.
func TestIntegrationMonitorDeliveryRecoveryAcrossServices(t *testing.T) {
	binary := os.Getenv("CASE_MANAGER_INTEGRATION_BINARY")
	if binary == "" {
		t.Skip("CASE_MANAGER_INTEGRATION_BINARY (a fresh build of case-manager-service/cmd/server) required for the cross-service test")
	}
	db := monitorSharedDatabase(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnvOn(db, t0)
	env.svc.Inboxes = storepostgres.NewMonitorInboxReader(db)
	f := seedMonitorCaseTenant(t, db, "analyst-1")

	worker := authtest.ServiceSigner(t, "decision-engine-worker")
	base := authtest.StartAPI(t, binary, db, "case-manager-service", []auth.TrustedKey{authtest.ServiceTrust(t, worker)}, nil)
	untrusted := dispatchclient.NewMonitorCaseIntakeClient(5*time.Second, base)
	untrusted.Signer = authtest.ServiceSigner(t, "decision-engine-worker") // a key case-manager does not trust
	env.engine.Intake = untrusted

	def := env.seedDef(t, f.tenant, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	b.add(monitor.Resolution1h, "g1", "", t0, 200)
	env.seedBuckets(t, f.tenant, def, b)
	spec := countSpec(def, ">", 100)
	spec.Case = &monitor.CaseRouting{InboxID: f.inbox}
	m, err := env.svc.Create(monitorAuthor(f.tenant), f.tenant, MonitorCommand{Name: "merchant_spike", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	cases := func() int {
		t.Helper()
		return countMonitorRows(t, db, `SELECT count(*)::int FROM case_manager.cases WHERE tenant_id = $1 AND type = 'monitor'`, f.tenant)
	}
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	if n, err := env.engine.DeliverCaseSignals(ctx); err != nil || n != 0 {
		t.Fatalf("delivery with an untrusted key = %d, %v", n, err)
	}
	rows := deliveryRows(t, env, f.tenant, m.ID)
	if len(rows) != 1 || rows[0].Status != monitor.DeliveryPending || rows[0].Class != monitor.DeliveryFailureConfiguration {
		t.Fatalf("after a 401: %+v", rows)
	}
	if !env.openOperational(t, f.tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) || cases() != 0 {
		t.Fatal("a configuration failure must open case_delivery_failed and create no case")
	}

	// The trust is fixed: the scheduled retry delivers by itself.
	trusted := dispatchclient.NewMonitorCaseIntakeClient(5*time.Second, base)
	trusted.Signer = worker
	env.engine.Intake = trusted
	env.clock.Set(env.clock.Now().Add(time.Minute))
	env.deliverAll(t)
	rows = deliveryRows(t, env, f.tenant, m.ID)
	if rows[0].Status != monitor.DeliveryDelivered || cases() != 1 {
		t.Fatalf("after the fix: %+v, cases %d", rows, cases())
	}
	if env.openOperational(t, f.tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("case_delivery_failed did not resolve after the scheduled retry succeeded")
	}
	sig := env.signals(t, f.tenant, m.ID, monitor.SignalKindDetection)[0]
	if sig.CaseID == nil {
		t.Fatal("signal not linked to its case")
	}
	caseID := *sig.CaseID

	// Lost acknowledgement: case-manager applied the event, the worker did
	// not record it. Re-driving re-sends the same delivery.
	loseAck := func() {
		t.Helper()
		execOrFatal(t, db, `UPDATE core.monitor_case_deliveries SET status = 'failed', failure_class = 'transient', delivered_at = NULL,
			case_id = NULL, last_error = 'monitor intake transport failed' WHERE tenant_id = $1 AND id = $2`, f.tenant, rows[0].ID)
	}
	for round := 0; round < 2; round++ {
		loseAck()
		first, err := env.svc.RedriveSignalDeliveries(monitorAuthor(f.tenant), f.tenant, sig.ID)
		if err != nil || first.Requeued != 1 {
			t.Fatalf("round %d re-drive = %+v, %v", round, first, err)
		}
		// Re-driving again before the worker runs re-queues nothing more.
		second, err := env.svc.RedriveSignalDeliveries(monitorAuthor(f.tenant), f.tenant, sig.ID)
		if err != nil || second.Requeued != 0 {
			t.Fatalf("round %d second re-drive = %+v, %v", round, second, err)
		}
		env.deliverAll(t)
		var status string
		var gotCase *string
		if err := db.QueryRow(ctx, `SELECT status, case_id::text FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND id = $2`,
			f.tenant, rows[0].ID).Scan(&status, &gotCase); err != nil || status != monitor.DeliveryDelivered || gotCase == nil || *gotCase != caseID {
			t.Fatalf("round %d after re-drive: %s %v, %v", round, status, gotCase, err)
		}
		if n := cases(); n != 1 {
			t.Fatalf("round %d: re-drive created a duplicate case (%d cases)", round, n)
		}
		if n := countMonitorRows(t, db, `SELECT count(*)::int FROM case_manager.monitor_signal_receipts WHERE tenant_id = $1 AND delivery_id = $2`,
			f.tenant, rows[0].ID); n != 1 {
			t.Fatalf("round %d receipts = %d", round, n)
		}
		if n := countMonitorRows(t, db, `SELECT count(*)::int FROM case_manager.case_events WHERE tenant_id = $1 AND case_id = $2
			AND event_type = 'monitor_signal_opened'`, f.tenant, caseID); n != 1 {
			t.Fatalf("round %d opened case events = %d", round, n)
		}
	}
}
