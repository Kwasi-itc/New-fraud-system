package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratepostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// All tests in this file require DECISION_ENGINE_TEST_DATABASE_URL and run
// only inside a freshly created disposable database (see
// executionIntegrationDatabaseURL); they never touch an application database.

func riskIntegrationPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	databaseURL := executionIntegrationDatabaseURL(t)
	ctx := context.Background()
	pool := executionIntegrationPool(t, ctx, databaseURL)
	t.Cleanup(pool.Close)
	var name string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil || !strings.HasPrefix(name, "decision_test_") {
		t.Fatalf("refusing test setup outside a disposable database: %q %v", name, err)
	}
	runExecutionMetadataMigrations(t, databaseURL)
	return pool, databaseURL
}

func newIntegrationSignal(tenant, subjectType, subject, name string, weight int, createdAt time.Time, ttl time.Duration) platform.RiskSignal {
	return platform.RiskSignal{
		ID: uuid.NewString(), TenantID: tenant, SubjectType: subjectType, SubjectValue: subject, SignalName: name,
		Weight: weight, SourceDecisionID: uuid.NewString(), SourceWorkflowActionID: uuid.NewString(),
		CreatedAt: createdAt, ExpiresAt: createdAt.Add(ttl),
	}
}

func TestIntegrationHasActiveRiskSignal(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	repo := storepostgres.NewRiskSignalRepository(pool)
	tenant, other := uuid.NewString(), uuid.NewString()
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	subject := "test-api-key"
	if n, err := repo.CreateMany(ctx, []platform.RiskSignal{
		newIntegrationSignal(tenant, "api_key", subject, "present", 10, at.Add(-time.Hour), 2*time.Hour),
		newIntegrationSignal(tenant, "api_key", subject, "present", -10, at.Add(-time.Hour), 2*time.Hour),
		newIntegrationSignal(tenant, "api_key", subject, "boundary", 10, at.Add(-time.Hour), time.Hour),
		newIntegrationSignal(tenant, "api_key", subject, "expired", 10, at.Add(-2*time.Hour), time.Hour),
		newIntegrationSignal(tenant, "ip", subject, "other-type", 10, at.Add(-time.Hour), 2*time.Hour),
		newIntegrationSignal(tenant, "api_key", "other-key", "other-subject", 10, at.Add(-time.Hour), 2*time.Hour),
	}); err != nil || n != 6 {
		t.Fatalf("CreateMany primary tenant = %d, %v", n, err)
	}
	if n, err := repo.CreateMany(ctx, []platform.RiskSignal{
		newIntegrationSignal(other, "api_key", subject, "other-tenant", 10, at.Add(-time.Hour), 2*time.Hour),
	}); err != nil || n != 1 {
		t.Fatalf("CreateMany other tenant = %d, %v", n, err)
	}
	for _, tc := range []struct {
		signal string
		asOf   time.Time
		want   bool
	}{
		{"present", at, true},
		{"boundary", at.Add(-time.Microsecond), true},
		{"boundary", at, false},
		{"expired", at, false},
		{"missing", at, false},
		{"other-tenant", at, false},
		{"other-type", at, false},
		{"other-subject", at, false},
	} {
		t.Run(tc.signal+"/"+tc.asOf.Format(time.RFC3339Nano), func(t *testing.T) {
			has, err := repo.HasActiveSignal(ctx, tenant, "api_key", subject, tc.signal, tc.asOf)
			if err != nil || has != tc.want {
				t.Fatalf("HasActiveSignal = %v, %v; want %v", has, err, tc.want)
			}
		})
	}
}

