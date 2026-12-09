package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// Phase 2D integration tests. Each test gets its own disposable database
// (contractTestDB: data-model and ingestion migrations) plus the
// decision-engine migration that owns core.training_exclusions and the
// core.training_exclusions_v1 contract. Exclusions are inserted with the
// decision-engine writers' statements and published by the real sequencer.

func exclusionTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := contractTestDB(t, true)
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "decision-engine-service", "internal", "migrations", "metadata", "000036_training_exclusions.up.sql")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file manages its own transaction (BEGIN ... COMMIT).
	if _, err := pool.Exec(context.Background(), string(raw)); err != nil {
		t.Fatalf("decision-engine 000036: %v", err)
	}
	return pool
}

type stubModelReader struct {
	mu     sync.Mutex
	models map[uuid.UUID]ingestion.PublishedDataModel
}

func (s *stubModelReader) GetPublishedDataModel(_ context.Context, tenantID uuid.UUID) (ingestion.PublishedDataModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.models[tenantID]
	if !ok {
		return ingestion.PublishedDataModel{}, fmt.Errorf("no model for tenant %s", tenantID)
	}
	return m, nil
}

type exclFixture struct {
	pool      *pgxpool.Pool
	model     ingestion.PublishedDataModel
	tm        TransactionManager
	now       time.Time
	profiles  []ProfileWithRollup
	aggregate ingestion.RollupDefinition
}

func (f exclFixture) tenant() string { return f.model.TenantID.String() }

func (f exclFixture) table() string { return sanitizeIdentifier(f.model.SchemaName, "transactions") }

// newExclusionFixture creates a tenant table, an entity+peer profile, an
// aggregate rollup on the same fields, n records (with NULLs), backfills,
// then ingests patches after backfill, applies all deltas and refreshes.
func newExclusionFixture(t *testing.T, pool *pgxpool.Pool, models *stubModelReader, indexed bool, n int, seed int64) exclFixture {
	t.Helper()
	ctx := context.Background()
	tenantID := uuid.New()
	schema := tenantSchemaName(tenantID)
	ddl := fmt.Sprintf(`
		CREATE SCHEMA %[1]s;
		CREATE TABLE %[1]s.transactions (
			id UUID NOT NULL PRIMARY KEY,
			object_id TEXT NOT NULL UNIQUE,
			merchant_id TEXT, account_id TEXT, kind TEXT, category TEXT,
			float_amount DOUBLE PRECISION, created_at TIMESTAMPTZ, label INTEGER,
			updated_at TIMESTAMPTZ NOT NULL)`, sanitizeIdentifier(schema))
	if indexed {
		ddl += fmt.Sprintf(`; CREATE INDEX tx_account_created_idx ON %s.transactions (account_id, created_at)`, sanitizeIdentifier(schema))
	}
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	model := ingestion.PublishedDataModel{
		TenantID: tenantID, RevisionID: "rev-1", SchemaName: schema, RecordLookupField: "object_id", Writable: true,
		Tables: map[string]ingestion.ObjectSchema{"transactions": {Name: "transactions", Fields: map[string]ingestion.FieldSchema{
			"object_id":    {Name: "object_id", DataType: "string"},
			"merchant_id":  {Name: "merchant_id", DataType: "string", Nullable: true},
			"account_id":   {Name: "account_id", DataType: "string", Nullable: true},
			"kind":         {Name: "kind", DataType: "string", Nullable: true},
			"category":     {Name: "category", DataType: "string", Nullable: true},
			"float_amount": {Name: "float_amount", DataType: "float", Nullable: true},
			"created_at":   {Name: "created_at", DataType: "timestamptz", Nullable: true},
			"label":        {Name: "label", DataType: "int", Nullable: true},
		}}},
	}
	models.mu.Lock()
	models.models[tenantID] = model
	models.mu.Unlock()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tm := NewTransactionManager(pool)
	created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{
			Name: "merchant_amount", SegmentField: "category",
			ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.99, MinSamples: 3,
		},
		Entity: ingestion.RollupDefinition{
			TenantID: tenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "float_amount",
			ValueType: ingestion.RollupValueTypeFloat, PartitionField: "kind", ModelVersion: model.RevisionID,
		},
		MaxPerTable: 4,
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	agg, err := NewRollupRepository(pool).UpsertDefinition(ctx, ingestion.RollupDefinition{
		TenantID: tenantID.String(), ID: uuid.NewString(), TableName: "transactions",
		GroupField: "merchant_id", TimeField: "created_at", ValueField: "float_amount",
		ValueType: ingestion.RollupValueTypeFloat, Purpose: ingestion.RollupPurposeAggregate,
		ModelVersion: model.RevisionID, Status: ingestion.RollupStatusCapturing,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := exclFixture{pool: pool, model: model, tm: tm, now: now, profiles: created, aggregate: agg}

	rng := rand.New(rand.NewSource(seed))
	for i := 0; i < n; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, randomExclRecord(rng, fmt.Sprintf("tx-%d", i), now), now)
	}
	for _, id := range f.definitionIDs() {
		if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenantID.String(), id, 20*time.Millisecond, now); err != nil {
			t.Fatal(err)
		}
	}
	tm.RollupCache().InvalidateAll()
	for i := 0; i < n/10; i++ {
		ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{
			"object_id":    fmt.Sprintf("tx-%d", rng.Intn(n)),
			"float_amount": math.Round(rng.Float64()*90000) / 100,
		}, now)
	}
	f.settle(t)
	return f
}

func randomExclRecord(rng *rand.Rand, id string, now time.Time) map[string]any {
	merchants := []any{"m1", "m2", "m3", "m4"}
	var amount any = math.Round(math.Exp(rng.NormFloat64()+4)*100) / 100
	if rng.Intn(12) == 0 {
		amount = nil
	}
	rec := map[string]any{
		"object_id":    id,
		"merchant_id":  merchants[rng.Intn(len(merchants))],
		"account_id":   fmt.Sprintf("a%d", 1+rng.Intn(5)),
		"kind":         []any{"payout", "collection", nil}[rng.Intn(3)],
		"category":     []any{"retail", "travel", nil}[rng.Intn(3)],
		"float_amount": amount,
		"created_at":   now.Add(-time.Duration(rng.Int63n(int64(60 * 24 * time.Hour)))).Truncate(time.Second),
	}
	if rng.Intn(40) == 0 {
		rec["merchant_id"] = nil
	}
	if rng.Intn(40) == 0 {
		rec["created_at"] = nil
	}
	return rec
}

func (f exclFixture) definitionIDs() []string {
	ids := []string{f.aggregate.ID}
	for _, p := range f.profiles {
		ids = append(ids, p.Rollup.ID)
	}
	return ids
}

func (f exclFixture) drain(t *testing.T) {
	t.Helper()
	for _, id := range f.definitionIDs() {
		drainAll(t, f.pool, f.tenant(), id, f.now)
	}
}

func (f exclFixture) settle(t *testing.T) {
	t.Helper()
	f.drain(t)
	stats, err := RefreshProfiles(context.Background(), f.pool, f.now, 3)
	if err != nil || stats.Failed != 0 {
		t.Fatalf("refresh: %+v %v", stats, err)
	}
}

func (f exclFixture) ingest(t *testing.T, mode ingestion.Mode, rec map[string]any) {
	t.Helper()
	ingestTM(t, f.tm, f.model, mode, rec, f.now)
}

// statSnapshot is everything a profile is derived from, and the profiles.
type statSnapshot struct {
	profiles, buckets, histograms []string
}

