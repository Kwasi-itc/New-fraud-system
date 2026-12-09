package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/httpapi"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

func monitorDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := testDatabase(t, true)
	applyMigration(t, db, "000017_monitor_signals.up.sql")
	return db
}

func monitorEvent(tenant, inbox, monitorID, signalID uuid.UUID, group, event string, sequence int) service.MonitorSignalInput {
	opened := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	in := service.MonitorSignalInput{Version: 1, DeliveryID: uuid.New(), TenantID: tenant, Event: event, Sequence: sequence,
		Monitor: service.MonitorSignalMonitor{ID: monitorID, Name: "h2_payout_failures", Kind: "threshold", Version: 1, Severity: "high"},
		Signal: service.MonitorSignalState{ID: signalID, State: "open", GroupKey: group, GroupField: "merchant_id", OpenedAt: opened,
			FirstWindowStart: &opened, WindowsBreached: sequence},
		Evidence: json.RawMessage(`{"summary":"merchant_id=` + group + ` count: observed 25, threshold >= 20","observed":25}`),
		Case:     service.MonitorSignalCase{InboxID: inbox, Title: "Payout failures: " + group}}
	if event == "resolved" {
		at := opened.Add(2 * time.Hour)
		in.Signal.State, in.Signal.ResolvedAt, in.Signal.Resolution = "resolved", &at, "returned_to_normal"
	}
	return in
}

