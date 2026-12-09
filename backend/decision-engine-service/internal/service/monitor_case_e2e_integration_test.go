package service

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	dispatchclient "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/dispatch"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

// These tests run on one disposable database with every owner's real
// migrations (authtest.SharedDatabase: data-model, identity, ingestion,
// decision-engine, screening, case-manager), as the services share it in
// production. AUTH_PREFLIGHT_TEST_DATABASE_URL (or
// DECISION_ENGINE_TEST_DATABASE_URL) names the server used to create it.

func monitorSharedDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if os.Getenv("AUTH_PREFLIGHT_TEST_DATABASE_URL") == "" {
		if dsn := os.Getenv("DECISION_ENGINE_TEST_DATABASE_URL"); dsn != "" {
			t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
		}
	}
	return authtest.SharedDatabase(t)
}

type monitorCaseFixture struct {
	tenant, inbox string
}

func seedMonitorCaseTenant(t *testing.T, db *pgxpool.Pool, members ...string) monitorCaseFixture {
	t.Helper()
	f := monitorCaseFixture{tenant: uuid.NewString(), inbox: uuid.NewString()}
	execOrFatal(t, db, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Monitor cases',$2,'active',now(),now())`,
		f.tenant, "mc_"+strings.ReplaceAll(f.tenant, "-", ""))
	execOrFatal(t, db, `INSERT INTO case_manager.inboxes(id,tenant_id,name,created_at,updated_at) VALUES($1,$2,'Monitor alerts',now(),now())`, f.inbox, f.tenant)
	for _, m := range members {
		execOrFatal(t, db, `INSERT INTO case_manager.inbox_users(id,tenant_id,inbox_id,user_id,created_at) VALUES($1,$2,$3,$4,now())`,
			uuid.NewString(), f.tenant, f.inbox, m)
	}
	return f
}

func TestIntegrationMonitorCaseRouteValidatedAtSave(t *testing.T) {
	db := monitorSharedDatabase(t)
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnvOn(db, t0)
	env.svc.Inboxes = storepostgres.NewMonitorInboxReader(db)
	f := seedMonitorCaseTenant(t, db, "analyst-1")
	other := seedMonitorCaseTenant(t, db, "analyst-1")
	archived := uuid.NewString()
	execOrFatal(t, db, `INSERT INTO case_manager.inboxes(id,tenant_id,name,status,created_at,updated_at) VALUES($1,$2,'Old alerts','archived',now(),now())`,
		archived, f.tenant)
	def := env.seedDef(t, f.tenant, "", "transfers", "merchant_id", "", "aggregate")

	create := func(ctx context.Context, name, inbox string) error {
		spec := countSpec(def, ">", 100)
		spec.Case = &monitor.CaseRouting{InboxID: inbox}
		_, err := env.svc.Create(ctx, f.tenant, MonitorCommand{Name: name, Spec: spec})
		return err
	}
	field := func(err error) (string, string) {
		me, ok := IsMonitorError(err)
		if !ok || len(me.Fields) != 1 {
			return "", ""
		}
		return me.Fields[0].Path, me.Fields[0].Code
	}
	for _, tc := range []struct {
		name, inbox, code string
		ctx               context.Context
	}{
		{"unknown_inbox", uuid.NewString(), monitor.FieldNotFound, monitorAuthor(f.tenant)},
		{"other_tenant_inbox", other.inbox, monitor.FieldNotFound, monitorAuthor(f.tenant)},
		{"archived_inbox", archived, monitor.FieldInactive, monitorAuthor(f.tenant)},
		{"not_a_member", f.inbox, monitor.FieldForbidden, humanCtx(f.tenant, "analyst-2", CapabilityMonitorsRead, CapabilityMonitorsWrite)},
	} {
		path, code := field(create(tc.ctx, tc.name, tc.inbox))
		if path != "spec.case.inbox_id" || code != tc.code {
			t.Fatalf("%s: field error = %s %s, want spec.case.inbox_id %s", tc.name, path, code, tc.code)
		}
	}
	if err := create(monitorAuthor(f.tenant), "member_route", f.inbox); err != nil {
		t.Fatalf("member: %v", err)
	}
	if err := create(humanCtx(f.tenant, "analyst-2", CapabilityMonitorsRead, CapabilityMonitorsWrite, "cases:access-all"), "all_cases_route", f.inbox); err != nil {
		t.Fatalf("cases:access-all: %v", err)
	}
	// Updates are validated too.
	views, _, err := env.svc.List(monitorAuthor(f.tenant), f.tenant, false, ports.MonitorPage{})
	if err != nil || len(views) != 2 {
		t.Fatalf("list = %d, %v", len(views), err)
	}
	spec := views[0].Spec
	spec.Case = &monitor.CaseRouting{InboxID: archived}
	_, err = env.svc.Update(monitorAuthor(f.tenant), f.tenant, views[0].ID, MonitorCommand{Name: views[0].Name, Spec: spec, ExpectedVersion: views[0].Version})
	if path, code := field(err); path != "spec.case.inbox_id" || code != monitor.FieldInactive {
		t.Fatalf("update to an archived inbox = %v", err)
	}
}