func snapshotStats(t *testing.T, pool *pgxpool.Pool, tenantID string, nonZeroOnly bool) statSnapshot {
	t.Helper()
	q := func(sql string) []string {
		rows, err := pool.Query(context.Background(), sql, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	bucketFilter, histFilter := "", ""
	if nonZeroOnly {
		bucketFilter = " AND (rows <> 0 OR value_count <> 0 OR value_sum <> 0 OR value_sum_sq <> 0" +
			" OR excluded_rows <> 0 OR excluded_value_count <> 0 OR excluded_value_sum <> 0 OR excluded_value_sum_sq <> 0)"
		histFilter = " AND count <> 0"
	}
	return statSnapshot{
		profiles: q(`SELECT (to_jsonb(v) - 'computed_at')::text FROM core_ingestion.entity_profiles_v1 v
			WHERE tenant_id = $1 ORDER BY profile_name, profile_scope, entity_value, partition_value`),
		buckets: q(`SELECT concat_ws('|', definition_id, resolution, group_value, partition_value, bucket_start,
				rows, value_count, trim_scale(value_sum), trim_scale(value_sum_sq),
				excluded_rows, excluded_value_count, trim_scale(excluded_value_sum), trim_scale(excluded_value_sum_sq))
			FROM core_ingestion.rollup_buckets WHERE tenant_id = $1` + bucketFilter + `
			ORDER BY definition_id, resolution, group_value, partition_value, bucket_start`),
		histograms: q(`SELECT concat_ws('|', definition_id, group_value, partition_value, bucket_start, bin, count)
			FROM core_ingestion.rollup_histograms WHERE tenant_id = $1` + histFilter + `
			ORDER BY definition_id, group_value, partition_value, bucket_start, bin`),
	}
}

func diffLines(a, b []string) string {
	if len(a) != len(b) {
		return fmt.Sprintf("%d rows vs %d rows", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			return fmt.Sprintf("row %d:\n  %s\n  %s", i, a[i], b[i])
		}
	}
	return ""
}

func assertSnapshotsEqual(t *testing.T, label string, want, got statSnapshot) {
	t.Helper()
	if d := diffLines(want.profiles, got.profiles); d != "" {
		t.Fatalf("%s: profiles differ: %s", label, d)
	}
	if d := diffLines(want.buckets, got.buckets); d != "" {
		t.Fatalf("%s: buckets differ: %s", label, d)
	}
	if d := diffLines(want.histograms, got.histograms); d != "" {
		t.Fatalf("%s: histograms differ: %s", label, d)
	}
}

// assertMatchesRebuild checks that the incrementally maintained rollups equal
// a rebuild from the raw rows (the backfill, which anti-joins covered records
// for profile definitions), and that reconcile finds no mismatch.
func (f exclFixture) assertMatchesRebuild(t *testing.T, label string) {
	t.Helper()
	ctx := context.Background()
	f.drain(t)
	incremental := snapshotStats(t, f.pool, f.tenant(), true)
	for _, id := range f.definitionIDs() {
		def, err := NewRollupRepository(f.pool).GetDefinition(ctx, f.tenant(), id)
		if err != nil {
			t.Fatal(err)
		}
		mismatches, err := ReconcileRollupSample(ctx, f.pool, nil, f.model, def, 5000)
		if err != nil || mismatches != 0 {
			t.Fatalf("%s: reconcile %s (%s): mismatches=%d err=%v", label, def.ID, def.Purpose, mismatches, err)
		}
	}
	for _, id := range f.definitionIDs() {
		if err := RunRollupBackfill(ctx, f.pool, f.tm.RollupCache(), f.model, f.tenant(), id, 20*time.Millisecond, f.now); err != nil {
			t.Fatal(err)
		}
	}
	f.tm.RollupCache().InvalidateAll()
	f.drain(t)
	rebuilt := snapshotStats(t, f.pool, f.tenant(), true)
	if d := diffLines(rebuilt.buckets, incremental.buckets); d != "" {
		t.Fatalf("%s: incremental buckets differ from rebuild: %s", label, d)
	}
	if d := diffLines(rebuilt.histograms, incremental.histograms); d != "" {
		t.Fatalf("%s: incremental histograms differ from rebuild: %s", label, d)
	}
}

// Decision-engine writer statements (training_exclusion_repository.go).

func insertDecisionExclusion(t *testing.T, pool *pgxpool.Pool, tenantID, objectType, objectID string) uuid.UUID {
	t.Helper()
	id, decision := uuid.New(), uuid.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO core.training_exclusions
		(tenant_id, id, scope, object_type, object_id, source, source_ref, reason_code, decision_id, case_id, actor_id, excluded_at)
		VALUES ($1, $2, 'record', $3, $4, 'decision_outcome', $5, 'decision_decline', $6, NULL, NULL, now())
		ON CONFLICT (tenant_id, source, source_ref) DO NOTHING`, tenantID, id, objectType, objectID, decision.String(), decision)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func insertManualExclusion(t *testing.T, pool *pgxpool.Pool, tenantID, objectType, objectID string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO core.training_exclusions
		(tenant_id, id, scope, object_type, object_id, entity_field, entity_value, time_field, period_start, period_end,
		 source, source_ref, reason_code, note, decision_id, case_id, actor_id, request_hash, excluded_at)
		VALUES ($1, $2, 'record', $3, $4, NULL, NULL, NULL, NULL, NULL,
		 'manual', $5, 'analyst_manual', 'suspected mule', NULL, NULL, 'analyst-1', 'sha256:test', now())`,
		tenantID, id, objectType, objectID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func insertPeriodExclusion(t *testing.T, pool *pgxpool.Pool, tenantID, objectType, entityField, entityValue, timeField string, start, end time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO core.training_exclusions
		(tenant_id, id, scope, object_type, object_id, entity_field, entity_value, time_field, period_start, period_end,
		 source, source_ref, reason_code, note, decision_id, case_id, actor_id, request_hash, excluded_at)
		VALUES ($1, $2, 'entity_period', $3, NULL, $4, $5, $6, $7, $8,
		 'account_period', $9, 'account_takeover', 'confirmed takeover', NULL, NULL, 'analyst-1', 'sha256:test', now())`,
		tenantID, id, objectType, entityField, entityValue, timeField, start, end, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func reverseExclusion(t *testing.T, pool *pgxpool.Pool, tenantID string, id uuid.UUID) {
	t.Helper()
	tag, err := pool.Exec(context.Background(), `UPDATE core.training_exclusions
		SET reversed_at = now(), reversed_by = 'analyst-2', reversal_note = 'false positive', reversal_operation_id = $3
		WHERE tenant_id = $1 AND id = $2 AND reversed_at IS NULL AND source IN ('manual', 'account_period')`,
		tenantID, id, uuid.New())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("reverse %s: %v (%d rows)", id, err, tag.RowsAffected())
	}
}

// sequence runs the decision-engine sequencer as autocommit statements, as
// its periodic job does, until nothing is pending.
func sequence(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for {
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT core.assign_training_exclusion_sequence(1000)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= 0 && n < 1000 {
			return
		}
	}
}

// consumeAll runs the consumer until the feed is drained and no expansion or
// reversal is pending.
func consumeAll(t *testing.T, c *TrainingExclusionConsumer) TrainingExclusionRunStats {
	t.Helper()
	var total TrainingExclusionRunStats
	for i := 0; i < 1000; i++ {
		stats, err := c.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("consumer: %v", err)
		}
		total.FeedRows += stats.FeedRows
		total.Applied += stats.Applied
		total.Reversed += stats.Reversed
		total.NoOps += stats.NoOps
		total.Invalid += stats.Invalid
		total.RecordsRetracted += stats.RecordsRetracted
		total.RecordsReadded += stats.RecordsReadded
		total.ExpansionBatches += stats.ExpansionBatches
		total.Cursor = stats.Cursor
		var pending int
		var maxSeq *int64
		if err := c.pool.QueryRow(context.Background(), `
			SELECT (SELECT count(*) FROM core_ingestion.training_exclusion_state WHERE state IN ('expanding', 'reversing')),
				(SELECT max(change_seq) FROM core.training_exclusions)`).Scan(&pending, &maxSeq); err != nil {
			t.Fatal(err)
		}
		if !stats.Deferred && pending == 0 && (maxSeq == nil || stats.Cursor >= *maxSeq) {
			return total
		}
	}
	t.Fatal("consumer did not converge")
	return total
}

func pendingDeltaCount(t *testing.T, pool *pgxpool.Pool, tenantID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func coverCount(t *testing.T, pool *pgxpool.Pool, tenantID, objectID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM core_ingestion.training_excluded_records WHERE tenant_id = $1 AND object_id = $2`,
		tenantID, objectID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// entityRowsAndSum reads one profile entity's applied 1d totals.
func entityRowsAndSum(t *testing.T, f exclFixture, merchant string) (int64, string) {
	t.Helper()
	var rows int64
	var sum string
	if err := f.pool.QueryRow(context.Background(), `
		SELECT COALESCE(sum(rows), 0)::bigint, trim_scale(COALESCE(sum(value_sum), 0))::text
		FROM core_ingestion.rollup_buckets
		WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 86400 AND group_value = $3`,
		f.tenant(), f.profiles[0].Rollup.ID, merchant).Scan(&rows, &sum); err != nil {
		t.Fatal(err)
	}
	return rows, sum
}

func newModels() *stubModelReader {
	return &stubModelReader{models: map[uuid.UUID]ingestion.PublishedDataModel{}}
}

// ---------------------------------------------------------------------------

func TestTrainingExclusionExcludeThenReverseRestoresProfileExactly(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 300, 7)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{FeedBatchSize: 4, ExpansionBatchSize: 7})
	before := snapshotStats(t, pool, f.tenant(), false)
	if len(before.profiles) < 8 || len(before.histograms) == 0 {
		t.Fatalf("fixture too small: %d profiles, %d histogram rows", len(before.profiles), len(before.histograms))
	}

	var ids []uuid.UUID
	for i := 0; i < 300; i += 23 {
		ids = append(ids, insertManualExclusion(t, pool, f.tenant(), "transactions", fmt.Sprintf("tx-%d", i)))
	}
	ids = append(ids, insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "a2", "created_at",
		f.now.Add(-30*24*time.Hour), f.now.Add(-10*24*time.Hour)))
	sequence(t, pool)
	stats := consumeAll(t, consumer)
	if stats.Applied != len(ids) || stats.RecordsRetracted == 0 {
		t.Fatalf("apply stats: %+v", stats)
	}
	retracted := stats.RecordsRetracted
	f.settle(t)
	excluded := snapshotStats(t, pool, f.tenant(), false)
	if diffLines(before.profiles, excluded.profiles) == "" {
		t.Fatal("exclusions did not change any profile")
	}
	assertAggregateUnchanged(t, f, before, excluded)

	// Replay of the feed while excluded: no deltas, no state change.
	if _, err := pool.Exec(context.Background(), `UPDATE core_ingestion.training_exclusion_cursors SET last_change_seq = 0`); err != nil {
		t.Fatal(err)
	}
	replay := consumeAll(t, consumer)
	if replay.RecordsRetracted != 0 || replay.RecordsReadded != 0 || replay.NoOps != len(ids) || pendingDeltaCount(t, pool, f.tenant()) != 0 {
		t.Fatalf("replay while excluded was not a no-op: %+v, pending deltas %d", replay, pendingDeltaCount(t, pool, f.tenant()))
	}

	for _, id := range ids {
		reverseExclusion(t, pool, f.tenant(), id)
	}
	sequence(t, pool)
	stats = consumeAll(t, consumer)
	if stats.Reversed != len(ids) || stats.RecordsReadded != retracted {
		t.Fatalf("reverse stats: %+v (retracted %d)", stats, retracted)
	}
	f.settle(t)
	assertSnapshotsEqual(t, "after reversal", before, snapshotStats(t, pool, f.tenant(), false))

	// Replay of the whole feed after reversal: still a no-op.
	if _, err := pool.Exec(context.Background(), `UPDATE core_ingestion.training_exclusion_cursors SET last_change_seq = 0`); err != nil {
		t.Fatal(err)
	}
	replay = consumeAll(t, consumer)
	if replay.RecordsRetracted != 0 || replay.RecordsReadded != 0 || pendingDeltaCount(t, pool, f.tenant()) != 0 {
		t.Fatalf("replay after reversal was not a no-op: %+v", replay)
	}
	f.settle(t)
	assertSnapshotsEqual(t, "after replay", before, snapshotStats(t, pool, f.tenant(), false))
	var covers int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core_ingestion.training_excluded_records`).Scan(&covers); err != nil || covers != 0 {
		t.Fatalf("covers left after reversal: %d %v", covers, err)
	}
}

func assertAggregateUnchanged(t *testing.T, f exclFixture, a, b statSnapshot) {
	t.Helper()
	pick := func(s statSnapshot) []string {
		var out []string
		for _, line := range s.buckets {
			if strings.HasPrefix(line, f.aggregate.ID) {
				out = append(out, line)
			}
		}
		return out
	}
	if d := diffLines(pick(a), pick(b)); d != "" {
		t.Fatalf("aggregate-purpose rollup changed by exclusions: %s", d)
	}
}

func TestTrainingExclusionExcludedProfileMatchesDirectComputation(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, false, 200, 11)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{ChunkScanRows: 17, ExpansionBatchSize: 3})
	for i := 0; i < 200; i += 9 {
		insertDecisionExclusion(t, pool, f.tenant(), "transactions", fmt.Sprintf("tx-%d", i))
	}
	insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "a1", "created_at", f.now.Add(-50*24*time.Hour), f.now)
	sequence(t, pool)
	consumeAll(t, consumer)
	var mode string
	if err := pool.QueryRow(context.Background(), `SELECT expansion_mode FROM core_ingestion.training_exclusion_state WHERE scope = 'entity_period'`).Scan(&mode); err != nil || mode != expansionModeChunked {
		t.Fatalf("expected chunked expansion without an account index, got %q %v", mode, err)
	}
	// Every merchant's applied totals equal the raw rows minus covered ones.
	f.drain(t)
	for _, m := range []string{"m1", "m2", "m3", "m4"} {
		rows, sum := entityRowsAndSum(t, f, m)
		var wantRows int64
		var wantSum string
		if err := pool.QueryRow(context.Background(), fmt.Sprintf(`
			SELECT count(*)::bigint, trim_scale(COALESCE(sum(float_amount::numeric), 0))::text
			FROM %s r
			WHERE merchant_id = $1 AND created_at IS NOT NULL
				AND NOT (r.object_id IN (SELECT 'tx-' || g FROM generate_series(0, 199, 9) g))
				AND NOT (account_id = 'a1' AND created_at >= $2 AND created_at < $3)`, f.table()),
			m, f.now.Add(-50*24*time.Hour), f.now).Scan(&wantRows, &wantSum); err != nil {
			t.Fatal(err)
		}
		if rows != wantRows || sum != wantSum {
			t.Fatalf("merchant %s: buckets rows=%d sum=%s, raw rows=%d sum=%s", m, rows, sum, wantRows, wantSum)
		}
	}
	f.assertMatchesRebuild(t, "excluded")
}

func TestTrainingExclusionOverlappingCoversRetractOnceReAddOnLast(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 60, 3)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	ctx := context.Background()
	// Pin two records to a known merchant, account and time.
	at := f.now.Add(-5 * 24 * time.Hour)
	for _, id := range []string{"x", "y"} {
		f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": id, "merchant_id": "mx", "account_id": "acct-x",
			"kind": "payout", "float_amount": 100.25, "created_at": at})
	}
	f.drain(t)
	baseRows, baseSum := entityRowsAndSum(t, f, "mx")
	if baseRows != 2 || baseSum != "200.5" {
		t.Fatalf("base: %d %s", baseRows, baseSum)
	}
	start, end := f.now.Add(-6*24*time.Hour), f.now.Add(-4*24*time.Hour)
	// x: manual + decision (irreversible) + period. y: manual + period.
	xManual := insertManualExclusion(t, pool, f.tenant(), "transactions", "x")
	insertDecisionExclusion(t, pool, f.tenant(), "transactions", "x")
	insertDecisionExclusion(t, pool, f.tenant(), "transactions", "x") // a second decision on the same record
	yManual := insertManualExclusion(t, pool, f.tenant(), "transactions", "y")
	period := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-x", "created_at", start, end)
	sequence(t, pool)
	stats := consumeAll(t, consumer)
	if stats.RecordsRetracted != 2 {
		t.Fatalf("each record must be retracted exactly once, got %d", stats.RecordsRetracted)
	}
	f.drain(t)
	if rows, sum := entityRowsAndSum(t, f, "mx"); rows != 0 || sum != "0" {
		t.Fatalf("after overlapping exclusions: %d %s", rows, sum)
	}
	if coverCount(t, pool, f.tenant(), "x") != 4 || coverCount(t, pool, f.tenant(), "y") != 2 {
		t.Fatalf("covers x=%d y=%d", coverCount(t, pool, f.tenant(), "x"), coverCount(t, pool, f.tenant(), "y"))
	}
	reverseExclusion(t, pool, f.tenant(), xManual)
	reverseExclusion(t, pool, f.tenant(), yManual)
	sequence(t, pool)
	if stats := consumeAll(t, consumer); stats.RecordsReadded != 0 {
		t.Fatalf("re-added while still covered: %+v", stats)
	}
	reverseExclusion(t, pool, f.tenant(), period)
	sequence(t, pool)
	if stats := consumeAll(t, consumer); stats.RecordsReadded != 1 {
		t.Fatalf("only y may be re-added (x keeps irreversible decision covers): %+v", stats)
	}
	f.drain(t)
	if rows, sum := entityRowsAndSum(t, f, "mx"); rows != 1 || sum != "100.25" {
		t.Fatalf("after reversals: %d %s", rows, sum)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.training_excluded_records WHERE object_id = 'x'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("x must keep its two decision covers: %d %v", n, err)
	}
	f.assertMatchesRebuild(t, "overlap")
}

func TestTrainingExclusionPeriodExpansionPaginatesIndexedAndChunked(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	for _, indexed := range []bool{true, false} {
		f := newExclusionFixture(t, pool, models, indexed, 40, 5)
		start, end := f.now.Add(-20*24*time.Hour), f.now.Add(-2*24*time.Hour)
		// 57 in-period rows for one account, with timestamp ties, plus
		// out-of-period and other-account rows.
		for i := 0; i < 57; i++ {
			f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": fmt.Sprintf("p-%02d", i), "merchant_id": "mp",
				"account_id": "acct-p", "float_amount": float64(i) + 0.5, "created_at": start.Add(time.Duration(i/3) * time.Hour)})
		}
		f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "p-before", "merchant_id": "mp", "account_id": "acct-p",
			"float_amount": 1.0, "created_at": start.Add(-time.Second)})
		f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "p-end", "merchant_id": "mp", "account_id": "acct-p",
			"float_amount": 1.0, "created_at": end})
		f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "q-other", "merchant_id": "mp", "account_id": "acct-q",
			"float_amount": 1.0, "created_at": start.Add(time.Hour)})
		f.drain(t)
		consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{ExpansionBatchSize: 5, ChunkScanRows: 9})
		id := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-p", "created_at", start, end)
		sequence(t, pool)
		stats := consumeAll(t, consumer)
		var mode string
		var covered int
		if err := pool.QueryRow(context.Background(), `
			SELECT s.expansion_mode, (SELECT count(*) FROM core_ingestion.training_excluded_records r WHERE r.tenant_id = s.tenant_id AND r.exclusion_id = s.exclusion_id)
			FROM core_ingestion.training_exclusion_state s WHERE s.tenant_id = $1 AND s.exclusion_id = $2 AND s.state = 'applied'`,
			f.tenant(), id).Scan(&mode, &covered); err != nil {
			t.Fatal(err)
		}
		wantMode := map[bool]string{true: expansionModeIndexed, false: expansionModeChunked}[indexed]
		if mode != wantMode || covered != 57 || stats.RecordsRetracted != 57 || stats.ExpansionBatches < 12 {
			t.Fatalf("indexed=%v: mode=%s covered=%d stats=%+v", indexed, mode, covered, stats)
		}
		f.drain(t)
		if rows, sum := entityRowsAndSum(t, f, "mp"); rows != 3 || sum != "3" {
			t.Fatalf("indexed=%v: remaining mp rows=%d sum=%s", indexed, rows, sum)
		}
		f.assertMatchesRebuild(t, fmt.Sprintf("expanded indexed=%v", indexed))
		reverseExclusion(t, pool, f.tenant(), id)
		sequence(t, pool)
		if stats := consumeAll(t, consumer); stats.RecordsReadded != 57 {
			t.Fatalf("indexed=%v: reversal re-added %d", indexed, stats.RecordsReadded)
		}
		f.assertMatchesRebuild(t, fmt.Sprintf("reversed indexed=%v", indexed))
	}
}

func TestTrainingExclusionUpdateWhileExcludedReAddsCurrentValues(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 50, 13)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	at := f.now.Add(-3 * 24 * time.Hour)
	f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "u1", "merchant_id": "mu", "account_id": "acct-u",
		"kind": "payout", "float_amount": 10.0, "created_at": at})
	f.drain(t)
	id := insertManualExclusion(t, pool, f.tenant(), "transactions", "u1")
	sequence(t, pool)
	consumeAll(t, consumer)
	f.settle(t)
	excluded := snapshotStats(t, pool, f.tenant(), true)

	// Patches and an upsert while excluded: value, entity, partition and time.
	f.ingest(t, ingestion.ModePatch, map[string]any{"object_id": "u1", "float_amount": 77.75})
	f.ingest(t, ingestion.ModePatch, map[string]any{"object_id": "u1", "merchant_id": "mv", "kind": "collection"})
	f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "u1", "merchant_id": "mv", "account_id": "acct-u",
		"kind": "collection", "float_amount": 80.5, "created_at": at.Add(time.Hour)})
	// The updates reach the profile ledger only as excluded deltas (all
	// activity), never as baseline deltas.
	var profileDeltas, excludedDeltas int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE NOT d.excluded), count(*) FILTER (WHERE d.excluded AND d.value_bin IS NULL)
		FROM core_ingestion.rollup_deltas d
		JOIN core_ingestion.rollup_definitions rd ON rd.tenant_id = d.tenant_id AND rd.id = d.definition_id
		WHERE d.tenant_id = $1 AND rd.purpose = 'profile'`, f.tenant()).Scan(&profileDeltas, &excludedDeltas); err != nil || profileDeltas != 0 || excludedDeltas == 0 {
		t.Fatalf("an excluded record's update reached the profile baseline: baseline=%d excluded=%d %v", profileDeltas, excludedDeltas, err)
	}
	if pendingDeltaCount(t, pool, f.tenant()) == 0 {
		t.Fatal("aggregate-purpose deltas for the update are missing")
	}
	f.settle(t)
	afterUpdates := snapshotStats(t, pool, f.tenant(), true)
	if d := diffLines(excluded.profiles, afterUpdates.profiles); d != "" {
		t.Fatalf("profiles changed by updates of an excluded record: %s", d)
	}
	reverseExclusion(t, pool, f.tenant(), id)
	sequence(t, pool)
	if stats := consumeAll(t, consumer); stats.RecordsReadded != 1 {
		t.Fatalf("re-add: %+v", stats)
	}
	f.drain(t)
	if rows, sum := entityRowsAndSum(t, f, "mv"); rows != 1 || sum != "80.5" {
		t.Fatalf("current values not re-added: %d %s", rows, sum)
	}
	if rows, _ := entityRowsAndSum(t, f, "mu"); rows != 0 {
		t.Fatalf("old entity still counted: %d", rows)
	}
	f.assertMatchesRebuild(t, "update while excluded")
}

