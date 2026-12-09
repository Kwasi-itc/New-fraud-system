package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/dashboard"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// All tests in this file require DECISION_ENGINE_TEST_DATABASE_URL and run in
// a disposable database each (README "Live dashboard").

type dashboardFixture struct {
	tenant, scenario, iteration1, iteration2 string
	// velocity1 and velocity2 are two versions of one rule (same
	// stable_rule_id); amount has no stable id.
	velocity1, velocity2, amount string
}

func seedDashboardScenario(t *testing.T, pool *pgxpool.Pool, tenant string) dashboardFixture {
	t.Helper()
	f := dashboardFixture{tenant: tenant, scenario: uuid.NewString(), iteration1: uuid.NewString(), iteration2: uuid.NewString(),
		velocity1: uuid.NewString(), velocity2: uuid.NewString(), amount: uuid.NewString()}
	execOrFatal(t, pool, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'Card payments', 'transactions', now(), now())`, f.scenario, tenant)
	for i, id := range []string{f.iteration1, f.iteration2} {
		execOrFatal(t, pool, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, trigger_formula, evaluation_semantics, created_at)
			VALUES ($1, $2, $3, $4, 'committed', '{"constant":true}', 'v3', now())`, id, f.scenario, tenant, i+1)
	}
	execOrFatal(t, pool, `UPDATE core.scenarios SET live_iteration_id = $1 WHERE id = $2`, f.iteration2, f.scenario)
	for _, r := range []struct{ id, iteration, name, stable string }{
		{f.velocity1, f.iteration1, "Velocity", "s-velocity"},
		{f.velocity2, f.iteration2, "Velocity (5 min)", "s-velocity"},
		{f.amount, f.iteration2, "High amount", ""},
	} {
		execOrFatal(t, pool, `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
			VALUES ($1, $2, $3, 1, $4, '{"constant":true}', 10, $5, now(), now())`, r.id, r.iteration, tenant, r.name, r.stable)
	}
	return f
}

// insertDashboardDecision stores one decision with its rule executions (hits
// and misses) in one statement, as the decision path does in its transaction.
func insertDashboardDecision(t *testing.T, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, f dashboardFixture, iteration, outcome string, at time.Time, lineage *string, hits, misses []string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := q.Exec(context.Background(), `WITH d AS (
			INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at, anomaly_lineage)
			VALUES ($1, $2, $3, $4, $10, 'transactions', $5, 0, true, $6, $7::jsonb) RETURNING id)
		INSERT INTO core.rule_executions (id, decision_id, rule_id, rule_name, outcome, created_at)
		SELECT gen_random_uuid(), d.id, r.id, r.name, CASE WHEN r.id = ANY($8::uuid[]) THEN 'hit' ELSE 'no_hit' END, $6
		FROM d, core.rules r WHERE r.id = ANY($8::uuid[] || $9::uuid[])`,
		id, f.tenant, f.scenario, iteration, outcome, at, lineage, hits, misses, "tx-"+id); err != nil {
		t.Fatalf("insert decision: %v", err)
	}
	return id
}

func newDashboardService(pool *pgxpool.Pool, now time.Time) (DashboardService, DashboardRollup, *monitorClock) {
	clock := &monitorClock{now: now}
	store := storepostgres.NewDashboardStore(pool)
	return DashboardService{Reader: store, Clock: clock},
		DashboardRollup{Store: store, Clock: clock, Batch: 5000, MaxBatches: 20, PruneBatch: 5000, PruneMaxBatches: 10}, clock
}

func dashboardReader(tenant string) context.Context {
	return humanCtx(tenant, "fraud-manager", CapabilityDecisionsRead)
}

