package postgres

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// All-activity totals (migration 000016): profile-purpose rollups keep
// excluding records under training exclusion from rows/value_*, and maintain
// the excluded contribution in excluded_* so that rollup_buckets_v1.all_* is
// the unadjusted total that monitors read.

// entityTotals is one entity's 1d totals read through rollup_buckets_v1.
type entityTotals struct {
	rows, excludedRows, allRows int64
	sum, excludedSum, allSum    string
}

func readEntityTotals(t *testing.T, f exclFixture, defID, group string) entityTotals {
	t.Helper()
	var e entityTotals
	if err := f.pool.QueryRow(context.Background(), `
		SELECT COALESCE(sum(v.rows), 0)::bigint, COALESCE(sum(v.all_rows - v.rows), 0)::bigint, COALESCE(sum(v.all_rows), 0)::bigint,
			trim_scale(COALESCE(sum(v.value_sum), 0))::text, trim_scale(COALESCE(sum(v.all_value_sum - v.value_sum), 0))::text,
			trim_scale(COALESCE(sum(v.all_value_sum), 0))::text
		FROM core_ingestion.rollup_buckets_v1 v
		WHERE v.tenant_id = $1 AND v.definition_id = $2 AND v.resolution = 86400 AND v.group_value = $3`,
		f.tenant(), defID, group).Scan(&e.rows, &e.excludedRows, &e.allRows, &e.sum, &e.excludedSum, &e.allSum); err != nil {
		t.Fatal(err)
	}
	return e
}