func TestTrainingExclusionIngestAfterPeriodExclusionIsExcluded(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 40, 17)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	start, end := f.now.Add(-10*24*time.Hour), f.now.Add(24*time.Hour)
	period := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-late", "created_at", start, end)
	sequence(t, pool)
	consumeAll(t, consumer)
	f.drain(t)

	in := f.now.Add(-time.Hour)
	// A batch transaction: one covered create, one create outside the period,
	// one for another account, one with a NULL time, then a patch of the
	// covered record in the same transaction.
	err := f.tm.Run(context.Background(), func(s ports.MutationStore) error {
		for _, rec := range []map[string]any{
			{"object_id": "late-in", "merchant_id": "ml", "account_id": "acct-late", "float_amount": 5.0, "created_at": in},
			{"object_id": "late-out", "merchant_id": "ml", "account_id": "acct-late", "float_amount": 7.0, "created_at": start.Add(-time.Hour)},
			{"object_id": "late-other", "merchant_id": "ml", "account_id": "acct-other", "float_amount": 11.0, "created_at": in},
			{"object_id": "late-null", "merchant_id": "ml", "account_id": "acct-late", "float_amount": 13.0},
		} {
			if _, err := s.TenantWriter().UpsertRecord(context.Background(), f.model, "transactions", rec, ingestion.ModeCreate, f.now); err != nil {
				return err
			}
		}
		_, err := s.TenantWriter().UpsertRecord(context.Background(), f.model, "transactions",
			map[string]any{"object_id": "late-in", "float_amount": 6.0}, ingestion.ModePatch, f.now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if coverCount(t, pool, f.tenant(), "late-in") != 1 || coverCount(t, pool, f.tenant(), "late-out") != 0 ||
		coverCount(t, pool, f.tenant(), "late-other") != 0 || coverCount(t, pool, f.tenant(), "late-null") != 0 {
		t.Fatal("ingest-time period covers wrong")
	}
	f.drain(t)
	if rows, sum := entityRowsAndSum(t, f, "ml"); rows != 2 || sum != "18" {
		t.Fatalf("ml after ingest: %d %s (want late-out + late-other)", rows, sum)
	}
	// A later patch of the covered record stays out of the profile.
	f.ingest(t, ingestion.ModePatch, map[string]any{"object_id": "late-in", "float_amount": 9.0})
	f.assertMatchesRebuild(t, "ingest after period")
	reverseExclusion(t, pool, f.tenant(), period)
	sequence(t, pool)
	consumeAll(t, consumer)
	f.drain(t)
	if rows, sum := entityRowsAndSum(t, f, "ml"); rows != 3 || sum != "27" {
		t.Fatalf("ml after reversal: %d %s (late-in re-added with its current value 9)", rows, sum)
	}
	f.assertMatchesRebuild(t, "period reversed")
}

func TestTrainingExclusionAbsentRecordsNullFieldsAndInvalidPeriods(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 30, 19)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	// A record that does not exist yet, one with NULL entity and time.
	f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "nulls", "account_id": "acct-n", "float_amount": 3.0})
	future := insertManualExclusion(t, pool, f.tenant(), "transactions", "future-1")
	nulls := insertManualExclusion(t, pool, f.tenant(), "transactions", "nulls")
	unknownType := insertDecisionExclusion(t, pool, f.tenant(), "not_a_table", "z")
	badTime := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-n", "label", f.now.Add(-time.Hour), f.now)
	badField := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "no_such_field", "x", "created_at", f.now.Add(-time.Hour), f.now)
	sequence(t, pool)
	stats := consumeAll(t, consumer)
	// "nulls" counts as withheld although its NULL entity and time give it no
	// delta; "future-1" does not exist yet.
	if stats.Invalid != 2 || stats.RecordsRetracted != 1 {
		t.Fatalf("stats: %+v", stats)
	}
	var invalid int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core_ingestion.training_exclusion_state WHERE state = 'invalid' AND invalid_reason IS NOT NULL`).Scan(&invalid); err != nil || invalid != 2 {
		t.Fatalf("invalid states: %d %v", invalid, err)
	}
	if coverCount(t, pool, f.tenant(), "future-1") != 1 || coverCount(t, pool, f.tenant(), "z") != 1 {
		t.Fatal("absent records must still be covered")
	}
	f.drain(t)
	at := f.now.Add(-2 * time.Hour)
	f.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "future-1", "merchant_id": "mf", "float_amount": 4.0, "created_at": at})
	f.ingest(t, ingestion.ModePatch, map[string]any{"object_id": "nulls", "merchant_id": "mn", "created_at": at})
	f.drain(t)
	if rows, _ := entityRowsAndSum(t, f, "mf"); rows != 0 {
		t.Fatal("record ingested after its exclusion entered the profile")
	}
	if rows, _ := entityRowsAndSum(t, f, "mn"); rows != 0 {
		t.Fatal("patch of an excluded NULL-field record entered the profile")
	}
	for _, id := range []uuid.UUID{future, nulls, badTime, badField} {
		reverseExclusion(t, pool, f.tenant(), id)
	}
	_ = unknownType // decision_outcome rows are never reversed
	sequence(t, pool)
	if stats := consumeAll(t, consumer); stats.RecordsReadded != 2 || stats.Reversed != 4 {
		t.Fatalf("reversal: %+v", stats)
	}
	f.drain(t)
	if rows, sum := entityRowsAndSum(t, f, "mf"); rows != 1 || sum != "4" {
		t.Fatalf("future-1 not re-added: %d %s", rows, sum)
	}
	if rows, sum := entityRowsAndSum(t, f, "mn"); rows != 1 || sum != "3" {
		t.Fatalf("nulls not re-added with current values: %d %s", rows, sum)
	}
	f.assertMatchesRebuild(t, "absent and nulls")
}

func TestTrainingExclusionTenantIsolation(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	a := newExclusionFixture(t, pool, models, true, 80, 23)
	b := newExclusionFixture(t, pool, models, true, 80, 23) // same object ids and values
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	bBefore := snapshotStats(t, pool, b.tenant(), false)
	insertManualExclusion(t, pool, a.tenant(), "transactions", "tx-1")
	insertPeriodExclusion(t, pool, a.tenant(), "transactions", "account_id", "a3", "created_at", a.now.Add(-60*24*time.Hour), a.now.Add(time.Hour))
	sequence(t, pool)
	if stats := consumeAll(t, consumer); stats.RecordsRetracted == 0 {
		t.Fatal("tenant A not excluded")
	}
	// A new a3 record in tenant B is not covered by tenant A's period.
	b.ingest(t, ingestion.ModeCreate, map[string]any{"object_id": "b-new", "merchant_id": "m1", "account_id": "a3", "float_amount": 1.0, "created_at": b.now.Add(-time.Hour)})
	if coverCount(t, pool, b.tenant(), "b-new") != 0 || coverCount(t, pool, b.tenant(), "tx-1") != 0 {
		t.Fatal("tenant A's exclusion covered tenant B's records")
	}
	var foreign int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core_ingestion.training_excluded_records WHERE tenant_id <> $1`, a.tenant()).Scan(&foreign); err != nil || foreign != 0 {
		t.Fatalf("covers outside tenant A: %d %v", foreign, err)
	}
	b.settle(t)
	bAfter := snapshotStats(t, pool, b.tenant(), true)
	// B changed only by its own new record (merchant m1); every other entity is identical.
	for i := range bBefore.profiles {
		if !strings.Contains(bBefore.profiles[i], `"entity_value": "m1"`) && !strings.Contains(bBefore.profiles[i], `"profile_scope": "peer_group"`) {
			found := false
			for _, p := range bAfter.profiles {
				if p == bBefore.profiles[i] {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("tenant B profile changed by tenant A's exclusions: %s", bBefore.profiles[i])
			}
		}
	}
	a.assertMatchesRebuild(t, "tenant A")
	b.assertMatchesRebuild(t, "tenant B")
}

