package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ruleperf"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// All tests in this file require DECISION_ENGINE_TEST_DATABASE_URL and run in
// a freshly created disposable database (riskIntegrationPool).

type rpFixture struct {
	pool      *pgxpool.Pool
	tenant    string
	scenario  string
	iteration string
	rules     []string
}

// newRPFixture creates a scenario with a live iteration and n rules.
func newRPFixture(t *testing.T, pool *pgxpool.Pool, tenant string, n int) rpFixture {
	t.Helper()
	ctx := context.Background()
	f := rpFixture{pool: pool, tenant: tenant, scenario: uuid.NewString(), iteration: uuid.NewString()}
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at) VALUES ($1,$2,$3,'payments',$4,$4)`,
		f.scenario, tenant, "rp-"+f.scenario[:8], at); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, created_at) VALUES ($1,$2,$3,1,'committed',$4)`,
		f.iteration, f.scenario, tenant, at); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE core.scenarios SET live_iteration_id = $1 WHERE id = $2`, f.iteration, f.scenario); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO core.rules (id, iteration_id, tenant_id, display_order, name, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$6)`,
			id, f.iteration, tenant, i, "rule "+string(rune('A'+i)), at); err != nil {
			t.Fatal(err)
		}
		f.rules = append(f.rules, id)
	}
	return f
}

