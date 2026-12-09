package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// planTracer records the statements a store issues so that the plan test can
// EXPLAIN exactly the production SQL with its arguments.
type planTracer struct {
	mu    sync.Mutex
	stmts []tracedStatement
}

type tracedStatement struct {
	sql  string
	args []any
}

func (p *planTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stmts = append(p.stmts, tracedStatement{d.SQL, d.Args})
	return ctx
}

func (p *planTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (p *planTracer) take() []tracedStatement {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.stmts
	p.stmts = nil
	return out
}

// TestRulePerformanceQueryPlans seeds a representative volume and records the
// plans and timings of the rule performance reads and of one hour's fold in
// RULE_PERFORMANCE_PLANS (a file path). Skipped unless that variable is set.
//
// Volume (target tenant): 5 scenarios x 20 rules; 90 days of hourly rule
// buckets (216,000 rows) and anomaly buckets (2 aliases x 5 bands, 108,000
// rows); 100,000 case-linked decisions (facts + case states) over 90 days in
// the measured scenario and 100,000 in the others; 3 hours of raw decisions
// (6,000 per hour, 20 rule executions each = 360,000 rows) for the fold. Two
// other tenants carry the same rollup volume.
func TestRulePerformanceQueryPlans(t *testing.T) {
	out := os.Getenv("RULE_PERFORMANCE_PLANS")
	if out == "" {
		t.Skip("set RULE_PERFORMANCE_PLANS to an output file to record query plans")
	}
	pool, databaseURL := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	tenant := uuid.NewString()
	f := newRPFixture(t, pool, tenant, 20)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	exec(`SET statement_timeout = 0`)
	tenants := []string{tenant, uuid.NewString(), uuid.NewString()}
	for ti, tn := range tenants {
		scenarios := []string{}
		for s := 0; s < 5; s++ {
			if ti == 0 && s == 0 {
				scenarios = append(scenarios, f.scenario)
			} else {
				scenarios = append(scenarios, uuid.NewString())
			}
		}
		for si, sc := range scenarios {
			rules := []string{}
			for r := 0; r < 20; r++ {
				if ti == 0 && si == 0 {
					rules = append(rules, f.rules[r])
				} else {
					rules = append(rules, uuid.NewString())
				}
			}
			exec(`INSERT INTO core.rule_performance_hourly
SELECT $1::uuid, $2::uuid, r::uuid, h, 1000, 30 + (extract(hour from h))::int, 0, 0, 5, 15, 5, 5
FROM unnest($3::text[]) r, generate_series($4::timestamptz - interval '90 days', $4::timestamptz - interval '1 hour', interval '1 hour') h`,
				tn, sc, rules, now.Truncate(time.Hour).Add(-time.Hour))
			exec(`INSERT INTO core.rule_performance_anomaly_hourly
SELECT $1::uuid, $2::uuid, a, b, h, 100, 60, 25, 10, 5
FROM unnest(ARRAY['iforest','gbm']) a, unnest(ARRAY['no_score','0_49','50_69','70_89','90_100']) b,
     generate_series($3::timestamptz - interval '90 days', $3::timestamptz - interval '1 hour', interval '1 hour') h`,
				tn, sc, now.Truncate(time.Hour).Add(-time.Hour))
			if ti == 0 && si <= 1 {
				// 100,000 case-linked decisions; ~3 decisions per case; each
				// hits 1-3 of the scenario's rules; 70% closed.
				exec(`WITH d AS (
  SELECT g, gen_random_uuid() AS id, $4::timestamptz - (g * interval '77 seconds') AS at FROM generate_series(1, 100000) g)
, ins AS (INSERT INTO core.case_decision_facts
  SELECT $1::uuid, d.id, $2::uuid, d.at, 'review',
    ARRAY[($3::uuid[])[1 + g % 20], ($3::uuid[])[1 + (g * 7) % 20]]::uuid[],
    jsonb_build_object('iforest', (g % 101)), now() FROM d RETURNING decision_id)
INSERT INTO core.case_training_states (tenant_id, decision_id, last_sequence, last_event_id, case_id, event, case_status, outcome, occurred_at, exclusion_effect, decision_found, updated_at)
SELECT $1::uuid, d.id, g, gen_random_uuid(), md5($2::text || (g / 3)::text)::uuid,
  CASE WHEN (g / 3) % 10 < 7 THEN 'closed' ELSE 'linked' END,
  CASE WHEN (g / 3) % 10 < 7 THEN 'closed' ELSE 'open' END,
  CASE WHEN (g / 3) % 10 < 4 THEN 'confirmed_risk' WHEN (g / 3) % 10 < 6 THEN 'false_positive' WHEN (g / 3) % 10 < 7 THEN 'valuable_alert' END,
  d.at, 'active', true, d.at FROM d`, tn, sc, rules, now.Add(-time.Hour))
			}
		}
	}
	// Raw decisions for the fold measurement: 3 hours x 6,000 decisions x 20 rules.
	foldHour := now.Add(-3 * time.Hour).Truncate(time.Hour)
	exec(`WITH d AS (
  INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, created_at, anomaly_lineage)
  SELECT gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, 'o' || g, 'payments',
    (ARRAY['approve','review','block_and_review','decline'])[1 + g % 4], 0, $4::timestamptz + (g * interval '0.6 seconds'),
    jsonb_build_object('models', jsonb_build_array(jsonb_build_object('alias', 'iforest', 'score', g % 101)))
  FROM generate_series(0, 17999) g RETURNING id, created_at)
INSERT INTO core.rule_executions (id, decision_id, rule_id, rule_name, outcome, created_at)
SELECT gen_random_uuid(), d.id, r, 'rule', CASE WHEN random() < 0.05 THEN 'hit' ELSE 'no_hit' END, d.created_at
FROM d, unnest($5::uuid[]) r`, tenant, f.scenario, f.iteration, foldHour, f.rules)
	exec(`ANALYZE`)
	// The rollup state: folded up to foldHour so that one run folds three hours.
	exec(`INSERT INTO core.rule_performance_rollup_state VALUES ($1, $2::timestamptz - interval '90 days', $2, $3)`, tenant, foldHour, now)
	exec(`DELETE FROM core.rule_performance_hourly WHERE tenant_id = $1 AND bucket_start >= $2`, tenant, foldHour)

	tracer := &planTracer{}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = tracer
	// riskIntegrationPool's URL names the admin database; use the test one.
	var dbName string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = dbName
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()

	var report strings.Builder
	fmt.Fprintf(&report, "Rule performance query plans (TestRulePerformanceQueryPlans, PostgreSQL %s)\n", serverVersion(t, pool))
	fmt.Fprintf(&report, "Volume: see the test doc comment. EXPLAIN sessions use work_mem 32MB (as the case outcome read). Recorded %s on a shared, loaded development machine: timings are indicative only.\n\n", time.Now().UTC().Format(time.RFC3339))

	// Fold: one run folds the three seeded hours (3 folds).
	started := time.Now()
	rollup := rpRollup(traced, now)
	result, err := rollup.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&report, "== Rollup run: %+v in %s (18,000 decisions, 360,000 rule executions)\n\n", result, time.Since(started).Round(time.Millisecond))
	tracer.take()

	// EXPLAIN on one session with the work_mem the case outcome read sets.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SET work_mem = '32MB'`); err != nil {
		t.Fatal(err)
	}
	perf := rpService(traced, now)
	readCtx := rpReaderContext(tenant, "scenarios:read", "decisions:read")
	for _, days := range []int{7, 30, 90} {
		started := time.Now()
		if _, err := perf.Scenario(readCtx, tenant, f.scenario, days); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&report, "== Scenario read, window_days=%d: %s end to end (service, warm)\n", days, time.Since(started).Round(time.Millisecond))
		stmts := tracer.take()
		if days == 90 {
			explainAll(t, ctx, conn, &report, stmts)
		}
	}
	started = time.Now()
	if _, err := perf.Rule(readCtx, tenant, f.scenario, f.rules[3], 90); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&report, "== Rule read, window_days=90: %s end to end (service, warm)\n", time.Since(started).Round(time.Millisecond))
	explainAll(t, ctx, conn, &report, tracer.take())

	// Fold statements: re-plan one hour's fold inside a rolled-back transaction.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE core.rule_performance_rollup_state SET rolled_up_to = $2 WHERE tenant_id = $1`, tenant, foldHour); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"rule_performance_hourly", "rule_performance_anomaly_hourly"} {
		var sql string
		for _, s := range storepostgres.RulePerformanceFoldStatements() {
			if strings.Contains(s, "INSERT INTO core."+q+"\n") {
				sql = s
			}
		}
		explainOne(t, ctx, tx, &report, "fold "+q+" (one hour, 6,000 decisions)", sql, []any{tenant, foldHour, foldHour.Add(time.Hour)})
	}
	if err := os.WriteFile(out, []byte(report.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func serverVersion(t *testing.T, pool *pgxpool.Pool) string {
	var v string
	if err := pool.QueryRow(context.Background(), `SHOW server_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

type explainer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func explainAll(t *testing.T, ctx context.Context, q explainer, report *strings.Builder, stmts []tracedStatement) {
	for _, s := range stmts {
		if !strings.Contains(s.sql, "core.") {
			continue
		}
		explainOne(t, ctx, q, report, "", s.sql, s.args)
	}
}

func explainOne(t *testing.T, ctx context.Context, q explainer, report *strings.Builder, label, sql string, args []any) {
	t.Helper()
	rows, err := q.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+sql, args...)
	if err != nil {
		t.Fatalf("explain %v\n%s", err, sql)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if label != "" {
		fmt.Fprintf(report, "-- %s\n", label)
	}
	fmt.Fprintf(report, "-- SQL:\n%s\n-- Plan:\n%s\n\n", strings.TrimSpace(sql), strings.Join(lines, "\n"))
}