func TestMonitorSignalIntakeRoutesOneOpenCasePerMonitorGroup(t *testing.T) {
	db := monitorDB(t)
	s, tenant, inbox, _ := fixture(t, db)
	ctx := serviceContext(tenant)
	monitorID, signalID := uuid.New(), uuid.New()

	opened := monitorEvent(tenant, inbox.ID, monitorID, signalID, "m-1", "opened", 1)
	first, err := s.ReceiveMonitorSignal(ctx, opened)
	if err != nil {
		t.Fatal(err)
	}
	if first.CaseID == nil || !first.Created {
		t.Fatalf("opened did not create a case: %+v", first)
	}
	// Retry: same answer, nothing new.
	again, err := s.ReceiveMonitorSignal(ctx, opened)
	if err != nil || again.CaseID == nil || *again.CaseID != *first.CaseID || !again.Created {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	// Same delivery id with a different body is a conflict.
	changed := opened
	changed.Case.Title = "Another title"
	if _, err := s.ReceiveMonitorSignal(ctx, changed); !errors.Is(err, casepkg.ErrConflict) {
		t.Fatalf("conflicting retry: %v", err)
	}
	// Update attaches to the same case.
	update := monitorEvent(tenant, inbox.ID, monitorID, signalID, "m-1", "updated", 2)
	upd, err := s.ReceiveMonitorSignal(ctx, update)
	if err != nil || upd.CaseID == nil || *upd.CaseID != *first.CaseID || upd.Created {
		t.Fatalf("update = %+v, %v", upd, err)
	}
	// A stale (lower sequence) delivery is recorded but changes nothing.
	stale := monitorEvent(tenant, inbox.ID, monitorID, signalID, "m-1", "updated", 2)
	if _, err := s.ReceiveMonitorSignal(ctx, stale); err != nil {
		t.Fatal(err)
	}
	// Another group of the same monitor gets its own case.
	other, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, uuid.New(), "m-2", "opened", 1))
	if err != nil || other.CaseID == nil || *other.CaseID == *first.CaseID {
		t.Fatalf("second group = %+v, %v", other, err)
	}
	item, err := s.GetCase(adminContext(t, db, tenant), tenant, *first.CaseID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Type != casepkg.TypeMonitor || item.Name != "Payout failures: m-1" || len(item.MonitorSignals) != 1 ||
		item.MonitorSignals[0].LastSequence != 2 || item.MonitorSignals[0].State != "open" || item.MonitorSignals[0].Summary == "" {
		t.Fatalf("case = %+v signals=%+v", item, item.MonitorSignals)
	}
	events := 0
	for _, e := range item.Events {
		if e.ResourceType == "monitor_signal" {
			events++
		}
	}
	if events != 2 {
		t.Fatalf("monitor events on case = %d, want 2 (opened, updated)", events)
	}

	// Resolution appends a note and leaves the case open.
	resolved := monitorEvent(tenant, inbox.ID, monitorID, signalID, "m-1", "resolved", 3)
	res, err := s.ReceiveMonitorSignal(ctx, resolved)
	if err != nil || res.CaseID == nil || *res.CaseID != *first.CaseID || res.Created {
		t.Fatalf("resolved = %+v, %v", res, err)
	}
	item, err = s.GetCase(adminContext(t, db, tenant), tenant, *first.CaseID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Status == casepkg.StatusClosed || item.MonitorSignals[0].State != "resolved" || item.MonitorSignals[0].Resolution != "returned_to_normal" {
		t.Fatalf("after resolve: status %s signal %+v", item.Status, item.MonitorSignals[0])
	}

	// Close the case; the monitor fires again for the group: a new case.
	if _, err := s.CloseCase(adminContext(t, db, tenant), tenant, *first.CaseID, casepkg.OutcomeConfirmedRisk, "handled"); err != nil {
		t.Fatal(err)
	}
	refire, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, uuid.New(), "m-1", "opened", 1))
	if err != nil || refire.CaseID == nil || *refire.CaseID == *first.CaseID || !refire.Created {
		t.Fatalf("re-fire after close = %+v, %v", refire, err)
	}
	// A late resolution of the old signal still lands on the closed case as a
	// note and does not reopen it.
	lateSignal := uuid.New()
	if _, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, lateSignal, "m-3", "opened", 1)); err != nil {
		t.Fatal(err)
	}
	lateCase, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, lateSignal, "m-3", "updated", 2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseCase(adminContext(t, db, tenant), tenant, *lateCase.CaseID, casepkg.OutcomeFalsePositive, "noise"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, lateSignal, "m-3", "resolved", 3)); err != nil ||
		r.CaseID == nil || *r.CaseID != *lateCase.CaseID || r.Created {
		t.Fatalf("resolution on closed case = %+v, %v", r, err)
	}
	closed, err := s.GetCase(adminContext(t, db, tenant), tenant, *lateCase.CaseID)
	if err != nil || closed.Status != casepkg.StatusClosed {
		t.Fatalf("closed case reopened: %+v %v", closed.Status, err)
	}
	// A resolution for a signal that never reached a case answers no case.
	if r, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, uuid.New(), "m-9", "resolved", 2)); err != nil || r.CaseID != nil {
		t.Fatalf("orphan resolution = %+v, %v", r, err)
	}

	// Tenant isolation: another tenant's service principal is refused, and
	// another tenant cannot route into this tenant's inbox.
	otherTenant := uuid.New()
	seedTenant(t, db, otherTenant)
	foreign := monitorEvent(tenant, inbox.ID, monitorID, uuid.New(), "m-5", "opened", 1)
	if _, err := s.ReceiveMonitorSignal(serviceContext(otherTenant), foreign); !errors.Is(err, casepkg.ErrForbidden) {
		t.Fatalf("foreign principal: %v", err)
	}
	cross := monitorEvent(otherTenant, inbox.ID, monitorID, uuid.New(), "m-5", "opened", 1)
	if _, err := s.ReceiveMonitorSignal(serviceContext(otherTenant), cross); err == nil {
		t.Fatal("another tenant routed a case into this tenant's inbox")
	}
}