func histogramCount(t *testing.T, f exclFixture, defID, group string) int64 {
	t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(sum(count), 0)::bigint FROM core_ingestion.rollup_histograms
		WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3`, f.tenant(), defID, group).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func allActivityFrom(t *testing.T, f exclFixture, defID string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT all_activity_from FROM core_ingestion.rollup_definitions_v1
		WHERE tenant_id = $1 AND definition_id = $2`, f.tenant(), defID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// TestRollupAllActivityFollowsExclusions: a record covered at ingest writes a
// flagged delta (no histogram bin) that reaches only the excluded columns; a
// patch of an excluded record moves its excluded contribution with its
// values (also across entities); an exclusion applied and reversed through
// the consumer, record or period scope, moves the contribution between the
// baseline and the excluded columns and leaves the all-activity total
// constant; excluded deltas never mark profile entities dirty; the
// aggregate-purpose rollup has no excluded contribution; and every column
// of the incremental state equals a from-scratch rebuild.
func TestRollupAllActivityFollowsExclusions(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 60, 29)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	ctx := context.Background()
	entity := f.profiles[0].Rollup.ID
	at := f.now.Add(-2 * 24 * time.Hour)
	create := func(id, merchant, account string, amount float64) {
		f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": id, "merchant_id": merchant, "account_id": account,
			"kind": "payout", "category": "retail", "float_amount": amount, "created_at": at})
	}
	want := func(label, group string, rows, excluded int64, sum, excludedSum string) {
		t.Helper()
		f.drain(t)
		got := readEntityTotals(t, f, entity, group)
		if got.rows != rows || got.excludedRows != excluded || got.allRows != rows+excluded || got.sum != sum || got.excludedSum != excludedSum {
			t.Fatalf("%s: %s totals = %+v, want rows=%d excluded=%d sum=%s excluded_sum=%s", label, group, got, rows, excluded, sum, excludedSum)
		}
		if h := histogramCount(t, f, entity, group); h != rows {
			t.Fatalf("%s: %s histogram count = %d, want %d (excluded records never enter histograms)", label, group, h, rows)
		}
	}

	create("aa-1", "ma", "acct-a", 10)
	create("aa-2", "ma", "acct-a", 20)
	want("created", "ma", 2, 0, "30", "0")

	// Record exclusion through the consumer: the retraction and its excluded
	// mirror are written together; only the retraction is urgent.
	manual := insertManualExclusion(t, pool, f.tenant(), "transactions", "aa-1")
	sequence(t, pool)
	consumeAll(t, consumer)
	var urgent, excluded, excludedUrgent, excludedBins int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE urgent), count(*) FILTER (WHERE excluded),
			count(*) FILTER (WHERE excluded AND urgent), count(*) FILTER (WHERE excluded AND value_bin IS NOT NULL)
		FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, f.tenant()).Scan(&urgent, &excluded, &excludedUrgent, &excludedBins); err != nil {
		t.Fatal(err)
	}
	if urgent == 0 || excluded != urgent || excludedUrgent != 0 || excludedBins != 0 {
		t.Fatalf("consumer deltas: urgent=%d excluded=%d excluded+urgent=%d excluded with bin=%d", urgent, excluded, excludedUrgent, excludedBins)
	}
	want("record excluded", "ma", 1, 1, "20", "10")

	// A record excluded before it exists is flagged at ingest.
	future := insertManualExclusion(t, pool, f.tenant(), "transactions", "aa-3")
	sequence(t, pool)
	consumeAll(t, consumer)
	create("aa-3", "ma", "acct-a", 5)
	var flagged int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.rollup_deltas
		WHERE tenant_id = $1 AND source_object_id = 'aa-3' AND excluded AND value_bin IS NULL AND NOT urgent`, f.tenant()).Scan(&flagged); err != nil || flagged != len(f.profiles) {
		t.Fatalf("ingest of a covered record: %d flagged deltas, want one per profile definition (%d): %v", flagged, len(f.profiles), err)
	}
	want("covered at ingest", "ma", 1, 2, "20", "15")

	// Patches of an excluded record: value, then entity. Nothing reaches the
	// baseline and no profile entity is marked dirty by them.
	f.settle(t)
	var dirtyBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.profile_dirty_entities WHERE tenant_id = $1`, f.tenant()).Scan(&dirtyBefore); err != nil {
		t.Fatal(err)
	}
	f.ingest(t, ingestion.ModePatch, map[string]any{"object_id": "aa-1", "float_amount": 12.5})
	want("value patch while excluded", "ma", 1, 2, "20", "17.5")
	f.ingest(t, ingestion.ModePatch, map[string]any{"object_id": "aa-1", "merchant_id": "mb"})
	want("entity patch while excluded (old entity)", "ma", 1, 1, "20", "5")
	want("entity patch while excluded (new entity)", "mb", 0, 1, "0", "12.5")
	var dirtyProfile int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.profile_dirty_entities p
		JOIN core_ingestion.rollup_definitions d ON d.tenant_id = p.tenant_id AND d.id = p.definition_id
		WHERE p.tenant_id = $1 AND d.purpose = 'profile'`, f.tenant()).Scan(&dirtyProfile); err != nil || dirtyProfile != dirtyBefore {
		t.Fatalf("excluded deltas marked profile entities dirty: %d (before %d) %v", dirtyProfile, dirtyBefore, err)
	}

	// Period exclusion: existing in-period records are covered by expansion,
	// a later create in the period at ingest; the all-activity total of the
	// entity stays what the raw table holds.
	create("pp-1", "mp", "acct-p", 1)
	create("pp-2", "mp", "acct-p", 2)
	create("pp-3", "mp", "acct-other", 4)
	want("period entity before", "mp", 3, 0, "7", "0")
	period := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-p", "created_at", at.Add(-time.Hour), at.Add(time.Hour))
	sequence(t, pool)
	consumeAll(t, consumer)
	want("period applied", "mp", 1, 2, "4", "3")
	create("pp-4", "mp", "acct-p", 8)
	want("created in period", "mp", 1, 3, "4", "11")

	// Reversals move everything back to the baseline at current values.
	for _, id := range []uuid.UUID{manual, future, period} {
		reverseExclusion(t, pool, f.tenant(), id)
	}
	sequence(t, pool)
	consumeAll(t, consumer)
	want("reversed (ma)", "ma", 2, 0, "25", "0")
	want("reversed (mb)", "mb", 1, 0, "12.5", "0")
	want("reversed (mp)", "mp", 4, 0, "15", "0")

	// Exclude again (so the rebuild compares non-zero excluded columns) and
	// check the aggregate-purpose rollup never carries excluded totals.
	insertManualExclusion(t, pool, f.tenant(), "transactions", "aa-2")
	insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-p", "created_at", at.Add(-time.Hour), at.Add(time.Hour))
	sequence(t, pool)
	consumeAll(t, consumer)
	want("excluded again (ma)", "ma", 1, 1, "5", "20")
	want("excluded again (mp)", "mp", 1, 3, "4", "11")
	var aggExcluded int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.rollup_buckets_v1
		WHERE tenant_id = $1 AND definition_id = $2 AND (all_rows <> rows OR all_value_sum <> value_sum)`, f.tenant(), f.aggregate.ID).Scan(&aggExcluded); err != nil || aggExcluded != 0 {
		t.Fatalf("aggregate-purpose buckets with excluded totals: %d %v", aggExcluded, err)
	}
	f.assertMatchesRebuild(t, "all activity")
	for _, p := range f.profiles {
		if m := allActivityFrom(t, f, p.Rollup.ID); m != nil {
			t.Fatalf("all_activity_from after rebuild = %v, want NULL", m)
		}
	}
}

