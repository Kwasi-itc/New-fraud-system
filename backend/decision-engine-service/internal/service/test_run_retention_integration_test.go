package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

type retentionScenario struct{ tenant, scenario, live, draft, rule string }

func seedRetentionScenario(t *testing.T, pool *pgxpool.Pool) retentionScenario {
	t.Helper()
	s := retentionScenario{tenant: uuid.NewString(), scenario: uuid.NewString(), live: uuid.NewString(), draft: uuid.NewString(), rule: uuid.NewString()}
	execOrFatal(t, pool, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'retention', 'transactions', now(), now())`, s.scenario, s.tenant)
	for i, id := range []string{s.live, s.draft} {
		execOrFatal(t, pool, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, trigger_formula, evaluation_semantics, created_at)
			VALUES ($1, $2, $3, $4, 'committed', '{"constant":true}', 'v3', now())`, id, s.scenario, s.tenant, i+1)
	}
	execOrFatal(t, pool, `UPDATE core.scenarios SET live_iteration_id = $1 WHERE id = $2`, s.live, s.scenario)
	execOrFatal(t, pool, `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
		VALUES ($1, $2, $3, 1, 'r', '{"constant":true}', 1, 's-r', now(), now())`, s.rule, s.draft, s.tenant)
	return s
}

// seedRun stores a test run with phantom decisions (two rule executions and
// one comparison each, one execution with an evaluation tree) and
// comparisons without a phantom decision.
func seedRun(t *testing.T, pool *pgxpool.Pool, s retentionScenario, status string, updatedAt, expiresAt time.Time, phantoms, bare int) string {
	t.Helper()
	id := uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.test_runs (id, tenant_id, scenario_id, live_iteration_id, phantom_iteration_id, status, created_at, expires_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $7)`, id, s.tenant, s.scenario, s.live, s.draft, status, updatedAt, expiresAt)
	execOrFatal(t, pool, `WITH pd AS (
			INSERT INTO core.phantom_decisions (id, test_run_id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, created_at)
			SELECT gen_random_uuid(), $1, $2, $3, $4, 'tx-' || n, 'transactions', 'approve', now() FROM generate_series(1, $5::int) n
			RETURNING id, object_id),
		pre AS (
			INSERT INTO core.phantom_rule_executions (id, phantom_decision_id, rule_id, rule_name, outcome, created_at, evaluation)
			SELECT gen_random_uuid(), pd.id, $6, 'r', 'hit', now(), CASE WHEN k = 1 THEN '{"function":"x"}'::jsonb END FROM pd, generate_series(1, 2) k)
		INSERT INTO core.test_run_comparisons (id, tenant_id, test_run_id, phantom_decision_id, object_id, category, live_semantics, draft_semantics,
			live_triggered, draft_triggered, created_at)
		SELECT gen_random_uuid(), $2, $1, pd.id, pd.object_id, 'unchanged', 'v3', 'v3', true, true, now() FROM pd`,
		id, s.tenant, s.scenario, s.draft, phantoms, s.rule)
	execOrFatal(t, pool, `INSERT INTO core.test_run_comparisons (id, tenant_id, test_run_id, object_id, category, live_semantics, draft_semantics,
			live_triggered, draft_triggered, created_at)
		SELECT gen_random_uuid(), $2, $1, 'tx-bare-' || n, 'trigger_changed', 'v3', 'v3', true, false, now() FROM generate_series(1, $3::int) n`, id, s.tenant, bare)
	return id
}

type runRows struct{ run, phantoms, executions, comparisons int }

func countRunRows(t *testing.T, pool *pgxpool.Pool, id string) runRows {
	t.Helper()
	var r runRows
	if err := pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM core.test_runs WHERE id = $1)::int,
		(SELECT count(*) FROM core.phantom_decisions WHERE test_run_id = $1)::int,
		(SELECT count(*) FROM core.phantom_rule_executions e JOIN core.phantom_decisions d ON d.id = e.phantom_decision_id WHERE d.test_run_id = $1)::int,
		(SELECT count(*) FROM core.test_run_comparisons WHERE test_run_id = $1)::int`, id).Scan(&r.run, &r.phantoms, &r.executions, &r.comparisons); err != nil {
		t.Fatal(err)
	}
	return r
}

type fixedRetentionClock struct{ now time.Time }

func (c fixedRetentionClock) Now() time.Time { return c.now }

// failingPruner fails the n-th batch (1-based) after the batch committed
// nothing: it returns an error instead of running it.
type failingPruner struct {
	ports.TestRunPruner
	failAt, calls int
}

var errRetentionInjected = errors.New("injected prune failure")

func (p *failingPruner) PruneTestRunBatch(ctx context.Context, run ports.TestRunRef, endedBefore time.Time, batch int) (ports.TestRunPruneBatch, error) {
	p.calls++
	if p.calls == p.failAt {
		return ports.TestRunPruneBatch{}, errRetentionInjected
	}
	return p.TestRunPruner.PruneTestRunBatch(ctx, run, endedBefore, batch)
}