func TestIntegrationDashboardDecisionActivity(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2027, 1, 5, 10, 7, 30, 0, time.UTC)
	svc, rollup, _ := newDashboardService(pool, now)
	a := seedDashboardScenario(t, pool, uuid.NewString())
	b := seedDashboardScenario(t, pool, uuid.NewString())
	empty := uuid.NewString()

	// 15m window at 10:07:30: [09:53, 10:08) in one-minute buckets.
	at := func(clock string) time.Time {
		parsed, err := time.Parse("15:04:05.000", clock)
		if err != nil {
			t.Fatal(err)
		}
		return time.Date(2027, 1, 5, parsed.Hour(), parsed.Minute(), parsed.Second(), parsed.Nanosecond(), time.UTC)
	}
	both := []string{a.velocity1, a.amount}
	insertDashboardDecision(t, pool, a, a.iteration1, "approve", at("09:52:59.999"), nil, both, nil)                                                                                                       // before the 15m window
	insertDashboardDecision(t, pool, a, a.iteration1, "review", at("09:53:00.000"), strPtr(`{"models":[{"alias":"a","score":12.5},{"alias":"b","score":87}]}`), []string{a.velocity1}, []string{a.amount}) // first bucket
	insertDashboardDecision(t, pool, a, a.iteration2, "decline", at("10:07:59.999"), strPtr(`{"models":[{"alias":"a","score":100}]}`), []string{a.velocity2, a.amount}, nil)                               // last bucket
	insertDashboardDecision(t, pool, a, a.iteration2, "block_and_review", at("10:07:00.000"), strPtr(`{"models":[{"alias":"a","score":0}]}`), nil, []string{a.velocity2})
	insertDashboardDecision(t, pool, a, a.iteration2, "approve", at("10:01:10.000"), strPtr(`{"models":[{"alias":"a","null_reason":"no_active_model"}]}`), nil, both)
	insertDashboardDecision(t, pool, a, a.iteration2, "approve", at("10:08:00.000"), nil, both, nil) // after the window (clock skew)
	// Tenant b: same minutes, other counts; must never appear in a's answer.
	for i := 0; i < 5; i++ {
		insertDashboardDecision(t, pool, b, b.iteration2, "decline", at("10:05:00.000"), strPtr(`{"models":[{"alias":"a","score":55}]}`), []string{b.amount}, nil)
	}

	if n, err := rollup.Run(ctx); err != nil || n != 11 {
		t.Fatalf("rollup = %d, %v; want 11", n, err)
	}

	got, err := svc.DecisionActivity(dashboardReader(a.tenant), a.tenant, "15m")
	if err != nil {
		t.Fatal(err)
	}
	if got.Window != "15m" || got.BucketSeconds != 60 || len(got.Buckets) != 15 || !got.WindowStart.Equal(at("09:53:00.000")) || !got.WindowEnd.Equal(at("10:08:00.000")) {
		t.Fatalf("window = %s %d %d %s %s", got.Window, got.BucketSeconds, len(got.Buckets), got.WindowStart, got.WindowEnd)
	}
	if want := (dashboard.OutcomeCounts{Approve: 1, Review: 1, BlockAndReview: 1, Decline: 1, Total: 4}); got.Totals != want {
		t.Fatalf("totals = %+v, want %+v", got.Totals, want)
	}
	if b0 := got.Buckets[0]; !b0.Start.Equal(at("09:53:00.000")) || b0.Review != 1 || b0.Total != 1 {
		t.Fatalf("first bucket = %+v", b0)
	}
	if last := got.Buckets[14]; !last.Start.Equal(at("10:07:00.000")) || last.Decline != 1 || last.BlockAndReview != 1 || last.Total != 2 {
		t.Fatalf("last bucket = %+v", last)
	}
	// Anomaly: 87 (highest of two aliases) in bin 8, 100 in bin 9, 0 in bin 0;
	// the null score and the decision without lineage are unscored.
	wantBins := [10]int64{1, 0, 0, 0, 0, 0, 0, 0, 1, 1}
	for i, bin := range got.Anomaly.Bins {
		if bin.From != i*10 || bin.To != i*10+10 || bin.Decisions != wantBins[i] {
			t.Fatalf("bin %d = %+v, want %d", i, bin, wantBins[i])
		}
	}
	if got.Anomaly.ScoredDecisions != 3 || got.Anomaly.UnscoredDecisions != 1 {
		t.Fatalf("anomaly = %+v", got.Anomaly)
	}
	// Rule hits: the two velocity versions are one rule (stable id), named
	// as at its latest hit; misses are not counted.
	if len(got.TopRules) != 2 {
		t.Fatalf("top rules = %+v", got.TopRules)
	}
	if r := got.TopRules[0]; r.RuleKey != "s-velocity" || r.RuleName != "Velocity (5 min)" || r.Hits != 2 || r.ScenarioName != "Card payments" || r.ScenarioID != a.scenario {
		t.Fatalf("top rule = %+v", r)
	}
	if r := got.TopRules[1]; r.RuleKey != a.amount || r.RuleName != "High amount" || r.Hits != 1 {
		t.Fatalf("second rule = %+v", r)
	}
	if got.LastDecisionAt == nil || !got.LastDecisionAt.Equal(at("10:08:00.000")) {
		t.Fatalf("last decision = %v", got.LastDecisionAt)
	}
	if got.DrainedThrough == nil || got.CoverageFrom.IsZero() || got.LatencyRecorded {
		t.Fatalf("state = drained %v coverage %v latency %v", got.DrainedThrough, got.CoverageFrom, got.LatencyRecorded)
	}

	t.Run("bucket boundaries of the 1h and 24h windows", func(t *testing.T) {
		hour, err := svc.DecisionActivity(dashboardReader(a.tenant), a.tenant, "")
		if err != nil {
			t.Fatal(err)
		}
		// Default 1h: 30 two-minute buckets [09:08, 10:08).
		if hour.Window != "1h" || hour.BucketSeconds != 120 || len(hour.Buckets) != 30 || !hour.WindowStart.Equal(at("09:08:00.000")) {
			t.Fatalf("1h = %s %d %d %s", hour.Window, hour.BucketSeconds, len(hour.Buckets), hour.WindowStart)
		}
		if hour.Totals.Total != 5 || hour.Buckets[22].Approve != 1 || !hour.Buckets[22].Start.Equal(at("09:52:00.000")) || hour.Buckets[22].Total != 2 {
			t.Fatalf("1h totals %+v bucket 22 %+v", hour.Totals, hour.Buckets[22])
		}
		day, err := svc.DecisionActivity(dashboardReader(a.tenant), a.tenant, "24h")
		if err != nil {
			t.Fatal(err)
		}
		// 24h: 48 thirty-minute buckets ending 10:30 (the bucket containing now).
		if day.BucketSeconds != 1800 || len(day.Buckets) != 48 || !day.WindowEnd.Equal(at("10:30:00.000")) ||
			!day.WindowStart.Equal(time.Date(2027, 1, 4, 10, 30, 0, 0, time.UTC)) {
			t.Fatalf("24h = %d %d %s %s", day.BucketSeconds, len(day.Buckets), day.WindowStart, day.WindowEnd)
		}
		// Every decision of a, including the one at 10:08 (inside 10:00-10:30).
		if day.Totals.Total != 6 || day.Buckets[46].Total != 2 || day.Buckets[47].Total != 4 {
			t.Fatalf("24h totals %+v; 09:30 %+v; 10:00 %+v", day.Totals, day.Buckets[46], day.Buckets[47])
		}
		if _, err := svc.DecisionActivity(dashboardReader(a.tenant), a.tenant, "7d"); !errors.Is(err, ErrDashboardInvalidWindow) {
			t.Fatalf("7d = %v", err)
		}
	})

	t.Run("tenant isolation and empty tenant", func(t *testing.T) {
		other, err := svc.DecisionActivity(dashboardReader(b.tenant), b.tenant, "15m")
		if err != nil || other.Totals.Total != 5 || other.Totals.Decline != 5 || other.Anomaly.Bins[5].Decisions != 5 ||
			len(other.TopRules) != 1 || other.TopRules[0].RuleKey != b.amount {
			t.Fatalf("b = %+v %v", other, err)
		}
		none, err := svc.DecisionActivity(dashboardReader(empty), empty, "24h")
		if err != nil {
			t.Fatal(err)
		}
		if none.Totals.Total != 0 || len(none.Buckets) != 48 || len(none.TopRules) != 0 || none.TopRules == nil || none.LastDecisionAt != nil ||
			none.Anomaly.ScoredDecisions != 0 || len(none.Anomaly.Bins) != 10 {
			t.Fatalf("empty tenant = %+v", none)
		}
	})

	t.Run("capability gating", func(t *testing.T) {
		for name, c := range map[string]context.Context{
			"no decisions:read": humanCtx(a.tenant, "viewer", CapabilityMonitorsRead),
			"other tenant":      dashboardReader(b.tenant),
			"service principal": auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalService, Subject: "svc",
				TenantID: uuid.MustParse(a.tenant), AuthzVersion: 1, Capabilities: map[string]bool{CapabilityDecisionsRead: true}}),
			"anonymous": context.Background(),
		} {
			var denied *auth.Error
			if _, err := svc.DecisionActivity(c, a.tenant, "15m"); !errors.As(err, &denied) || denied.Code != 403 {
				t.Errorf("%s: err = %v, want 403", name, err)
			}
		}
	})

	t.Run("top rules are capped", func(t *testing.T) {
		c := seedDashboardScenario(t, pool, uuid.NewString())
		rules := make([]string, 12)
		for i := range rules {
			rules[i] = uuid.NewString()
			execOrFatal(t, pool, `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, '{"constant":true}', 1, $6, now(), now())`, rules[i], c.iteration2, c.tenant, i, fmt.Sprintf("rule %d", i), fmt.Sprintf("s-%d", i))
			// Rule i hits i+1 times.
			for k := 0; k <= i; k++ {
				insertDashboardDecision(t, pool, c, c.iteration2, "review", at("10:00:00.000"), nil, []string{rules[i]}, nil)
			}
		}
		if _, err := rollup.Run(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := svc.DecisionActivity(dashboardReader(c.tenant), c.tenant, "15m")
		if err != nil {
			t.Fatal(err)
		}
		if len(got.TopRules) != dashboard.TopRulesLimit || got.TopRules[0].RuleKey != "s-11" || got.TopRules[0].Hits != 12 || got.TopRules[9].RuleKey != "s-2" {
			t.Fatalf("top rules = %+v", got.TopRules)
		}
	})
}

