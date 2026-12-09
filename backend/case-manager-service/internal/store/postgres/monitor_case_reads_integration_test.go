package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
)

// Migration 000018: monitor case reads (queue/overview summary, paginated
// monitor_signals links) and owner 'monitor' in authorize_case_access_v1.

const (
	monitorMember    = "2f2e747e-27db-57e8-b365-d06520fe4a76" // fixture inbox member
	monitorNonMember = "ce046d26-69de-593f-893d-c9810a448c58" // tenant user without inbox membership
)

func monitorReadsDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := monitorDB(t)
	applyMigration(t, db, "000015_platform_authority.up.sql")
	applyMigration(t, db, "000018_monitor_case_reads.up.sql")
	return db
}

func authorizeMonitor(t *testing.T, db *pgxpool.Pool, tenant, caseID uuid.UUID, actor string, signal uuid.UUID) bool {
	t.Helper()
	var allowed bool
	var caseStatus, inboxStatus string
	// The arguments platformauth.CaseEvidence passes (take_locks false, read
	// capability), with owner 'monitor'.
	if err := db.QueryRow(context.Background(), `SELECT allowed,case_status,inbox_status FROM case_manager.authorize_case_access_v1($1,$2,$3,'monitor',$4,$5,1,false,false,'cases:read')`,
		tenant, caseID, actor, signal.String(), uuid.New()).Scan(&allowed, &caseStatus, &inboxStatus); err != nil {
		t.Fatal(err)
	}
	return allowed
}

func TestMonitorSignalCaseAccessAuthorizationAndRollback(t *testing.T) {
	db := monitorReadsDB(t)
	s, tenant, inbox, _ := fixture(t, db)
	signal := uuid.New()
	res, err := s.ReceiveMonitorSignal(serviceContext(tenant), monitorEvent(tenant, inbox.ID, uuid.New(), signal, "m-1", "opened", 1))
	if err != nil {
		t.Fatal(err)
	}
	caseID := *res.CaseID
	other := uuid.New()
	seedTenant(t, db, other)

	if !authorizeMonitor(t, db, tenant, caseID, monitorMember, signal) {
		t.Fatal("inbox member denied a signal attached to the case")
	}
	if authorizeMonitor(t, db, tenant, caseID, monitorMember, uuid.New()) {
		t.Fatal("unlinked signal allowed")
	}
	if authorizeMonitor(t, db, other, caseID, monitorMember, signal) {
		t.Fatal("another tenant's case allowed")
	}
	if authorizeMonitor(t, db, tenant, caseID, monitorNonMember, signal) {
		t.Fatal("non-member allowed")
	}
	// A signal attached to a different case of the tenant is not linked here.
	otherSignal := uuid.New()
	if _, err := s.ReceiveMonitorSignal(serviceContext(tenant), monitorEvent(tenant, inbox.ID, uuid.New(), otherSignal, "m-2", "opened", 1)); err != nil {
		t.Fatal(err)
	}
	if authorizeMonitor(t, db, tenant, caseID, monitorMember, otherSignal) {
		t.Fatal("signal of another case allowed")
	}

	// Rollback restores the 000015 body: owner 'monitor' is unknown again.
	applyMigration(t, db, "000018_monitor_case_reads.down.sql")
	if authorizeMonitor(t, db, tenant, caseID, monitorMember, signal) {
		t.Fatal("owner monitor still allowed after rollback")
	}
	var indexes int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM pg_indexes WHERE schemaname='case_manager' AND indexname LIKE 'case_monitor_signals_case_%_idx'`).Scan(&indexes); err != nil || indexes != 0 {
		t.Fatalf("indexes after rollback = %d %v", indexes, err)
	}
	applyMigration(t, db, "000018_monitor_case_reads.up.sql")
	if !authorizeMonitor(t, db, tenant, caseID, monitorMember, signal) {
		t.Fatal("re-applied migration denies a linked signal")
	}
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM pg_indexes WHERE schemaname='case_manager' AND indexname LIKE 'case_monitor_signals_case_%_idx'`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatalf("indexes after re-apply = %d %v", indexes, err)
	}
}