func TestIntegrationHasActiveRiskSignalDoesNotApplyScoreGroupLimit(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	repo := storepostgres.NewRiskSignalRepository(pool)
	tenant := uuid.NewString()
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	const subject = "hot-api-key"
	items := make([]platform.RiskSignal, platform.MaxActiveRiskSignalNames+1)
	for i := range items {
		items[i] = newIntegrationSignal(tenant, "api_key", subject, fmt.Sprintf("signal-%d", i), 1, at, time.Hour)
	}
	if n, err := repo.CreateMany(ctx, items); err != nil || n != len(items) {
		t.Fatalf("CreateMany = %d, %v", n, err)
	}
	if _, err := repo.ActiveSummary(ctx, tenant, "api_key", subject, at); err == nil || !strings.Contains(err.Error(), "distinct active risk signal names") {
		t.Fatalf("score summary must still fail on overflow: %v", err)
	}
	if found, err := repo.HasActiveSignal(ctx, tenant, "api_key", subject, items[len(items)-1].SignalName, at); err != nil || !found {
		t.Fatalf("presence must not depend on the group limit: %v, %v", found, err)
	}
}

type riskPresencePlanProbe struct {
	*pgxpool.Pool
	stmt string
	args []any
}

func (p *riskPresencePlanProbe) QueryRow(ctx context.Context, stmt string, args ...any) pgx.Row {
	p.stmt, p.args = stmt, args
	return p.Pool.QueryRow(ctx, stmt, args...)
}