// Every committed decision is folded exactly once: across repeated and
// concurrent drains, small batches, and a decision that commits after a
// drain has run.
func TestIntegrationDashboardRollupExactlyOnce(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2027, 1, 5, 10, 7, 30, 0, time.UTC)
	svc, rollup, _ := newDashboardService(pool, now)
	f := seedDashboardScenario(t, pool, uuid.NewString())
	at := now.Add(-5 * time.Minute)

	// A decision whose transaction is still open is invisible to the drain.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	insertDashboardDecision(t, tx, f, f.iteration2, "decline", at, nil, []string{f.amount}, nil)

	const n = 230
	for i := 0; i < n; i++ {
		insertDashboardDecision(t, pool, f, f.iteration2, "approve", at, nil, []string{f.velocity2}, nil)
	}
	// Four concurrent drains in batches of 7 (each claims disjoint rows).
	small := rollup
	small.Batch, small.MaxBatches = 7, 1000
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := small.Run(ctx); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if _, err := rollup.Run(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := svc.DecisionActivity(dashboardReader(f.tenant), f.tenant, "15m")
	if err != nil {
		t.Fatal(err)
	}
	if got.Totals.Total != n || got.Totals.Approve != n || len(got.TopRules) != 1 || got.TopRules[0].Hits != n {
		t.Fatalf("after concurrent drains: totals %+v rules %+v", got.Totals, got.TopRules)
	}
	firstDrain := *got.DrainedThrough

	// The late decision commits now and is folded by the next drain.
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if folded, err := rollup.Run(ctx); err != nil || folded != 1 {
		t.Fatalf("late drain = %d, %v", folded, err)
	}
	if folded, err := rollup.Run(ctx); err != nil || folded != 0 {
		t.Fatalf("idle drain = %d, %v", folded, err)
	}
	got, err = svc.DecisionActivity(dashboardReader(f.tenant), f.tenant, "15m")
	if err != nil {
		t.Fatal(err)
	}
	if got.Totals.Total != n+1 || got.Totals.Decline != 1 || len(got.TopRules) != 2 {
		t.Fatalf("after late commit: totals %+v rules %+v", got.Totals, got.TopRules)
	}
	if got.DrainedThrough.Before(firstDrain) {
		t.Fatalf("drained_through went back: %s < %s", got.DrainedThrough, firstDrain)
	}
	if left := countMonitorRows(t, pool, `SELECT count(*) FROM core.dashboard_decision_feed`); left != 0 {
		t.Fatalf("%d feed rows left", left)
	}
}

