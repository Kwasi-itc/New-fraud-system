package service

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type settingsView struct {
	ModelCallsEnabled bool    `json:"model_calls_enabled"`
	Explicit          bool    `json:"explicit"`
	Reason            *string `json:"reason"`
	UpdatedBy         *string `json:"updated_by"`
	UpdatedByName     *string `json:"updated_by_name"`
	Version           int     `json:"version"`
	Deployment        *struct {
		Provider                string `json:"provider"`
		Model                   string `json:"model"`
		ScheduledReviewsEnabled bool   `json:"scheduled_reviews_enabled"`
	} `json:"deployment"`
}

type settingsEvent struct {
	ID                string  `json:"id"`
	ModelCallsEnabled bool    `json:"model_calls_enabled"`
	PreviousEnabled   *bool   `json:"previous_enabled"`
	Reason            *string `json:"reason"`
	ActorID           string  `json:"actor_id"`
	ActorName         *string `json:"actor_name"`
	Version           int     `json:"version"`
}

type settingsEventPage struct {
	Events     []settingsEvent `json:"events"`
	Pagination a.Pagination    `json:"pagination"`
}

func decodeSettings(t *testing.T, raw json.RawMessage, err error) settingsView {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var v settingsView
	if e := json.Unmarshal(raw, &v); e != nil {
		t.Fatalf("%s: %v", raw, e)
	}
	return v
}

func settingsEvents(t *testing.T, s AdaptationSettingsService, ctx context.Context, tenant string, values url.Values) settingsEventPage {
	t.Helper()
	raw, err := s.Events(ctx, tenant, values)
	if err != nil {
		t.Fatal(err)
	}
	var page settingsEventPage
	if err = json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return page
}