func TestIntegrationHasActiveRiskSignalQueryPlan(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	// The hot key has 30k active and 5k expired rows; background rows keep
	// the table larger than this one tenant/key. Probe the real repository SQL.
	if _, err := pool.Exec(ctx, `
INSERT INTO core.risk_signals (tenant_id,id,subject_type,subject_value,signal_name,weight,source_decision_id,source_workflow_action_id,created_at,expires_at)
SELECT CASE WHEN g <= 35004 THEN $1::uuid ELSE gen_random_uuid() END, gen_random_uuid(), 'api_key',
       CASE WHEN g <= 35000 THEN 'hot' WHEN g <= 35004 THEN 'sparse' ELSE 'key-' || g % 5000 END,
       CASE WHEN g <= 5000 THEN 'expired_only' WHEN g = 10000 THEN 'rare' WHEN g % 3 = 0 THEN 'present' ELSE 'other' END,
       1, gen_random_uuid(), gen_random_uuid(), $2::timestamptz - interval '2 days',
       CASE WHEN g <= 5000 THEN $2::timestamptz - interval '1 hour' ELSE $2::timestamptz + (1 + g % 60) * interval '1 minute' END
FROM generate_series(1, 235000) g`, tenant, at); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE core.risk_signals`); err != nil {
		t.Fatal(err)
	}
	probe := &riskPresencePlanProbe{Pool: pool}
	repo := storepostgres.NewRiskSignalRepository(probe)
	for _, tc := range []struct {
		subject, signal string
		want            bool
	}{
		{"hot", "present", true},
		{"hot", "rare", true},
		{"hot", "missing", false},
		{"hot", "expired_only", false},
		{"sparse", "present", true},
		{"sparse", "missing", false},
	} {
		t.Run(tc.subject+"/"+tc.signal, func(t *testing.T) {
			found, err := repo.HasActiveSignal(ctx, tenant, "api_key", tc.subject, tc.signal, at)
			if err != nil || found != tc.want {
				t.Fatalf("HasActiveSignal = %v, %v; want %v", found, err, tc.want)
			}
			if !strings.HasPrefix(probe.stmt, "SELECT EXISTS (") {
				t.Fatalf("presence read is not an EXISTS query: %s", probe.stmt)
			}
			rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+probe.stmt, probe.args...)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(plan, "\n")
			t.Logf("%s", text)
			if tc.subject == "hot" && tc.signal != "present" {
				if !strings.Contains(text, "risk_signals_presence_idx") || !strings.Contains(text, "(signal_name = ") || strings.Contains(text, "Rows Removed by Filter:") {
					t.Fatal("expected a keyed presence lookup for rare, absent and expired hot-key signals")
				}
			} else if !strings.Contains(text, "risk_signals_presence_idx") && !strings.Contains(text, "risk_signals_subject_expiry_idx") {
				t.Fatal("expected an indexed presence lookup")
			}
		})
	}
}

func TestIntegrationRiskSignalRepositoryExpiryIsolationReplayRollbackAndConcurrency(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	repo := storepostgres.NewRiskSignalRepository(pool)
	tenant, other := uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	first := newIntegrationSignal(tenant, "ip", "203.0.113.7", "declined", 20, base, time.Hour)
	second := newIntegrationSignal(tenant, "ip", "203.0.113.7", "reconnaissance", 15, base, 2*time.Hour)
	otherTenant := newIntegrationSignal(other, "ip", "203.0.113.7", "declined", 500, base, time.Hour)
	if n, err := repo.CreateMany(ctx, []platform.RiskSignal{first, second}); err != nil || n != 2 {
		t.Fatalf("CreateMany = %d, %v", n, err)
	}
	if _, err := repo.CreateMany(ctx, []platform.RiskSignal{otherTenant}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateMany(ctx, []platform.RiskSignal{first, otherTenant}); err == nil {
		t.Fatal("mixed-tenant batch accepted")
	}

	t.Run("expiry boundary", func(t *testing.T) {
		cases := []struct {
			at    time.Time
			total int64
		}{
			{base, 35},
			{first.ExpiresAt.Add(-time.Microsecond), 35},
			{first.ExpiresAt, 15}, // expires_at = asOf is expired
			{second.ExpiresAt, 0},
		}
		for _, tc := range cases {
			summary, err := repo.ActiveSummary(ctx, tenant, "ip", "203.0.113.7", tc.at)
			if err != nil || summary.TotalWeight() != tc.total {
				t.Fatalf("at %s total = %d (%v), want %d", tc.at, summary.TotalWeight(), err, tc.total)
			}
		}
	})

	t.Run("tenant isolation", func(t *testing.T) {
		summary, err := repo.ActiveSummary(ctx, tenant, "ip", "203.0.113.7", base)
		if err != nil || summary.TotalWeight() != 35 || summary.Has("missing") {
			t.Fatalf("tenant summary = %#v, %v", summary, err)
		}
		summary, err = repo.ActiveSummary(ctx, other, "ip", "203.0.113.7", base)
		if err != nil || summary.TotalWeight() != 500 || summary.Has("reconnaissance") {
			t.Fatalf("other tenant summary = %#v, %v", summary, err)
		}
		summary, err = repo.ActiveSummary(ctx, uuid.NewString(), "ip", "203.0.113.7", base)
		if err != nil || len(summary.Signals) != 0 {
			t.Fatalf("unrelated tenant summary = %#v, %v", summary, err)
		}
		summary, err = repo.ActiveSummary(ctx, tenant, "api_key", "203.0.113.7", base)
		if err != nil || len(summary.Signals) != 0 {
			t.Fatalf("different subject type summary = %#v, %v", summary, err)
		}
	})

	t.Run("idempotent replay", func(t *testing.T) {
		replay := first
		replay.ID = uuid.NewString() // a retried persist generates new row ids
		replay.Weight = 999
		n, err := repo.CreateMany(ctx, []platform.RiskSignal{replay, second})
		if err != nil || n != 0 {
			t.Fatalf("replay inserted %d rows, %v", n, err)
		}
		summary, _ := repo.ActiveSummary(ctx, tenant, "ip", "203.0.113.7", base)
		if summary.TotalWeight() != 35 {
			t.Fatalf("replay changed the score to %d", summary.TotalWeight())
		}
	})

	t.Run("rollback", func(t *testing.T) {
		injected := errors.New("later decision write failed")
		txManager := storepostgres.NewTransactionManager(pool)
		subject := "rollback-subject"
		err := txManager.Run(ctx, func(store ports.MutationStore) error {
			if _, err := store.RiskSignals().CreateMany(ctx, []platform.RiskSignal{newIntegrationSignal(tenant, "api_key", subject, "declined", 10, base, time.Hour)}); err != nil {
				return err
			}
			return injected
		})
		if !errors.Is(err, injected) {
			t.Fatalf("Run error = %v", err)
		}
		summary, err := repo.ActiveSummary(ctx, tenant, "api_key", subject, base)
		if err != nil || len(summary.Signals) != 0 {
			t.Fatalf("signal survived rollback: %#v %v", summary, err)
		}
	})

	t.Run("concurrent writes for one subject", func(t *testing.T) {
		const writers = 16
		txManager := storepostgres.NewTransactionManager(pool)
		var wg sync.WaitGroup
		errs := make(chan error, writers)
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- txManager.Run(ctx, func(store ports.MutationStore) error {
					_, err := store.RiskSignals().CreateMany(ctx, []platform.RiskSignal{
						newIntegrationSignal(tenant, "merchant", "m-1", "declined", 3, base, time.Hour),
						newIntegrationSignal(tenant, "merchant", "m-1", "velocity", 2, base, time.Hour),
					})
					return err
				})
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent writer failed: %v", err)
			}
		}
		summary, err := repo.ActiveSummary(ctx, tenant, "merchant", "m-1", base)
		if err != nil || summary.TotalWeight() != writers*5 || summary.Count() != writers*2 {
			t.Fatalf("concurrent summary = %#v, %v", summary, err)
		}
	})

	t.Run("database constraints", func(t *testing.T) {
		bad := newIntegrationSignal(tenant, "ip", "203.0.113.8", "declined", 1, base, time.Hour)
		if _, err := pool.Exec(ctx, `INSERT INTO core.risk_signals (tenant_id,id,subject_type,subject_value,signal_name,weight,source_decision_id,source_workflow_action_id,created_at,expires_at) VALUES ($1,$2,'IP',$3,$4,$5,$6,$7,$8,$9)`,
			bad.TenantID, bad.ID, bad.SubjectValue, bad.SignalName, bad.Weight, bad.SourceDecisionID, bad.SourceWorkflowActionID, bad.CreatedAt, bad.ExpiresAt); err == nil {
			t.Fatal("database accepted an invalid subject type")
		}
		if _, err := pool.Exec(ctx, `INSERT INTO core.risk_signals (tenant_id,id,subject_type,subject_value,signal_name,weight,source_decision_id,source_workflow_action_id,created_at,expires_at) VALUES ($1,$2,'ip',$3,$4,0,$5,$6,$7,$8)`,
			bad.TenantID, bad.ID, bad.SubjectValue, bad.SignalName, bad.SourceDecisionID, bad.SourceWorkflowActionID, bad.CreatedAt, bad.ExpiresAt); err == nil {
			t.Fatal("database accepted a zero weight")
		}
	})

	t.Run("bounded prune", func(t *testing.T) {
		pruner := storepostgres.NewRiskStatePruneRepository(pool)
		expired := make([]platform.RiskSignal, 0, 5)
		for i := 0; i < 5; i++ {
			expired = append(expired, newIntegrationSignal(tenant, "api_key", fmt.Sprintf("expired-%d", i), "declined", 1, base.Add(-48*time.Hour), time.Hour))
		}
		if _, err := repo.CreateMany(ctx, expired); err != nil {
			t.Fatal(err)
		}
		cutoff := base.Add(-time.Hour)
		deleted, err := pruner.PruneExpiredRiskSignals(ctx, cutoff, 3)
		if err != nil || deleted != 3 {
			t.Fatalf("first batch = %d, %v", deleted, err)
		}
		deleted, err = pruner.PruneExpiredRiskSignals(ctx, cutoff, 3)
		if err != nil || deleted != 2 {
			t.Fatalf("second batch = %d, %v", deleted, err)
		}
		summary, err := repo.ActiveSummary(ctx, tenant, "ip", "203.0.113.7", base)
		if err != nil || summary.TotalWeight() != 35 {
			t.Fatalf("prune removed unexpired signals: %#v %v", summary, err)
		}
	})
}

func TestIntegrationCustomListEntryExpiry(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	repo := storepostgres.NewCustomListRepository(pool)
	tenant, other := uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	expiry := base.Add(time.Hour)
	listID := uuid.NewString()
	if _, err := repo.CreateList(ctx, platform.CustomList{ID: listID, TenantID: tenant, Name: "blocked_keys", Kind: "generic_text", CreatedAt: base, UpdatedAt: base}); err != nil {
		t.Fatal(err)
	}
	created, err := repo.Create(ctx, platform.CustomListEntry{ID: uuid.NewString(), TenantID: tenant, ListID: &listID, ListName: "blocked_keys", Value: "key-1", CreatedAt: base, ExpiresAt: &expiry})
	if err != nil || created.ExpiresAt == nil || !created.ExpiresAt.Equal(expiry) {
		t.Fatalf("created = %#v, %v", created, err)
	}
	if _, err := repo.Create(ctx, platform.CustomListEntry{ID: uuid.NewString(), TenantID: tenant, ListID: &listID, ListName: "blocked_keys", Value: "key-permanent", CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tenant, value string
		at            time.Time
		want          bool
	}{
		{tenant, "key-1", base, true},
		{tenant, "key-1", expiry.Add(-time.Microsecond), true},
		{tenant, "key-1", expiry, false},
		{tenant, "key-permanent", expiry.Add(1000 * time.Hour), true},
		{other, "key-1", base, false},
	} {
		got, err := repo.Contains(ctx, tc.tenant, "blocked_keys", tc.value, tc.at)
		if err != nil || got != tc.want {
			t.Fatalf("Contains(%s,%s,%s) = %v, %v; want %v", tc.tenant, tc.value, tc.at, got, err, tc.want)
		}
	}
	entries, err := repo.ListEntriesByListID(ctx, tenant, listID)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries = %#v, %v", entries, err)
	}
	// PUT semantics: clearing the expiry makes the entry permanent.
	created.ExpiresAt = nil
	created.Value = "key-1"
	updated, err := repo.UpdateEntry(ctx, created)
	if err != nil || updated.ExpiresAt != nil {
		t.Fatalf("update = %#v, %v", updated, err)
	}
	if got, _ := repo.Contains(ctx, tenant, "blocked_keys", "key-1", expiry.Add(time.Hour)); !got {
		t.Fatal("entry still expired after clearing expiry")
	}
	past := base.Add(-time.Hour)
	if _, err := repo.Create(ctx, platform.CustomListEntry{ID: uuid.NewString(), TenantID: tenant, ListID: &listID, ListName: "blocked_keys", Value: "key-old", CreatedAt: base.Add(-2 * time.Hour), ExpiresAt: &past}); err != nil {
		t.Fatal(err)
	}
	deleted, err := storepostgres.NewRiskStatePruneRepository(pool).PruneExpiredCustomListEntries(ctx, base, 100)
	if err != nil || deleted != 1 {
		t.Fatalf("prune deleted %d, %v; want only the expired entry", deleted, err)
	}
	entries, _ = repo.ListEntriesByListID(ctx, tenant, listID)
	if len(entries) != 2 {
		t.Fatalf("entries after prune = %#v", entries)
	}
}

// TestIntegrationRiskStateMigrationRollback applies 000034/000035 down and up
// again on a populated disposable database.
func TestIntegrationRiskStateMigrationRollback(t *testing.T) {
	pool, databaseURL := riskIntegrationPool(t)
	ctx := context.Background()
	_, fileName, _, _ := runtime.Caller(0)
	migrationsPath := "file://" + filepath.ToSlash(filepath.Join(filepath.Dir(fileName), "..", "migrations", "metadata"))
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	driver, err := migratepostgres.WithInstance(db, &migratepostgres.Config{MigrationsTable: "schema_migrations_decision_engine"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithDatabaseInstance(migrationsPath, "postgres", driver)
	if err != nil {
		t.Fatal(err)
	}
	version, _, err := m.Version()
	if err != nil || version < 35 {
		t.Fatalf("version = %d, %v", version, err)
	}
	if _, err := storepostgres.NewRiskSignalRepository(pool).CreateMany(ctx, []platform.RiskSignal{newIntegrationSignal(uuid.NewString(), "ip", "203.0.113.1", "declined", 1, time.Now().UTC(), time.Hour)}); err != nil {
		t.Fatal(err)
	}
	steps := int(version) - 33
	if err := m.Steps(-steps); err != nil {
		t.Fatalf("down to 000033: %v", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('core.risk_signals') IS NOT NULL OR EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema='core' AND table_name='custom_list_entries' AND column_name='expires_at')`).Scan(&exists); err != nil || exists {
		t.Fatalf("down migration left risk state objects: %v %v", exists, err)
	}
	if err := m.Up(); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	var indexes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname='core' AND indexname IN ('risk_signals_subject_expiry_idx','risk_signals_expiry_idx','risk_signals_source_uidx','custom_list_entries_expiry_idx')`).Scan(&indexes); err != nil || indexes != 4 {
		t.Fatalf("indexes after re-apply = %d, %v", indexes, err)
	}
}

// TestIntegrationRiskSignalSummaryQueryPlan seeds a representative volume and
// records the plan of the decision-time read. It asserts index use; it is not
// a latency budget measurement.
func TestIntegrationRiskSignalSummaryQueryPlan(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	if _, err := pool.Exec(ctx, `
INSERT INTO core.risk_signals (tenant_id,id,subject_type,subject_value,signal_name,weight,source_decision_id,source_workflow_action_id,created_at,expires_at)
SELECT CASE WHEN g % 10 = 0 THEN $1::uuid ELSE gen_random_uuid() END, gen_random_uuid(), 'ip',
       '10.' || (g % 250) || '.' || ((g / 250) % 250) || '.1', 'signal_' || (g % 5), 1 + (g % 50),
       gen_random_uuid(), gen_random_uuid(), now() - interval '25 hours',
       now() + ((g % 48) - 24) * interval '1 hour'
