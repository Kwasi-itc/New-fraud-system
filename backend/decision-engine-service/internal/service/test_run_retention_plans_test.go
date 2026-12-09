package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// TestIntegrationTestRunRetentionQueryPlans pins the plans of the test-run
// retention statements on a representative fixture. Set
// TEST_RUN_RETENTION_PLANS_OUT to write documentation/test-run-retention-query-plans.txt.
func TestIntegrationTestRunRetentionQueryPlans(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	// 40 tenants x 50 runs (2,000 runs; ended between 0 and 199 days ago,
	// a quarter still active), each with 100 phantom decisions, their
	// comparisons and two rule executions each; one large
	// ended run with 20,000 phantom decisions and 5,000 comparisons without
	// a phantom decision.
	var big string
	var target retentionScenario
	for i := 0; i < 40; i++ {
		s := seedRetentionScenario(t, pool)
		if i == 0 {
			target = s
			big = seedRun(t, pool, s, "down", now.Add(-120*day), now.Add(day), 20000, 5000)
		}
		execOrFatal(t, pool, `WITH r AS (
				INSERT INTO core.test_runs (id, tenant_id, scenario_id, live_iteration_id, phantom_iteration_id, status, created_at, expires_at, updated_at)
				SELECT gen_random_uuid(), $1, $2, $3, $4, CASE WHEN n % 4 = 0 THEN 'up' ELSE 'down' END, $5::timestamptz - make_interval(days => n * 4),
				       CASE WHEN n % 4 = 0 THEN $5::timestamptz + interval '1 day' ELSE $5::timestamptz + interval '1 day' END,
				       $5::timestamptz - make_interval(days => n * 4)
				FROM generate_series(1, 50) n RETURNING id)
			INSERT INTO core.phantom_decisions (id, test_run_id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, created_at)
			SELECT gen_random_uuid(), r.id, $1, $2, $4, 'tx-' || k, 'transactions', 'approve', now() FROM r, generate_series(1, 100) k`,
			s.tenant, s.scenario, s.live, s.draft, now)
		execOrFatal(t, pool, `INSERT INTO core.test_run_comparisons (id, tenant_id, test_run_id, phantom_decision_id, object_id, category, live_semantics,
				draft_semantics, live_triggered, draft_triggered, created_at)
			SELECT gen_random_uuid(), d.tenant_id, d.test_run_id, d.id, d.object_id, 'unchanged', 'v3', 'v3', true, true, now()
			FROM core.phantom_decisions d WHERE d.tenant_id = $1 AND d.test_run_id <> $2`, s.tenant, big)
		execOrFatal(t, pool, `INSERT INTO core.phantom_rule_executions (id, phantom_decision_id, rule_id, rule_name, outcome, created_at)
			SELECT gen_random_uuid(), d.id, $3, 'r', 'no_hit', now() FROM core.phantom_decisions d, generate_series(1, 2) k
			WHERE d.tenant_id = $1 AND d.test_run_id <> $2`, s.tenant, big, s.rule)
	}
	var smallRun string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM core.test_runs WHERE tenant_id = $1 AND id <> $2 LIMIT 1`, target.tenant, big).Scan(&smallRun); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, pool, `VACUUM (ANALYZE) core.test_runs, core.phantom_decisions, core.phantom_rule_executions, core.test_run_comparisons`)

	var report strings.Builder
	var counts [4]int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM core.test_runs)::int, (SELECT count(*) FROM core.phantom_decisions)::int,
		(SELECT count(*) FROM core.phantom_rule_executions)::int, (SELECT count(*) FROM core.test_run_comparisons)::int`).
		Scan(&counts[0], &counts[1], &counts[2], &counts[3]); err != nil {
		t.Fatal(err)
	}
	var version string
	_ = pool.QueryRow(ctx, `SELECT version()`).Scan(&version)
	fmt.Fprintf(&report, "# Test-run retention and statistics query plans (README \"Test runs\"; migrations 000049, 000050, 000051)\n#\n")
	fmt.Fprintf(&report, "# Captured by TestIntegrationTestRunRetentionQueryPlans (internal/service/test_run_retention_plans_test.go)\n")
	fmt.Fprintf(&report, "# on %s,\n# disposable database, VACUUM ANALYZEd, EXPLAIN (ANALYZE, BUFFERS, COSTS OFF); deletes run in a rolled-back transaction.\n", version)
	fmt.Fprintf(&report, "# Reproduce with:\n#   DECISION_ENGINE_TEST_DATABASE_URL=... TEST_RUN_RETENTION_PLANS_OUT=$PWD/documentation/test-run-retention-query-plans.txt \\\n")
	fmt.Fprintf(&report, "#     go test -count=1 -run TestIntegrationTestRunRetentionQueryPlans ./internal/service/\n")
	fmt.Fprintf(&report, "# Laptop container: timings are indicative only; the evidence is the access path. Each delete is bounded by its LIMIT\n")
	fmt.Fprintf(&report, "# (TEST_RUN_PRUNE_BATCH_SIZE, default 500; 500 here); cascades from a phantom decision probe\n")
	fmt.Fprintf(&report, "# phantom_rule_executions_decision_idx and test_run_comparisons_phantom_decision_idx per row (foreign-key triggers do not\n# appear in EXPLAIN; their cost shows as trigger time).\n\n")
	fmt.Fprintf(&report, "fixture: test_runs=%d phantom_decisions=%d phantom_rule_executions=%d test_run_comparisons=%d\n", counts[0], counts[1], counts[2], counts[3])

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
		for _, rel := range []string{"test_runs", "phantom_decisions", "phantom_rule_executions", "test_run_comparisons"} {
			if strings.Contains(plan, "Seq Scan on "+rel+" ") {
				t.Errorf("%s scans %s sequentially", label, rel)
			}
		}
		for _, index := range mustUse { // "a|b" accepts either
			used := false
			for _, alt := range strings.Split(index, "|") {
				used = used || strings.Contains(plan, alt)
			}
			if !used {
				t.Errorf("%s does not use %s", label, index)
			}
		}
	}
	inTx := func(fn func(pgx.Tx)) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		fn(tx)
	}
	cutoff := now.Add(-DefaultTestRunRetention)
	explain(pool, "prunable runs (list of 200)", storepostgres.TestRunPrunableSQL, []string{"test_runs_ended_at_idx"}, cutoff, 200)
	inTx(func(tx pgx.Tx) {
		explain(tx, "lock prunable run", storepostgres.TestRunLockPrunableSQL, []string{"test_runs_tenant_id_id_key|test_runs_pkey"}, target.tenant, big, cutoff)
		explain(tx, "delete 500 phantom decisions (cascading 1,000 rule executions and 500 comparisons)", storepostgres.TestRunPrunePhantomDecisionsSQL,
			// Any index leading with (tenant_id, test_run_id) bounds the victim
			// scan; 000050's run/outcome/score index is chosen under some loads.
			[]string{"phantom_decisions_test_run_idx|phantom_decisions_run_outcome_score_idx", "phantom_decisions_pkey"}, target.tenant, big, 500)
		explain(tx, "delete 500 comparisons without a phantom decision", storepostgres.TestRunPruneComparisonsSQL,
			[]string{"test_run_comparisons_category_idx", "test_run_comparisons_pkey"}, target.tenant, big, 500)
	})
	report.WriteString("\n# Test-run statistics (GET .../decision-data-by-score, GET .../data-by-rule-execution), one statement each for the\n")
	report.WriteString("# large run (20,000 phantom decisions, 40,000 rule executions). Before migration 000050 and this change, the summary\n")
	report.WriteString("# loaded every phantom decision row of the run (\"before\" plan below) and the rule statistics issued that read plus\n")
	report.WriteString("# one rule-execution read per phantom decision: 1 + 20,000 statements for this run (TestIntegrationTestRunStatsQueryCount\n")
	report.WriteString("# measured 11 and 401 statements for runs of 10 and 400 phantom decisions; now 1 and 1).\n")
	explain(pool, "before: phantom decisions of the run, all columns (the former ListByTestRun)", `select id, test_run_id, tenant_id, scenario_id,
		scenario_iteration_id, object_id, object_type, outcome, score, triggered, created_at from core.phantom_decisions where tenant_id = $1 and test_run_id = $2
		order by created_at desc`, nil, target.tenant, big)
	explain(pool, "decision summary by outcome and score", storepostgres.PhantomOutcomeSummarySQL, []string{"Index Only Scan using phantom_decisions_run_outcome_score_idx"},
		target.tenant, big)
	explain(pool, "rule statistics", storepostgres.PhantomRuleStatsSQL, []string{"phantom_decisions_run_outcome_score_idx|phantom_decisions_test_run_idx",
		"phantom_rule_executions_decision_idx"}, target.tenant, big)
	explain(pool, "rule statistics (a run of 100 phantom decisions)", storepostgres.PhantomRuleStatsSQL, []string{"phantom_rule_executions_decision_idx"},
		target.tenant, smallRun)
	var samplePhantom string
	if err := pool.QueryRow(ctx, `SELECT phantom_decision_id::text FROM core.test_run_comparisons WHERE tenant_id = $1 AND test_run_id = $2 AND phantom_decision_id IS NOT NULL LIMIT 1`,
		target.tenant, smallRun).Scan(&samplePhantom); err != nil {
		t.Fatal(err)
	}
	report.WriteString("\n# Live-only rule changes of one phantom decision (GET .../phantom-decisions/{id}/rule-executions, migration 000051):\n")
	report.WriteString("# one row through the existing partial index on phantom_decision_id; tenant and test run are checked on that row.\n")
	explain(pool, "live-only rule changes of one phantom decision", storepostgres.TestRunComparisonLiveOnlySQLForTests,
		[]string{"test_run_comparisons_phantom_decision_idx"}, samplePhantom, target.tenant, smallRun)
	if out := os.Getenv("TEST_RUN_RETENTION_PLANS_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