// TestIntegrationTestRunRetention: only runs that ended more than the
// retention ago are pruned (cancelled at updated_at, expired at
// expires_at); active runs and recently ended runs are kept whatever their
// age; deletion runs in bounded batches across passes; an interrupted pass
// leaves a consistent, resumable state; tenants are isolated.
func TestIntegrationTestRunRetention(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	a := seedRetentionScenario(t, pool)
	b := seedRetentionScenario(t, pool)

	cancelledOld := seedRun(t, pool, a, "down", now.Add(-100*day), now.Add(30*day), 25, 7) // cancelled 100 days ago (expiry still ahead)
	expiredOld := seedRun(t, pool, a, "up", now.Add(-200*day), now.Add(-95*day), 3, 0)     // expired 95 days ago
	cancelledRecent := seedRun(t, pool, a, "down", now.Add(-10*day), now.Add(-95*day), 3, 1)
	expiredRecent := seedRun(t, pool, a, "up", now.Add(-300*day), now.Add(-89*day), 3, 1)
	active := seedRun(t, pool, a, "up", now.Add(-400*day), now.Add(day), 3, 1) // created long ago, still active
	otherTenantOld := seedRun(t, pool, b, "down", now.Add(-120*day), now.Add(day), 4, 2)

	repo := storepostgres.NewTestRunRetentionRepository(pool)
	svc := TestRunRetentionService{Pruner: repo, Clock: fixedRetentionClock{now}, Retention: DefaultTestRunRetention, BatchSize: 10, MaxBatches: 3}

	// Pass 1: three batches of at most 10 rows. The oldest-ended run is
	// otherTenantOld (120 days), then cancelledOld (100 days).
	res, err := svc.Prune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.Batches != 3 {
		t.Fatalf("pass 1 = %+v; want truncated after 3 batches", res)
	}
	if r := countRunRows(t, pool, otherTenantOld); r.run != 0 || r.phantoms != 0 || r.comparisons != 0 {
		t.Fatalf("other tenant's old run after pass 1 = %+v", r)
	}
	// cancelledOld is partially pruned and consistent: no execution or
	// comparison without its phantom decision, run row still present.
	mid := countRunRows(t, pool, cancelledOld)
	if mid.run != 1 || mid.phantoms == 25 || mid.executions != 2*mid.phantoms {
		t.Fatalf("cancelledOld after pass 1 = %+v", mid)
	}

	// An interrupted pass: the failing batch changes nothing; earlier
	// batches stay committed.
	failing := svc
	fp := &failingPruner{TestRunPruner: repo, failAt: 2}
	failing.Pruner = fp
	if _, err := failing.Prune(ctx); !errors.Is(err, errRetentionInjected) {
		t.Fatalf("interrupted pass = %v", err)
	}
	after := countRunRows(t, pool, cancelledOld)
	if after.run != 1 || after.phantoms >= mid.phantoms || after.executions != 2*after.phantoms {
		t.Fatalf("cancelledOld after the interrupted pass = %+v (before %+v)", after, mid)
	}

	// Later passes finish the work.
	svc.MaxBatches = 50
	if res, err = svc.Prune(ctx); err != nil || res.Truncated {
		t.Fatalf("final pass = %+v, %v", res, err)
	}
	for name, id := range map[string]string{"cancelledOld": cancelledOld, "expiredOld": expiredOld} {
		if r := countRunRows(t, pool, id); r != (runRows{}) {
			t.Fatalf("%s not pruned: %+v", name, r)
		}
	}
	for name, id := range map[string]string{"cancelledRecent": cancelledRecent, "expiredRecent": expiredRecent, "active": active} {
		if r := countRunRows(t, pool, id); r.run != 1 || r.phantoms != 3 || r.executions != 6 || r.comparisons != 4 {
			t.Fatalf("%s was touched: %+v", name, r)
		}
	}
	// Idempotent: nothing left to do.
	if res, err = svc.Prune(ctx); err != nil || res.RunsDeleted != 0 || res.Batches != 0 {
		t.Fatalf("idempotent pass = %+v, %v", res, err)
	}
	// A run that is not prunable is never deleted by a direct batch call,
	// even with another tenant's id pairing.
	if got, err := repo.PruneTestRunBatch(ctx, ports.TestRunRef{TenantID: a.tenant, ID: active}, now.Add(-DefaultTestRunRetention), 10); err != nil || !got.RunDeleted || got.RowsDeleted != 0 {
		t.Fatalf("batch on an active run = %+v, %v", got, err)
	}
	if got, err := repo.PruneTestRunBatch(ctx, ports.TestRunRef{TenantID: b.tenant, ID: cancelledRecent}, now, 10); err != nil || got.RowsDeleted != 0 {
		t.Fatalf("batch with another tenant = %+v, %v", got, err)
	}
	if r := countRunRows(t, pool, active); r.run != 1 || r.phantoms != 3 {
		t.Fatalf("active run after direct batch = %+v", r)
	}
	if r := countRunRows(t, pool, cancelledRecent); r.run != 1 || r.phantoms != 3 {
		t.Fatalf("cancelledRecent after a cross-tenant batch = %+v", r)
	}
}