FROM generate_series(1, 200000) AS g`, tenant); err != nil {
		t.Fatal(err)
	}
	// One heavily signalled subject: 500 active plus 500 expired rows.
	if _, err := pool.Exec(ctx, `
INSERT INTO core.risk_signals (tenant_id,id,subject_type,subject_value,signal_name,weight,source_decision_id,source_workflow_action_id,created_at,expires_at)
SELECT $1::uuid, gen_random_uuid(), 'ip', '10.10.0.1', 'signal_' || (g % 5), 1,
       gen_random_uuid(), gen_random_uuid(), now() - interval '25 hours',
       CASE WHEN g % 2 = 0 THEN now() + interval '1 hour' ELSE now() - interval '1 hour' END
FROM generate_series(1, 1000) AS g`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE core.risk_signals`); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS)
SELECT signal_name, sum(weight)::bigint, count(*)::bigint
FROM core.risk_signals
WHERE tenant_id = $1 AND subject_type = 'ip' AND subject_value = '10.10.0.1' AND expires_at > now()
GROUP BY signal_name ORDER BY signal_name LIMIT 257`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	text := strings.Join(plan, "\n")
	t.Logf("risk_signal_score plan (201k rows; probed subject has 500 active and 500 expired rows):\n%s", text)
	if !strings.Contains(text, "rows=5 loops=1") {
		t.Fatalf("expected five active signal groups for the hot subject")
	}
	if !strings.Contains(text, "risk_signals_subject_expiry_idx") {
		t.Fatalf("decision-time read does not use risk_signals_subject_expiry_idx")
	}
}
