package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// TestIntegrationMonitorQueryPlans pins the access path of every monitor
// query that runs per window, per schedule tick or per delivery on a
// representative fixture (1,000 groups with nine weeks of hourly buckets for
// the target definition, other tenants' buckets, 5,000 scheduled monitors,
// 300,000 observations, 50,000 signals, 200,000 decisions). Set
// MONITOR_PLANS_OUT to write the report. With MONITOR_MEASURE=1 it also
// measures one evaluation cycle of 200 monitors over 1,000 groups and the
// decision-count aggregation.
func TestIntegrationMonitorQueryPlans(t *testing.T) {
	now0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, now0)
	ctx := context.Background()
	pool := env.pool
	tenant, other := uuid.NewString(), uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	otherDef := env.seedDef(t, other, "", "transfers", "merchant_id", "", "aggregate")
	hourFrom, until := now0.Add(-63*24*time.Hour), now0.Add(2*time.Hour)

	var report strings.Builder
	started := time.Now()
	execOrFatal(t, pool, `INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value, rows, value_count, value_sum)
		SELECT $1, $2, 3600, 'g' || lpad(g::text, 4, '0'), h, '', 20 + (g % 7) + (extract(hour from h)::int % 5), 20, 100
		FROM generate_series(0, 999) g, generate_series($3::timestamptz, $4::timestamptz - interval '1 hour', interval '1 hour') h`, tenant, def, hourFrom, until)
	execOrFatal(t, pool, `INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value, rows, value_count, value_sum)
		SELECT $1, $2, 900, 'g' || lpad(g::text, 4, '0'), h, '', 5 + (g % 3), 5, 25
		FROM generate_series(0, 999) g, generate_series($3::timestamptz, $4::timestamptz - interval '15 minutes', interval '15 minutes') h`,
		tenant, def, now0.Add(-48*time.Hour), until)
	execOrFatal(t, pool, `INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value, rows, value_count, value_sum)
		SELECT $1, $2, 3600, 'o' || g, h, '', 7, 7, 70
		FROM generate_series(0, 299) g, generate_series($3::timestamptz, $4::timestamptz - interval '1 hour', interval '1 hour') h`, other, otherDef, hourFrom, until)
	execOrFatal(t, pool, `INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		SELECT $1, $2, 'o' || (i % 300), $3::timestamptz - make_interval(secs => i % 3600), 1, 1, 10 FROM generate_series(1, 50000) i`, other, otherDef, now0)
	execOrFatal(t, pool, `INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		SELECT $1, $2, 'g0001', $3::timestamptz + make_interval(secs => i), 1, 1, 10 FROM generate_series(1, 100) i`, tenant, def, now0.Add(time.Hour))

	// 5,000 rollup definitions in 500 tenants (the definition read is a
	// primary-key probe, also with many tenants).
	execOrFatal(t, pool, `INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, model_version, status, purpose, partition_field)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i / 10), 12, '0'))::uuid, gen_random_uuid(), 'table_' || (i % 10), 'merchant_id',
		       'created_at', 'amount', 'float', 'v1', 'ready', CASE WHEN i % 2 = 0 THEN 'profile' ELSE 'aggregate' END, ''
		FROM generate_series(0, 4999) i`)
	// 5,000 scheduled monitors in 500 tenants, due over the next day.
	execOrFatal(t, pool, `WITH m AS (
			SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i / 10), 12, '0'))::uuid AS tenant_id, gen_random_uuid() AS id, i FROM generate_series(0, 4999) i)
		, ins AS (INSERT INTO core.monitors (tenant_id, id, name, status, kind, severity, source_type, rollup_definition_id, spec, version,
				created_at, created_by, updated_at, updated_by)
			SELECT tenant_id, id, 'bulk_' || i, 'enabled', 'threshold', 'medium', 'rollup', gen_random_uuid(), '{}'::jsonb, 1, $1, 'fixture', $1, 'fixture' FROM m
			RETURNING tenant_id, id)
		INSERT INTO core.monitor_states (tenant_id, monitor_id, enabled, spec_version, watermark, next_due_at)
		SELECT tenant_id, id, true, 1, $1, $1 + make_interval(secs => (abs(hashtext(id::text)) % 86400) + 60) FROM ins`, now0)
	// Evaluations (with a revision for every tenth) for 1,000 bulk monitors.
	execOrFatal(t, pool, `INSERT INTO core.monitor_evaluations (tenant_id, monitor_id, window_end, window_start, spec_version, outcome, evaluated_at)
		SELECT s.tenant_id, s.monitor_id, $1::timestamptz - make_interval(hours => w), $1::timestamptz - make_interval(hours => w + 1), 1, 'evaluated', $1
		FROM (SELECT tenant_id, monitor_id FROM core.monitor_states ORDER BY monitor_id LIMIT 1000) s, generate_series(0, 99) w`, now0)
	execOrFatal(t, pool, `INSERT INTO core.monitor_evaluation_revisions (tenant_id, monitor_id, window_end, reason, revisions, revised_at)
		SELECT tenant_id, monitor_id, window_end, 'late_rollup_data', 1, $1 FROM core.monitor_evaluations WHERE extract(hour from window_end)::int % 10 = 0`, now0)
	// History for the bulk monitors: 100 observations each (a tenth breached),
	// 10 signals each with 4 delivered and 1 pending delivery for some.
	execOrFatal(t, pool, `INSERT INTO core.monitor_signal_observations (tenant_id, monitor_id, group_key, window_start, window_end, breached, observed, recorded_at)
		SELECT s.tenant_id, s.monitor_id, 'g' || (w % 10), $1::timestamptz - make_interval(hours => w), $1::timestamptz - make_interval(hours => w - 1),
		       w % 10 = 0, 1, $1
		FROM (SELECT tenant_id, monitor_id FROM core.monitor_states ORDER BY monitor_id LIMIT 3000) s, generate_series(1, 100) w`, now0)
	execOrFatal(t, pool, `INSERT INTO core.monitor_signals (tenant_id, id, monitor_id, kind, code, group_key, state, severity, spec_version,
			opened_at, updated_at, resolved_at, resolution, delivery_sequence)
		SELECT s.tenant_id, gen_random_uuid(), s.monitor_id, 'detection', 'fired', 'g' || k, CASE WHEN k = 0 THEN 'open' ELSE 'resolved' END, 'medium', 1,
		       $1::timestamptz - make_interval(hours => k * 7), $1::timestamptz - make_interval(hours => k * 7 - 1),
		       CASE WHEN k = 0 THEN NULL ELSE $1::timestamptz - make_interval(hours => k * 7 - 1) END, CASE WHEN k = 0 THEN '' ELSE 'returned_to_normal' END, 2
		FROM (SELECT tenant_id, monitor_id FROM core.monitor_states ORDER BY monitor_id LIMIT 5000) s, generate_series(0, 9) k`, now0)
	execOrFatal(t, pool, `INSERT INTO core.monitor_case_deliveries (tenant_id, id, signal_id, monitor_id, sequence, event, payload, status, attempts,
			available_at, created_at, delivered_at)
		SELECT tenant_id, gen_random_uuid(), id, monitor_id, q, CASE WHEN q = 1 THEN 'opened' ELSE 'updated' END, '{}'::jsonb,
		       CASE WHEN q = 5 AND hashtext(id::text) % 50 = 0 THEN 'pending' ELSE 'delivered' END, 1, opened_at, opened_at,
		       CASE WHEN q = 5 AND hashtext(id::text) % 50 = 0 THEN NULL ELSE opened_at END
		FROM core.monitor_signals s, generate_series(1, 5) q WHERE s.code = 'fired' AND hashtext(s.id::text) % 10 = 0`)
	// Delivery recovery (migrations 000053/000054): about 4% of the latest
	// events failed and outstanding, by class; about 5% of the third events
	// failed and superseded by the later delivered ones; a third of the
	// pending rows in a configuration back-off.
	execOrFatal(t, pool, `UPDATE core.monitor_case_deliveries SET status = 'failed', delivered_at = NULL, last_error = 'fixture',
			failure_class = (ARRAY['transient', 'configuration', 'rejected'])[1 + abs(hashtext(id::text)) % 3], class_failures = 1
		WHERE sequence = 5 AND status = 'delivered' AND abs(hashtext(signal_id::text)) % 23 = 0`)
	execOrFatal(t, pool, `UPDATE core.monitor_case_deliveries SET status = 'failed', delivered_at = NULL, last_error = 'fixture',
			failure_class = 'rejected', class_failures = 1, superseded_at = created_at
		WHERE sequence = 3 AND abs(hashtext(signal_id::text)) % 19 = 0`)
	execOrFatal(t, pool, `UPDATE core.monitor_case_deliveries SET failure_class = 'configuration', class_failures = 2, failing_since = created_at,
			available_at = $1::timestamptz + interval '1 hour'
		WHERE status = 'pending' AND abs(hashtext(id::text)) % 3 = 0`, now0)
	// Decision counts for 30 tenants over 14 days; 200,000 decisions for the target tenant.
	execOrFatal(t, pool, `INSERT INTO core.monitor_decision_counts (tenant_id, bucket_start, scenario_id, outcome, decisions)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(t), 12, '0'))::uuid, b, ('00000000-0000-4000-9000-' || lpad(to_hex(s), 12, '0'))::uuid, o, 10
		FROM generate_series(0, 29) t, generate_series($1::timestamptz - interval '14 days', $1::timestamptz, interval '15 minutes') b,
		     generate_series(0, 1) s, unnest(ARRAY['approve', 'decline']) o`, now0)
	scenario, iteration := uuid.NewString(), uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Monitors',$2,'active',now(),now())`,
		tenant, "mon_"+strings.ReplaceAll(tenant, "-", ""))
	execOrFatal(t, pool, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payouts','transactions',now(),now())`, scenario, tenant)
	execOrFatal(t, pool, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iteration, scenario, tenant)
	execOrFatal(t, pool, `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at)
		SELECT gen_random_uuid(), $1, $2, $3, 'o' || i, 'transactions', CASE WHEN i % 20 = 0 THEN 'decline' ELSE 'approve' END,
		       $4::timestamptz - make_interval(secs => i * 0.432)
		FROM generate_series(1, 200000) i`, tenant, scenario, iteration, now0)
	// Late-decision change log, feed rows and replay jobs for 30 tenants.
	execOrFatal(t, pool, `INSERT INTO core.monitor_decision_count_changes (tenant_id, seq, bucket_from, bucket_to, decisions, recorded_at)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(t), 12, '0'))::uuid, q, $1::timestamptz - make_interval(mins => 15 * q),
		       $1::timestamptz - make_interval(mins => 15 * q - 15), 1, $1
		FROM generate_series(0, 29) t, generate_series(1, 2000) q`, now0)
	execOrFatal(t, pool, `INSERT INTO core.monitor_decision_count_feed (tenant_id, decision_id, created_at, scenario_id, outcome)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i % 30), 12, '0'))::uuid, gen_random_uuid(), $1, gen_random_uuid(), 'approve'
		FROM generate_series(1, 60000) i`, now0)
	execOrFatal(t, pool, `INSERT INTO core.monitor_replay_jobs (tenant_id, id, kind, proposed_spec, status, requested_by, request_hash, spec, range_from,
			range_to, first_window_end, last_window_end, windows_total, created_at, updated_at, finished_at, expires_at)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i % 30), 12, '0'))::uuid, gen_random_uuid(), 'dry_run', true,
		       CASE WHEN i % 100 = 0 THEN 'queued' ELSE 'succeeded' END, 'fixture', 'h', '{}'::jsonb, $1, $1, $1, $1, 1,
		       $1::timestamptz - make_interval(secs => i), $1, CASE WHEN i % 100 = 0 THEN NULL ELSE $1::timestamptz END, $1::timestamptz + interval '1 day'
		FROM generate_series(1, 30000) i`, now0)
	// One tenant far above the open-signal summary cap: 5,000 open detection
	// and 1,500 open operational signals on its first monitor.
	const capTenant = "00000000-0000-4000-8000-000000000001"
	execOrFatal(t, pool, `INSERT INTO core.monitor_signals (tenant_id, id, monitor_id, kind, code, group_key, state, severity, spec_version,
			opened_at, updated_at, resolution, delivery_sequence)
		SELECT m.tenant_id, gen_random_uuid(), m.id, CASE WHEN k <= 5000 THEN 'detection' ELSE 'operational' END, 'cap', 'c' || k, 'open', 'medium', 1,
		       $2::timestamptz, $2::timestamptz, '', 0
		FROM (SELECT tenant_id, id FROM core.monitors WHERE tenant_id = $1 ORDER BY id LIMIT 1) m, generate_series(1, 6500) k`, capTenant, now0)
	execOrFatal(t, pool, `ANALYZE`)
	// Signals are long-lived rows that autovacuum keeps all-visible; vacuum
	// the fixture so the plans are those of a vacuumed table (index-only
	// scans can skip the heap).
	execOrFatal(t, pool, `VACUUM (ANALYZE) core.monitor_signals`)
	counts := map[string]int{}
	for _, rel := range []string{"core_ingestion.rollup_buckets", "core_ingestion.rollup_deltas", "core_ingestion.rollup_definitions", "core.monitors", "core.monitor_states",
		"core.monitor_signal_observations", "core.monitor_signals", "core.monitor_case_deliveries", "core.monitor_decision_counts", "core.decisions",
		"core.monitor_evaluations", "core.monitor_evaluation_revisions", "core.monitor_decision_count_changes", "core.monitor_decision_count_feed",
		"core.monitor_replay_jobs"} {
		counts[rel] = countMonitorRows(t, pool, `SELECT count(*)::int FROM `+rel)
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	report.WriteString("fixture:")
	for _, k := range keys {
		fmt.Fprintf(&report, " %s=%d", k, counts[k])
	}
	fmt.Fprintf(&report, "\nfixture build: %s\n", time.Since(started).Round(time.Second))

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
		for _, relation := range []string{"rollup_buckets", "rollup_deltas", "rollup_definitions", "monitors", "monitor_states", "monitor_evaluations",
			"monitor_signals", "monitor_signal_observations", "monitor_case_deliveries", "monitor_decision_counts", "decisions",
			"monitor_evaluation_revisions", "monitor_decision_count_changes", "monitor_decision_count_feed", "monitor_replay_jobs"} {
			if seqScans(lines, "Seq Scan on "+relation+" ") {
				t.Errorf("%s scans %s sequentially", label, relation)
			}
		}
		// An entry "a|b" accepts either index.
		for _, index := range mustUse {
			used := false
			for _, alt := range strings.Split(index, "|") {
				used = used || strings.Contains(plan, alt)
			}
			if !used {
				t.Errorf("%s does not use %s", label, index)
			}
		}
	}
	explain := func(label, sql string, mustUse []string, args ...any) {
		t.Helper()
		explainOn(pool, label, sql, mustUse, args...)
	}
	explainRollback := func(label, sql string, mustUse []string, args ...any) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		explainOn(tx, label, sql, mustUse, args...)
	}

	window := monitor.TimeRange{Start: now0, End: now0.Add(time.Hour)}
	cp := monitor.Spec{Kind: monitor.KindChangePoint, ChangePoint: &monitor.ChangePointTest{BaselineWeeks: 8}}
	ranges := append([]monitor.TimeRange{window}, cp.BaselineRanges(window)...)
	lo, hi := make([]time.Time, len(ranges)), make([]time.Time, len(ranges))
	for i, r := range ranges {
		lo[i], hi[i] = r.Start, r.End
	}
	groups := make([]string, MonitorGroupBatch)
	for i := range groups {
		groups[i] = fmt.Sprintf("g%04d", i)
	}
	far, maxID := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), "ffffffff-ffff-ffff-ffff-ffffffffffff"
	var bulkTenant, bulkMonitor string
	if err := pool.QueryRow(ctx, `SELECT tenant_id::text, monitor_id::text FROM core.monitor_states ORDER BY monitor_id LIMIT 1`).Scan(&bulkTenant, &bulkMonitor); err != nil {
		t.Fatal(err)
	}

	report.WriteString("\n# Scheduler (River periodic job monitor_schedule, every MONITOR_SCHEDULE_INTERVAL)\n")
	explainRollback("claim due monitors (200)", storepostgres.MonitorClaimDueSQL, []string{"monitor_states_due_idx"}, now0.Add(time.Hour), 200, 600.0)
	report.WriteString("\n# Evaluation of one window (River job monitor_evaluate)\n")
	explain("settle check: pending deltas before the window end", storepostgres.MonitorPendingDeltasSQL, []string{"idx_rollup_deltas_"}, tenant, def, window.End)
	explain("rollup change poll since the last poll (nothing new)", storepostgres.MonitorRollupChangesSQL, []string{"rollup_buckets_changed_idx"},
		tenant, def, int32(3600), time.Now().Add(-time.Second), 60.0, now0.Add(-3*time.Hour), now0, MonitorRollupChangeLimit)
	explain("rollup change poll after a rebuild (limit 10000 of 1.5M changed)", storepostgres.MonitorRollupChangesSQL, []string{"rollup_buckets_changed_idx"},
		tenant, def, int32(3600), time.Time{}, 0.0, now0.Add(-3*time.Hour), now0, MonitorRollupChangeLimit)
	explain("group enumeration (skip scan, batch of 501)", storepostgres.MonitorRollupGroupsSQL, []string{"rollup_buckets_pkey"}, tenant, def, int32(3600), "", MonitorGroupBatch+1)
	explain("cells: 500 groups x 9 ranges (window + 8 baseline weeks)", storepostgres.MonitorRollupCellsSQL, []string{"rollup_buckets_pkey"},
		tenant, def, int32(3600), groups, lo, hi)
	explain("cells, population all_activity: 500 groups x 9 ranges (rollup_buckets_v1.all_*)", storepostgres.MonitorRollupAllActivityCellsSQL,
		[]string{"rollup_buckets_pkey"}, tenant, def, int32(3600), groups, lo, hi)
	explain("rollup definition with all_activity_from (once per run)", storepostgres.MonitorRollupDefinitionSQL, []string{"rollup_definitions_pkey"},
		tenant, def)
	explain("breached windows for baseline exclusion (8 weeks)", storepostgres.MonitorBreachedWindowsSQL, []string{"monitor_signal_observations_pkey"},
		bulkTenant, bulkMonitor, now0.Add(-8*monitor.Week), now0)
	dLo, dHi := []time.Time{now0.Add(-time.Hour)}, []time.Time{now0}
	explain("decision cells: one window", storepostgres.MonitorDecisionCellsSQL, []string{"monitor_decision_counts_pkey"},
		"00000000-0000-4000-8000-000000000001", dLo, dHi)
	report.WriteString("\n# Decision-count aggregation (River periodic job monitor_decision_counts)\n")
	explain("decisions keyset batch (5000)", storepostgres.MonitorDecisionCountBatchSQL, []string{"decisions_tenant_created_idx"},
		tenant, now0.Add(-25*time.Hour), "00000000-0000-0000-0000-000000000000", now0.Add(-5*time.Minute), 5000)
	report.WriteString("\n# Case delivery (River periodic job monitor_case_delivery)\n")
	explainRollback("claim due deliveries (50)", storepostgres.MonitorClaimDeliveriesSQL, []string{"monitor_case_deliveries_due_idx"}, now0, 50, 120.0)
	var failedTenant, failedMonitor, failedSignal string
	var failedSeq int
	if err := pool.QueryRow(ctx, `SELECT tenant_id::text, monitor_id::text, signal_id::text, sequence FROM core.monitor_case_deliveries
		WHERE status = 'failed' AND superseded_at IS NULL ORDER BY tenant_id, monitor_id LIMIT 1`).Scan(&failedTenant, &failedMonitor, &failedSignal, &failedSeq); err != nil {
		t.Fatal(err)
	}
	var redriveIDs, redriveSignals []string
	if rows, err := pool.Query(ctx, storepostgres.MonitorRedriveMonitorCandidatesSQL, failedTenant, failedMonitor, MonitorRedriveMaxLimit+1, now0); err == nil {
		for rows.Next() {
			var id, sig string
			_ = rows.Scan(&id, &sig)
			redriveIDs, redriveSignals = append(redriveIDs, id), append(redriveSignals, sig)
		}
		rows.Close()
	}
	if len(redriveIDs) == 0 {
		t.Fatal("fixture has no outstanding failed deliveries")
	}
	explainRollback("delivered event: lock the signal's earlier outstanding rows", storepostgres.MonitorLockEarlierOutstandingSQL,
		[]string{"monitor_case_deliveries_tenant_id_signal_id_sequence_key"}, failedTenant, failedSignal, failedSeq+1, now0)
	report.WriteString("\n# Delivery recovery (API re-drive and case_delivery_failed self-resolution; migrations 000053, 000054)\n")
	// Either the signal's rows (unique key) or the tenant's attention set
	// (partial index): both are bounded by the signal or tenant.
	explain("re-drive: a signal's candidates (101)", storepostgres.MonitorRedriveSignalCandidatesSQL,
		[]string{"monitor_case_deliveries_tenant_id_signal_id_sequence_key|monitor_case_deliveries_attention_idx"}, failedTenant, failedSignal, MonitorSignalRedriveLimit+1, now0)
	explain("re-drive: a monitor's candidates (201)", storepostgres.MonitorRedriveMonitorCandidatesSQL,
		[]string{"monitor_case_deliveries_attention_idx"}, failedTenant, failedMonitor, MonitorRedriveMaxLimit+1, now0)
	explainRollback("re-drive: lock candidates and their signals' pending rows", storepostgres.MonitorRedriveLockSQL,
		[]string{"monitor_case_deliveries_pkey", "monitor_case_deliveries_tenant_id_signal_id_sequence_key"}, failedTenant, redriveIDs, redriveSignals, now0)
	explain("re-drive: per-signal delivered and in-flight sequences", storepostgres.MonitorRedriveSignalStateSQL,
		[]string{"monitor_case_deliveries_tenant_id_signal_id_sequence_key"}, failedTenant, redriveSignals, now0)
	explainRollback("re-drive: re-queue", storepostgres.MonitorRedriveRequeueSQL, []string{"monitor_case_deliveries_pkey"},
		failedTenant, redriveIDs, now0, "fixture")
	explainRollback("resolve case_delivery_failed when nothing needs attention", storepostgres.MonitorResolveCaseDeliveryFailedSQL,
		[]string{"monitor_signals_open_key|monitor_signals_open_kind_idx", "monitor_case_deliveries_attention_idx"}, failedTenant, failedMonitor, now0)
	report.WriteString("\n# API and AI Assist evidence read\n")
	explain("tenant signals page (51)", storepostgres.MonitorTenantSignalsSQL, []string{"monitor_signals_recent_idx"}, bulkTenant, "", "", far, maxID, 51)
	explain("tenant signals page filtered by monitor (51)", storepostgres.MonitorTenantSignalsByMonitorSQL, []string{"monitor_signals_monitor_recent_idx"},
		bulkTenant, bulkMonitor, "", "", far, maxID, 51)
	var pageIDs []string
	if rows, err := pool.Query(ctx, `SELECT monitor_id::text FROM core.monitor_states WHERE tenant_id = $1 ORDER BY monitor_id`, bulkTenant); err == nil {
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			pageIDs = append(pageIDs, id)
		}
		rows.Close()
	}
	// A page holding every monitor of the tenant reads all of the tenant's
	// open signals either way, so the planner may use either open-only
	// partial index; a partial page probes monitor_signals_open_key.
	explain("open signal counts for a page of monitors (all of the tenant's)", storepostgres.MonitorOpenSignalCountsSQL,
		[]string{"monitor_signals_open_key|monitor_signals_open_kind_idx"}, bulkTenant, pageIDs)
	explain("open signal counts for a page of monitors (2 of the tenant's)", storepostgres.MonitorOpenSignalCountsSQL,
		[]string{"monitor_signals_open_key"}, bulkTenant, pageIDs[:2])
	explain("open signal summary (cap 999)", storepostgres.MonitorOpenSignalSummarySQL, []string{"Index Only Scan using monitor_signals_open_kind_idx"},
		bulkTenant, MonitorOpenSignalSummaryCap+1)
	explain("open signal summary, tenant above the cap (cap 999)", storepostgres.MonitorOpenSignalSummarySQL, []string{"Index Only Scan using monitor_signals_open_kind_idx"},
		capTenant, MonitorOpenSignalSummaryCap+1)
	explain("evaluations page with revisions (51)", storepostgres.MonitorEvaluationsSQL, []string{"monitor_evaluations_pkey", "monitor_evaluation_revisions_pkey"},
		bulkTenant, bulkMonitor, far, 51)
	var anySignal string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM core.monitor_signals WHERE tenant_id = $1 LIMIT 1`, bulkTenant).Scan(&anySignal); err != nil {
		t.Fatal(err)
	}
	explain("case evidence: signal observations as of (201)", storepostgres.MonitorSignalObservationsAsOfSQL,
		[]string{"monitor_signal_observations_signal_idx"}, bulkTenant, anySignal, now0, 201)
	explain("case evidence: signal breaches as of", storepostgres.MonitorSignalBreachesAsOfSQL, []string{"monitor_signal_observations_signal_idx"},
		bulkTenant, anySignal, now0)
	report.WriteString("\n# Late data\n")
	explain("late-decision changes after a sequence", storepostgres.MonitorDecisionChangesSQL, []string{"monitor_decision_count_changes_pkey"},
		"00000000-0000-4000-8000-000000000001", int64(1990))
	explainRollback("decision feed drain (5000)", storepostgres.MonitorDecisionCountFeedSQL, []string{"monitor_decision_count_feed_pkey"},
		"00000000-0000-4000-8000-000000000001", 5000)

	report.WriteString("\n# Runtime metrics\n")
	// The gauges use database time; the fixture schedule is relative to
	// now0, so it is shifted to the database clock (rolled back): the 5,000
	// monitors fall due over the next day, 1% of them overdue.
	func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE core.monitor_states SET next_due_at = now() + (next_due_at - $1::timestamptz)
			- CASE WHEN abs(hashtext(monitor_id::text)) % 100 = 0 THEN interval '2 days' ELSE interval '0' END`, now0); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `ANALYZE core.monitor_states`); err != nil {
			t.Fatal(err)
		}
		explainOn(tx, "database-wide monitor gauges (runtime-metrics monitors section)", storepostgres.MonitorRuntimeGaugesSQL,
			[]string{"monitor_states_due_idx", "monitor_case_deliveries_due_idx", "monitor_case_deliveries_retention_idx", "monitor_replay_jobs_active_idx",
				"monitor_decision_count_feed_pkey"}, MonitorOverdueAfter.Seconds(), MonitorGaugeLimit)
		explainOn(tx, "delivery gauges by failure class (runtime-metrics monitors section)", storepostgres.MonitorDeliveryClassGaugesSQL,
			[]string{"monitor_case_deliveries_due_idx", "monitor_case_deliveries_attention_idx"}, MonitorGaugeLimit)
	}()

	if os.Getenv("MONITOR_MEASURE") == "1" {
		measureMonitorCycle(t, env, tenant, def, now0, &report)
	}

	if out := os.Getenv("MONITOR_PLANS_OUT"); out != "" {
		var version string
		_ = pool.QueryRow(ctx, `SELECT version()`).Scan(&version)
		header := "# Monitor query plans and evaluation cost (decision-engine Phase 6)\n#\n" +
			"# Captured " + time.Now().UTC().Format("2006-01-02") + " by TestIntegrationMonitorQueryPlans\n" +
			"# (internal/service/monitor_plans_test.go) on " + version + ",\n" +
			"# disposable database with all data-model, ingestion and decision-engine migrations, ANALYZEd,\n" +
			"# EXPLAIN (ANALYZE, BUFFERS, COSTS OFF). Reproduce with:\n" +
			"#   DECISION_ENGINE_TEST_DATABASE_URL=... MONITOR_MEASURE=1 MONITOR_PLANS_OUT=$PWD/documentation/monitor-query-plans.txt \\\n" +
			"#     go test -count=1 -run TestIntegrationMonitorQueryPlans ./internal/service/\n" +
			"# Laptop Docker container: timings are indicative only; the evidence is the access path.\n" +
			"# The test fails on a sequential scan of any rollup, monitor or decisions table and on a missing expected index.\n" +
			"# Monitors add no statement to the decision path: decision counts are folded from committed rows by a\n" +
			"# background job, and rollups are maintained by ingestion as before.\n\n"
		if err := os.WriteFile(out, []byte(header+report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// measureMonitorCycle creates 200 monitors over the 1,000-group definition
// (100 hourly thresholds, 50 fifteen-minute thresholds, 50 hourly change
// points with an eight-week baseline), runs one hour of windows with four
// concurrent workers (MONITOR_QUEUE_WORKERS default) and reports the cost.
func measureMonitorCycle(t *testing.T, env *monitorEnv, tenant, def string, now0 time.Time, report *strings.Builder) {
	t.Helper()
	ctx := context.Background()
	env.clock.Set(now0)
	execOrFatal(t, env.pool, `DELETE FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, tenant)
	// The bulk plan-fixture monitors have no real spec; only the measured ones run.
	execOrFatal(t, env.pool, `UPDATE core.monitor_states SET enabled = false WHERE tenant_id <> $1`, tenant)
	kinds := map[string]string{}
	for i := 0; i < 200; i++ {
		var spec monitor.Spec
		kind := "threshold_1h"
		switch {
		case i < 100:
			spec = countSpec(def, ">", 1000)
		case i < 150:
			kind = "threshold_15m"
			spec = countSpec(def, ">", 1000)
			spec.Window = monitor.Window{Minutes: 15, StepMinutes: 15}
		default:
			kind = "change_point_1h"
			spec = monitor.Spec{Kind: monitor.KindChangePoint, Source: monitor.Source{Type: monitor.SourceRollup, RollupDefinitionID: def},
				Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, ChangePoint: &monitor.ChangePointTest{BaselineWeeks: 8, ZThreshold: 20}}
		}
		m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: fmt.Sprintf("measure_%03d", i), Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		kinds[m.ID] = kind
	}
	env.clock.Set(now0.Add(time.Hour + 5*time.Minute))
	started := time.Now()
	if err := runMonitorsParallel(ctx, env.engine, 4); err != nil {
		t.Fatalf("measurement run: %v", err)
	}
	wall := time.Since(started)
	rows, err := env.pool.Query(ctx, `SELECT monitor_id::text, duration_ms, groups_evaluated FROM core.monitor_evaluations WHERE tenant_id = $1`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	byKind := map[string][]int{}
	windows, seriesTotal := 0, 0
	for rows.Next() {
		var id string
		var ms, g int
		if err := rows.Scan(&id, &ms, &g); err != nil {
			t.Fatal(err)
		}
		byKind[kinds[id]] = append(byKind[kinds[id]], ms)
		windows++
		seriesTotal += g
	}
	rows.Close()
	if windows != 100+50*4+50 {
		t.Fatalf("measured %d windows, want 350", windows)
	}
	fmt.Fprintf(report, "\n# Measured evaluation cost: 200 monitors x 1,000 groups, one hour of windows, 4 concurrent workers\n")
	fmt.Fprintf(report, "windows evaluated: %d (100 hourly thresholds, 50 x 4 fifteen-minute thresholds, 50 hourly change points); series evaluated: %d\n", windows, seriesTotal)
	fmt.Fprintf(report, "wall time for the cycle: %s (%.1f series/s)\n", wall.Round(time.Millisecond), float64(seriesTotal)/wall.Seconds())
	names := make([]string, 0, len(byKind))
	for k := range byKind {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		ms := byKind[k]
		sort.Ints(ms)
		fmt.Fprintf(report, "%s window duration_ms: n=%d p50=%d p95=%d max=%d\n", k, len(ms), ms[len(ms)/2], ms[len(ms)*95/100], ms[len(ms)-1])
	}

	// Decision-count aggregation of 200,000 decisions (5,000 per batch).
	spec := monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceDecisionCounts},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, Window: monitor.Window{Minutes: 15, StepMinutes: 15},
		Threshold: &monitor.ThresholdTest{Operator: ">", Value: 1e9}}
	env.svc.DecisionCountBackfill = 2 * 24 * time.Hour
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "measure_decisions", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	env.engine.Config.DecisionCountMaxBatches = 1000
	started = time.Now()
	n, err := env.engine.AggregateDecisionCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	agg := time.Since(started)
	fmt.Fprintf(report, "\n# Measured decision-count aggregation (background job; not on the decision path)\n")
	fmt.Fprintf(report, "decisions folded: %d in %s (%.0f decisions/s, batches of %d)\n", n, agg.Round(time.Millisecond), float64(n)/agg.Seconds(),
		env.engine.Config.DecisionCountBatch)
	if n == 0 {
		t.Fatal("aggregation folded nothing")
	}
	measureDecisionCaptureTrigger(t, env, tenant, report)
}

// measureDecisionCaptureTrigger measures what the decision-count capture
// trigger adds to decision inserts: single-row inserts (the decision path
// inserts one decision per statement) and one 10,000-row statement, with the
// trigger disabled (baseline), with rows the trigger examines but does not
// capture (created before the cursor's feed_from, the same join cost as a
// tenant without a cursor) and with rows it captures into the feed. The
// trigger is disabled only inside this disposable database.
func measureDecisionCaptureTrigger(t *testing.T, env *monitorEnv, tenant string, report *strings.Builder) {
	t.Helper()
	ctx := context.Background()
	var scenario, iteration string
	var feedFrom time.Time
	if err := env.pool.QueryRow(ctx, `SELECT scenario_id::text, scenario_iteration_id::text FROM core.decisions WHERE tenant_id = $1 LIMIT 1`,
		tenant).Scan(&scenario, &iteration); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT feed_from FROM core.monitor_decision_count_cursors WHERE tenant_id = $1`, tenant).Scan(&feedFrom); err != nil {
		t.Fatal(err)
	}
	const single, bulk = 2000, 10000
	insertOne := `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, 'transactions', 'approve', $5)`
	insertMany := `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at)
		SELECT gen_random_uuid(), $1, $2, $3, $4 || i, 'transactions', 'approve', $5 FROM generate_series(1, $6::int) i`
	run := func(label string, at time.Time) (time.Duration, time.Duration) {
		durations := make([]time.Duration, single)
		for i := 0; i < single; i++ {
			started := time.Now()
			execOrFatal(t, env.pool, insertOne, tenant, scenario, iteration, fmt.Sprintf("%s-%d", label, i), at)
			durations[i] = time.Since(started)
		}
		sort.Slice(durations, func(a, b int) bool { return durations[a] < durations[b] })
		started := time.Now()
		execOrFatal(t, env.pool, insertMany, tenant, scenario, iteration, label+"-bulk-", at, bulk)
		return durations[single/2], time.Since(started)
	}
	feedBefore := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_decision_count_feed WHERE tenant_id = $1`, tenant)
	execOrFatal(t, env.pool, `ALTER TABLE core.decisions DISABLE TRIGGER monitor_decision_count_capture`)
	baseP50, baseBulk := run("base", feedFrom.Add(time.Hour))
	execOrFatal(t, env.pool, `ALTER TABLE core.decisions ENABLE TRIGGER monitor_decision_count_capture`)
	skipP50, skipBulk := run("skip", feedFrom.Add(-time.Hour))
	capP50, capBulk := run("cap", feedFrom.Add(time.Hour))
	captured := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_decision_count_feed WHERE tenant_id = $1`, tenant) - feedBefore
	if captured != single+bulk {
		t.Fatalf("trigger captured %d decisions, want %d", captured, single+bulk)
	}
	fmt.Fprintf(report, "\n# Measured decision-count capture trigger cost (on the decision insert path)\n")
	fmt.Fprintf(report, "single-row insert p50 over %d statements: trigger disabled %s, examined not captured %s, captured %s\n",
		single, baseP50.Round(time.Microsecond), skipP50.Round(time.Microsecond), capP50.Round(time.Microsecond))
	fmt.Fprintf(report, "one %d-row insert: trigger disabled %s, examined not captured %s, captured %s\n",
		bulk, baseBulk.Round(time.Millisecond), skipBulk.Round(time.Millisecond), capBulk.Round(time.Millisecond))
}

// runMonitorsParallel schedules due monitors and runs the claimed
// evaluations on a fixed number of workers, as River does with
// MONITOR_QUEUE_WORKERS, until nothing is due.
func runMonitorsParallel(ctx context.Context, engine MonitorEngine, workers int) error {
	for i := 0; i < 1000; i++ {
		var claims []ports.MonitorClaim
		n, err := engine.ScheduleDue(ctx, enqueueFunc(func(_ context.Context, _ pgx.Tx, c []ports.MonitorClaim) error {
			claims = append(claims, c...)
			return nil
		}))
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		work := make(chan ports.MonitorClaim)
		errs := make(chan error, len(claims))
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for c := range work {
					if err := engine.RunMonitor(ctx, c); err != nil {
						errs <- err
					}
				}
			}()
		}
		for _, c := range claims {
			work <- c
		}
		close(work)
		wg.Wait()
		close(errs)
		for err := range errs {
			return err
		}
	}
	return errors.New("monitors never settled")
}