// TestIntegrationMonitorCaseDeliveryAcrossServices drives the real
// decision-engine engine and delivery worker against the real case-manager
// API process (CASE_MANAGER_INTEGRATION_BINARY, built from
// case-manager-service/cmd/server) on one shared database: a firing creates
// one case through the outbox and intake, a second firing updates it, the
// resolution adds a note, a firing after the case was closed opens a new
// case, and an unreachable intake is retried and then raises
// case_delivery_failed.
func TestIntegrationMonitorCaseDeliveryAcrossServices(t *testing.T) {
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
	intake := dispatchclient.NewMonitorCaseIntakeClient(5*time.Second, base+"/internal/v1/monitor-signals")
	intake.Signer = worker
	env.engine.Intake = intake

	def := env.seedDef(t, f.tenant, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for h, n := range []int64{200, 200, 10, 10, 200, 200, 10, 10} {
		b.add(monitor.Resolution1h, "g1", "", t0.Add(time.Duration(h)*time.Hour), n)
	}
	env.seedBuckets(t, f.tenant, def, b)
	spec := countSpec(def, ">", 100)
	spec.Confirmation = monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 2, UpdateCooldownMinutes: 60}
	spec.Case = &monitor.CaseRouting{InboxID: f.inbox}
	m, err := env.svc.Create(monitorAuthor(f.tenant), f.tenant, MonitorCommand{Name: "merchant_spike", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	cases := func() []string {
		t.Helper()
		rows, err := db.Query(ctx, `SELECT id::text FROM case_manager.cases WHERE tenant_id = $1 AND type = 'monitor' ORDER BY created_at, id`, f.tenant)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}
	attached := func(caseID, signalID string) (state, event string, seq, breached int) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT state, last_event, last_sequence, windows_breached FROM case_manager.case_monitor_signals
			WHERE tenant_id = $1 AND case_id = $2 AND signal_id = $3`, f.tenant, caseID, signalID).Scan(&state, &event, &seq, &breached); err != nil {
			t.Fatalf("case %s signal %s: %v", caseID, signalID, err)
		}
		return
	}

	// Fire: one case through the outbox and the intake.
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	got := cases()
	sigs := env.signals(t, f.tenant, m.ID, monitor.SignalKindDetection)
	if len(got) != 1 || len(sigs) != 1 || sigs[0].CaseID == nil || *sigs[0].CaseID != got[0] {
		t.Fatalf("after the first firing: cases %v signals %+v", got, sigs)
	}
	first := sigs[0].ID
	if state, event, seq, _ := attached(got[0], first); state != "open" || event != "opened" || seq != 1 {
		t.Fatalf("attached signal = %s %s %d", state, event, seq)
	}

	// Second firing: the same case is updated.
	env.clock.Set(t0.Add(2*time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	if again := cases(); len(again) != 1 {
		t.Fatalf("second firing created a case: %v", again)
	}
	if _, event, seq, breached := attached(got[0], first); event != "updated" || seq != 2 || breached != 2 {
		t.Fatalf("after the update: %s %d %d", event, seq, breached)
	}

	// Resolution: a note on the case, which stays open.
	env.clock.Set(t0.Add(4*time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	if state, event, _, _ := attached(got[0], first); state != "resolved" || event != "resolved" {
		t.Fatalf("after the resolution: %s %s", state, event)
	}
	var notes int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM case_manager.case_events WHERE tenant_id = $1 AND case_id = $2
		AND event_type = 'monitor_signal_resolved' AND resource_id = $3 AND additional_note <> ''`, f.tenant, got[0], first).Scan(&notes); err != nil || notes != 1 {
		t.Fatalf("resolution notes = %d, %v", notes, err)
	}

	// Closed case: the next firing opens a new case.
	execOrFatal(t, db, `UPDATE case_manager.cases SET status = 'closed', updated_at = now() WHERE tenant_id = $1 AND id = $2`, f.tenant, got[0])
	env.clock.Set(t0.Add(5*time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	after := cases()
	sigs = env.signals(t, f.tenant, m.ID, monitor.SignalKindDetection)
	if len(after) != 2 || len(sigs) != 2 {
		t.Fatalf("after the closed case: cases %v, signals %d", after, len(sigs))
	}
	var second string
	for _, s := range sigs {
		if s.ID != first {
			second = s.ID
			if s.CaseID == nil || *s.CaseID != after[1] {
				t.Fatalf("second signal case = %v, want %s", s.CaseID, after[1])
			}
		}
	}

	// Delivery failure: an unreachable intake is retried with back-off and,
	// after the attempt budget, the delivery fails and case_delivery_failed
	// opens.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://127.0.0.1:" + strconv.Itoa(listener.Addr().(*net.TCPAddr).Port) + "/internal/v1/monitor-signals"
	listener.Close()
	unreachable := dispatchclient.NewMonitorCaseIntakeClient(time.Second, closed)
	unreachable.Signer = worker
	env.engine.Intake = unreachable
	env.engine.Config.DeliveryMaxAttempts = 2
	env.clock.Set(t0.Add(6*time.Hour + 5*time.Minute))
	env.runDue(t) // window t0+6h: the second signal updates
	if n, err := env.engine.DeliverCaseSignals(ctx); err != nil || n != 0 {
		t.Fatalf("delivery to an unreachable intake = %d, %v", n, err)
	}
	var status, lastError string
	var attempts int
	if err := db.QueryRow(ctx, `SELECT status, attempts, last_error FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND signal_id = $2
		ORDER BY sequence DESC LIMIT 1`, f.tenant, second).Scan(&status, &attempts, &lastError); err != nil || status != monitor.DeliveryPending ||
		attempts != 1 || lastError == "" {
		t.Fatalf("after one failed attempt: %s %d %q %v", status, attempts, lastError, err)
	}
	if env.openOperational(t, f.tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("case_delivery_failed raised before the attempt budget")
	}
	env.clock.Set(env.clock.Now().Add(time.Minute))
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `SELECT status, attempts FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND signal_id = $2
		ORDER BY sequence DESC LIMIT 1`, f.tenant, second).Scan(&status, &attempts); err != nil || status != monitor.DeliveryFailed || attempts != 2 {
		t.Fatalf("after the attempt budget: %s %d %v", status, attempts, err)
	}
	if !env.openOperational(t, f.tenant, m.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("no case_delivery_failed signal")
	}
	if n := len(cases()); n != 2 {
		t.Fatalf("cases after the failed delivery = %d", n)
	}
}

// TestIntegrationMonitorCaseRouteBeforeCaseManagerMigrations: on a database
// where case-manager's migrations have not run, saving a monitor with a case
// route reports ports.ErrMonitorCaseManagerUnavailable (HTTP 503
// case_manager_unavailable) and stores nothing; a monitor without a case
// route still saves.
func TestIntegrationMonitorCaseRouteBeforeCaseManagerMigrations(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0) // decision-engine prerequisites only: no case_manager schema
	env.svc.Inboxes = storepostgres.NewMonitorInboxReader(env.pool)
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	spec := countSpec(def, ">", 100)
	spec.Case = &monitor.CaseRouting{InboxID: uuid.NewString()}
	_, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "routed", Spec: spec})
	if !errors.Is(err, ports.ErrMonitorCaseManagerUnavailable) {
		t.Fatalf("create with a case route = %v; want ErrMonitorCaseManagerUnavailable", err)
	}
	var n int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.monitors WHERE tenant_id = $1`, tenant).Scan(&n); err != nil || n != 0 {
		t.Fatalf("monitors stored = %d, %v", n, err)
	}
	spec.Case = nil
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "unrouted", Spec: spec}); err != nil {
		t.Fatalf("create without a case route = %v", err)
	}
}