// TestRollupAllActivityMarkerAndMigrationRollback: migration 000016 marks
// only profile-purpose definitions of tables that already have covers;
// re-running it does not move a marker; its down migration drops the columns
// and pending excluded deltas but keeps the baseline; a new backfill run
// clears the marker; and a reconcile that finds wrong all-activity totals in
// a bucket the marker claims complete advances the marker instead of
// disabling the profile.
func TestRollupAllActivityMarkerAndMigrationRollback(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	covered := newExclusionFixture(t, pool, models, true, 40, 31)
	plain := newExclusionFixture(t, pool, models, true, 40, 37)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	ctx := context.Background()
	insertManualExclusion(t, pool, covered.tenant(), "transactions", "tx-1")
	insertManualExclusion(t, pool, covered.tenant(), "transactions", "tx-2")
	sequence(t, pool)
	consumeAll(t, consumer)
	// Leave the consumer's deltas pending: the down migration must delete
	// the excluded ones and keep the baseline ones.
	var pendingExcluded, pendingBaseline int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE excluded), count(*) FILTER (WHERE NOT excluded)
		FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, covered.tenant()).Scan(&pendingExcluded, &pendingBaseline); err != nil || pendingExcluded == 0 {
		t.Fatalf("pending excluded deltas = %d %v", pendingExcluded, err)
	}

	_, file, _, _ := runtime.Caller(0)
	base := filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata", "000016_rollup_all_activity")
	columnsOf := func(table string) string {
		var cols string
		if err := pool.QueryRow(ctx, `SELECT string_agg(column_name, ',' ORDER BY ordinal_position) FROM information_schema.columns
			WHERE table_schema = 'core_ingestion' AND table_name = $1`, table).Scan(&cols); err != nil {
			t.Fatal(err)
		}
		return cols
	}
	latest := map[string]string{}
	tables := []string{"rollup_buckets_v1", "rollup_definitions_v1", "rollup_buckets", "rollup_deltas", "rollup_definitions"}
	for _, v := range tables {
		latest[v] = columnsOf(v)
	}

	applyContractSQL(t, pool, base+".down.sql")
	for _, v := range tables {
		if got := columnsOf(v); strings.Contains(got, "excluded") || strings.Contains(got, "all_") {
			t.Fatalf("%s after down: %s", v, got)
		}
	}
	if got := columnsOf("rollup_buckets_v1"); !strings.HasSuffix(got, "value_sum_sq,last_changed_at") {
		t.Fatalf("rollup_buckets_v1 after down = %s, want the 000010 shape", got)
	}
	var pendingAfterDown int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, covered.tenant()).Scan(&pendingAfterDown); err != nil || pendingAfterDown != pendingBaseline {
		t.Fatalf("pending deltas after down = %d, want the %d baseline deltas %v", pendingAfterDown, pendingBaseline, err)
	}

	applyContractSQL(t, pool, base+".up.sql")
	for _, v := range tables {
		if got := columnsOf(v); got != latest[v] {
			t.Fatalf("%s after up = %s, want %s", v, got, latest[v])
		}
	}
	markers := func() map[string]*time.Time {
		out := map[string]*time.Time{}
		for _, f := range []exclFixture{covered, plain} {
			for _, id := range f.definitionIDs() {
				out[id] = allActivityFrom(t, f, id)
			}
		}
		return out
	}
	first := markers()
	for _, p := range covered.profiles {
		if first[p.Rollup.ID] == nil {
			t.Fatalf("profile definition %s of a table with covers has no marker", p.Rollup.ID)
		}
	}
	if first[covered.aggregate.ID] != nil {
		t.Fatal("aggregate-purpose definition was marked")
	}
	for _, id := range plain.definitionIDs() {
		if first[id] != nil {
			t.Fatalf("definition %s of a tenant without covers was marked", id)
		}
	}
	applyContractSQL(t, pool, base+".up.sql") // re-runnable: markers unchanged
	for id, m := range markers() {
		if (m == nil) != (first[id] == nil) || (m != nil && !m.Equal(*first[id])) {
			t.Fatalf("re-run moved the marker of %s: %v -> %v", id, first[id], m)
		}
	}

	// After the round trip the baseline is still exact (the down migration
	// deleted only excluded deltas). The excluded columns restarted at zero,
	// which is what the marker reports; the rebuild restores them and clears
	// the marker.
	covered.drain(t)
	entity := covered.profiles[0].Rollup
	def, err := NewRollupRepository(pool).GetDefinition(ctx, covered.tenant(), entity.ID)
	if err != nil {
		t.Fatal(err)
	}
	if def.AllActivityFrom == nil {
		t.Fatal("definition API read lacks all_activity_from")
	}
	res, err := reconcileRollupSample(ctx, pool, nil, covered.model, def, 5000)
	if err != nil || res.mismatches != 0 || res.allActivityChecked != 0 {
		t.Fatalf("reconcile before rebuild: %+v %v (all buckets precede the marker)", res, err)
	}
	baseline := func() []string {
		rows, err := pool.Query(ctx, `SELECT concat_ws('|', definition_id, resolution, group_value, partition_value, bucket_start,
				rows, value_count, trim_scale(value_sum), trim_scale(value_sum_sq))
			FROM core_ingestion.rollup_buckets WHERE tenant_id = $1 AND (rows <> 0 OR value_count <> 0)
			ORDER BY definition_id, resolution, group_value, partition_value, bucket_start`, covered.tenant())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			out = append(out, l)
		}
		return out
	}
	incremental := baseline()
	for _, id := range covered.definitionIDs() {
		if err := RunRollupBackfill(ctx, pool, covered.tm.RollupCache(), covered.model, covered.tenant(), id, 20*time.Millisecond, covered.now); err != nil {
			t.Fatal(err)
		}
	}
	covered.tm.RollupCache().InvalidateAll()
	covered.drain(t)
	if d := diffLines(baseline(), incremental); d != "" {
		t.Fatalf("baseline after the migration round trip differs from a rebuild: %s", d)
	}
	covered.assertMatchesRebuild(t, "after rebuild")
	if m := allActivityFrom(t, covered, entity.ID); m != nil {
		t.Fatalf("all_activity_from after rebuild = %v", m)
	}

	// A wrong all-activity total in a bucket the marker claims complete.
	tag, err := pool.Exec(ctx, `UPDATE core_ingestion.rollup_buckets SET excluded_rows = excluded_rows + 3
		WHERE ctid = (SELECT ctid FROM core_ingestion.rollup_buckets WHERE tenant_id = $1 AND definition_id = $2
			ORDER BY bucket_start DESC LIMIT 1)`, covered.tenant(), entity.ID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("corrupt bucket: %v", err)
	}
	def, err = NewRollupRepository(pool).GetDefinition(ctx, covered.tenant(), entity.ID)
	if err != nil {
		t.Fatal(err)
	}
	metricBefore := RollupMetricsSnapshot().RollupAllActivityMismatchTotal
	before := time.Now()
	res, err = reconcileRollupSample(ctx, pool, nil, covered.model, def, 5000)
	if err != nil || res.mismatches != 0 || res.allActivityMismatches != 1 || res.allActivityChecked == 0 {
		t.Fatalf("reconcile with a wrong all-activity total: %+v %v", res, err)
	}
	if RollupMetricsSnapshot().RollupAllActivityMismatchTotal != metricBefore+1 {
		t.Fatal("all-activity mismatch not counted")
	}
	def, err = NewRollupRepository(pool).GetDefinition(ctx, covered.tenant(), entity.ID)
	if err != nil {
		t.Fatal(err)
	}
	if def.Status != ingestion.RollupStatusReady || def.AllActivityFrom == nil || def.AllActivityFrom.Before(before.Add(-time.Minute)) {
		t.Fatalf("after all-activity mismatch: status=%s all_activity_from=%v (want ready and advanced)", def.Status, def.AllActivityFrom)
	}
	// The corrupted bucket now precedes the marker: no longer checked.
	res, err = reconcileRollupSample(ctx, pool, nil, covered.model, def, 5000)
	if err != nil || res.mismatches != 0 || res.allActivityMismatches != 0 {
		t.Fatalf("reconcile after the marker advanced: %+v %v", res, err)
	}
	// A baseline mismatch still disables the definition, as before.
	if _, err := pool.Exec(ctx, `UPDATE core_ingestion.rollup_buckets SET rows = rows + 1
		WHERE ctid = (SELECT ctid FROM core_ingestion.rollup_buckets WHERE tenant_id = $1 AND definition_id = $2
			ORDER BY bucket_start DESC LIMIT 1)`, covered.tenant(), entity.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := ReconcileRollupSample(ctx, pool, nil, covered.model, def, 5000); err != nil || n == 0 {
		t.Fatalf("baseline mismatch not detected: %d %v", n, err)
	}
	def, _ = NewRollupRepository(pool).GetDefinition(ctx, covered.tenant(), entity.ID)
	if def.Status != ingestion.RollupStatusDisabled {
		t.Fatalf("status after baseline mismatch = %s", def.Status)
	}
}