// TestTrainingExclusionConcurrentWithLiveIngest runs the consumer against
// concurrent patches of excluded and non-excluded records, creates of records
// that are excluded before they exist, and creates that fall into an active
// period, then checks for errors (no deadlock) and that the rollups equal a
// rebuild (no double counting or missed retraction).
func TestTrainingExclusionConcurrentWithLiveIngest(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 120, 29)
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{
		FeedBatchSize: 3, ExpansionBatchSize: 4, LockTimeout: 2 * time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ingestErrs, deadlocks atomic.Int32
	var created atomic.Int32
	var wg sync.WaitGroup
	at := f.now.Add(-36 * time.Hour)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := 0; ctx.Err() == nil && i < 400; i++ {
				err := f.tm.Run(ctx, func(s ports.MutationStore) error {
					// Mixed transactions: create a new record and patch existing ones.
					n := created.Add(1)
					if _, err := s.TenantWriter().UpsertRecord(ctx, f.model, "transactions", map[string]any{
						"object_id": fmt.Sprintf("live-%d", n), "merchant_id": fmt.Sprintf("m%d", 1+rng.Intn(4)),
						"account_id": fmt.Sprintf("a%d", 1+rng.Intn(5)), "float_amount": float64(rng.Intn(1000)) / 4,
						"created_at": at.Add(time.Duration(rng.Intn(3600)) * time.Second),
					}, ingestion.ModeCreate, f.now); err != nil {
						return err
					}
					// Patched keys in sorted order: two ingest transactions
					// patching the same records in opposite orders deadlock
					// with each other regardless of exclusions.
					a, b := rng.Intn(120), rng.Intn(120)
					keys := []string{fmt.Sprintf("tx-%d", a), fmt.Sprintf("tx-%d", b)}
					sortStringsForTest(keys)
					for _, key := range keys {
						if _, err := s.TenantWriter().UpsertRecord(ctx, f.model, "transactions", map[string]any{
							"object_id": key, "float_amount": float64(rng.Intn(1000)) / 8,
							"merchant_id": fmt.Sprintf("m%d", 1+rng.Intn(4)),
						}, ingestion.ModePatch, f.now); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil && ctx.Err() == nil {
					var pgErr *pgconn.PgError
					if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
						deadlocks.Add(1)
						t.Errorf("ingest deadlock: %s", pgErr.Detail)
					}
					ingestErrs.Add(1)
					t.Errorf("ingest: %v", err)
					return
				}
			}
		}(w)
	}
	// Exclusions issued while ingest runs: existing records, records that
	// will be created soon, and periods; then reversals of half of them.
	rng := rand.New(rand.NewSource(99))
	var reversible []uuid.UUID
	for round := 0; round < 12; round++ {
		for k := 0; k < 4; k++ {
			reversible = append(reversible, insertManualExclusion(t, pool, f.tenant(), "transactions", fmt.Sprintf("tx-%d", rng.Intn(120))))
			insertDecisionExclusion(t, pool, f.tenant(), "transactions", fmt.Sprintf("live-%d", int(created.Load())+1+rng.Intn(20)))
		}
		if round%3 == 0 {
			reversible = append(reversible, insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id",
				fmt.Sprintf("a%d", 1+rng.Intn(5)), "created_at", at, at.Add(30*time.Minute)))
		}
		if round%2 == 1 {
			for _, id := range reversible[:len(reversible)/2] {
				var active bool
				if err := pool.QueryRow(context.Background(), `SELECT reversed_at IS NULL FROM core.training_exclusions WHERE tenant_id = $1 AND id = $2`, f.tenant(), id).Scan(&active); err != nil {
					t.Fatal(err)
				}
				if active {
					reverseExclusion(t, pool, f.tenant(), id)
				}
			}
		}
		sequence(t, pool)
		if _, err := consumer.RunOnce(context.Background()); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
				deadlocks.Add(1)
				t.Errorf("consumer deadlock: %s", pgErr.Detail)
			}
			t.Fatalf("consumer during live ingest: %v", err)
		}
	}
	wg.Wait()
	if deadlocks.Load() != 0 || ingestErrs.Load() != 0 {
		t.Fatalf("deadlocks=%d ingest errors=%d", deadlocks.Load(), ingestErrs.Load())
	}
	sequence(t, pool)
	consumeAll(t, consumer)
	var covered int
	if err := pool.QueryRow(context.Background(), `SELECT count(DISTINCT object_id) FROM core_ingestion.training_excluded_records WHERE tenant_id = $1`, f.tenant()).Scan(&covered); err != nil || covered == 0 {
		t.Fatalf("expected covered records: %d %v", covered, err)
	}
	t.Logf("live ingest transactions=%d, covered records=%d", created.Load(), covered)
	f.assertMatchesRebuild(t, "concurrent")
}