// A decision transaction that rolls back leaves nothing in the feed.
func TestIntegrationDashboardRolledBackDecisionNotCounted(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := seedDashboardScenario(t, pool, uuid.NewString())
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	insertDashboardDecision(t, tx, f, f.iteration2, "review", time.Now().UTC(), nil, nil, nil)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if left := countMonitorRows(t, pool, `SELECT count(*) FROM core.dashboard_decision_feed`); left != 0 {
		t.Fatalf("%d feed rows after rollback", left)
	}
}

// Minutes older than the retention are pruned in bounded batches; newer
// minutes stay.
func TestIntegrationDashboardRetention(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2027, 1, 5, 10, 7, 30, 0, time.UTC)
	_, rollup, _ := newDashboardService(pool, now)
	tenant := uuid.NewString()
	cutoff := now.Add(-dashboard.Retention)
	for i := 0; i < 25; i++ {
		old := cutoff.Add(-time.Duration(i+1) * time.Minute)
		execOrFatal(t, pool, `INSERT INTO core.dashboard_decision_minutes VALUES ($1, $2, 'approve', 1)`, tenant, old)
		execOrFatal(t, pool, `INSERT INTO core.dashboard_rule_hit_minutes VALUES ($1, $2, $3, 'k', 'n', 1)`, tenant, old, uuid.NewString())
		execOrFatal(t, pool, `INSERT INTO core.dashboard_anomaly_minutes VALUES ($1, $2, 3, 1)`, tenant, old)
	}
	execOrFatal(t, pool, `INSERT INTO core.dashboard_decision_minutes VALUES ($1, $2, 'approve', 1)`, tenant, cutoff)
	rollup.PruneBatch, rollup.PruneMaxBatches = 10, 2
	if _, err := rollup.Run(ctx); err != nil {
		t.Fatal(err)
	}
	// Two batches of 10 per run.
	if left := countMonitorRows(t, pool, `SELECT count(*) FROM core.dashboard_decision_minutes WHERE bucket_start < $1`, cutoff); left != 5 {
		t.Fatalf("%d old minutes after one run, want 5", left)
	}
	if _, err := rollup.Run(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"dashboard_decision_minutes", "dashboard_rule_hit_minutes", "dashboard_anomaly_minutes"} {
		if left := countMonitorRows(t, pool, `SELECT count(*) FROM core.`+table+` WHERE bucket_start < $1`, cutoff); left != 0 {
			t.Fatalf("%s: %d old minutes left", table, left)
		}
	}
	if kept := countMonitorRows(t, pool, `SELECT count(*) FROM core.dashboard_decision_minutes WHERE bucket_start = $1`, cutoff); kept != 1 {
		t.Fatalf("minute at the cutoff pruned")
	}
}

// 000058 down removes the trigger and tables (decisions still insert; the
// read fails with undefined_table, which the API maps to 503), and up
// restores them.
func TestIntegrationDashboardMigrationDownUp(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := seedDashboardScenario(t, pool, uuid.NewString())
	migration := func(direction string) {
		raw, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", "000058_dashboard_decision_rollup."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("000058 %s: %v", direction, err)
		}
	}
	migration("down")
	insertDashboardDecision(t, pool, f, f.iteration2, "approve", time.Now().UTC(), nil, nil, nil)
	store := storepostgres.NewDashboardStore(pool)
	var sqlErr *pgconn.PgError
	if _, err := store.DecisionActivity(ctx, f.tenant, time.Now().Add(-time.Hour), time.Now(), time.Minute, 10); !errors.As(err, &sqlErr) || sqlErr.Code != "42P01" {
		t.Fatalf("read after down = %v, want undefined_table", err)
	}
	migration("up")
	insertDashboardDecision(t, pool, f, f.iteration2, "approve", time.Now().UTC(), nil, nil, nil)
	if n := countMonitorRows(t, pool, `SELECT count(*) FROM core.dashboard_decision_feed`); n != 1 {
		t.Fatalf("feed after up = %d, want 1", n)
	}
}