func optInMigration(t *testing.T, direction string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", "000056_adaptation_model_calls_opt_in."+direction+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAdaptationOptInMigrationBackfillAndRollback(t *testing.T) {
	db := assistTestDB(t)
	ctx := context.Background()
	decode := func(raw json.RawMessage, err error) settingsView { t.Helper(); return decodeSettings(t, raw, err) }
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Recreate the pre-000056 state, then seed tenants under the old semantics.
	exec(optInMigration(t, "down"))
	used, request, proposed, fresh, explicit := seedSetupTenant(t, db), seedSetupTenant(t, db), seedSetupTenant(t, db), seedSetupTenant(t, db), seedSetupTenant(t, db)
	exec(`INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status) VALUES($1,$2,now()-interval '1 hour',now(),'completed')`, used, uuid.NewString())
	exec(`INSERT INTO core.adaptation_run_requests(tenant_id,id,requested_by,idempotency_key) VALUES($1,$2,'someone',$3)`, request, uuid.NewString(), uuid.NewString())
	seedSetupProposal(t, db, proposed)
	exec(`INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status) VALUES($1,$2,now()-interval '1 hour',now(),'completed')`, explicit, uuid.NewString())
	exec(`INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,reason,updated_by,version) VALUES($1,false,'Pending DPA','admin-fixture',3)`, explicit)

	exec(optInMigration(t, "up"))
	type row struct {
		enabled   bool
		reason    *string
		updatedBy string
		version   int
	}
	settingsRow := func(tenant string) (row, bool) {
		var r row
		err := db.QueryRow(ctx, `SELECT model_calls_enabled,reason,updated_by,version FROM core.adaptation_tenant_settings WHERE tenant_id=$1`, tenant).Scan(&r.enabled, &r.reason, &r.updatedBy, &r.version)
		return r, err == nil
	}
	for _, tenant := range []string{used, request, proposed} {
		r, ok := settingsRow(tenant)
		if !ok || !r.enabled || r.updatedBy != "migration:000056" || r.version != 1 || r.reason == nil || !strings.Contains(*r.reason, "already used AI Assist") {
			t.Fatalf("backfilled row for tenant with history: %+v %v", r, ok)
		}
		var events int
		var previous *bool
		var actor string
		if err := db.QueryRow(ctx, `SELECT count(*) OVER (),previous_enabled,actor_id FROM core.adaptation_tenant_setting_events WHERE tenant_id=$1 AND model_calls_enabled AND version=1`, tenant).Scan(&events, &previous, &actor); err != nil || events != 1 || previous != nil || actor != "migration:000056" {
			t.Fatalf("backfill audit event: %d %v %s %v", events, previous, actor, err)
		}
	}
	if _, ok := settingsRow(fresh); ok {
		t.Fatal("tenant without history was given a settings row")
	}
	if r, ok := settingsRow(explicit); !ok || r.enabled || r.updatedBy != "admin-fixture" || r.version != 3 {
		t.Fatalf("explicit row changed: %+v", r)
	}
	var count int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM core.adaptation_tenant_setting_events WHERE tenant_id=ANY($1::uuid[])`, []string{fresh, explicit}).Scan(&count); err != nil || count != 0 {
		t.Fatalf("events for untouched tenants: %d %v", count, err)
	}
	// No row now means disabled, for the API and for the column default.
	tx := AdaptationSettingsService{Tx: store.NewTransactionManager(db)}
	if v := decode(tx.Get(setupCtx(fresh, "adaptation:read"), fresh)); v.ModelCallsEnabled || v.Explicit || v.Version != 0 {
		t.Fatalf("fresh tenant settings: %+v", v)
	}
	if v := decode(tx.Get(setupCtx(used, "adaptation:read"), used)); !v.ModelCallsEnabled || !v.Explicit || v.Version != 1 {
		t.Fatalf("backfilled tenant settings: %+v", v)
	}
	exec(`INSERT INTO core.adaptation_tenant_settings(tenant_id,updated_by) VALUES($1,'default-check')`, fresh)
	if r, _ := settingsRow(fresh); r.enabled {
		t.Fatal("column default still enables model calls")
	}
	exec(`DELETE FROM core.adaptation_tenant_settings WHERE tenant_id=$1`, fresh)

	// Down with only migration events restores the old state exactly.
	exec(optInMigration(t, "down"))
	for _, tenant := range []string{used, request, proposed} {
		if _, ok := settingsRow(tenant); ok {
			t.Fatal("rollback kept a backfilled row")
		}
	}
	if r, ok := settingsRow(explicit); !ok || r.enabled || r.version != 3 {
		t.Fatalf("rollback changed an explicit row: %+v", r)
	}
	var tables int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname='core' AND tablename IN ('adaptation_tenant_setting_events','adaptation_deployment_info')`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("rollback left opt-in tables: %d %v", tables, err)
	}
	var columnDefault string
	if err := db.QueryRow(ctx, `SELECT column_default FROM information_schema.columns WHERE table_schema='core' AND table_name='adaptation_tenant_settings' AND column_name='model_calls_enabled'`).Scan(&columnDefault); err != nil || columnDefault != "true" {
		t.Fatalf("rollback default: %q %v", columnDefault, err)
	}

	// Down refuses once a person has made an opt-in decision.
	exec(optInMigration(t, "up"))
	on, zero := true, 0
	if _, err := tx.Put(setupCtx(fresh, "adaptation:read", SettingsChangeCapability), fresh, SettingsCommand{ModelCallsEnabled: &on, ExpectedVersion: &zero}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, optInMigration(t, "down")); err == nil || !strings.Contains(err.Error(), "Preserve AI Assist opt-in audit records") {
		t.Fatalf("rollback with human audit events: %v", err)
	}
	if _, ok := settingsRow(fresh); !ok {
		t.Fatal("refused rollback changed data")
	}
}