// decision inserts a decision created at `at` whose rules in hits hit (the
// others did not) and returns its id. lineage may be nil.
func (f rpFixture) decision(t *testing.T, at time.Time, outcome string, hits map[string]bool, lineage any) string {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	var raw []byte
	if lineage != nil {
		var err error
		if raw, err = json.Marshal(lineage); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, score, created_at, anomaly_lineage)
VALUES ($1,$2,$3,$4,$5,'payments',$6,0,$7,$8)`, id, f.tenant, f.scenario, f.iteration, "obj-"+id[:8], outcome, at, raw); err != nil {
		t.Fatal(err)
	}
	for i, rule := range f.rules {
		result := "no_hit"
		if hits[rule] {
			result = "hit"
		}
		if _, err := f.pool.Exec(ctx, `INSERT INTO core.rule_executions (id, decision_id, rule_id, rule_name, outcome, created_at) VALUES ($1,$2,$3,$4,$5,$6)`,
			uuid.NewString(), id, rule, "rule", result, at.Add(time.Duration(i)*time.Microsecond)); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func rpReaderContext(tenant string, caps ...string) context.Context {
	m := map[string]bool{}
	for _, c := range caps {
		m[c] = true
	}
	return auth.WithTestPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalUser, Subject: "analyst", TenantID: uuid.MustParse(tenant), Capabilities: m})
}

func rpRollup(pool *pgxpool.Pool, now time.Time) RulePerformanceRollupService {
	return RulePerformanceRollupService{Store: storepostgres.RulePerformanceStore{DB: pool}, Clock: caseClock{now}, Lag: 10 * time.Minute,
		BackfillDays: 30, MaxFoldsPerTenant: 1000, RetentionDays: 100, PruneBatch: 1000}
}

func rpService(pool *pgxpool.Pool, now time.Time) RulePerformanceService {
	return RulePerformanceService{Reader: storepostgres.RulePerformanceStore{DB: pool}, Clock: caseClock{now}}
}

func ruleByID(t *testing.T, rules []RulePerformanceRule, id string) RulePerformanceRule {
	t.Helper()
	for _, r := range rules {
		if r.Meta.RuleID == id {
			return r
		}
	}
	t.Fatalf("rule %s missing from %+v", id, rules)
	return RulePerformanceRule{}
}

func TestIntegrationRulePerformanceRollupCountingRuleAndIsolation(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	tenant, other := uuid.NewString(), uuid.NewString()
	f := newRPFixture(t, pool, tenant, 3)
	g := newRPFixture(t, pool, other, 1)
	r1, r2, r3 := f.rules[0], f.rules[1], f.rules[2]
	h := now.Add(-5 * time.Hour).Truncate(time.Hour)
	score := 95.0
	lineage := map[string]any{"models": []map[string]any{{"alias": "iforest", "score": score}, {"alias": "gbm", "null_reason": "no_active_model"}}}

	d1 := f.decision(t, h.Add(5*time.Minute), "decline", map[string]bool{r1: true, r2: true}, lineage)
	d2 := f.decision(t, h.Add(10*time.Minute), "review", map[string]bool{r1: true}, nil)
	d3 := f.decision(t, h.Add(70*time.Minute), "review", map[string]bool{r2: true}, nil)
	_ = f.decision(t, h.Add(80*time.Minute), "approve", map[string]bool{}, nil)
	d5 := f.decision(t, h.Add(90*time.Minute), "review", map[string]bool{r3: true}, nil)
	// After the watermark (hour not yet folded because of the lag): excluded.
	late := f.decision(t, now.Add(-2*time.Minute), "decline", map[string]bool{r1: true}, nil)
	// Other tenant, same hour.
	od := g.decision(t, h.Add(5*time.Minute), "decline", map[string]bool{g.rules[0]: true}, nil)

	// Case A: d1 and d2, closed confirmed_risk. Case B: d3, open. d5 was linked
	// then transferred away (unlinked). The late decision is in case A too.
	caseA, caseB, caseC := uuid.NewString(), uuid.NewString(), uuid.NewString()
	svc := newCaseTrainingService(pool)
	seq := int64(0)
	next := func() int64 { seq++; return seq }
	for _, d := range []string{d1, d2, late} {
		applyCase(t, svc, caseEvent(tenant, d, caseA, next(), "linked", "open", ""))
	}
	applyCase(t, svc, caseEvent(tenant, d3, caseB, next(), "linked", "open", ""))
	applyCase(t, svc, caseEvent(tenant, d5, caseC, next(), "linked", "open", ""))
	applyCase(t, svc, caseEvent(tenant, d5, caseC, next(), "unlinked", "", ""))
	for _, d := range []string{d1, d2, late} {
		applyCase(t, svc, caseEvent(tenant, d, caseA, next(), "closed", "closed", "confirmed_risk"))
	}
	// The other tenant's case uses the same case id as case A.
	applyCase(t, svc, caseEvent(other, od, caseA, next(), "closed", "closed", "false_positive"))

	result, err := rpRollup(pool, now).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Tenants != 2 || result.Behind != 0 {
		t.Fatalf("rollup result %+v", result)
	}
	// A second run folds nothing new: the watermark is at the target.
	again, err := rpRollup(pool, now).Run(ctx)
	if err != nil || again.Folds != 0 {
		t.Fatalf("second run %+v %v", again, err)
	}
	var watermark time.Time
	if err := pool.QueryRow(ctx, `SELECT rolled_up_to FROM core.rule_performance_rollup_state WHERE tenant_id = $1`, tenant).Scan(&watermark); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-10 * time.Minute).Truncate(time.Hour); !watermark.Equal(want) {
		t.Fatalf("watermark %s, want %s", watermark, want)
	}

	perf := rpService(pool, now)
	got, err := perf.Scenario(rpReaderContext(tenant, "scenarios:read", "decisions:read"), tenant, f.scenario, 7)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Window.To.Equal(watermark) || got.Window.Complete() != true {
		t.Fatalf("window %+v", got.Window)
	}
	a := ruleByID(t, got.Rules, r1)
	// Executions: d1..d5 (late is after the watermark).
	if a.Counts.Executions != 5 || a.Counts.Hits != 2 || a.Counts.Decline != 1 || a.Counts.Review != 1 || !a.Meta.Live || a.Meta.Name != "rule A" {
		t.Fatalf("r1 counts %+v meta %+v", a.Counts, a.Meta)
	}
	// Case A counted once for r1 although two of its decisions hit r1.
	if a.Outcomes.Cases != 1 || a.Outcomes.DecisionsInCases != 2 || a.Outcomes.ConfirmedRisk != 1 || a.Outcomes.Open != 0 {
		t.Fatalf("r1 outcomes %+v", a.Outcomes)
	}
	b := ruleByID(t, got.Rules, r2)
	if b.Counts.Hits != 2 || b.Outcomes.Cases != 2 || b.Outcomes.ConfirmedRisk != 1 || b.Outcomes.Open != 1 || b.Outcomes.DecisionsInCases != 2 {
		t.Fatalf("r2 %+v %+v", b.Counts, b.Outcomes)
	}
	c := ruleByID(t, got.Rules, r3)
	// d5 was unlinked: no case outcome.
	if c.Counts.Hits != 1 || c.Outcomes.Cases != 0 {
		t.Fatalf("r3 %+v %+v", c.Counts, c.Outcomes)
	}
	if p, status := a.Outcomes.Precision(); p != nil || status != ruleperf.PrecisionInsufficientSample {
		t.Fatalf("small sample precision %v %s", p, status)
	}
	// Totals: cases A and B.
	if got.Totals.Cases != 2 || got.Totals.DecisionsInCases != 3 {
		t.Fatalf("totals %+v", got.Totals)
	}
	var band90, noScore *RulePerformanceBand
	for i := range got.Anomaly {
		switch {
		case got.Anomaly[i].Alias == "iforest" && got.Anomaly[i].Band == "90_100":
			band90 = &got.Anomaly[i]
		case got.Anomaly[i].Alias == "gbm" && got.Anomaly[i].Band == "no_score":
			noScore = &got.Anomaly[i]
		}
	}
	if band90 == nil || band90.Counts.Executions != 1 || band90.Counts.Decline != 1 || band90.Outcomes.Cases != 1 || band90.Outcomes.ConfirmedRisk != 1 {
		t.Fatalf("anomaly bands %+v", got.Anomaly)
	}
	if noScore == nil || noScore.Counts.Executions != 1 {
		t.Fatalf("no_score band %+v", got.Anomaly)
	}

	// Rule read and daily series.
	one, err := perf.Rule(rpReaderContext(tenant, "scenarios:read", "decisions:read"), tenant, f.scenario, r1, 7)
	if err != nil || one.Rule.Counts.Hits != 2 || one.Rule.Outcomes.Cases != 1 || len(one.Daily) != 1 || one.Daily[0].Hits != 2 {
		t.Fatalf("rule read %+v %v", one, err)
	}

	// Reopening case A: it counts as open again (history is case-manager's).
	for _, d := range []string{d1, d2, late} {
		applyCase(t, svc, caseEvent(tenant, d, caseA, next(), "reopened", "open", ""))
	}
	got, err = perf.Scenario(rpReaderContext(tenant, "scenarios:read", "decisions:read"), tenant, f.scenario, 7)
	if err != nil {
		t.Fatal(err)
	}
	if a := ruleByID(t, got.Rules, r1); a.Outcomes.Open != 1 || a.Outcomes.ConfirmedRisk != 0 {
		t.Fatalf("after reopen %+v", a.Outcomes)
	}

	t.Run("tenant isolation", func(t *testing.T) {
		o, err := perf.Scenario(rpReaderContext(other, "scenarios:read", "decisions:read"), other, g.scenario, 7)
		if err != nil {
			t.Fatal(err)
		}
		r := ruleByID(t, o.Rules, g.rules[0])
		if r.Counts.Hits != 1 || r.Outcomes.Cases != 1 || r.Outcomes.FalsePositive != 1 || r.Outcomes.ConfirmedRisk != 0 {
			t.Fatalf("other tenant %+v %+v", r.Counts, r.Outcomes)
		}
		// The tenant's own scenario is not visible to the other tenant.
		if _, err := perf.Scenario(rpReaderContext(other, "scenarios:read", "decisions:read"), other, f.scenario, 7); !errors.Is(err, ErrRulePerformanceNotFound) {
			t.Fatalf("cross-tenant scenario: %v", err)
		}
		if _, err := perf.Rule(rpReaderContext(tenant, "scenarios:read", "decisions:read"), tenant, f.scenario, g.rules[0], 7); !errors.Is(err, ErrRulePerformanceNotFound) {
			t.Fatalf("cross-tenant rule: %v", err)
		}
		// A principal of one tenant cannot read another tenant's path.
		if _, err := perf.Scenario(rpReaderContext(other, "scenarios:read", "decisions:read"), tenant, f.scenario, 7); err == nil {
			t.Fatal("principal tenant mismatch accepted")
		}
	})
	t.Run("decisions:read required", func(t *testing.T) {
		var authErr *auth.Error
		if _, err := perf.Scenario(rpReaderContext(tenant, "scenarios:read"), tenant, f.scenario, 7); !errors.As(err, &authErr) || authErr.Code != 403 {
			t.Fatalf("without decisions:read: %v", err)
		}
	})
}

func TestIntegrationRulePerformancePrecisionThresholdAndBackfill(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	tenant := uuid.NewString()
	f := newRPFixture(t, pool, tenant, 1)
	rule := f.rules[0]
	svc := newCaseTrainingService(pool)
	seq := int64(0)
	// 15 confirmed + 5 false positive = 20 resolved, one decision per case,
	// spread over 3 days; plus 2 valuable alerts outside the denominator.
	outcomes := make([]string, 0, 22)
	for i := 0; i < 15; i++ {
		outcomes = append(outcomes, "confirmed_risk")
	}
	for i := 0; i < 5; i++ {
		outcomes = append(outcomes, "false_positive")
	}
	outcomes = append(outcomes, "valuable_alert", "valuable_alert")
	for i, o := range outcomes {
		at := now.Add(-time.Duration(2+i*3) * time.Hour)
		d := f.decision(t, at, "review", map[string]bool{rule: true}, nil)
		seq++
		applyCase(t, svc, caseEvent(tenant, d, uuid.NewString(), seq, "closed", "closed", o))
	}
	// Decision 40 days old: outside a 30-day window, inside a 90-day one.
	old := f.decision(t, now.Add(-40*24*time.Hour), "review", map[string]bool{rule: true}, nil)
	seq++
	applyCase(t, svc, caseEvent(tenant, old, uuid.NewString(), seq, "closed", "closed", "false_positive"))

	// Bounded folds per run: backfill of 30 days needs several runs.
	rollup := rpRollup(pool, now)
	rollup.MaxFoldsPerTenant = 5
	first, err := rollup.Run(ctx)
	if err != nil || first.Behind != 1 {
		t.Fatalf("first bounded run %+v %v", first, err)
	}
	for i := 0; i < 20; i++ {
		r, err := rollup.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if r.Behind == 0 {
			break
		}
	}
	perf := rpService(pool, now)
	readCtx := rpReaderContext(tenant, "scenarios:read", "decisions:read")
	got, err := perf.Rule(readCtx, tenant, f.scenario, rule, 30)
	if err != nil {
		t.Fatal(err)
	}
	o := got.Rule.Outcomes
	p, status := o.Precision()
	if o.Resolved() != 20 || o.ValuableAlert != 2 || status != ruleperf.PrecisionOK || p == nil || *p != 0.75 {
		t.Fatalf("outcomes %+v precision %v %s", o, p, status)
	}
	// The rollup started BackfillDays (30) back: a 90-day window is reported
	// incomplete and the 40-day-old decision is not counted.
	wide, err := perf.Rule(readCtx, tenant, f.scenario, rule, 90)
	if err != nil {
		t.Fatal(err)
	}
	if wide.Window.Complete() || wide.Rule.Counts.Hits != 22 {
		t.Fatalf("90-day window %+v hits %d", wide.Window, wide.Rule.Counts.Hits)
	}
	// Case outcomes are read over the same covered range as the counts, so
	// the 40-day-old false positive is excluded too.
	if wide.Rule.Outcomes.FalsePositive != 5 {
		t.Fatalf("90-day case outcomes %+v", wide.Rule.Outcomes)
	}
}

func TestIntegrationRulePerformanceMigrationBackfillsFacts(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	f := newRPFixture(t, pool, tenant, 2)
	d := f.decision(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), "decline", map[string]bool{f.rules[1]: true}, nil)
	applyCase(t, newCaseTrainingService(pool), caseEvent(tenant, d, uuid.NewString(), 1, "linked", "open", ""))
	// Re-run the migration's backfill as a pre-000059 database would: drop
	// the facts and re-apply the up migration's INSERT through down/up.
	runSQLFile(t, pool, "000059_rule_performance.down.sql")
	runSQLFile(t, pool, "000059_rule_performance.up.sql")
	var hits []string
	if err := pool.QueryRow(ctx, `SELECT hit_rule_ids::text[] FROM core.case_decision_facts WHERE tenant_id = $1 AND decision_id = $2`, tenant, d).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0] != f.rules[1] {
		t.Fatalf("backfilled hits %v", hits)
	}
}

func runSQLFile(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), string(raw)); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}