// TestRollupAllActivityChunkedBackfillWithExclusionChanges: training
// exclusions applied and reversed by the consumer, and patches of covered and
// uncovered records, between the chunks of an interrupted and resumed
// backfill of a profile definition. The consumer's mirror pairs and ingest's
// flagged deltas are reconciled with the chunk snapshots like any other
// delta, so the result equals a from-scratch rebuild in every column.
func TestRollupAllActivityChunkedBackfillWithExclusionChanges(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 400, 41)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	ctx := context.Background()
	pre := insertManualExclusion(t, pool, f.tenant(), "transactions", "tx-5")
	insertManualExclusion(t, pool, f.tenant(), "transactions", "tx-390")
	sequence(t, pool)
	consumeAll(t, consumer)
	f.drain(t)

	entity := f.profiles[0].Rollup.ID
	var later []uuid.UUID
	exclude := func() {
		// Keys sort as text, so these fall on both sides of any cursor.
		for _, id := range []string{"tx-1", "tx-77", "tx-120", "tx-301", "tx-99"} {
			later = append(later, insertManualExclusion(t, pool, f.tenant(), "transactions", id))
		}
		later = append(later, insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "a3", "created_at",
			f.now.Add(-20*24*time.Hour), f.now))
		sequence(t, pool)
		consumeAll(t, consumer)
	}
	patch := func(merchant string, ids ...string) {
		f.tm.RollupCache().InvalidateAll()
		for _, id := range ids {
			rec := map[string]any{"object_id": id, "float_amount": 4242.5}
			if merchant != "" {
				rec["merchant_id"] = merchant
			}
			f.ingest(t, ingestion.ModePatch, rec)
		}
	}
	reverse := func(ids ...uuid.UUID) {
		for _, id := range ids {
			reverseExclusion(t, pool, f.tenant(), id)
		}
		sequence(t, pool)
		consumeAll(t, consumer)
	}

	// A rebuild of the ready definition: run 1 is interrupted after chunk 3.
	if err := NewRollupRepository(pool).ResetDefinitionToCapturing(ctx, f.tenant(), entity, uuid.New()); err != nil {
		t.Fatal(err)
	}
	res, err := ContinueRollupBackfill(ctx, pool, f.tm.RollupCache(), f.model, f.tenant(), entity, RollupBackfillOptions{ChunkRows: 40, Now: f.now,
		afterChunk: func(chunk int) error {
			switch chunk {
			case 1:
				exclude()
			case 3:
				return errInjectedInterrupt
			}
			return nil
		}})
	if err != errInjectedInterrupt || !res.Started {
		t.Fatalf("run 1: %+v %v", res, err)
	}
	// While interrupted: patches of covered records, two reversals.
	patch("", "tx-5", "tx-77", "tx-301", "tx-390")
	reverse(pre, later[0])
	// Resume, with more changes between chunks.
	res, err = ContinueRollupBackfill(ctx, pool, f.tm.RollupCache(), f.model, f.tenant(), entity, RollupBackfillOptions{ChunkRows: 40, Now: f.now,
		afterChunk: func(chunk int) error {
			switch chunk {
			case 1:
				patch("m-moved", "tx-99", "tx-120", "tx-200", "tx-10")
			case 2:
				reverse(later[len(later)-1])
				insertManualExclusion(t, pool, f.tenant(), "transactions", "tx-250")
				sequence(t, pool)
				consumeAll(t, consumer)
			}
			return nil
		}})
	if err != nil || !res.Done || res.Started {
		t.Fatalf("resumed run: %+v %v", res, err)
	}
	f.tm.RollupCache().InvalidateAll()
	var excludedRows int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(excluded_rows), 0)::bigint FROM core_ingestion.rollup_buckets
		WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 86400`, f.tenant(), entity).Scan(&excludedRows); err != nil || excludedRows == 0 {
		t.Fatalf("excluded rows after the run = %d %v", excludedRows, err)
	}
	f.assertMatchesRebuild(t, "chunked backfill with exclusion changes")
}

// TestRollupBucketUpsertAllActivityCost times the applier's bucket upsert
// with the four excluded columns against the baseline-only statement (the
// pre-000016 statement, still used for chunks without excluded changes):
// 5,000 buckets per statement (2,500 existing), alternating, each in a
// rolled-back transaction. Opt-in (timing): INGESTION_EXCLUSION_OVERHEAD=1.
func TestRollupBucketUpsertAllActivityCost(t *testing.T) {
	if os.Getenv("INGESTION_EXCLUSION_OVERHEAD") != "1" {
		t.Skip("set INGESTION_EXCLUSION_OVERHEAD=1 to measure the bucket upsert")
	}
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	def := newChunkedDefinition(t, pool, model, ingestion.RollupPurposeProfile)
	hour := time.Now().UTC().Truncate(time.Hour)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value,
			rows, value_count, value_sum, value_sum_sq)
		SELECT $1, $2, 3600, 'm' || (g % 23), $3::timestamptz - make_interval(hours => g / 23), 'card', 1, 1, 1, 1
		FROM generate_series(0, 2499) g`, tenant, def.ID, hour)
	execOrFatalPool(t, pool, `VACUUM (ANALYZE) core_ingestion.rollup_buckets`)
	var keys []rollupBucketKey
	folded := map[rollupBucketKey]*rollupBucketAccum{}
	for g := 0; g < 5000; g++ {
		k := rollupBucketKey{resolution: 3600, groupValue: fmt.Sprintf("m%d", g%23), partitionValue: "card",
			bucketStart: hour.Add(-time.Duration(g/23) * time.Hour)}
		if g >= 2500 {
			k.partitionValue = "wire"
		}
		acc := newRollupBucketAccum()
		acc.add(g%2 == 0, 1, 1, big.NewRat(int64(g), 1), big.NewRat(int64(g*g), 1))
		keys = append(keys, k)
		folded[k] = acc
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.groupValue != b.groupValue {
			return a.groupValue < b.groupValue
		}
		if !a.bucketStart.Equal(b.bucketStart) {
			return a.bucketStart.Before(b.bucketStart)
		}
		return a.partitionValue < b.partitionValue
	})
	args := rollupBucketUpsertArgs(tenant, def.ID, keys, folded)
	timings := map[string][]time.Duration{}
	for i := 0; i < 60; i++ {
		for _, v := range []struct {
			label string
			sql   string
			args  []any
		}{{"baseline", rollupBucketUpsertBaselineSQL, args[:10]}, {"full", rollupBucketUpsertSQL, args}} {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			if _, err := tx.Exec(ctx, v.sql, v.args...); err != nil {
				t.Fatal(err)
			}
			timings[v.label] = append(timings[v.label], time.Since(started))
			_ = tx.Rollback(ctx)
		}
	}
	for _, label := range []string{"baseline", "full"} {
		d := timings[label][5:] // warm-up excluded
		sortDurations(d)
		t.Logf("bucket upsert %-10s n=%d p50=%v p95=%v p99=%v", label, len(d), d[len(d)/2], d[len(d)*95/100], d[len(d)*99/100])
	}
}