func TestMonitorSignalIntakeConcurrentDeliveriesCreateOneCase(t *testing.T) {
	db := monitorDB(t)
	s, tenant, inbox, _ := fixture(t, db)
	ctx := serviceContext(tenant)
	monitorID := uuid.New()
	// Different signals of the same monitor group racing (for example two
	// engine workers after a lease takeover): one case.
	const workers = 8
	results := make(chan service.MonitorSignalResult, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := s.ReceiveMonitorSignal(ctx, monitorEvent(tenant, inbox.ID, monitorID, uuid.New(), "m-1", "opened", 1))
			results <- r
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	seen := map[uuid.UUID]bool{}
	created := 0
	for r := range results {
		seen[*r.CaseID] = true
		if r.Created {
			created++
		}
	}
	if len(seen) != 1 || created != 1 || count(t, db, "monitor_case_routes") != 1 || count(t, db, "case_monitor_signals") != workers {
		t.Fatalf("cases=%d created=%d", len(seen), created)
	}
}

func TestMonitorSignalIntakeRollsBackOnFailure(t *testing.T) {
	db := monitorDB(t)
	s, tenant, inbox, _ := fixture(t, db)
	failInserts(t, db, "monitor_signal_receipts")
	if _, err := s.ReceiveMonitorSignal(serviceContext(tenant), monitorEvent(tenant, inbox.ID, uuid.New(), uuid.New(), "m-1", "opened", 1)); err == nil {
		t.Fatal("injected failure was ignored")
	}
	if count(t, db, "case_monitor_signals") != 0 || count(t, db, "monitor_case_routes") != 0 {
		t.Fatal("partial intake committed")
	}
	var cases int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM case_manager.cases WHERE tenant_id=$1 AND type='monitor'`, tenant).Scan(&cases); err != nil || cases != 0 {
		t.Fatalf("monitor cases after rollback = %d %v", cases, err)
	}
}

func TestMonitorSignalHTTPIntake(t *testing.T) {
	db := monitorDB(t)
	_, tenant, inbox, _ := fixture(t, db)
	signer := authtest.ServiceSigner(t, "decision-engine-service")
	verifier := authtest.ServiceVerifier(t, signer, "urn:fraud:case-manager-service")
	token, err := signer.Sign(tenant, "urn:fraud:case-manager-service", []string{"workflows:execute"}, auth.Principal{})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(httpapi.NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), db, httpapi.RouterConfig{Verifier: verifier}))
	defer server.Close()
	in := monitorEvent(tenant, inbox.ID, uuid.New(), uuid.New(), "m-1", "opened", 1)
	post := func(body any, bearer string, want int) []byte {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/internal/v1/monitor-signals", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("HTTP %d, want %d: %s", resp.StatusCode, want, data)
		}
		return data
	}
	post(in, "wrong", http.StatusUnauthorized)
	var out struct {
		CaseID  *uuid.UUID `json:"case_id"`
		Created bool       `json:"created"`
	}
	if err := json.Unmarshal(post(in, token, http.StatusOK), &out); err != nil || out.CaseID == nil || !out.Created {
		t.Fatalf("answer %+v %v", out, err)
	}
	bad := in
	bad.DeliveryID = uuid.New()
	bad.Version = 2
	post(bad, token, http.StatusBadRequest)
	bad = in
	bad.TenantID = uuid.New()
	post(bad, token, http.StatusForbidden)
}

func TestMonitorSignalMigrationRollback(t *testing.T) {
	db := monitorDB(t)
	applyMigration(t, db, "000017_monitor_signals.down.sql")
	applyMigration(t, db, "000017_monitor_signals.up.sql")
	s, tenant, inbox, _ := fixture(t, db)
	if _, err := s.ReceiveMonitorSignal(serviceContext(tenant), monitorEvent(tenant, inbox.ID, uuid.New(), uuid.New(), "m-1", "opened", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), migration(t, "000017_monitor_signals.down.sql")); err == nil {
		t.Fatal("rollback dropped monitor cases' type")
	}
	if count(t, db, "case_monitor_signals") != 1 {
		t.Fatal("refused rollback changed data")
	}
}