func optInPrincipal(t *testing.T, db *pgxpool.Pool, tenant, name string, caps ...string) context.Context {
	t.Helper()
	ctx := setupCtx(tenant, caps...)
	p, _ := auth.FromContext(ctx)
	if _, err := db.Exec(context.Background(), `INSERT INTO identity.users(id,display_name) VALUES($1,$2)`, p.Subject, name); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), `INSERT INTO identity.memberships(tenant_id,user_id) VALUES($1,$2)`, tenant, p.Subject); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestAdaptationOptInSettingsAuditConflictsAndIsolation(t *testing.T) {
	db := assistTestDB(t)
	decode := func(raw json.RawMessage, err error) settingsView { t.Helper(); return decodeSettings(t, raw, err) }
	settings := AdaptationSettingsService{Tx: store.NewTransactionManager(db)}
	runs := AdaptationRunService{Tx: store.NewTransactionManager(db)}
	tenant, other := seedSetupTenant(t, db), seedSetupTenant(t, db)
	admin := optInPrincipal(t, db, tenant, "Tenant admin", "adaptation:read", "adaptation:run", SettingsChangeCapability)
	adminPrincipal, _ := auth.FromContext(admin)
	reader := setupCtx(tenant, "adaptation:read", "adaptation:run", "adaptation:approve")

	// No row: disabled, version 0, no deployment report, and every
	// model-calling entry point refuses with the opt-in explanation.
	v := decode(settings.Get(reader, tenant))
	if v.ModelCallsEnabled || v.Explicit || v.Version != 0 || v.Deployment != nil || v.UpdatedBy != nil {
		t.Fatalf("default settings: %+v", v)
	}
	for _, cmd := range []a.RunRequestCommand{{}, {Mode: a.ModeSetup, Description: "payouts"}} {
		_, err := runs.Request(reader, tenant, uuid.NewString(), cmd)
		var e *a.Error
		if adaptationErrorCode(err) != "model_calls_disabled" || !asAdaptationError(err, &e) || e.Status != 409 || e.Message != ModelCallsDisabledMessage {
			t.Fatalf("%s request without a settings row: %v", cmd.Mode, err)
		}
	}
	var queued int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM core.adaptation_run_requests WHERE tenant_id=$1`, tenant).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("refused requests queued work: %d %v", queued, err)
	}

	// Only the administrator capability may change it.
	on, off, zero, one, five := true, false, 0, 1, 5
	if _, err := settings.Put(reader, tenant, SettingsCommand{ModelCallsEnabled: &on, ExpectedVersion: &zero}); err == nil {
		t.Fatal("adaptation:approve enabled model calls")
	}
	if _, err := settings.Put(setupCtx(other, "adaptation:read", SettingsChangeCapability), tenant, SettingsCommand{ModelCallsEnabled: &on, ExpectedVersion: &zero}); err == nil {
		t.Fatal("foreign tenant administrator enabled model calls")
	}

	// Enabling writes the row and an audit event naming the trusted actor.
	v = decode(settings.Put(admin, tenant, SettingsCommand{ModelCallsEnabled: &on, Reason: "  DPA signed  ", ExpectedVersion: &zero}))
	if !v.ModelCallsEnabled || !v.Explicit || v.Version != 1 || v.UpdatedBy == nil || *v.UpdatedBy != adminPrincipal.Subject || v.UpdatedByName == nil || *v.UpdatedByName != "Tenant admin" {
		t.Fatalf("enabled settings: %+v", v)
	}
	page := settingsEvents(t, settings, reader, tenant, url.Values{})
	if len(page.Events) != 1 || page.Pagination.HasMore {
		t.Fatalf("events after enable: %+v", page)
	}
	if e := page.Events[0]; !e.ModelCallsEnabled || e.PreviousEnabled != nil || e.ActorID != adminPrincipal.Subject || e.ActorName == nil || *e.ActorName != "Tenant admin" || e.Version != 1 || e.Reason == nil || *e.Reason != "DPA signed" {
		t.Fatalf("enable event: %+v", e)
	}
	if _, err := runs.Request(reader, tenant, uuid.NewString(), a.RunRequestCommand{}); err != nil {
		t.Fatalf("request after opt-in: %v", err)
	}

	// Version conflicts write nothing.
	for _, expected := range []*int{&zero, &five} {
		if _, err := settings.Put(admin, tenant, SettingsCommand{ModelCallsEnabled: &off, ExpectedVersion: expected}); adaptationErrorCode(err) != "review_conflict" {
			t.Fatalf("stale expected_version %d: %v", *expected, err)
		}
	}
	v = decode(settings.Put(admin, tenant, SettingsCommand{ModelCallsEnabled: &off, Reason: "Paused", ExpectedVersion: &one}))
	if v.ModelCallsEnabled || v.Version != 2 {
		t.Fatalf("disabled settings: %+v", v)
	}
	page = settingsEvents(t, settings, reader, tenant, url.Values{"limit": {"1"}})
	if len(page.Events) != 1 || !page.Pagination.HasMore || page.Events[0].ModelCallsEnabled || page.Events[0].PreviousEnabled == nil || !*page.Events[0].PreviousEnabled || page.Events[0].Version != 2 {
		t.Fatalf("newest event page: %+v", page)
	}
	next := settingsEvents(t, settings, reader, tenant, url.Values{"limit": {"1"}, "cursor": {page.Pagination.NextCursor}})
	if len(next.Events) != 1 || next.Pagination.HasMore || next.Events[0].Version != 1 {
		t.Fatalf("second event page: %+v", next)
	}
	if _, err := runs.Request(reader, tenant, uuid.NewString(), a.RunRequestCommand{Mode: a.ModeSetup}); adaptationErrorCode(err) != "model_calls_disabled" {
		t.Fatalf("request after disable: %v", err)
	}

	// Concurrent first writes for one tenant: exactly one wins.
	otherAdmin := setupCtx(other, "adaptation:read", SettingsChangeCapability)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, conflicts := 0, 0
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := settings.Put(otherAdmin, other, SettingsCommand{ModelCallsEnabled: &on, ExpectedVersion: &zero})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else if adaptationErrorCode(err) == "review_conflict" {
				conflicts++
			} else {
				t.Errorf("concurrent opt-in: %v", err)
			}
		}()
	}
	wg.Wait()
	if won != 1 || conflicts != 5 {
		t.Fatalf("concurrent opt-in won=%d conflicts=%d", won, conflicts)
	}

	// Tenant isolation of settings and events, including cursors.
	otherReader := setupCtx(other, "adaptation:read")
	if events := settingsEvents(t, settings, otherReader, other, url.Values{}); len(events.Events) != 1 || events.Events[0].ActorName != nil {
		t.Fatalf("other tenant events: %+v", events)
	}
	if v = decode(settings.Get(otherReader, other)); !v.ModelCallsEnabled || v.Version != 1 {
		t.Fatalf("other tenant settings: %+v", v)
	}
	if _, err := settings.Get(otherReader, tenant); err == nil {
		t.Fatal("foreign tenant read settings")
	}
	if _, err := settings.Events(otherReader, tenant, url.Values{}); err == nil {
		t.Fatal("foreign tenant read setting events")
	}
	if _, err := settings.Events(otherReader, other, url.Values{"limit": {"1"}, "cursor": {page.Pagination.NextCursor}}); adaptationErrorCode(err) != "invalid_request" {
		t.Fatalf("cross-tenant cursor: %v", err)
	}

	// The deployment block reports what the worker last wrote.
	if _, err := db.Exec(context.Background(), `INSERT INTO core.adaptation_deployment_info(provider,model,scheduled_reviews_enabled) VALUES('openrouter','vendor/model-x',false)`); err != nil {
		t.Fatal(err)
	}
	if v = decode(settings.Get(reader, tenant)); v.Deployment == nil || v.Deployment.Provider != "openrouter" || v.Deployment.Model != "vendor/model-x" || v.Deployment.ScheduledReviewsEnabled {
		t.Fatalf("deployment block: %+v", v.Deployment)
	}
	if _, err := db.Exec(context.Background(), `INSERT INTO core.adaptation_deployment_info(id,provider,scheduled_reviews_enabled) VALUES(2,'replay',true)`); err == nil {
		t.Fatal("second deployment row accepted")
	}
	if _, err := db.Exec(context.Background(), `UPDATE core.adaptation_tenant_setting_events SET reason='edited' WHERE tenant_id=$1`, tenant); err == nil {
		t.Fatal("audit event edited")
	}
}

// TestAdaptationOptInEventsUseKeysetIndex checks the plan, not just results:
// with enough rows the page query walks the tenant index without sorting.
func TestAdaptationOptInEventsUseKeysetIndex(t *testing.T) {
	db := assistTestDB(t)
	ctx := context.Background()
	tenants := []string{seedSetupTenant(t, db), seedSetupTenant(t, db), seedSetupTenant(t, db)}
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_tenant_setting_events(tenant_id,model_calls_enabled,actor_id,version,occurred_at)
 SELECT t, g%2=0, 'fixture', g, now()-make_interval(secs=>g) FROM unnest($1::uuid[]) t, generate_series(1,4000) g`, tenants); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `ANALYZE core.adaptation_tenant_setting_events`); err != nil {
		t.Fatal(err)
	}
	for _, cursor := range []any{nil, time.Now().Add(-time.Hour)} {
		rows, err := db.Query(ctx, `EXPLAIN SELECT e.id FROM core.adaptation_tenant_setting_events e
 WHERE e.tenant_id=$1 AND ($2::timestamptz IS NULL OR (e.occurred_at,e.id) < ($2::timestamptz,$3::uuid))
 ORDER BY e.occurred_at DESC,e.id DESC LIMIT 21`, tenants[0], cursor, uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err = rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		t.Logf("events page plan (cursor %v):\n%s", cursor != nil, text)
		if !strings.Contains(text, "adaptation_tenant_setting_events_page_idx") || strings.Contains(text, "Sort") {
			t.Fatalf("events page plan:\n%s", text)
		}
	}
}

func asAdaptationError(err error, target **a.Error) bool {
	e, ok := err.(*a.Error)
	if ok {
		*target = e
	}
	return ok
}
