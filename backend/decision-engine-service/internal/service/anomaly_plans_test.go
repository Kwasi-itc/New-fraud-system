package service

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// AnomalyTrainerBatchSQL is the trainer's documented read of the feature log
// contract: one version, a bounded evaluated_at window, keyset order on the
// primary key. README "Anomaly model plumbing" documents it.
const AnomalyTrainerBatchSQL = `SELECT decision_id, evaluated_at, object_id, model_revision, feature_values, excluded
FROM core.anomaly_feature_log_v1
WHERE tenant_id = $1 AND feature_set_version_id = $2
  AND evaluated_at >= $3 AND evaluated_at < $4
  AND (evaluated_at, decision_id) > ($5, $6::uuid)
ORDER BY tenant_id, feature_set_version_id, evaluated_at, decision_id
LIMIT 5000`

// TestIntegrationAnomalyQueryPlans pins the access path of every new
// registry, engine-poll, decision-path (feature-log insert) and trainer read
// on a representative fixture. Set ANOMALY_PLANS_OUT to write the report.
func TestIntegrationAnomalyQueryPlans(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx := context.Background()
	pool := env.pool
	tenant := env.tenant
	const cloneTenants, logRows, otherLogRows, decisionsForTenant = 1000, 200000, 200000, 200000

	// Target tenant through the service: one serving version, an alias with
	// history, 30 models.
	version, models := setupServingModel(t, env, tenant, "payments_anomaly", 41)
	rows := anomalytest.GaussianRows(64, 4, 7)
	for i := 0; i < 27; i++ {
		raw, _ := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), rows, anomalytest.Options{Trees: 4, SampleSize: 16, Seed: int64(100 + i)})
		res, err := env.submitFenced(t, env.svc, tenant, version.ID, raw)
		if err != nil {
			t.Fatal(err)
		}
		models = append(models, res.Model.ID)
	}
	for _, id := range models[:10] {
		if _, err := env.svc.ActivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: id, Note: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	// Clone the tenant's base registry rows into 1,000 other tenants (ids are
	// unique per tenant): 30 models with the 30 training requests they
	// answered, 11 alias events, one version and alias each.
	execOrFatal(t, pool, `CREATE TEMP TABLE clone_tenants AS SELECT gen_random_uuid() AS tenant_id FROM generate_series(1, $1::int)`, cloneTenants)
	for _, table := range []string{"anomaly_registry_state", "anomaly_feature_sets", "anomaly_feature_set_versions", "anomaly_feature_set_bindings",
		"anomaly_training_requests", "anomaly_models", "anomaly_aliases", "anomaly_promotion_approvals", "anomaly_alias_events"} {
		// Cloned requests drop result_model_id (it references the models,
		// which are cloned after them).
		override := `'tenant_id', c.tenant_id`
		if table == "anomaly_training_requests" {
			override += `, 'result_model_id', NULL`
		}
		execOrFatal(t, pool, fmt.Sprintf(`INSERT INTO core.%[1]s
			SELECT (jsonb_populate_record(NULL::core.%[1]s, to_jsonb(x) || jsonb_build_object(%[2]s))).*
			FROM core.%[1]s x CROSS JOIN clone_tenants c WHERE x.tenant_id = $1`, table, override), tenant)
	}
	// Feature set metadata history: 300 updates of the tenant's set and 5
	// of every clone's.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_feature_set_events (tenant_id, feature_set_id, revision, action, previous_name, name, actor_type, actor_id, created_at)
		SELECT s.tenant_id, s.id, n, 'metadata_updated', s.name, s.name, 'user', 'analyst', now() - n * interval '1 hour'
		FROM core.anomaly_feature_sets s CROSS JOIN generate_series(2, CASE WHEN s.tenant_id = $1 THEN 301 ELSE 6 END) n`, tenant)
	// The target tenant then grows a long history: 600 models on the version
	// (a year of twice-daily retraining), 500 more alias events, 5,000 signals
	// (10% open); other tenants get 20 signals each. The copies carry no
	// training request (one accepted model per request; the plans read
	// models by version, alias and status, not by request).
	execOrFatal(t, pool, `INSERT INTO core.anomaly_models
		SELECT (jsonb_populate_record(NULL::core.anomaly_models, to_jsonb(m) || jsonb_build_object('id', gen_random_uuid(), 'submission_id', gen_random_uuid(),
		        'training_request_id', NULL, 'status', 'retired', 'submitted_at', now() - n * interval '12 hours'))).*
		FROM (SELECT * FROM core.anomaly_models WHERE tenant_id = $1 AND id = $2) m CROSS JOIN generate_series(1, 570) n`, tenant, models[len(models)-1])
	execOrFatal(t, pool, `INSERT INTO core.anomaly_alias_events (tenant_id, id, alias_id, revision, action, actor_type, actor_id, reason, created_at)
		SELECT a.tenant_id, gen_random_uuid(), a.id, a.revision + n, 'deactivate', 'user', 'ops', 'fixture', now()
		FROM core.anomaly_aliases a CROSS JOIN generate_series(1, 500) n WHERE a.tenant_id = $1`, tenant)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_signals (tenant_id, id, kind, subject_type, subject_id, model_revision, first_seen_at, last_seen_at, occurrences, resolved_at, resolved_by)
		SELECT $1, gen_random_uuid(), 'artifact_load_failed', 'model', 'm-' || n, '', now() - n * interval '1 minute', now() - n * interval '1 minute', 1,
		       CASE WHEN n % 10 = 0 THEN NULL ELSE now() END, CASE WHEN n % 10 = 0 THEN NULL ELSE 'ops' END
		FROM generate_series(1, 5000) n`, tenant)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_signals (tenant_id, id, kind, subject_type, subject_id, model_revision, first_seen_at, last_seen_at, occurrences, resolved_at, resolved_by)
		SELECT c.tenant_id, gen_random_uuid(), 'artifact_load_failed', 'model', 'm-' || n, '', now() - n * interval '1 minute', now() - n * interval '1 minute', 1, now(), 'ops'
		FROM clone_tenants c CROSS JOIN generate_series(1, 20) n`)

	// Feature log: today's partition holds the tenant's 200,000 vectors over
	// the last 20 hours plus 200,000 of 200 other tenants; decisions exist for
	// the tenant's vectors (the period-exclusion join reads them).
	scenarioID := env.seedScenario(t, tenant, "payments_anomaly")
	execOrFatal(t, pool, `CREATE TEMP TABLE fixture_log AS
		SELECT gen_random_uuid() AS decision_id, (date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + make_interval(secs => n * 0.36) AS evaluated_at, n
		FROM generate_series(1, $1::int) n`, logRows)
	execOrFatal(t, pool, `INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, created_at, request_body)
		SELECT f.decision_id, $1, $2, i.id, 'tx-' || f.n, 'transactions', 'approve', f.evaluated_at,
		       jsonb_build_object('fields', jsonb_build_object('object_id', 'tx-' || f.n, 'account_id', 'acct-' || (f.n % 5000), 'created_at', f.evaluated_at))
		FROM fixture_log f CROSS JOIN LATERAL (SELECT id FROM core.scenario_iterations WHERE scenario_id = $2 LIMIT 1) i
		WHERE f.n <= $3`, tenant, scenarioID, decisionsForTenant)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_feature_log (tenant_id, feature_set_version_id, evaluated_at, decision_id, object_type, object_id, model_revision, feature_values)
		SELECT $1, $2, evaluated_at, decision_id, 'transactions', 'tx-' || n, 'rev-1', ARRAY[n % 500, n % 24, n % 2]::float8[] FROM fixture_log`, tenant, version.ID)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_feature_log (tenant_id, feature_set_version_id, evaluated_at, decision_id, object_type, object_id, model_revision, feature_values)
		SELECT c.tenant_id, $2, f.evaluated_at, gen_random_uuid(), 'transactions', 'tx-' || f.n, 'rev-1', ARRAY[1, 2, 0]::float8[]
		FROM fixture_log f JOIN (SELECT tenant_id, row_number() OVER () AS k FROM clone_tenants LIMIT 200) c ON c.k = 1 + f.n % 200
		WHERE f.n <= $1`, otherLogRows, version.ID)
	// Training exclusions: 5,000 record and 100 account-period rows.
	execOrFatal(t, pool, `INSERT INTO core.training_exclusions (tenant_id, id, scope, object_type, object_id, source, source_ref, reason_code, note, actor_id, request_hash, excluded_at)
		SELECT $1, gen_random_uuid(), 'record', 'transactions', 'tx-' || (n * 37), 'manual', gen_random_uuid()::text, 'confirmed_fraud', 'fixture', 'analyst', 'h', now()
		FROM generate_series(1, 5000) n`, tenant)
	execOrFatal(t, pool, `INSERT INTO core.training_exclusions (tenant_id, id, scope, object_type, entity_field, entity_value, time_field, period_start, period_end, source, source_ref, reason_code, note, actor_id, request_hash, excluded_at)
		SELECT $1, gen_random_uuid(), 'entity_period', 'transactions', 'account_id', 'acct-' || n, 'created_at', now() - interval '1 day', now(), 'account_period', gen_random_uuid()::text, 'account_takeover', 'fixture', 'analyst', 'h', now()
		FROM generate_series(1, 100) n`, tenant)
	// Other tenants' record exclusions (decision outcomes and reviews accrue
	// one per declined or reviewed record): 300 each.
	execOrFatal(t, pool, `INSERT INTO core.training_exclusions (tenant_id, id, scope, object_type, object_id, source, source_ref, reason_code, note, actor_id, request_hash, excluded_at)
		SELECT c.tenant_id, gen_random_uuid(), 'record', 'transactions', 'tx-' || n, 'manual', gen_random_uuid()::text, 'confirmed_fraud', 'fixture', 'analyst', 'h', now()
		FROM clone_tenants c CROSS JOIN generate_series(1, 300) n`)
	candidateID := seedPromotionPlanFixture(t, env, version, models[0])
	execOrFatal(t, pool, `ANALYZE`)

	var report strings.Builder
	counts := map[string]int64{}
	for _, table := range []string{"anomaly_feature_set_versions", "anomaly_feature_set_events", "anomaly_models", "anomaly_aliases", "anomaly_alias_events", "anomaly_signals", "anomaly_registry_state", "anomaly_feature_log", "decisions", "training_exclusions",
		"anomaly_training_requests", "anomaly_candidate_evaluations", "anomaly_shadow_scores", "anomaly_promotion_approvals",
		"anomaly_feature_backfills", "anomaly_training_settings"} {
		var n int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.`+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		counts[table] = n
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(&report, "fixture:")
	for _, k := range keys {
		fmt.Fprintf(&report, " %s=%d", k, counts[k])
	}
	report.WriteString("\n")

	explainOn := func(q interface {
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
		for _, relation := range []string{"anomaly_feature_set_versions", "anomaly_feature_sets", "anomaly_feature_set_bindings", "anomaly_models",
			"anomaly_aliases", "anomaly_alias_events", "anomaly_signals", "anomaly_registry_state", "decisions", "training_exclusions",
			"anomaly_training_requests", "anomaly_candidate_evaluations", "anomaly_promotion_approvals", "anomaly_feature_backfills",
			"anomaly_training_settings", "anomaly_feature_set_events"} {
			if relation == "anomaly_registry_state" && strings.HasPrefix(label, "generations poll") {
				continue
			}
			if seqScans(lines, "Seq Scan on "+relation+" ") {
				t.Errorf("%s scans %s sequentially", label, relation)
			}
		}
		if seqScans(lines, "Seq Scan on anomaly_feature_log_p") {
			t.Errorf("%s scans a feature-log partition sequentially", label)
		}
		if seqScans(lines, "Seq Scan on anomaly_shadow_scores_p") {
			t.Errorf("%s scans a shadow-score partition sequentially", label)
		}
		for _, index := range mustUse {
			if !strings.Contains(plan, index) {
				t.Errorf("%s does not use %s", label, index)
			}
		}
	}
	explain := func(label, sql string, mustUse []string, args ...any) {
		t.Helper()
		explainOn(pool, label, sql, mustUse, args...)
	}
	// Writes are explained inside a transaction that is rolled back, so
	// EXPLAIN ANALYZE leaves the fixture unchanged.
	explainRollback := func(label, sql string, mustUse []string, args ...any) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		explainOn(tx, label, sql, mustUse, args...)
	}
	q := storepostgres.AnomalyQuerySQLForTests
	alias, err := env.svc.GetAlias(approver(tenant), tenant, "payments_anomaly")
	if err != nil {
		t.Fatal(err)
	}
	someTenants := []string{tenant}
	tenantRows, err := pool.Query(ctx, `SELECT tenant_id::text FROM clone_tenants LIMIT 199`)
	if err != nil {
		t.Fatal(err)
	}
	for tenantRows.Next() {
		var id string
		if err := tenantRows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		someTenants = append(someTenants, id)
	}
	tenantRows.Close()
	far := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	maxID := "ffffffff-ffff-ffff-ffff-ffffffffffff"

	report.WriteString("\n# Engine snapshot load (off the decision path; once per tenant per registry generation change)\n")
	explain("generation", q["generation"], []string{"anomaly_registry_state_pkey"}, tenant)
	explain("load aliases", q["load aliases"], []string{"anomaly_aliases_name_key"}, tenant, storepostgres.MaxAnomalyAliasesPerTenant)
	explain("load active models", q["load active models"], []string{"anomaly_models_pkey"}, tenant, []string{alias.ActiveModelID}, []string{})
	explain("load versions", q["load versions"], nil, tenant, []string{version.ID})
	explain("load bindings", q["load bindings"], []string{"anomaly_feature_set_bindings_pkey"}, tenant, []string{version.ID})
	report.WriteString("\n# Engine poll (every ANOMALY_REGISTRY_POLL_INTERVAL; one statement for all loaded tenants) and horizon (every minute)\n")
	// One row per tenant with a registry; a process polls the tenants it has
	// loaded, often a large share of the table, so a scan of this small table
	// is an expected plan (the check below allows it for this statement only).
	explain("generations poll (200 of 1,001 tenants)", q["generations poll"], nil, someTenants)
	explain("partition horizon", q["partition horizon"], nil)
	report.WriteString("\n# Decision path: the only statement (inside the decision transaction)\n")
	explain("feature-log insert (1 row)", "WITH ins AS ("+q["feature-log insert"]+" RETURNING 1) SELECT count(*) FROM ins", nil,
		tenant, version.ID, time.Now().UTC(), uuid.NewString(), "transactions", "tx-plan", "rev-1", []*float64{ptr(1), nil, ptr(0)})
	report.WriteString("\n# Trainer read contract (core.anomaly_feature_log_v1), first and a middle keyset batch of 5,000\n")
	dayStart := time.Now().UTC().Truncate(24 * time.Hour)
	explain("trainer batch (first)", AnomalyTrainerBatchSQL, []string{"anomaly_feature_log_p" + dayStart.Format("20060102") + "_pkey", "training_exclusions_record_idx", "training_exclusions_entity_period_idx", "decisions_pkey"},
		tenant, version.ID, dayStart, dayStart.Add(24*time.Hour), dayStart.Add(-time.Second), "00000000-0000-0000-0000-000000000000")
	explain("trainer batch (middle)", AnomalyTrainerBatchSQL, []string{"anomaly_feature_log_p" + dayStart.Format("20060102") + "_pkey"},
		tenant, version.ID, dayStart, dayStart.Add(24*time.Hour), dayStart.Add(10*time.Hour), "00000000-0000-0000-0000-000000000000")
	explain("trainer versions view", `SELECT * FROM core.anomaly_feature_set_versions_v1 WHERE tenant_id = $1 AND feature_set_version_id = $2`,
		nil, tenant, version.ID)
	report.WriteString("\n# Registry API (human and trainer); keyset pages of 51\n")
	explain("list models", q["list models"], []string{"anomaly_models_version_idx"}, tenant, version.ID, far, maxID, 51)
	explain("list alias events", q["list alias events"], []string{"anomaly_alias_events_revision_key"}, tenant, alias.ID, int64(1<<62), 51)
	explain("list feature set events", q["list feature set events"], []string{"anomaly_feature_set_events_pkey"}, tenant, version.FeatureSetID, int64(1<<62), 51)
	explain("list open signals", q["list signals"], nil, tenant, far, maxID, true, 51)
	explain("list all signals", q["list signals"], []string{"anomaly_signals_recent_idx"}, tenant, far, maxID, false, 51)
	explain("model by submission", q["model by submission"], []string{"anomaly_models_submission_key"}, tenant, uuid.NewString())
	explain("accepted model of a training request (submit and complete fence)", q["accepted model of request"],
		[]string{"anomaly_models_training_request_accepted_key"}, tenant, uuid.NewString())
	explain("load shadow models", q["load shadow models"], []string{"anomaly_models_shadow_idx"}, tenant, []string{}, 2*storepostgres.MaxAnomalyAliasesPerTenant)

	p := storepostgres.AnomalyPromotionSQLForTests
	now := time.Now().UTC()
	report.WriteString("\n# Phase 5: trainer protocol (claim and reclaim are writes; explained in a rolled-back transaction)\n")
	explainRollback("training claim (per tenant)", p["claim"], []string{"anomaly_training_requests_tenant_pending_idx"},
		tenant, "trainer-plan", uuid.NewString(), 0)
	explainRollback("training reclaim (global sweep)", p["reclaim"], []string{"anomaly_training_requests_lease_idx"}, "", 200)
	explainRollback("training reclaim (per tenant, before a claim)", p["reclaim"], []string{"anomaly_training_requests_lease_idx"}, tenant, 200)
	var lockedRequest string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM core.anomaly_training_requests WHERE tenant_id = $1 ORDER BY requested_at DESC LIMIT 1`, tenant).Scan(&lockedRequest); err != nil {
		t.Fatal(err)
	}
	explainRollback("lock training request + database clock (heartbeat, submit, complete)", p["lock request"],
		[]string{"anomaly_training_requests_pkey"}, tenant, lockedRequest)
	report.WriteString("\n# Phase 5: training scheduler (River job; one page of aliases, then per alias)\n")
	explain("schedule aliases (page of 200)", p["schedule aliases"], []string{"anomaly_aliases_feature_set_key"}, "00000000-0000-0000-0000-000000000000", "00000000-0000-0000-0000-000000000000", 200)
	explain("latest request of a version", p["latest request"], []string{"anomaly_training_requests_pair_idx"}, tenant, version.ID)
	explain("has shadowing candidate", p["has shadowing"], []string{"anomaly_candidate_evaluations_shadowing_idx"}, tenant, alias.ID)
	explain("count logged rows (bounded by min_rows)", p["count logged"], []string{"anomaly_feature_log_p" + dayStart.Format("20060102") + "_pkey"},
		tenant, version.ID, dayStart, dayStart.Add(24*time.Hour), 1000)
	explain("get settings (tenant scope)", p["get settings"], []string{"anomaly_training_settings_scope_key"}, tenant, "00000000-0000-0000-0000-000000000000")
	explain("get settings (feature-set scope)", p["get settings"], []string{"anomaly_training_settings_scope_key"}, tenant, version.FeatureSetID)
	report.WriteString("\n# Phase 5: shadow scoring (asynchronous batch writer, after the decision commits; one-row form)\n")
	explainRollback("shadow insert (1 row)", p["shadow insert"], nil, tenant, candidateID, now, uuid.NewString(), alias.ID, version.ID, "tx-plan",
		ptr(1.0), ptr(0.5), nil, alias.ActiveModelID, version.ID, ptr(2.0), nil)
	report.WriteString("\n# Phase 5: candidate gate (River job)\n")
	explain("shadowing queue (cross-tenant)", p["shadowing queue"], []string{"anomaly_candidate_evaluations_shadowing_idx"}, 100)
	explain("count shadow scores (bounded by min_samples)", p["count shadow"], []string{"anomaly_shadow_scores_p" + dayStart.Format("20060102") + "_pkey"},
		tenant, candidateID, dayStart, 5000)
	explain("gate sample (newest 5,000 with exclusion status)", p["gate sample"], []string{"anomaly_shadow_scores_p" + dayStart.Format("20060102") + "_pkey",
		"anomaly_feature_log_p" + dayStart.Format("20060102") + "_pkey"}, tenant, candidateID, dayStart, dayStart.Add(24*time.Hour), 5000)
	// The fixture holds one scenario and rule for the tenant, so this plan
	// shows the statement's shape only; at scale it is served by the
	// existing scenarios (tenant_id, ...) and rules (iteration_id, ...)
	// indexes, and the gate runs it once per candidate evaluation.
	report.WriteString("# live rules: fixture has one scenario; shape only (existing scenario/rule indexes serve it at scale)\n")
	explain("live rules mentioning the alias", p["live rules"], nil, tenant, "transactions", `"payments_anomaly"`, 2000)
	report.WriteString("\n# Phase 5: approval and candidate reads (API)\n")
	explain("open approvals (reviewer inbox)", p["open approvals"], []string{"anomaly_promotion_approvals_open_key"}, tenant, storepostgres.MaxOpenApprovalsListed)
	explain("count open approvals (runtime-metrics gauge, all tenants, at most once a minute)", p["count open approvals"],
		[]string{"anomaly_promotion_approvals_open_key"})
	explain("alias candidates (page of 51)", p["list evaluations"], []string{"anomaly_candidate_evaluations_alias_idx"}, tenant, alias.ID, far, maxID, 51)
	explain("alias approvals (page of 51)", p["list alias approvals"], []string{"anomaly_promotion_approvals_alias_idx"}, tenant, alias.ID, far, maxID, 51)
	explain("version backfills (page of 51)", p["list backfills"], []string{"anomaly_feature_backfills_pkey"}, tenant, version.ID, far, maxID, 51)
	explain("version training requests (page of 51)", p["list requests"], []string{"anomaly_training_requests_pair_idx"}, tenant, version.ID, far, maxID, 51)
	report.WriteString("\n# Phase 5: approximate backfill (River job)\n")
	explain("next backfill (cross-tenant)", p["next backfill"], []string{"anomaly_feature_backfills_queue_idx"})
	explain("backfill decisions batch (500)", p["backfill decisions"], []string{"decisions_tenant_created_idx"},
		tenant, dayStart.Add(-time.Second), "00000000-0000-0000-0000-000000000000", dayStart.Add(24*time.Hour), 500)

	if out := os.Getenv("ANOMALY_PLANS_OUT"); out != "" {
		var version string
		_ = pool.QueryRow(ctx, `SELECT version()`).Scan(&version)
		header := "# Anomaly model plumbing, training, shadow and approval query plans (decision-engine Phases 4 and 5)\n#\n" +
			"# Captured " + time.Now().UTC().Format("2006-01-02") + " by TestIntegrationAnomalyQueryPlans\n" +
			"# (internal/service/anomaly_plans_test.go) on " + version + ",\n" +
			"# disposable database with all decision-engine migrations, ANALYZEd, EXPLAIN (ANALYZE, BUFFERS, COSTS OFF).\n" +
			"# Reproduce with:\n#   DECISION_ENGINE_TEST_DATABASE_URL=... ANOMALY_PLANS_OUT=$PWD/documentation/anomaly-query-plans.txt \\\n" +
			"#     go test -count=1 -run TestIntegrationAnomalyQueryPlans ./internal/service/\n" +
			"# Laptop container shared with another benchmark: timings are indicative only; the evidence is the access path.\n" +
			"# The test fails on a sequential scan of any registry table (except the generations poll of\n" +
			"# anomaly_registry_state, see below), decisions, training_exclusions, a feature-log or shadow-score partition,\n" +
			"# and on a missing\n" +
			"# expected index. The decision path reads no registry table: scoring and feature\n" +
			"# definitions come from the in-memory snapshot; the feature-log INSERT is its only statement.\n\n"
		if err := os.WriteFile(out, []byte(header+report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// seedPromotionPlanFixture adds the Phase 5 rows to the plan fixture and
// returns the target tenant's shadowing candidate. Target tenant: a year of
// twice-daily training requests (730 finished, 1 pending), two shadow models
// (the candidate has 100,000 shadow scores today, half of the day's
// feature-log rows), an evaluation per model, 300 decided approvals and one
// open, 50 finished backfills, tenant and feature-set settings. Each of the
// 1,000 clone tenants: 20 finished requests and one active (950 pending, 50
// claimed with a live lease), an evaluation per model (20 still shadowing
// across tenants), a tenant settings row, 3 finished backfills; 100 have an open approval, 20 a
// pending backfill; 200 have 500 shadow scores each today.
func seedPromotionPlanFixture(t *testing.T, env *anomalyEnv, version anomaly.FeatureSetVersion, templateModelID string) string {
	t.Helper()
	pool := env.pool
	tenant := env.tenant
	candidateID := uuid.NewString()
	// Every alias trains from the version's feature set (the scheduler keyset).
	execOrFatal(t, pool, `UPDATE core.anomaly_aliases SET feature_set_id = $1`, version.FeatureSetID)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_models
		SELECT (jsonb_populate_record(NULL::core.anomaly_models, to_jsonb(m) || jsonb_build_object(
		        'id', CASE WHEN n = 1 THEN $3::uuid ELSE gen_random_uuid() END, 'submission_id', gen_random_uuid(),
		        'training_request_id', NULL, 'status', 'shadow', 'shadow_alias_id', a.id, 'submitted_at', now() - n * interval '21 hours'))).*
		FROM (SELECT * FROM core.anomaly_models WHERE tenant_id = $1 AND id = $2) m
		JOIN core.anomaly_aliases a ON a.tenant_id = m.tenant_id
		CROSS JOIN generate_series(1, 2) n`, tenant, templateModelID, candidateID)
	// Candidate evaluations: one per retired or shadow model.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_candidate_evaluations (tenant_id, model_id, alias_id, feature_set_version_id, status,
		shadow_started_at, evaluated_at, outcome_reason, sample_size, comparison, updated_at)
		SELECT m.tenant_id, m.id, a.id, m.feature_set_version_id, CASE WHEN s.shadowing THEN 'shadowing' ELSE 'not_material' END,
		       m.submitted_at, CASE WHEN s.shadowing THEN NULL ELSE m.submitted_at + interval '2 hours' END,
		       CASE WHEN s.shadowing THEN NULL ELSE 'fixture' END, CASE WHEN s.shadowing THEN NULL ELSE 5000 END,
		       CASE WHEN s.shadowing THEN NULL ELSE '{"material": false}'::jsonb END, now()
		FROM core.anomaly_models m
		JOIN core.anomaly_aliases a ON a.tenant_id = m.tenant_id
		CROSS JOIN LATERAL (SELECT m.status = 'shadow' OR (m.id = $1 AND m.tenant_id IN (SELECT tenant_id FROM clone_tenants ORDER BY tenant_id LIMIT 20)) AS shadowing) s
		WHERE m.status IN ('retired', 'shadow') OR m.id = $1`, templateModelID)
	// Shadow scores (today's partition): the candidate scored the first
	// 100,000 logged decisions; 200 clone tenants have 500 rows each.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_shadow_scores (tenant_id, model_id, evaluated_at, decision_id, alias_id, feature_set_version_id,
		object_id, score, raw_score, active_model_id, active_feature_set_version_id, active_score)
		SELECT $1, $2, f.evaluated_at, f.decision_id, a.id, $3, 'tx-' || f.n, (f.n % 100)::float8, 0.5, a.active_model_id, $3, ((f.n * 7) % 100)::float8
		FROM fixture_log f JOIN core.anomaly_aliases a ON a.tenant_id = $1 WHERE f.n <= 100000`, tenant, candidateID, version.ID)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_shadow_scores (tenant_id, model_id, evaluated_at, decision_id, alias_id, feature_set_version_id,
		object_id, score, raw_score, active_model_id, active_feature_set_version_id, active_score)
		SELECT c.tenant_id, c.model_id, f.evaluated_at, gen_random_uuid(), c.alias_id, $1, 'tx-' || f.n, 1, 0.5, NULL, NULL, NULL
		FROM (SELECT ct.tenant_id, gen_random_uuid() AS model_id, a.id AS alias_id, row_number() OVER () AS k
		      FROM (SELECT tenant_id FROM clone_tenants LIMIT 200) ct JOIN core.anomaly_aliases a ON a.tenant_id = ct.tenant_id) c
		JOIN fixture_log f ON f.n BETWEEN (c.k - 1) * 500 + 1 AND c.k * 500`, version.ID)
	// Training requests.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, alias_id, status, window_start, window_end,
		requested_at, attempts, claimed_at, claimed_by, claim_expires_at, claim_token, heartbeat_at, finished_at, outcome_code, rows_used,
		rows_excluded, parameters)
		SELECT a.tenant_id, gen_random_uuid(), $1, a.id, 'completed', r.at - interval '30 days', r.at, r.at, 1, r.at, 'trainer-1',
		       r.at + interval '10 minutes', gen_random_uuid(), r.at, r.at + interval '5 minutes', NULL, 100000, 100, '{"lease_seconds": 600}'::jsonb
		FROM core.anomaly_aliases a
		CROSS JOIN LATERAL (SELECT now() - n * interval '12 hours' AS at
		                    FROM generate_series(1, CASE WHEN a.tenant_id = $2 THEN 730 ELSE 20 END) n) r`, version.ID, tenant)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, alias_id, status, window_start, window_end,
		requested_at, attempts, claimed_at, claimed_by, claim_expires_at, claim_token, heartbeat_at, parameters)
		SELECT a.tenant_id, gen_random_uuid(), $1, a.id, CASE WHEN c.claimed THEN 'claimed' ELSE 'pending' END,
		       now() - interval '30 days', now() - interval '1 minute', now() - interval '1 minute', CASE WHEN c.claimed THEN 1 ELSE 0 END,
		       CASE WHEN c.claimed THEN now() END, CASE WHEN c.claimed THEN 'trainer-1' END, CASE WHEN c.claimed THEN now() + interval '10 minutes' END,
		       CASE WHEN c.claimed THEN gen_random_uuid() END, CASE WHEN c.claimed THEN now() END, '{"lease_seconds": 600}'::jsonb
		FROM core.anomaly_aliases a
		CROSS JOIN LATERAL (SELECT a.tenant_id IN (SELECT tenant_id FROM clone_tenants ORDER BY tenant_id DESC LIMIT 50) AS claimed) c`, version.ID)
	// Approvals: 300 decided for the target alias, one open; 100 clone
	// tenants have an open approval.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_promotion_approvals (tenant_id, id, alias_id, model_id, reason, status, requested_at, requested_by,
		decided_at, decided_by, decision_note, decision_reason)
		SELECT $1, gen_random_uuid(), a.id, $2, 'material_difference', 'rejected', now() - n * interval '1 day', 'system:anomaly-gate',
		       now() - n * interval '1 day' + interval '1 hour', 'reviewer', 'fixture', 'other'
		FROM core.anomaly_aliases a CROSS JOIN generate_series(1, 300) n WHERE a.tenant_id = $1`, tenant, templateModelID)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_promotion_approvals (tenant_id, id, alias_id, model_id, reason, status, requested_at, requested_by)
		SELECT a.tenant_id, gen_random_uuid(), a.id, CASE WHEN a.tenant_id = $1 THEN $2::uuid ELSE $3::uuid END, 'material_difference', 'requested',
		       now() - interval '1 hour', 'system:anomaly-gate'
		FROM core.anomaly_aliases a
		WHERE a.tenant_id = $1 OR a.tenant_id IN (SELECT tenant_id FROM clone_tenants ORDER BY tenant_id LIMIT 100)`, tenant, candidateID, templateModelID)
	// Backfills.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_feature_backfills (tenant_id, id, feature_set_version_id, status, window_start, window_end,
		requested_at, requested_by, started_at, finished_at, updated_at)
		SELECT c.tenant_id, gen_random_uuid(), $2, 'completed', now() - interval '60 days', now() - interval '30 days', now() - n * interval '1 day',
		       'analyst', now() - n * interval '1 day', now() - n * interval '1 day' + interval '1 hour', now()
		FROM (SELECT $1::uuid AS tenant_id UNION ALL SELECT tenant_id FROM clone_tenants) c
		CROSS JOIN generate_series(1, CASE WHEN c.tenant_id = $1 THEN 50 ELSE 3 END) n`, tenant, version.ID)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_feature_backfills (tenant_id, id, feature_set_version_id, status, window_start, window_end,
		requested_at, requested_by, updated_at)
		SELECT tenant_id, gen_random_uuid(), $1, 'pending', now() - interval '60 days', now() - interval '30 days', now(), 'analyst', now()
		FROM (SELECT tenant_id FROM clone_tenants ORDER BY tenant_id LIMIT 20) c`, version.ID)
	// Settings: a tenant row everywhere, a feature-set row for the target.
	execOrFatal(t, pool, `INSERT INTO core.anomaly_training_settings (tenant_id, id, feature_set_id, settings, revision, updated_at, updated_by)
		SELECT tenant_id, gen_random_uuid(), NULL, '{"min_rows": 1000}'::jsonb, 1, now(), 'analyst'
		FROM (SELECT $1::uuid AS tenant_id UNION ALL SELECT tenant_id FROM clone_tenants) c`, tenant)
	execOrFatal(t, pool, `INSERT INTO core.anomaly_training_settings (tenant_id, id, feature_set_id, settings, revision, updated_at, updated_by)
		VALUES ($1, gen_random_uuid(), $2, '{"min_rows": 2000}'::jsonb, 1, now(), 'analyst')`, tenant, version.FeatureSetID)
	return candidateID
}

// seqScans reports whether a plan line contains the sequential-scan marker
// on a node that ran. Partitions pruned at execution time show as
// "(never executed)" and cost nothing.
func seqScans(lines []string, marker string) bool {
	for _, line := range lines {
		if strings.Contains(line, marker) && !strings.Contains(line, "(never executed)") {
			return true
		}
	}
	return false
}