func TestTrainingExclusionConsumerRequiresContract(t *testing.T) {
	pool := contractTestDB(t, true)
	_, err := NewTrainingExclusionConsumer(pool, newModels(), TrainingExclusionConsumerConfig{}).RunOnce(context.Background())
	if !errors.Is(err, ErrTrainingExclusionContractMissing) {
		t.Fatalf("expected ErrTrainingExclusionContractMissing, got %v", err)
	}
}

func TestTrainingExclusionMigrationDownUp(t *testing.T) {
	pool := exclusionTestDB(t)
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata")
	base := filepath.Join(dir, "000006_training_exclusion_consumer")
	// entity_seen_value_records_v1 (000011) reads training_excluded_records,
	// so 000012 and 000011 roll back first and re-apply after.
	later := []string{"000012_seen_value_marker_pair_index", "000011_seen_value_marker_provenance"}
	for _, m := range later {
		applyContractSQL(t, pool, filepath.Join(dir, m+".down.sql"))
	}
	applyContractSQL(t, pool, base+".down.sql")
	var exists bool
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass('core_ingestion.training_excluded_records') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("down left the table: %v", err)
	}
	applyContractSQL(t, pool, base+".up.sql")
	applyContractSQL(t, pool, base+".up.sql") // re-runnable
	for i := len(later) - 1; i >= 0; i-- {
		applyContractSQL(t, pool, filepath.Join(dir, later[i]+".up.sql"))
	}
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 20, 31)
	insertManualExclusion(t, pool, f.tenant(), "transactions", "tx-1")
	sequence(t, pool)
	consumeAll(t, NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{}))
	f.assertMatchesRebuild(t, "after down/up")
}

