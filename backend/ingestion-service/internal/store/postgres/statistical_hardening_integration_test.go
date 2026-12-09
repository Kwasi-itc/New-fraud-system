package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// Hardening of the statistical pipeline (migrations 000010-000012): the
// delta drain plan, apply passes, bucket change tracking, backfill fencing
// and the urgent exclusion path.

func explainLines(t *testing.T, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, stmt string, args ...any) string {
	t.Helper()
	rows, err := q.Query(context.Background(), stmt, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func insertReadyRollupDefinition(t *testing.T, pool *pgxpool.Pool, tenantID, valueField string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `INSERT INTO core_ingestion.rollup_definitions
		(tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status)
		VALUES ($1, $2, 'transactions', 'merchant_id', 'created_at', $3, 'int', 'rev-1', 'ready')`, tenantID, id, valueField); err != nil {
		t.Fatal(err)
	}
	return id
}

func insertSyntheticDeltas(t *testing.T, pool *pgxpool.Pool, tenantID, defID string, n int, at time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		SELECT $1, $2, 'k-' || (g % 500), $4::timestamptz - make_interval(mins => g % 1440), 1, 1, g % 100
		FROM generate_series(1, $3) g`, tenantID, defID, n, at); err != nil {
		t.Fatal(err)
	}
}

// TestRollupDeltaDrainPlanIgnoresStaleStatistics pins the drain plan for a
// tenant the column statistics do not know yet (estimated at one row). The
// previous form, DELETE ... WHERE id IN (SELECT id ... FOR UPDATE SKIP
// LOCKED), was planned as a nested-loop semi join that re-ran the locking
// subquery per outer row in this state: in TestRollupApplyLagUnderIngestLoad
// (mode legacy) no delta was applied while one DELETE ran for over five
// minutes. The ctid form evaluates the claim once (InitPlan) and deletes by
// Tid Scan.
func TestRollupDeltaDrainPlanIgnoresStaleStatistics(t *testing.T) {
	pool, _, model := setupRollupIntegrationDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)

	// A known tenant in the statistics, then a new one inserted after ANALYZE.
	known := uuid.NewString()
	insertSyntheticDeltas(t, pool, known, insertReadyRollupDefinition(t, pool, known, "amount"), 20000, now)
	if _, err := pool.Exec(ctx, `ANALYZE core_ingestion.rollup_deltas`); err != nil {
		t.Fatal(err)
	}
	tenant := model.TenantID.String()
	def := insertReadyRollupDefinition(t, pool, tenant, "amount")
	insertSyntheticDeltas(t, pool, tenant, def, 20000, now)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	legacy := explainLines(t, tx, `EXPLAIN (COSTS OFF)
		DELETE FROM core_ingestion.rollup_deltas
		WHERE tenant_id = $1 AND id IN (
			SELECT id FROM core_ingestion.rollup_deltas
			WHERE tenant_id = $1 AND definition_id = $2
			ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING id`, tenant, def, 5000)
	t.Logf("legacy drain plan (not executed):\n%s", legacy)

	started := time.Now()
	plan := explainLines(t, tx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+rollupDeltaDrainSQL, tenant, def, 5000, nil, int64(0))
	elapsed := time.Since(started)
	t.Logf("drain plan (%v):\n%s", elapsed, plan)
	for _, want := range []string{"Tid Scan", "InitPlan"} {
		if !strings.Contains(plan, want) {
			t.Fatalf("drain plan lacks %q", want)
		}
	}
	for _, bad := range []string{"SubPlan", "Semi Join", "Seq Scan"} {
		if strings.Contains(plan, bad) {
			t.Fatalf("drain plan contains %q", bad)
		}
	}
	if !strings.Contains(plan, "rows=5000") {
		t.Fatalf("drain did not claim 5000 deltas")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("drain of 5000 deltas took %v", elapsed)
	}
}

// TestRollupApplyPassQueryPlans pins the apply pass's work-list probe and
// the "buckets changed since X for definition Y" read of rollup_buckets_v1
// at a representative bucket count.
func TestRollupApplyPassQueryPlans(t *testing.T) {
	pool, _, model := setupRollupIntegrationDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	now := time.Now().UTC().Truncate(time.Hour)
	var defs []string
	for i := 0; i < 20; i++ {
		defs = append(defs, insertReadyRollupDefinition(t, pool, tenant, fmt.Sprintf("v%d", i)))
	}
	// 20 definitions x 3 resolutions x 2,000 buckets, changed over 10 days.
	if _, err := pool.Exec(ctx, `
		INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, rows, value_count, value_sum, last_changed_at)
		SELECT $1, d, r, 'k-' || g, $3::timestamptz - make_interval(hours => g), 1, 1, 1,
			$3::timestamptz - make_interval(mins => (g * 7) % 14400)
		FROM unnest($2::uuid[]) d, unnest(ARRAY[900, 3600, 86400]) r, generate_series(1, 2000) g`, tenant, defs, now); err != nil {
		t.Fatal(err)
	}
	insertSyntheticDeltas(t, pool, tenant, defs[3], 100, now)
	if _, err := pool.Exec(ctx, `ANALYZE core_ingestion.rollup_buckets; ANALYZE core_ingestion.rollup_deltas; ANALYZE core_ingestion.rollup_definitions`); err != nil {
		t.Fatal(err)
	}

	ready := explainLines(t, pool, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+readyDefinitionsWithPendingDeltasSQL)
	t.Logf("ready definitions with pending deltas:\n%s", ready)
	if strings.Contains(ready, "Seq Scan on rollup_deltas") {
		t.Fatalf("work-list probe scans rollup_deltas")
	}

	changed := explainLines(t, pool, `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF)
		SELECT group_value, bucket_start, partition_value, rows, value_count, value_sum, value_sum_sq, last_changed_at
		FROM core_ingestion.rollup_buckets_v1
		WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 3600 AND last_changed_at > $3
		ORDER BY last_changed_at
		LIMIT 1000`, tenant, defs[7], now.Add(-2*time.Hour))
	t.Logf("buckets changed since X:\n%s", changed)
	if !strings.Contains(changed, "rollup_buckets_changed_idx") {
		t.Fatalf("changed-since read does not use rollup_buckets_changed_idx")
	}
	if strings.Contains(changed, "Seq Scan") {
		t.Fatalf("changed-since read scans rollup_buckets")
	}
}

// TestRollupLastChangedAtTracksApplierAndBackfill: the applier bumps
// last_changed_at of exactly the buckets it folds into (including a late
// event into an old bucket); a backfill rewrites every bucket.
func TestRollupLastChangedAtTracksApplierAndBackfill(t *testing.T) {
	pool, cache, model := setupRollupIntegrationDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	tm := NewTransactionManager(pool)
	now := time.Now().UTC().Truncate(time.Hour)
	day := 24 * time.Hour
	for i := 0; i < 5; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
			"object_id": fmt.Sprintf("lc-%d", i), "merchant_id": "m1", "amount": int64(10), "created_at": now.Add(-time.Duration(i) * day),
		}, now)
	}
	def, err := NewRollupRepository(pool).UpsertDefinition(ctx, ingestion.RollupDefinition{
		TenantID: tenant, ID: uuid.NewString(), TableName: "transactions", GroupField: "merchant_id", TimeField: "created_at",
		ValueField: "amount", ValueType: ingestion.RollupValueTypeInt, ModelVersion: model.RevisionID, Status: ingestion.RollupStatusCapturing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 20*time.Millisecond, now); err != nil {
		t.Fatal(err)
	}
	tm.RollupCache().InvalidateAll()
	_ = cache
	changedAt := func() map[string]time.Time {
		rows, err := pool.Query(ctx, `SELECT bucket_start, last_changed_at FROM core_ingestion.rollup_buckets_v1
			WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 86400`, tenant, def.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]time.Time{}
		for rows.Next() {
			var b, c time.Time
			if err := rows.Scan(&b, &c); err != nil {
				t.Fatal(err)
			}
			out[b.UTC().Format(time.DateOnly)] = c
		}
		return out
	}
	afterBackfill := changedAt()
	if len(afterBackfill) != 5 {
		t.Fatalf("buckets after backfill = %d", len(afterBackfill))
	}

	// A late event into the bucket three days back.
	late := now.Add(-3 * day)
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "lc-late", "merchant_id": "m1", "amount": int64(5), "created_at": late}, now)
	drainAll(t, pool, tenant, def.ID, now)
	afterApply := changedAt()
	lateKey := late.Format(time.DateOnly)
	for k, v := range afterApply {
		if k == lateKey {
			if !v.After(afterBackfill[k]) {
				t.Fatalf("late bucket %s last_changed_at not bumped: %v -> %v", k, afterBackfill[k], v)
			}
			continue
		}
		if !v.Equal(afterBackfill[k]) {
			t.Fatalf("untouched bucket %s last_changed_at moved: %v -> %v", k, afterBackfill[k], v)
		}
	}

	// A rebuild rewrites every bucket.
	if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 20*time.Millisecond, now); err != nil {
		t.Fatal(err)
	}
	for k, v := range changedAt() {
		if !v.After(afterApply[k]) {
			t.Fatalf("bucket %s not rewritten by backfill", k)
		}
	}
}

// rollupTruth compares a definition's daily buckets with the tenant table.
func assertRollupMatchesTable(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel, defID string) {
	t.Helper()
	var diff int
	if err := pool.QueryRow(context.Background(), fmt.Sprintf(`
		WITH truth AS (
			SELECT merchant_id AS g, count(*)::bigint AS n, COALESCE(sum(amount), 0)::numeric AS s
			FROM %s WHERE merchant_id IS NOT NULL AND created_at IS NOT NULL GROUP BY 1
		), got AS (
			SELECT group_value AS g, sum(rows)::bigint AS n, sum(value_sum)::numeric AS s
			FROM core_ingestion.rollup_buckets
			WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 86400
			GROUP BY 1 HAVING sum(rows) <> 0
		)
		SELECT count(*) FROM truth FULL JOIN got USING (g)
		WHERE truth.n IS DISTINCT FROM got.n OR truth.s IS DISTINCT FROM got.s`,
		sanitizeIdentifier(model.SchemaName, "transactions")), model.TenantID.String(), defID).Scan(&diff); err != nil {
		t.Fatal(err)
	}
	if diff != 0 {
		t.Fatalf("%d groups differ between rollup and table", diff)
	}
}

func seedRollupTable(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel, n int, now time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), fmt.Sprintf(`
		INSERT INTO %s (id, object_id, merchant_id, amount, created_at, updated_at)
		SELECT gen_random_uuid(), 'seed-' || g, 'm' || (g %% 20), g %% 1000, $1::timestamptz - make_interval(mins => g %% 20000), now()
		FROM generate_series(1, $2) g`, sanitizeIdentifier(model.SchemaName, "transactions")), now, n); err != nil {
		t.Fatal(err)
	}
}

func newCapturingDefinition(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel) ingestion.RollupDefinition {
	t.Helper()
	def, err := NewRollupRepository(pool).UpsertDefinition(context.Background(), ingestion.RollupDefinition{
		TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions", GroupField: "merchant_id", TimeField: "created_at",
		ValueField: "amount", ValueType: ingestion.RollupValueTypeInt, ModelVersion: model.RevisionID, Status: ingestion.RollupStatusCapturing,
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

// TestRollupBackfillFencing: a run overtaken by a newer run of the same
// definition (a River rescue re-running the job while the first execution is
// still alive) stops with ErrRollupBackfillSuperseded and leaves the newer
// run's buckets exact; a run whose definition is disabled meanwhile does not
// flip it back to 'ready'; running a completed backfill again is harmless.
func TestRollupBackfillFencing(t *testing.T) {
	pool, _, model := setupRollupIntegrationDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	tm := NewTransactionManager(pool)
	now := time.Now().UTC().Truncate(time.Minute)
	seedRollupTable(t, pool, model, 3000, now)
	def := newCapturingDefinition(t, pool, model)

	t.Run("superseded", func(t *testing.T) {
		firstErr := make(chan error, 1)
		go func() {
			// The first execution stalls in its cache barrier after stamping
			// its run id.
			firstErr <- RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 600*time.Millisecond, now)
		}()
		time.Sleep(150 * time.Millisecond)
		if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 0, now); err != nil {
			t.Fatalf("second execution: %v", err)
		}
		if err := <-firstErr; !errors.Is(err, ErrRollupBackfillSuperseded) {
			t.Fatalf("first execution = %v, want ErrRollupBackfillSuperseded", err)
		}
		got, err := NewRollupRepository(pool).GetDefinition(ctx, tenant, def.ID)
		if err != nil || got.Status != ingestion.RollupStatusReady {
			t.Fatalf("status = %v %v", got.Status, err)
		}
		assertRollupMatchesTable(t, pool, model, def.ID)
	})

	t.Run("rerun", func(t *testing.T) {
		tm.RollupCache().InvalidateAll()
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "fence-new", "merchant_id": "m3", "amount": int64(7), "created_at": now}, now)
		if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 0, now); err != nil {
			t.Fatal(err)
		}
		drainAll(t, pool, tenant, def.ID, now)
		assertRollupMatchesTable(t, pool, model, def.ID)
	})

	t.Run("disabled", func(t *testing.T) {
		runErr := make(chan error, 1)
		go func() {
			runErr <- RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 600*time.Millisecond, now)
		}()
		time.Sleep(150 * time.Millisecond)
		if err := NewRollupRepository(pool).UpdateDefinitionStatus(ctx, tenant, def.ID, ingestion.RollupStatusDisabled, nil); err != nil {
			t.Fatal(err)
		}
		if err := <-runErr; !errors.Is(err, ErrRollupBackfillSuperseded) {
			t.Fatalf("run = %v, want ErrRollupBackfillSuperseded", err)
		}
		got, err := NewRollupRepository(pool).GetDefinition(ctx, tenant, def.ID)
		if err != nil || got.Status != ingestion.RollupStatusDisabled {
			t.Fatalf("status = %v %v, want disabled", got.Status, err)
		}
		// A disabled definition is not restarted by a late execution either.
		if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 0, now); !errors.Is(err, ErrRollupBackfillSuperseded) {
			t.Fatalf("late execution on disabled = %v", err)
		}
	})
}

// TestRollupApplyPassConcurrentWithIngest runs two apply passes in a loop
// (two workers or replicas) while ingest writes, then checks exact parity
// with the table and that the passes partitioned the definitions.
func TestRollupApplyPassConcurrentWithIngest(t *testing.T) {
	pool, _, model := setupRollupIntegrationDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	tm := NewTransactionManager(pool)
	now := time.Now().UTC().Truncate(time.Minute)
	seedRollupTable(t, pool, model, 2000, now)
	def := newCapturingDefinition(t, pool, model)
	if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 20*time.Millisecond, now); err != nil {
		t.Fatal(err)
	}
	tm.RollupCache().InvalidateAll()
	keys := []RollupDefinitionKey{{TenantID: tenant, DefinitionID: def.ID}}

	stop := make(chan struct{})
	var appliers sync.WaitGroup
	var mu sync.Mutex
	var passErrs []error
	busy := 0
	for w := 0; w < 2; w++ {
		appliers.Add(1)
		go func() {
			defer appliers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				stats, err := RunRollupApplyPass(ctx, pool, RollupApplyPassOptions{BatchSize: 50, Definitions: keys})
				mu.Lock()
				busy += stats.Busy
				if err != nil {
					passErrs = append(passErrs, err)
				}
				mu.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	var writers sync.WaitGroup
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			for i := 0; i < 50; i++ {
				err := tm.Run(ctx, func(s ports.MutationStore) error {
					for j := 0; j < 10; j++ {
						rec := map[string]any{"object_id": fmt.Sprintf("live-%d-%d-%d", w, i, j), "merchant_id": fmt.Sprintf("m%d", (i+j)%20),
							"amount": int64(i * j), "created_at": now.Add(-time.Duration(j) * time.Hour)}
						if _, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions", rec, ingestion.ModeCreate, now); err != nil {
							return err
						}
					}
					// Moves a seeded record to another group and amount.
					_, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions",
						map[string]any{"object_id": fmt.Sprintf("seed-%d", 1+(w*50+i)), "merchant_id": "moved", "amount": int64(1)}, ingestion.ModePatch, now)
					return err
				})
				if err != nil {
					t.Errorf("ingest: %v", err)
					return
				}
			}
		}(w)
	}
	writers.Wait()
	close(stop)
	appliers.Wait()
	if len(passErrs) > 0 {
		t.Fatalf("apply pass errors: %v", passErrs)
	}
	if _, err := RunRollupApplyPass(ctx, pool, RollupApplyPassOptions{Definitions: keys}); err != nil {
		t.Fatal(err)
	}
	assertRollupMatchesTable(t, pool, model, def.ID)
	t.Logf("passes skipped a definition held by the other pass %d times", busy)
}

// TestTrainingExclusionReachesProfilesWithoutHourlyRefresh measures the
// exclusion -> profile path. Before (the hourly refresh is the only profile
// writer): after the consumer and the applier have run, the profile still
// counts the excluded record until RefreshProfiles. After: the consumer's
// deltas are urgent, and RefreshUrgentProfiles applies them and recomputes
// the touched entities, so the profile reflects the exclusion as soon as the
// urgent refresh job runs (enqueued by the consumer; periodic fallback 10s).
func TestTrainingExclusionReachesProfilesWithoutHourlyRefresh(t *testing.T) {
	pool := exclusionTestDB(t)
	ctx := context.Background()
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 300, 41)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	tenant := f.tenant()

	profileRows := func(merchant string) int64 {
		var n int64
		if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(row_count), 0)::bigint FROM core_ingestion.entity_profiles_v1
			WHERE tenant_id = $1 AND profile_scope = 'entity' AND entity_value = $2`, tenant, merchant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	pick := func(skip string) (string, string) {
		var obj, merchant string
		if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT object_id, merchant_id FROM %s
			WHERE merchant_id IS NOT NULL AND created_at IS NOT NULL AND merchant_id <> $1 ORDER BY object_id LIMIT 1`, f.table()), skip).
			Scan(&obj, &merchant); err != nil {
			t.Fatal(err)
		}
		return obj, merchant
	}

	// Before: the path without the urgent refresh.
	objA, merchantA := pick("")
	beforeA := profileRows(merchantA)
	startA := time.Now()
	insertManualExclusion(t, pool, tenant, "transactions", objA)
	sequence(t, pool)
	consumeAll(t, consumer)
	f.drain(t)
	if got := profileRows(merchantA); got != beforeA {
		t.Fatalf("profile changed without a refresh: %d -> %d", beforeA, got)
	}
	t.Logf("before: after sequencer, consumer and applier (%v) the profile still counts the excluded record; it is corrected only by the hourly refresh", time.Since(startA).Round(time.Millisecond))
	if _, err := RefreshProfiles(ctx, pool, f.now, 100); err != nil {
		t.Fatal(err)
	}
	if got := profileRows(merchantA); got != beforeA-1 {
		t.Fatalf("after hourly refresh = %d, want %d", got, beforeA-1)
	}

	// After: the urgent path.
	objB, merchantB := pick(merchantA)
	beforeB := profileRows(merchantB)
	startB := time.Now()
	insertManualExclusion(t, pool, tenant, "transactions", objB)
	sequence(t, pool)
	consumeAll(t, consumer)
	var urgent int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1 AND urgent`, tenant).Scan(&urgent); err != nil || urgent == 0 {
		t.Fatalf("urgent deltas = %d %v", urgent, err)
	}
	stats, err := RefreshUrgentProfiles(ctx, pool, f.now, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(startB)
	if got := profileRows(merchantB); got != beforeB-1 {
		t.Fatalf("after urgent refresh = %d, want %d (stats %+v)", got, beforeB-1, stats)
	}
	if stats.Recomputed == 0 || stats.Remaining {
		t.Fatalf("urgent refresh stats %+v", stats)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM core_ingestion.profile_dirty_entities WHERE tenant_id = $1 AND urgent)
		+ (SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1 AND urgent)`, tenant).Scan(&left); err != nil || left != 0 {
		t.Fatalf("urgent work left = %d %v", left, err)
	}
	t.Logf("after: sequencer + consumer + urgent refresh took %v of processing; stats %+v", elapsed.Round(time.Millisecond), stats)
	// The result equals what the hourly refresh would compute.
	f.assertMatchesRebuild(t, "after urgent refresh")

	// An idle urgent run is two empty partial-index probes.
	idleStart := time.Now()
	if idle, err := RefreshUrgentProfiles(ctx, pool, f.now, 100, 0); err != nil || idle.Recomputed != 0 || idle.Applied.Batches != 0 {
		t.Fatalf("idle urgent run %+v %v", idle, err)
	}
	t.Logf("idle urgent run %v", time.Since(idleStart).Round(time.Microsecond))
}

// TestRollupPipelineMetrics: backlog and oldest age per definition, capped
// counts, dirty entity counts, and the bounded plan of the backlog read.
func TestRollupPipelineMetrics(t *testing.T) {
	pool, _, model := setupRollupIntegrationDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	now := time.Now().UTC()
	small := insertReadyRollupDefinition(t, pool, tenant, "amount")
	big := insertReadyRollupDefinition(t, pool, tenant, "float_amount")
	insertSyntheticDeltas(t, pool, tenant, small, 25, now)
	insertSyntheticDeltas(t, pool, tenant, big, PipelineCountCap+500, now)
	// Representative table size for the plan: another tenant's large backlog.
	other := uuid.NewString()
	insertSyntheticDeltas(t, pool, other, insertReadyRollupDefinition(t, pool, other, "amount"), 200000, now)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM core_ingestion.rollup_definitions WHERE tenant_id = $1`, other)
	})
	if _, err := pool.Exec(ctx, `UPDATE core_ingestion.rollup_deltas SET captured_at = now() - interval '10 minutes'
		WHERE tenant_id = $1 AND definition_id = $2`, tenant, small); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE core_ingestion.rollup_deltas`); err != nil {
		t.Fatal(err)
	}
	m, err := ReadRollupPipelineMetrics(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	byDef := map[string]RollupDefinitionBacklog{}
	for _, b := range m.PendingByDefinition {
		if b.TenantID == tenant {
			byDef[b.DefinitionID] = b
		}
	}
	if b := byDef[small]; b.PendingDeltas != 25 || b.PendingDeltasCapped || b.OldestAgeSeconds < 590 {
		t.Fatalf("small backlog = %+v", b)
	}
	if b := byDef[big]; b.PendingDeltas != PipelineCountCap || !b.PendingDeltasCapped {
		t.Fatalf("big backlog = %+v", b)
	}
	if m.OldestPendingAgeSeconds < 590 {
		t.Fatalf("oldest age = %v", m.OldestPendingAgeSeconds)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, rollupBacklogPlannerSettings); err != nil {
		t.Fatal(err)
	}
	plan := explainLines(t, tx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+rollupBacklogSQL, PipelineCountCap, maxPipelineDefinitions)
	t.Logf("backlog read:\n%s", plan)
	for _, bad := range []string{"Seq Scan on rollup_deltas", "Bitmap Heap Scan on rollup_deltas"} {
		if strings.Contains(plan, bad) {
			t.Fatalf("backlog read uses %s", bad)
		}
	}
}

// seenPairProbeSQL is the reference decision-engine probe for "a record other
// than the one being evaluated, not excluded from training, sighted this
// pair before T": $1 tenant, $2 set name, $3 entity, $4 value, $5 the
// evaluated record's object_id, $6 T.
const seenPairProbeSQL = `
	SELECT EXISTS (
		SELECT 1 FROM core_ingestion.entity_seen_value_records_v1
		WHERE tenant_id = $1 AND set_name = $2 AND entity_value = $3 AND seen_value = $4
			AND object_id <> $5 AND sighted_at < $6 AND NOT training_excluded)`

// TestSeenValueMarkersTrainingExcludedFlag: in a table with a seen-value set
// and no profile, records created inside an active period exclusion are
// covered at ingest, so the markers view flags them; a reversal clears the
// flag; the exclusion-aware pair probe is indexed.
func TestSeenValueMarkersTrainingExcludedFlag(t *testing.T) {
	pool := exclusionTestDB(t)
	ctx := context.Background()
	model := newTenantModel(t, pool)
	models := modelsFor(t, pool, model)
	tenant := model.TenantID.String()
	def := createSeenSet(t, pool, model, 1000, 400)
	tm := NewTransactionManager(pool)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	at := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	periodStart, periodEnd := at.Add(-24*time.Hour), at.Add(24*time.Hour)

	excl := insertPeriodExclusion(t, pool, tenant, "transactions", "merchant_id", "m1", "created_at", periodStart, periodEnd)
	sequence(t, pool)
	consumeAll(t, consumer)

	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "te-in", "merchant_id": "m1", "card_id": "c1", "created_at": at}, at)
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "te-out", "merchant_id": "m1", "card_id": "c1", "created_at": periodEnd.Add(time.Hour)}, at.Add(time.Minute))
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "te-other", "merchant_id": "m2", "card_id": "c1", "created_at": at}, at)
	flags := func() map[string]bool {
		out := map[string]bool{}
		for _, id := range []string{"te-in", "te-out", "te-other"} {
			m := readMarkerRow(t, pool, tenant, def.Name, id)
			if m == nil {
				t.Fatalf("no marker for %s", id)
			}
			out[id] = m.excluded
		}
		return out
	}
	if got := flags(); !got["te-in"] || got["te-out"] || got["te-other"] {
		t.Fatalf("training_excluded = %v, want only te-in", got)
	}
	probe := func(objectID string, before time.Time) bool {
		var seen bool
		if err := pool.QueryRow(ctx, seenPairProbeSQL, tenant, def.Name, "m1", "c1", objectID, before).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		return seen
	}
	// For a new record at at+2m: te-out (not excluded) proves the pair seen.
	if !probe("te-new", at.Add(2*time.Minute)) {
		t.Fatal("non-excluded earlier sighting not found")
	}
	// Before te-out's sighting only the excluded te-in exists: the probe is
	// false, which means "no non-excluded proof", not "unseen" (README).
	if probe("te-new", at.Add(30*time.Second)) {
		t.Fatal("excluded sighting counted as proof")
	}

	reverseExclusion(t, pool, tenant, excl)
	sequence(t, pool)
	consumeAll(t, consumer)
	if got := flags(); got["te-in"] {
		t.Fatalf("training_excluded after reversal = %v", got)
	}

	// Plan of the probe at a representative marker count.
	if _, err := pool.Exec(ctx, `
		INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
		SELECT $1, $2, 'bulk-' || g, 'm' || (g % 2000), 'c' || (g % 37), $3::timestamptz - make_interval(secs => g)
		FROM generate_series(1, 200000) g`, tenant, def.ID, at); err != nil {
		t.Fatal(err)
	}
	// A quarter of the bulk records covered (the reversed exclusion's state
	// row satisfies the foreign key).
	if _, err := pool.Exec(ctx, `
		INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1, 'transactions', 'bulk-' || g, $2 FROM generate_series(4, 200000, 4) g`, tenant, excl); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE core_ingestion.entity_seen_value_records; ANALYZE core_ingestion.training_excluded_records`); err != nil {
		t.Fatal(err)
	}
	plan := explainLines(t, pool, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+seenPairProbeSQL, tenant, def.Name, "m7", "c7", "te-new", at)
	t.Logf("exclusion-aware pair probe:\n%s", plan)
	if !strings.Contains(plan, "entity_seen_value_records_pair_idx") {
		t.Fatalf("probe does not use entity_seen_value_records_pair_idx")
	}
	if strings.Contains(plan, "Seq Scan on entity_seen_value_records") || strings.Contains(plan, "Seq Scan on training_excluded_records") {
		t.Fatalf("probe scans a table")
	}
}
