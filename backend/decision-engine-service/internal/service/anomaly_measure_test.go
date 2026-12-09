package service

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

func percentile(samples []time.Duration, p float64) time.Duration {
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

// TestMeasureAnomalyDecisionCost measures, on a real database, what the
// anomaly plumbing adds to a decision: (a) collecting (feature evaluation
// plus one feature-log row in the decision transaction) and (b) serving
// (the same plus anomaly_score from memory), against a baseline tenant with
// the same rule and no feature set; and the feature-log INSERT statement on
// its own inside a transaction. Opt-in: ANOMALY_MEASURE=<decisions per arm>.
func TestMeasureAnomalyDecisionCost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("ANOMALY_MEASURE"))
	if n <= 0 {
		t.Skip("set ANOMALY_MEASURE=<decisions per arm> to measure")
	}
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx := context.Background()
	rule := domainast.Node{Function: ">=", Children: []domainast.Node{anomPayload("amount"), {Constant: 0}}}

	baseline, collecting := uuid.NewString(), uuid.NewString()
	for _, tenant := range []string{baseline, collecting} {
		env.seedTenant(t, tenant)
	}
	env.seedScenarioWithRule(t, baseline, rule)
	env.seedScenarioWithRule(t, collecting, rule)
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(collecting), collecting, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()}); err != nil {
		t.Fatal(err)
	}
	// Serving tenants use production-sized models (200 trees, depth <= 8):
	// the active model plus 0, 1 or 2 shadow candidates (the most an alias
	// can have).
	var version anomaly.FeatureSetVersion
	servingTenant := func(shadows int) string {
		tenant := uuid.NewString()
		env.seedTenant(t, tenant)
		v, _ := setupServingModel(t, env, tenant, "payments_anomaly", 3)
		version = v
		rows := anomalytest.GaussianRows(2000, 4, 17)
		submit := func(seed int64) string {
			raw, _ := anomalytest.Build(v.ID, v.ContentHash, anomaly.Inputs(v.Features), rows, anomalytest.Options{Trees: 200, SampleSize: 256, Seed: seed})
			res, err := env.submitFenced(t, env.svc, tenant, v.ID, raw)
			if err != nil {
				t.Fatal(err)
			}
			return res.Model.ID
		}
		if _, err := env.svc.ActivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: submit(5), Note: "measurement"}); err != nil {
			t.Fatal(err)
		}
		if shadows > 0 {
			if _, err := env.svc.SetAliasTrainingSource(analyst(tenant), tenant, "payments_anomaly", AliasTrainingSourceCommand{FeatureSetID: &v.FeatureSetID}); err != nil {
				t.Fatal(err)
			}
		}
		for k := 0; k < shadows; k++ {
			id := submit(int64(6 + k))
			if k+1 < shadows {
				// A candidate awaiting approval keeps shadowing when a newer
				// one arrives; mark it so (the gate's outcome) directly.
				execOrFatal(t, env.pool, `UPDATE core.anomaly_candidate_evaluations SET status = 'approval_requested', evaluated_at = now()
					WHERE tenant_id = $1 AND model_id = $2`, tenant, id)
			}
		}
		var n int
		if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_models WHERE tenant_id = $1 AND status = 'shadow'`, tenant).Scan(&n); err != nil || n != shadows {
			t.Fatalf("serving tenant has %d shadow models, want %d (%v)", n, shadows, err)
		}
		env.seedScenario(t, tenant, "payments_anomaly")
		return tenant
	}
	serving, shadow1, shadow2 := servingTenant(0), servingTenant(1), servingTenant(2)

	// Run the background loops (generation poll, signal and shadow-score
	// writers) as a process does: the shadow writer's inserts compete with
	// the decisions being measured.
	env.runtime.Start()

	arms := []string{baseline, collecting, serving, shadow1, shadow2}
	names := []string{"baseline (no feature set)", "collecting (evaluate + log)", "serving (evaluate + log + score)",
		"serving + 1 shadow candidate", "serving + 2 shadow candidates"}
	svcs := []*DecisionService{env.decisions(), env.decisions(), env.decisions(), env.decisions(), env.decisions()}
	samples := make([][]time.Duration, len(arms))
	for i := -50; i < n; i++ { // 50 warm-up rounds, arms interleaved
		for a, tenant := range arms {
			id := fmt.Sprintf("m-%d-%d", a, i+1000)
			f := txn(id, float64(10+i%50), 9+i%10, []string{"web", "app"}[i&1])
			start := time.Now()
			if _, err := svcs[a].EvaluateAllLiveScenarios(ctx, tenant, DecisionEvaluationRequest{ObjectID: id, ObjectType: "transactions", Fields: f}); err != nil {
				t.Fatal(err)
			}
			if i >= 0 {
				samples[a] = append(samples[a], time.Since(start))
			}
		}
	}
	for a := range arms {
		t.Logf("%-34s n=%d p50=%v p90=%v p99=%v", names[a], len(samples[a]), percentile(samples[a], .5), percentile(samples[a], .9), percentile(samples[a], .99))
	}
	var logged int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id = ANY($1::uuid[])`, []string{collecting, serving, shadow1, shadow2}).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	t.Logf("feature-log rows written: %d (one per decision)", logged)
	for a, tenant := range []string{shadow1, shadow2} {
		var written int
		// The shadow writer is asynchronous: wait for its flush.
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_shadow_scores WHERE tenant_id = $1`, tenant).Scan(&written); err != nil {
				t.Fatal(err)
			}
			if written >= (a+1)*(n+50) || time.Now().After(deadline) {
				break
			}
		}
		t.Logf("shadow-score rows written for %d shadow(s): %d (want %d)", a+1, written, (a+1)*(n+50))
	}
	m := env.runtime.Metrics()
	t.Logf("shadow writer: queued=%d written=%d dropped=%d write_failures=%d", m.ShadowQueued, m.ShadowWritten, m.ShadowDropped, m.ShadowWriteFailures)

	// The feature-log write on its own, inside a transaction (what the
	// decision transaction pays), against a log already holding the rows
	// above, in three forms, interleaved: the bare INSERT (before the
	// savepoint), the decision path's write (SAVEPOINT, INSERT and RELEASE
	// pipelined in one round trip), and a naive savepoint (three round trips).
	writers := []struct {
		name  string
		write func(tx pgx.Tx, rows []anomaly.LogRow) error
	}{
		{"feature-log INSERT, bare (1 row)", func(tx pgx.Tx, rows []anomaly.LogRow) error {
			return storepostgres.WriteAnomalyFeatureLog(ctx, tx, rows)
		}},
		{"feature-log write, pipelined savepoint", func(tx pgx.Tx, rows []anomaly.LogRow) error {
			return env.registry.WriteFeatureLog(ctx, tx, rows)
		}},
		{"feature-log write, naive savepoint", func(tx pgx.Tx, rows []anomaly.LogRow) error {
			return pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { return storepostgres.WriteAnomalyFeatureLog(ctx, sp, rows) })
		}},
	}
	insert := make([][]time.Duration, len(writers))
	for i := -50; i < n; i++ {
		for w, writer := range writers {
			row := anomaly.LogRow{TenantID: collecting, FeatureSetVersionID: version.ID, EvaluatedAt: time.Now().UTC(), DecisionID: uuid.NewString(),
				ObjectType: "transactions", ObjectID: "direct", ModelRevision: "rev-1", Values: []*float64{ptr(1.5), nil, ptr(0)}}
			err := pgx.BeginFunc(ctx, env.pool, func(tx pgx.Tx) error {
				start := time.Now()
				err := writer.write(tx, []anomaly.LogRow{row})
				if i >= 0 {
					insert[w] = append(insert[w], time.Since(start))
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for w, writer := range writers {
		t.Logf("%-38s n=%d p50=%v p90=%v p99=%v", writer.name+" (in tx)", len(insert[w]), percentile(insert[w], .5), percentile(insert[w], .9), percentile(insert[w], .99))
	}
	var size string
	if err := env.pool.QueryRow(ctx, `SELECT pg_size_pretty(sum(pg_total_relation_size(c.oid))) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = 'core.anomaly_feature_log'::regclass`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	t.Logf("feature-log size after %d rows: %s", logged+n, size)
}

func ptr(v float64) *float64 { return &v }