// TestTrainingExclusionQueryPlans records the plans of the per-delta ingest
// anti-join and the indexed expansion batch over a representative table.
func TestTrainingExclusionQueryPlans(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 10, 37)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s (id, object_id, merchant_id, account_id, float_amount, created_at, updated_at)
		SELECT gen_random_uuid(), 'bulk-' || g, 'm' || (g %% 50), 'acct-' || (g %% 2000), g, $1::timestamptz - make_interval(mins => g %% 86400), now()
		FROM generate_series(1, 200000) g`, f.table()), f.now); err != nil {
		t.Fatal(err)
	}
	exclusionID := insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-7", "created_at", f.now.Add(-60*24*time.Hour), f.now)
	sequence(t, pool)
	coverSQL := `INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1, 'transactions', 'bulk-' || g, $2 FROM generate_series(1, 200000, 7) g ON CONFLICT DO NOTHING`
	if _, err := pool.Exec(ctx, coverSQL, f.tenant(), uuid.New()); err == nil {
		t.Fatal("covers must reference a known exclusion state")
	}
	consumeAll(t, NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{}))
	// Plan evidence only: ~28.6k covers so the planner sees a populated table.
	if _, err := pool.Exec(ctx, coverSQL, f.tenant(), exclusionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`ANALYZE %s; ANALYZE core_ingestion.training_excluded_records`, f.table())); err != nil {
		t.Fatal(err)
	}
	explain := func(sql string, args ...any) string {
		rows, err := pool.Query(ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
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
	plan := explain(`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
		SELECT d.tenant_id FROM unnest($1::uuid[], $2::text[], $3::text[], $4::boolean[]) AS d(tenant_id, source_table, source_object_id, scoped)
		WHERE NOT d.scoped OR NOT EXISTS (
			SELECT 1 FROM core_ingestion.training_excluded_records e
			WHERE e.tenant_id = d.tenant_id AND e.object_type = d.source_table AND e.object_id = d.source_object_id)`,
		[]uuid.UUID{f.model.TenantID, f.model.TenantID}, []string{"transactions", "transactions"},
		[]string{"bulk-14", "bulk-15"}, []bool{true, true})
	if !strings.Contains(plan, "training_excluded_records_pkey") {
		t.Fatalf("ingest anti-join must probe the primary key: %s", plan)
	}
	t.Logf("ingest anti-join plan:\n%s", plan)

	// The full ingest delta insert (000016: covered profile deltas flagged),
	// one covered and one uncovered record, in a rolled-back transaction.
	captured := []ingestion.RollupDelta{}
	for _, id := range []string{"bulk-14", "bulk-15"} {
		captured = append(captured, ingestion.RollupDelta{TenantID: f.tenant(), DefinitionID: f.profiles[0].Rollup.ID, GroupValue: "m1",
			EventTime: f.now, DRows: 1, DValueCount: 1, DValueSum: "1", DValueSumSq: "1",
			SourceTable: "transactions", SourceObjectID: id, ExclusionScoped: true})
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	insertPlan := explainLines(t, tx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+capturedRollupDeltasInsertSQL, capturedRollupDeltaArgs(captured)...)
	if strings.Count(insertPlan, "training_excluded_records_pkey") != 1 || strings.Contains(insertPlan, "Seq Scan") {
		t.Fatalf("ingest delta insert must probe the covers primary key once per delta: %s", insertPlan)
	}
	var flagged []bool
	rows, err := tx.Query(ctx, `SELECT excluded FROM core_ingestion.rollup_deltas WHERE tenant_id = $1 AND source_object_id IN ('bulk-14', 'bulk-15')
		ORDER BY source_object_id`, f.tenant())
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var b bool
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		flagged = append(flagged, b)
	}
	rows.Close()
	// Covers are bulk-1, bulk-8, bulk-15, ...: bulk-15 is covered, bulk-14 not.
	if len(flagged) != 2 || flagged[0] || !flagged[1] {
		t.Fatalf("flags = %v, want [false true]", flagged)
	}
	t.Logf("ingest delta insert with cover probe (000016):\n%s", insertPlan)
	_ = tx.Rollback(ctx)

	st := exclusionStateRow{objectType: "transactions", entityField: strPtr("account_id"), entityValue: strPtr("acct-11"),
		timeField: strPtr("created_at"), periodStart: timePtr(f.now.Add(-60 * 24 * time.Hour)), periodEnd: timePtr(f.now),
		expansionMode: strPtr(expansionModeIndexed), cursorTime: timePtr(f.now.Add(-30 * 24 * time.Hour)), cursorObjectID: strPtr("bulk-1")}
	q, args := expansionQuery(f.model, st, nil, 500, 0, nil)
	expansionPlan := explain("EXPLAIN (ANALYZE, BUFFERS) "+q, args...)
	if !strings.Contains(expansionPlan, "tx_account_created_idx") || strings.Contains(expansionPlan, "Seq Scan") {
		t.Fatalf("indexed expansion must use the (account_id, created_at) index: %s", expansionPlan)
	}
	t.Logf("indexed expansion batch plan (200k rows):\n%s", expansionPlan)
}

func strPtr(s string) *string        { return &s }
func timePtr(t time.Time) *time.Time { return &t }

func sortStringsForTest(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// TestTrainingExclusionCaptureOverhead measures the ingest-path cost added by
// training exclusions: single-record ingest transactions on a table with an
// entity+peer profile and an aggregate rollup, flushed with the pre-2D delta
// insert versus the exclusion-aware flush; and the all-activity change
// (migration 000016: covered profile deltas flagged instead of dropped)
// against the pre-000016 capture statement, for uncovered and covered
// records. Rounds interleave the variants on the same table and connection
// pool. Opt-in (timing, not a pass/fail property):
// INGESTION_EXCLUSION_OVERHEAD=1.
func TestTrainingExclusionCaptureOverhead(t *testing.T) {
	if os.Getenv("INGESTION_EXCLUSION_OVERHEAD") != "1" {
		t.Skip("set INGESTION_EXCLUSION_OVERHEAD=1 to measure ingest-path overhead")
	}
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, true, 2000, 41)
	ctx := context.Background()
	// 5,000 covers so the cover probe reads a populated index, plus covers of
	// tx-1..tx-999 (the "covered" patches below).
	coverID := insertManualExclusion(t, pool, f.tenant(), "transactions", "tx-0")
	sequence(t, pool)
	consumeAll(t, NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{}))
	if _, err := pool.Exec(ctx, `INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1::uuid, 'transactions', 'cover-' || g, $2::uuid FROM generate_series(1, 5000) g
		UNION ALL SELECT $1::uuid, 'transactions', 'tx-' || g, $2::uuid FROM generate_series(1, 999) g`, f.tenant(), coverID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE core_ingestion.training_excluded_records`); err != nil {
		t.Fatal(err)
	}
	cache := NewRollupDefinitionCache(pool, time.Hour)
	type flushFunc func(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta, created []capturedCreatedRecord) error
	legacy2D := func(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta, _ []capturedCreatedRecord) error {
		return insertRollupDeltasTx(ctx, tx, deltas)
	}
	pre000016 := func(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta, created []capturedCreatedRecord) error {
		return flushRollupCapturePre000016Tx(ctx, tx, deltas, created)
	}
	current := func(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta, created []capturedCreatedRecord) error {
		return flushRollupCaptureTx(ctx, tx, deltas, created)
	}
	run := func(label string, n int, flush flushFunc, rec func(i int) (map[string]any, ingestion.Mode)) {
		durations := make([]time.Duration, 0, n)
		for i := 0; i < n; i++ {
			record, mode := rec(i)
			started := time.Now()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var deltas []ingestion.RollupDelta
			var created []capturedCreatedRecord
			w := NewTenantDataWriterWithRollups(tx, cache, &deltas).withCreatedRecords(&created)
			if _, err := w.UpsertRecord(ctx, f.model, "transactions", record, mode, f.now); err != nil {
				t.Fatal(err)
			}
			if err := flush(ctx, tx, deltas, created); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			durations = append(durations, time.Since(started))
		}
		sortDurations(durations)
		var total time.Duration
		for _, d := range durations {
			total += d
		}
		t.Logf("%-52s n=%d mean=%v p50=%v p95=%v p99=%v", label, n, total/time.Duration(n), durations[n/2], durations[n*95/100], durations[n*99/100])
	}
	at := f.now.Add(-time.Hour)
	create := func(prefix string) func(int) (map[string]any, ingestion.Mode) {
		return func(i int) (map[string]any, ingestion.Mode) {
			return map[string]any{"object_id": fmt.Sprintf("%s-%d", prefix, i), "merchant_id": "m1", "account_id": "a1",
				"kind": "payout", "category": "retail", "float_amount": float64(i) + 0.25, "created_at": at}, ingestion.ModeCreate
		}
	}
	// Uncovered: tx-1000..tx-1998; covered: tx-1..tx-999.
	patch := func(offset int) func(int) (map[string]any, ingestion.Mode) {
		return func(i int) (map[string]any, ingestion.Mode) {
			return map[string]any{"object_id": fmt.Sprintf("tx-%d", offset+i%999), "float_amount": float64(i) + 0.5}, ingestion.ModePatch
		}
	}
	for round := 0; round < 2; round++ {
		run(fmt.Sprintf("create, pre-2D flush (round %d)", round), 1000, legacy2D, create(fmt.Sprintf("legacy%d", round)))
		run(fmt.Sprintf("create, pre-000016 flush (round %d)", round), 1000, pre000016, create(fmt.Sprintf("pre16-%d", round)))
		run(fmt.Sprintf("create, current flush (round %d)", round), 1000, current, create(fmt.Sprintf("new%d", round)))
		run(fmt.Sprintf("patch uncovered, pre-2D flush (round %d)", round), 1000, legacy2D, patch(1000))
		run(fmt.Sprintf("patch uncovered, pre-000016 flush (round %d)", round), 1000, pre000016, patch(1000))
		run(fmt.Sprintf("patch uncovered, current flush (round %d)", round), 1000, current, patch(1000))
		run(fmt.Sprintf("patch covered, pre-000016 flush (round %d)", round), 1000, pre000016, patch(1))
		run(fmt.Sprintf("patch covered, current flush (round %d)", round), 1000, current, patch(1))
	}
	insertPeriodExclusion(t, pool, f.tenant(), "transactions", "account_id", "acct-none", "created_at", f.now.Add(-24*time.Hour), f.now)
	sequence(t, pool)
	consumeAll(t, NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{}))
	run("create, current flush, one active period (no match)", 1000, current, create("period"))
}

