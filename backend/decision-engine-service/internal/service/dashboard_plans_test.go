package service

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/dashboard"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// TestIntegrationDashboardQueryPlans records the plans and timings of the
// live dashboard's statements on a representative fixture (README "Live
// dashboard"). It is heavy (about 650,000 decisions and 4 million rule
// executions), so it runs only when DASHBOARD_PLANS_OUT names the output
// file:
//
//	DECISION_ENGINE_TEST_DATABASE_URL=... DASHBOARD_PLANS_OUT=$PWD/documentation/dashboard-query-plans.txt \
//	  go test -count=1 -timeout 30m -run TestIntegrationDashboardQueryPlans ./internal/service/
func TestIntegrationDashboardQueryPlans(t *testing.T) {
	out := os.Getenv("DASHBOARD_PLANS_OUT")
	if out == "" {
		t.Skip("set DASHBOARD_PLANS_OUT to record documentation/dashboard-query-plans.txt")
	}
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	var report strings.Builder

	// Main tenant: 24 h at 5 decisions/s (432,000), 40 rules, 8 rule
	// executions per decision of which 2 hit, half the decisions with an
	// anomaly score. Nine noise tenants: 24,000 decisions each over the same
	// 24 h, 10 rules, 4 executions (2 hits).
	type tenantSpec struct {
		tenant, scenario, iteration string
		rules, names                []string
		perHour, executions         int
	}
	seed := func(rules, perHour, executions int) tenantSpec {
		s := tenantSpec{tenant: uuid.NewString(), scenario: uuid.NewString(), iteration: uuid.NewString(), perHour: perHour, executions: executions}
		execOrFatal(t, pool, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1, $2, 'Payments', 'transactions', now(), now())`, s.scenario, s.tenant)
		execOrFatal(t, pool, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, trigger_formula, evaluation_semantics, created_at)
			VALUES ($1, $2, $3, 1, 'committed', '{"constant":true}', 'v3', now())`, s.iteration, s.scenario, s.tenant)
		for i := 0; i < rules; i++ {
			id, name := uuid.NewString(), fmt.Sprintf("Rule %02d", i)
			execOrFatal(t, pool, `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, '{"constant":true}', 10, $6, now(), now())`, id, s.iteration, s.tenant, i, name, "s-"+id)
			s.rules, s.names = append(s.rules, id), append(s.names, name)
		}
		return s
	}
	main := seed(40, 18000, 6)
	tenants := []tenantSpec{main}
	for i := 0; i < 9; i++ {
		tenants = append(tenants, seed(10, 1000, 4))
	}
	// Scenario history of other tenants: 50,000 rules in 500 iterations, so
	// core.rules is not trivially small.
	execOrFatal(t, pool, `WITH s AS (
			INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at)
			SELECT gen_random_uuid(), gen_random_uuid(), 'history', 'transactions', now(), now() FROM generate_series(1, 50) RETURNING id, tenant_id),
		i AS (
			INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, trigger_formula, evaluation_semantics, created_at)
			SELECT gen_random_uuid(), s.id, s.tenant_id, v, 'committed', '{"constant":true}', 'v3', now() FROM s, generate_series(1, 10) v
			RETURNING id, tenant_id)
		INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, formula, score_modifier, stable_rule_id, created_at, updated_at)
		SELECT gen_random_uuid(), i.id, i.tenant_id, k, 'history ' || k, '{"constant":true}', 1, 'h-' || k, now(), now() FROM i, generate_series(1, 100) k`)
	start := now.Add(-24 * time.Hour)
	generated := time.Now()
	for _, s := range tenants {
		for h := 0; h < 24; h++ {
			from := start.Add(time.Duration(h) * time.Hour)
			execOrFatal(t, pool, `WITH d AS (
				INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at, anomaly_lineage)
				SELECT gen_random_uuid(), $1, $2, $3, 'tx-' || $4::text || '-' || n, 'transactions',
					(ARRAY['approve','approve','approve','approve','approve','approve','approve','review','block_and_review','decline'])[1 + (n % 10)],
					n % 100, true, $5::timestamptz + (n * 3600.0 / $6) * interval '1 second',
					CASE WHEN n % 2 = 0 THEN jsonb_build_object('feature_sets', '[]'::jsonb, 'models',
						jsonb_build_array(jsonb_build_object('alias', 'default', 'score', ((n * 37) % 1001) / 10.0))) END
				FROM generate_series(0, $6 - 1) n
				RETURNING id, created_at, hashtext(id::text) & 2147483647 AS h)
			INSERT INTO core.rule_executions (id, decision_id, rule_id, rule_name, outcome, created_at)
			SELECT gen_random_uuid(), d.id, ($7::uuid[])[1 + ((d.h + k * 7) % $9)], ($8::text[])[1 + ((d.h + k * 7) % $9)],
				CASE WHEN k < 2 THEN 'hit' ELSE 'no_hit' END, d.created_at
			FROM d CROSS JOIN generate_series(0, $10 - 1) k`,
				s.tenant, s.scenario, s.iteration, fmt.Sprintf("%d", h), from, s.perHour, s.rules, s.names, len(s.rules), s.executions)
		}
	}
	generation := time.Since(generated)
	execOrFatal(t, pool, `VACUUM (ANALYZE) core.decisions, core.rule_executions, core.rules, core.scenarios, core.dashboard_decision_feed`)

	var decisions, executions, feed int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM core.decisions)::int, (SELECT count(*) FROM core.rule_executions)::int,
		(SELECT count(*) FROM core.dashboard_decision_feed)::int`).Scan(&decisions, &executions, &feed); err != nil {
		t.Fatal(err)
	}
	var version string
	_ = pool.QueryRow(ctx, `SELECT version()`).Scan(&version)
	fmt.Fprintf(&report, "# Live dashboard query plans (README \"Live dashboard\"; migration 000058)\n#\n")
	fmt.Fprintf(&report, "# Captured by TestIntegrationDashboardQueryPlans (internal/service/dashboard_plans_test.go)\n")
	fmt.Fprintf(&report, "# on %s,\n# disposable database, EXPLAIN (ANALYZE, BUFFERS, COSTS OFF); writes run in a rolled-back transaction.\n", version)
	fmt.Fprintf(&report, "# Reproduce with:\n#   DECISION_ENGINE_TEST_DATABASE_URL=... DASHBOARD_PLANS_OUT=$PWD/documentation/dashboard-query-plans.txt \\\n")
	fmt.Fprintf(&report, "#     go test -count=1 -timeout 30m -run TestIntegrationDashboardQueryPlans ./internal/service/\n")
	fmt.Fprintf(&report, "# Laptop Docker container shared with other work: timings are indicative; the evidence is the access path and the\n# buffer counts.\n#\n")
	fmt.Fprintf(&report, "# Fixture: 24 h ending at capture time. Main tenant: 5 decisions/s (432,000), 40 rules, 6 rule executions per decision\n")
	fmt.Fprintf(&report, "# (2 hits), half the decisions with an anomaly score. Nine noise tenants: 24,000 decisions each, 10 rules, 4 executions\n")
	fmt.Fprintf(&report, "# (2 hits). 50,000 further rules (other tenants' scenario history). Every decision went through the capture trigger\n# into the feed.\n\n")
	fmt.Fprintf(&report, "fixture: decisions=%d rule_executions=%d feed_rows=%d (generated in %s)\n", decisions, executions, feed, generation.Round(time.Second))

	// allowSeqScan lists statements where a sequential scan is the right
	// plan for this fixture (see the report's note).
	allowSeqScan := map[string]bool{"24h top 10 rules": true}
	explain := func(q interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}, label, sql string, mustUse []string, args ...any) {
		t.Helper()
		rows, err := q.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+sql, args...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		rows.Close()
		plan := strings.Join(lines, "\n")
		fmt.Fprintf(&report, "\n%s plan:\n%s\n", label, plan)
		for _, rel := range []string{"decisions", "rule_executions", "dashboard_decision_minutes", "dashboard_rule_hit_minutes", "dashboard_anomaly_minutes", "rules"} {
			if strings.Contains(plan, "Seq Scan on "+rel+" ") && !allowSeqScan[label] {
				t.Errorf("%s scans %s sequentially", label, rel)
			}
		}
		for _, index := range mustUse {
			if !strings.Contains(plan, index) {
				t.Errorf("%s does not use %s", label, index)
			}
		}
	}

	report.WriteString("\n# --- Drain (worker job dashboard_rollup) ---------------------------------------------------------------------\n")
	report.WriteString("# One batch of 5,000 (DASHBOARD_ROLLUP_BATCH) with the whole fixture still in the feed (the worst case: a backlog).\n")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	explain(tx, "drain 5,000 decisions", storepostgres.DashboardDrainSQL,
		[]string{"dashboard_decision_feed_pkey", "Tid Scan on dashboard_decision_feed", "rule_executions_decision_idx", "decisions_pkey", "rules_pkey"}, 5000)
	_ = tx.Rollback(ctx)

	store := storepostgres.NewDashboardStore(pool)
	drainStart := time.Now()
	var batches []time.Duration
	total := 0
	for {
		t0 := time.Now()
		n, err := store.DrainDecisionFeed(ctx, 5000)
		if err != nil {
			t.Fatal(err)
		}
		batches = append(batches, time.Since(t0))
		total += n
		if n < 5000 {
			break
		}
	}
	drainWall := time.Since(drainStart)
	slices.Sort(batches)
	fmt.Fprintf(&report, "\ndrain of the whole feed: %d decisions in %d transactions, %s (%.0f decisions/s); per 5,000-decision transaction p50 %s, p95 %s, max %s\n",
		total, len(batches), drainWall.Round(time.Millisecond), float64(total)/drainWall.Seconds(),
		pct(batches, 50), pct(batches, 95), batches[len(batches)-1].Round(time.Millisecond))
	execOrFatal(t, pool, `VACUUM (ANALYZE) core.dashboard_decision_minutes, core.dashboard_rule_hit_minutes, core.dashboard_anomaly_minutes, core.dashboard_decision_feed`)
	var minuteRows, hitRows, anomalyRows int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM core.dashboard_decision_minutes)::int, (SELECT count(*) FROM core.dashboard_rule_hit_minutes)::int,
		(SELECT count(*) FROM core.dashboard_anomaly_minutes)::int`).Scan(&minuteRows, &hitRows, &anomalyRows); err != nil {
		t.Fatal(err)
	}
	var mainHitRows int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM core.dashboard_rule_hit_minutes WHERE tenant_id = $1`, main.tenant).Scan(&mainHitRows); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&report, "rollup rows: decision_minutes=%d rule_hit_minutes=%d (main tenant %d) anomaly_minutes=%d\n", minuteRows, hitRows, mainHitRows, anomalyRows)
	explain(pool, "state update after a drain", `UPDATE core.dashboard_rollup_state
		SET drained_through = greatest(coalesce(drained_through, '-infinity'::timestamptz), now()), updated_at = now() WHERE singleton`, nil)

	report.WriteString("\n# --- Reads (GET .../dashboard/decision-activity), main tenant -------------------------------------------------\n")
	for _, w := range dashboard.Windows {
		from, to := w.Range(now)
		explain(pool, w.Name+" buckets", storepostgres.DashboardBucketsSQL, []string{"dashboard_decision_minutes_pkey"}, main.tenant, from, to, w.Bucket.Seconds())
		explain(pool, w.Name+" anomaly bins", storepostgres.DashboardAnomalySQL, []string{"dashboard_anomaly_minutes_pkey"}, main.tenant, from, to)
		explain(pool, w.Name+" top 10 rules", storepostgres.DashboardTopRulesSQL, []string{"dashboard_rule_hit_minutes_pkey"}, main.tenant, from, to, dashboard.TopRulesLimit)
	}
	report.WriteString("\n# The main tenant owns about 31% of dashboard_rule_hit_minutes in this fixture (57,600 of 184,000 rows: 1,440 minutes x\n")
	report.WriteString("# 40 rules), so for its 24 h window the planner reads the table sequentially (in parallel) instead of a 31% index range.\n")
	report.WriteString("# With many tenants the same statement is an index range scan, as for a noise tenant below. Either way the read is\n")
	report.WriteString("# bounded by 1,440 minutes x the rules that hit.\n")
	{
		from, to := dashboard.Windows[2].Range(now)
		explain(pool, "24h top 10 rules, noise tenant", storepostgres.DashboardTopRulesSQL, []string{"dashboard_rule_hit_minutes_pkey"}, tenants[1].tenant, from, to, dashboard.TopRulesLimit)
	}
	explain(pool, "last decision", storepostgres.DashboardLastDecisionSQL, []string{"decisions_tenant_created_idx"}, main.tenant)
	explain(pool, "rollup state", storepostgres.DashboardStateSQL, nil)

	svc := DashboardService{Reader: store, Clock: &monitorClock{now: now}}
	report.WriteString("\n# Whole request in the service (one read-only repeatable-read transaction, one batch round trip), 50 calls each:\n")
	for _, w := range dashboard.Windows {
		var times []time.Duration
		var activity dashboard.Activity
		for i := 0; i < 50; i++ {
			t0 := time.Now()
			activity, err = svc.DecisionActivity(dashboardReader(main.tenant), main.tenant, w.Name)
			if err != nil {
				t.Fatal(err)
			}
			times = append(times, time.Since(t0))
		}
		slices.Sort(times)
		fmt.Fprintf(&report, "%s: p50 %s, p95 %s (decisions in window %d, top rules %d)\n", w.Name, pct(times, 50), pct(times, 95), activity.Totals.Total, len(activity.TopRules))
		if w.Name == "24h" && activity.Totals.Total < 400000 {
			t.Errorf("24h total = %d, want the fixture's decisions", activity.Totals.Total)
		}
	}

	report.WriteString("\n# --- Retention (DASHBOARD_ROLLUP_PRUNE_BATCH 5,000) ------------------------------------------------------------\n")
	report.WriteString("# The fixture holds 24 h, so the cutoff is set 23.5 h back (about 2% of the minutes qualify, as the 48 h retention\n")
	report.WriteString("# cutoff would in steady state, where the tables hold 48 h).\n")
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, sql := range storepostgres.DashboardPruneSQL {
		explain(tx, fmt.Sprintf("prune %d", i+1), sql, []string{"_retention_idx"}, now.Add(-23*time.Hour-30*time.Minute), 5000)
	}
	_ = tx.Rollback(ctx)

	report.WriteString("\n# --- Write cost of the capture trigger on the decision path ---------------------------------------------------\n")
	measureDashboardTrigger(t, pool, main.tenant, main.scenario, main.iteration, &report)

	if err := os.WriteFile(out, []byte(report.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// measureDashboardTrigger times single-row decision inserts (autocommit) with
// the capture trigger enabled and disabled, interleaved in rounds.
func measureDashboardTrigger(t *testing.T, pool *pgxpool.Pool, tenant, scenario, iteration string, report *strings.Builder) {
	ctx := context.Background()
	insert := `INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at)
		VALUES (gen_random_uuid(), $1, $2, $3, 'probe', 'transactions', 'approve', 0, true, now())`
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var enabled, disabled []time.Duration
	for round := 0; round < 10; round++ {
		for _, on := range []bool{true, false} {
			mode := "ENABLE"
			if !on {
				mode = "DISABLE"
			}
			if _, err := conn.Exec(ctx, `ALTER TABLE core.decisions `+mode+` TRIGGER dashboard_decision_capture`); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 200; i++ {
				t0 := time.Now()
				if _, err := conn.Exec(ctx, insert, tenant, scenario, iteration); err != nil {
					t.Fatal(err)
				}
				if on {
					enabled = append(enabled, time.Since(t0))
				} else {
					disabled = append(disabled, time.Since(t0))
				}
			}
		}
	}
	if _, err := conn.Exec(ctx, `ALTER TABLE core.decisions ENABLE TRIGGER dashboard_decision_capture`); err != nil {
		t.Fatal(err)
	}
	slices.Sort(enabled)
	slices.Sort(disabled)
	fmt.Fprintf(report, "single-row decision insert, autocommit, 2,000 each, interleaved: trigger disabled p50 %s p95 %s; enabled p50 %s p95 %s\n",
		pct(disabled, 50), pct(disabled, 95), pct(enabled, 50), pct(enabled, 95))
	report.WriteString("(the existing monitor_decision_count_capture trigger is enabled in both; this tenant has no decision-count cursor)\n")
	// One multi-row statement of 10,000 decisions, three rounds alternating.
	bulk := map[bool][]time.Duration{}
	for round := 0; round < 3; round++ {
		for _, on := range []bool{true, false} {
			mode := "ENABLE"
			if !on {
				mode = "DISABLE"
			}
			if _, err := conn.Exec(ctx, `ALTER TABLE core.decisions `+mode+` TRIGGER dashboard_decision_capture`); err != nil {
				t.Fatal(err)
			}
			t0 := time.Now()
			if _, err := conn.Exec(ctx, `INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at)
				SELECT gen_random_uuid(), $1, $2, $3, 'bulk', 'transactions', 'approve', 0, true, now() FROM generate_series(1, 10000)`, tenant, scenario, iteration); err != nil {
				t.Fatal(err)
			}
			bulk[on] = append(bulk[on], time.Since(t0))
		}
	}
	if _, err := conn.Exec(ctx, `ALTER TABLE core.decisions ENABLE TRIGGER dashboard_decision_capture`); err != nil {
		t.Fatal(err)
	}
	slices.Sort(bulk[true])
	slices.Sort(bulk[false])
	fmt.Fprintf(report, "one 10,000-row decision insert, 3 rounds alternating: trigger disabled median %s; enabled median %s\n",
		bulk[false][1].Round(time.Millisecond), bulk[true][1].Round(time.Millisecond))
}

func pct(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	d := sorted[(len(sorted)-1)*p/100]
	if d > time.Millisecond {
		return d.Round(10 * time.Microsecond)
	}
	return d.Round(time.Microsecond)
}