func TestMonitorCaseQueueOverviewAndSignalPagination(t *testing.T) {
	db := monitorReadsDB(t)
	s, tenant, inbox, decisionCase := fixture(t, db)
	ctx := serviceContext(tenant)
	monitorID := uuid.New()
	var caseID uuid.UUID
	var latest uuid.UUID
	const attached = 130
	for i := 0; i < attached; i++ {
		latest = uuid.New()
		in := monitorEvent(tenant, inbox.ID, monitorID, latest, "merchant-7", "opened", 1)
		in.Evidence = json.RawMessage(`{"summary":"merchant_id=merchant-7 count: observed 25, threshold >= 20","observed":25,"expected":null,"threshold":20}`)
		res, err := s.ReceiveMonitorSignal(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			caseID = *res.CaseID
		} else if *res.CaseID != caseID {
			t.Fatal("same monitor group routed to a second open case")
		}
	}
	// Resolve the newest signal: it is among the 100 most recently updated
	// attachments, so 99 of them are open.
	resolved := monitorEvent(tenant, inbox.ID, monitorID, latest, "merchant-7", "resolved", 2)
	resolved.Evidence = json.RawMessage(`{"summary":"merchant_id=merchant-7 count: observed 25, threshold >= 20","observed":25,"expected":null,"threshold":20}`)
	if _, err := s.ReceiveMonitorSignal(ctx, resolved); err != nil {
		t.Fatal(err)
	}

	// Queue: the monitor case carries a summary; the decision case does not.
	page, err := s.WorkspaceQueue(adminContext(t, db, tenant), tenant, casepkg.WorkspaceFilters{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, item := range page.Cases {
		switch item.ID {
		case caseID:
			found = true
			m := item.Monitor
			if m == nil {
				t.Fatal("monitor case without a monitor summary")
			}
			if m.SignalID != latest || m.State != "resolved" || m.LastEvent != "resolved" || m.MonitorID != monitorID ||
				m.GroupField != "merchant_id" || m.GroupKey != "merchant-7" || m.Observed == nil || *m.Observed != 25 || m.Threshold == nil ||
				*m.Threshold != 20 || m.Expected != nil || m.Summary == "" {
				t.Fatalf("summary = %+v", *m)
			}
			if m.Signals != casepkg.MonitorSummaryCountCap || !m.SignalsCapped || m.OpenSignals != casepkg.MonitorSummaryCountCap-1 {
				t.Fatalf("counts = %d/%d capped %v", m.Signals, m.OpenSignals, m.SignalsCapped)
			}
			if len(item.MonitorSignals) != 0 {
				t.Fatal("queue loaded the signal history")
			}
		case decisionCase.ID:
			if item.Monitor != nil {
				t.Fatal("decision case carries a monitor summary")
			}
		}
	}
	if !found {
		t.Fatal("monitor case missing from the queue")
	}
	raw, _ := json.Marshal(page)
	if !strings.Contains(string(raw), `"monitor":{`) || strings.Count(string(raw), `"monitor":{`) != 1 {
		t.Fatalf("queue JSON monitor objects: %s", raw)
	}

	// Overview for an inbox member.
	member := userContext(t, db, tenant, monitorMember)
	overview, err := s.WorkspaceOverview(member, tenant, caseID)
	if err != nil || overview.Monitor == nil || overview.Monitor.SignalID != latest {
		t.Fatalf("overview = %+v %v", overview.Monitor, err)
	}
	if decision, err := s.WorkspaceOverview(member, tenant, decisionCase.ID); err != nil || decision.Monitor != nil {
		t.Fatalf("decision overview = %+v %v", decision.Monitor, err)
	}

	// Pagination beyond 100 (GET /cases/{id} still returns at most 100).
	seen := map[string]bool{}
	var cursor *casepkg.Cursor
	pages := 0
	for {
		links, err := s.WorkspaceLinks(member, tenant, caseID, "monitor_signals", cursor, 50)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, item := range links.Items {
			var sig casepkg.MonitorSignal
			if err := json.Unmarshal(item, &sig); err != nil || sig.CaseID != caseID || sig.TenantID != tenant {
				t.Fatalf("item %s %v", item, err)
			}
			if seen[sig.SignalID.String()] {
				t.Fatal("signal listed twice")
			}
			seen[sig.SignalID.String()] = true
		}
		if links.NextCursor == "" {
			break
		}
		if cursor, err = casepkg.ParseCursor(links.NextCursor); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != attached || pages != 3 {
		t.Fatalf("paginated %d signals over %d pages", len(seen), pages)
	}
	full, err := s.GetCase(adminContext(t, db, tenant), tenant, caseID)
	if err != nil || len(full.MonitorSignals) != 100 {
		t.Fatalf("GET case monitor_signals = %d %v", len(full.MonitorSignals), err)
	}

	// Inbox access: a tenant user outside the inbox is refused.
	outsider := userContext(t, db, tenant, monitorNonMember)
	if _, err := s.WorkspaceLinks(outsider, tenant, caseID, "monitor_signals", nil, 50); !errors.Is(err, casepkg.ErrForbidden) {
		t.Fatalf("non-member links: %v", err)
	}
	if _, err := s.WorkspaceOverview(outsider, tenant, caseID); !errors.Is(err, casepkg.ErrForbidden) {
		t.Fatalf("non-member overview: %v", err)
	}

	// Tenant isolation: another tenant sees neither the case nor its signals.
	other := uuid.New()
	seedTenant(t, db, other)
	if _, err := s.WorkspaceLinks(adminContext(t, db, other), other, caseID, "monitor_signals", nil, 50); !errors.Is(err, casepkg.ErrNotFound) && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("foreign links: %v", err)
	}
	foreignQueue, err := s.WorkspaceQueue(adminContext(t, db, other), other, casepkg.WorkspaceFilters{}, 50)
	if err != nil || len(foreignQueue.Cases) != 0 {
		t.Fatalf("foreign queue = %d %v", len(foreignQueue.Cases), err)
	}
	if got, err := store.NewRepositories(db).Monitors.Summaries(context.Background(), other, []uuid.UUID{caseID}); err != nil || len(got) != 0 {
		t.Fatalf("foreign summaries = %v %v", got, err)
	}
}

// TestMonitorCaseReadQueryPlans pins the plans of the queue/overview summary
// and the monitor_signals page (documentation/monitor-query-plans.txt). Set
// CASE_MANAGER_PLAN_OUTPUT to a file path to write the measured plans.
func TestMonitorCaseReadQueryPlans(t *testing.T) {
	db := monitorReadsDB(t)
	s, tenant, inbox, _ := fixture(t, db)
	ctx := context.Background()
	// 40 monitor cases with 150 attached signals each (6,000 rows), plus
	// another tenant's rows, then ANALYZE.
	var ids []uuid.UUID
	for _, tn := range []uuid.UUID{tenant, uuid.New()} {
		box := inbox.ID
		if tn != tenant {
			seedTenant(t, db, tn)
			created, err := s.CreateInbox(adminContext(t, db, tn), service.CreateInboxInput{TenantID: tn, Name: "Other"})
			if err != nil {
				t.Fatal(err)
			}
			box = created.ID
		}
		for i := 0; i < 40; i++ {
			c, err := s.CreateCase(serviceContext(tn), service.CreateCaseInput{TenantID: tn, InboxID: box, Name: "Monitor", Type: casepkg.TypeMonitor}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tn == tenant {
				ids = append(ids, c.ID)
			}
			if _, err := db.Exec(ctx, `INSERT INTO case_manager.case_monitor_signals (tenant_id, case_id, signal_id, monitor_id, monitor_name, group_key,
				group_field, severity, state, last_sequence, last_event, summary, evidence, opened_at, created_at, updated_at)
				SELECT $1, $2, gen_random_uuid(), $3, 'h4_payouts', 'merchant-7', 'merchant_id', 'high',
				  CASE WHEN g % 10 = 0 THEN 'open' ELSE 'resolved' END, 1, 'opened', 's', '{"observed":25}',
				  now() - g * interval '1 minute', now() - g * interval '1 minute', now() - g * interval '30 seconds'
				FROM generate_series(1, 150) g`, tn, c.ID, uuid.New()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(ctx, `VACUUM ANALYZE case_manager.case_monitor_signals`); err != nil {
		t.Fatal(err)
	}
	explain := func(sql string, args ...any) string {
		rows, err := db.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF, SUMMARY OFF) "+sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(line + "\n")
		}
		return b.String()
	}
	summary := explain(store.MonitorSummariesSQL, tenant, ids, casepkg.MonitorSummaryCountCap+1)
	page := explain(store.MonitorSignalPageSQL, tenant, ids[0], "9999-01-01T00:00:00Z", uuid.Max, 51)
	for name, plan := range map[string]string{"summaries": summary, "page": page} {
		if strings.Contains(plan, "Seq Scan on case_monitor_signals") || strings.Contains(plan, "Sort") {
			t.Errorf("%s plan scans or sorts:\n%s", name, plan)
		}
	}
	if !strings.Contains(summary, "case_monitor_signals_case_updated_idx") {
		t.Errorf("summaries plan does not use case_monitor_signals_case_updated_idx:\n%s", summary)
	}
	if !strings.Contains(page, "case_monitor_signals_case_created_idx") {
		t.Errorf("page plan does not use case_monitor_signals_case_created_idx:\n%s", page)
	}
	if out := os.Getenv("CASE_MANAGER_PLAN_OUTPUT"); out != "" {
		if err := os.WriteFile(out, []byte("-- MonitorSummariesSQL (40 cases x 150 signals, page of 40 case ids)\n"+summary+
			"\n-- MonitorSignalPageSQL (first page of 50)\n"+page), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