// flushRollupCapturePre000016Tx is flushRollupCaptureTx as it was before
// migration 000016 (profile deltas of covered records dropped by an
// anti-join), kept only so TestTrainingExclusionCaptureOverhead can measure
// the change against it on the same machine and data.
func flushRollupCapturePre000016Tx(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta, created []capturedCreatedRecord) error {
	if len(created) > 0 {
		if err := coverCreatedRecordsTx(ctx, tx, created); err != nil {
			return err
		}
	}
	scoped := false
	for _, d := range deltas {
		scoped = scoped || d.ExclusionScoped
	}
	if !scoped {
		return insertRollupDeltasTx(ctx, tx, deltas)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core_ingestion.rollup_deltas (
			tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, value_bin, source_object_id
		)
		SELECT d.tenant_id, d.definition_id, d.group_value, d.partition_value, d.event_time,
			d.d_rows, d.d_value_count, d.d_value_sum, d.d_value_sum_sq, d.value_bin, NULLIF(d.source_object_id, '')
		FROM unnest(
			$1::uuid[], $2::uuid[], $3::text[], $4::text[], $5::timestamptz[],
			$6::bigint[], $7::bigint[], $8::numeric[], $9::numeric[], $10::integer[],
			$11::text[], $12::text[], $13::boolean[]
		) AS d(tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, value_bin,
			source_table, source_object_id, scoped)
		WHERE NOT d.scoped OR NOT EXISTS (
			SELECT 1 FROM core_ingestion.training_excluded_records e
			WHERE e.tenant_id = d.tenant_id AND e.object_type = d.source_table AND e.object_id = d.source_object_id
		)
	`, capturedRollupDeltaArgs(deltas)...)
	return err
}

func sortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j] < d[j-1]; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

// A table without profile definitions has no ingest-time period check, so
// records created there after a period exclusion started are uncovered until
// a profile definition is created: its backfill re-runs the period expansion.
func TestTrainingExclusionPeriodCoversRecordsCreatedBeforeProfileExisted(t *testing.T) {
	pool := exclusionTestDB(t)
	models := newModels()
	f := newExclusionFixture(t, pool, models, false, 10, 43)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s.events (
		id UUID PRIMARY KEY, object_id TEXT NOT NULL UNIQUE, user_id TEXT, amount DOUBLE PRECISION,
		created_at TIMESTAMPTZ, updated_at TIMESTAMPTZ NOT NULL)`, sanitizeIdentifier(f.model.SchemaName))); err != nil {
		t.Fatal(err)
	}
	f.model.Tables["events"] = ingestion.ObjectSchema{Name: "events", Fields: map[string]ingestion.FieldSchema{
		"object_id":  {Name: "object_id", DataType: "string"},
		"user_id":    {Name: "user_id", DataType: "string", Nullable: true},
		"amount":     {Name: "amount", DataType: "float", Nullable: true},
		"created_at": {Name: "created_at", DataType: "timestamptz", Nullable: true},
	}}
	models.mu.Lock()
	models.models[f.model.TenantID] = f.model
	models.mu.Unlock()
	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{ChunkScanRows: 4})
	start, end := f.now.Add(-48*time.Hour), f.now
	insertPeriodExclusion(t, pool, f.tenant(), "events", "user_id", "u-bad", "created_at", start, end)
	sequence(t, pool)
	consumeAll(t, consumer)
	ingestEvent := func(id, user string, amount float64) {
		err := f.tm.Run(ctx, func(s ports.MutationStore) error {
			_, err := s.TenantWriter().UpsertRecord(ctx, f.model, "events", map[string]any{
				"object_id": id, "user_id": user, "amount": amount, "created_at": f.now.Add(-time.Hour)}, ingestion.ModeCreate, f.now)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 6; i++ {
		ingestEvent(fmt.Sprintf("e-bad-%d", i), "u-bad", 100)
		ingestEvent(fmt.Sprintf("e-ok-%d", i), "u-ok", 1)
	}
	if coverCount(t, pool, f.tenant(), "e-bad-0") != 0 {
		t.Fatal("a table without profile definitions has no ingest-time check")
	}
	created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{Name: "user_amount", ValueWindowDays: 30, HourlyWindowDays: 7, CapQuantile: 0.99, MinSamples: 1},
		Entity: ingestion.RollupDefinition{TenantID: f.tenant(), ID: uuid.NewString(), TableName: "events", GroupField: "user_id",
			TimeField: "created_at", ValueField: "amount", ValueType: ingestion.RollupValueTypeFloat, ModelVersion: f.model.RevisionID},
		MaxPerTable: 4, Now: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := RunRollupBackfill(ctx, pool, f.tm.RollupCache(), f.model, f.tenant(), created[0].Rollup.ID, 20*time.Millisecond, f.now); err != nil {
		t.Fatal(err)
	}
	f.tm.RollupCache().InvalidateAll()
	stats := consumeAll(t, consumer)
	if stats.RecordsRetracted != 6 {
		t.Fatalf("re-expansion must cover the 6 records created before the profile existed: %+v", stats)
	}
	// After the backfill, a new create is checked at ingest time.
	ingestEvent("e-bad-late", "u-bad", 100)
	if coverCount(t, pool, f.tenant(), "e-bad-late") != 1 {
		t.Fatal("create after the profile existed was not covered at ingest time")
	}
	drainAll(t, pool, f.tenant(), created[0].Rollup.ID, f.now)
	var rows int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(rows), 0)::bigint FROM core_ingestion.rollup_buckets
		WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 86400 AND group_value = 'u-bad'`, f.tenant(), created[0].Rollup.ID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("u-bad still counted: %d %v", rows, err)
	}
	def, err := NewRollupRepository(pool).GetDefinition(ctx, f.tenant(), created[0].Rollup.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mismatches, err := ReconcileRollupSample(ctx, pool, nil, f.model, def, 5000); err != nil || mismatches != 0 {
		t.Fatalf("reconcile: %d %v", mismatches, err)
	}
}
