package postgres

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// Marker backfill (migration 000011, RunSeenValueMarkerBackfill). Records
// whose pair was set before migration 000008 are simulated by deleting the
// markers ingest wrote and setting the set's marker_backfill_state back to
// 'pending', as 000011 does for sets that existed when it ran.

type markerRow struct {
	entity, value string
	sightedAt     time.Time
	approximate   bool
	notBefore     *time.Time
	excluded      bool
}

func readMarkerRow(t *testing.T, pool *pgxpool.Pool, tenantID, setName, objectID string) *markerRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT entity_value, seen_value, sighted_at, sighted_at_approximate, sighted_not_before, training_excluded
		FROM core_ingestion.entity_seen_value_records_v1
		WHERE tenant_id = $1 AND set_name = $2 AND object_id = $3`, tenantID, setName, objectID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil
	}
	var m markerRow
	if err := rows.Scan(&m.entity, &m.value, &m.sightedAt, &m.approximate, &m.notBefore, &m.excluded); err != nil {
		t.Fatal(err)
	}
	return &m
}

func markerBackfillProgress(t *testing.T, pool *pgxpool.Pool, tenantID, defID string) (state string, scanned, created int64, cursor *string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `
		SELECT marker_backfill_state, marker_backfill_scanned, marker_backfill_created, marker_backfill_cursor
		FROM core_ingestion.seen_value_definitions WHERE tenant_id = $1 AND id = $2`, tenantID, defID).
		Scan(&state, &scanned, &created, &cursor); err != nil {
		t.Fatal(err)
	}
	return
}

// simulatePre000008 removes the markers of the given records (or all of the
// set's markers when objectIDs is empty) and marks the set pending.
func simulatePre000008(t *testing.T, pool *pgxpool.Pool, tenantID, defID string, objectIDs ...string) {
	t.Helper()
	ctx := context.Background()
	if len(objectIDs) == 0 {
		if _, err := pool.Exec(ctx, `DELETE FROM core_ingestion.entity_seen_value_records WHERE tenant_id = $1 AND definition_id = $2`, tenantID, defID); err != nil {
			t.Fatal(err)
		}
	} else if _, err := pool.Exec(ctx, `DELETE FROM core_ingestion.entity_seen_value_records
		WHERE tenant_id = $1 AND definition_id = $2 AND object_id = ANY($3)`, tenantID, defID, objectIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE core_ingestion.seen_value_definitions
		SET marker_backfill_state = 'pending', marker_backfill_cursor = NULL, marker_backfill_scanned = 0, marker_backfill_created = 0
		WHERE tenant_id = $1 AND id = $2`, tenantID, defID); err != nil {
		t.Fatal(err)
	}
}

// modelsFor returns a model reader for the given tenants. The integration
// database is shared by many tests, and re-applying 000011 sets every
// existing set back to 'pending'; other tenants' sets are taken out of the
// backfill's work list so that each test runs the job over its own tenants.
func modelsFor(t *testing.T, pool *pgxpool.Pool, models ...ingestion.PublishedDataModel) *stubModelReader {
	t.Helper()
	r := newModels()
	tenants := make([]string, 0, len(models))
	for _, m := range models {
		r.models[m.TenantID] = m
		tenants = append(tenants, m.TenantID.String())
	}
	if _, err := pool.Exec(context.Background(), `UPDATE core_ingestion.seen_value_definitions
		SET marker_backfill_state = 'not_needed'
		WHERE marker_backfill_state IN ('pending', 'running') AND NOT (tenant_id::text = ANY($1))`, tenants); err != nil {
		t.Fatal(err)
	}
	return r
}

func runMarkerBackfillToCompletion(t *testing.T, pool *pgxpool.Pool, models PublishedModelReader, opts SeenValueMarkerBackfillOptions) SeenValueMarkerBackfillStats {
	t.Helper()
	var total SeenValueMarkerBackfillStats
	for i := 0; i < 1000; i++ {
		stats, err := RunSeenValueMarkerBackfill(context.Background(), pool, models, opts)
		if err != nil {
			t.Fatalf("marker backfill: %v", err)
		}
		total.Batches += stats.Batches
		total.Scanned += stats.Scanned
		total.Created += stats.Created
		total.Completed += stats.Completed
		if stats.Sets == 0 {
			return total
		}
	}
	t.Fatal("marker backfill did not finish")
	return total
}

// TestSeenValueMarkerBackfillBoundsCoverageRetentionAndIsolation: approximate
// markers carry [valid_from, updated_at] bounds; exact markers are never
// touched; records last written before coverage or outside retention get no
// marker; runs are resumable from the cursor with progress on the
// definition; another tenant's set and records are untouched; a set created
// after 000011 is 'not_needed'.
func TestSeenValueMarkerBackfillBoundsCoverageRetentionAndIsolation(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	table := sanitizeIdentifier(model.SchemaName, "transactions")
	if _, err := pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN valid_from TIMESTAMPTZ NOT NULL DEFAULT now()`, table)); err != nil {
		t.Fatal(err)
	}
	def := createSeenSet(t, pool, model, 100, 60)
	if state, _, _, _ := markerBackfillProgress(t, pool, tenant, def.ID); state != ingestion.MarkerBackfillNotNeeded {
		t.Fatalf("new set state = %s, want not_needed", state)
	}

	other := newTenantModel(t, pool)
	otherDef := createSeenSet(t, pool, other, 100, 60)

	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	const n = 250
	for i := 0; i < n; i++ {
		rec := map[string]any{"object_id": fmt.Sprintf("bf-%03d", i), "merchant_id": fmt.Sprintf("m%d", i%7), "card_id": fmt.Sprintf("c%d", i%11)}
		ingestTM(t, tm, model, ingestion.ModeCreate, rec, t0.Add(time.Duration(i)*time.Second))
		ingestTM(t, tm, other, ingestion.ModeCreate, rec, t0)
	}
	// A record without a pair, one last written before coverage, one older
	// than retention, and one whose exact marker survives.
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "bf-nopair", "merchant_id": "m1"}, t0)
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET updated_at = $2 WHERE object_id = $1`, table),
		"bf-001", def.CoverageStartAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET updated_at = $2 WHERE object_id = $1`, table),
		"bf-002", time.Now().Add(-61*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// valid_from is the creation time: before updated_at for most records,
	// after it for bf-003 (capped to updated_at).
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET valid_from = updated_at - interval '5 minutes'`, table)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET valid_from = updated_at + interval '1 minute' WHERE object_id = 'bf-003'`, table)); err != nil {
		t.Fatal(err)
	}
	exact := readMarkerRow(t, pool, tenant, def.Name, "bf-010")
	removed := make([]string, 0, n)
	for i := 0; i < n; i++ {
		if i != 10 {
			removed = append(removed, fmt.Sprintf("bf-%03d", i))
		}
	}
	simulatePre000008(t, pool, tenant, def.ID, removed...)
	otherBefore := readMarkerRow(t, pool, other.TenantID.String(), otherDef.Name, "bf-005")

	models := modelsFor(t, pool, model, other)
	// Resumable: a run bounded to one batch stops with a cursor.
	stats, err := RunSeenValueMarkerBackfill(ctx, pool, models, SeenValueMarkerBackfillOptions{BatchSize: 100, MaxDuration: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Batches != 1 {
		t.Fatalf("bounded run batches = %d, want 1", stats.Batches)
	}
	state, scanned, _, cursor := markerBackfillProgress(t, pool, tenant, def.ID)
	if state != ingestion.MarkerBackfillRunning || scanned != 100 || cursor == nil {
		t.Fatalf("after one batch: state=%s scanned=%d cursor=%v", state, scanned, cursor)
	}
	runMarkerBackfillToCompletion(t, pool, models, SeenValueMarkerBackfillOptions{BatchSize: 100, BatchPause: -1})
	state, scanned, created, _ := markerBackfillProgress(t, pool, tenant, def.ID)
	// n records + bf-nopair; markers for every removed record except the
	// pre-coverage and out-of-retention ones.
	if state != ingestion.MarkerBackfillComplete || scanned != n+1 || created != int64(len(removed)-2) {
		t.Fatalf("final progress: state=%s scanned=%d created=%d (want complete, %d, %d)", state, scanned, created, n+1, len(removed)-2)
	}
	var viewState string
	var completedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT marker_backfill_state, marker_backfill_completed_at FROM core_ingestion.seen_value_definitions_v1
		WHERE tenant_id = $1 AND definition_id = $2`, tenant, def.ID).Scan(&viewState, &completedAt); err != nil {
		t.Fatal(err)
	}
	if viewState != "complete" || completedAt == nil {
		t.Fatalf("view progress = %s %v", viewState, completedAt)
	}

	var updatedAt, validFrom time.Time
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT updated_at, valid_from FROM %s WHERE object_id = 'bf-050'`, table)).Scan(&updatedAt, &validFrom); err != nil {
		t.Fatal(err)
	}
	m := readMarkerRow(t, pool, tenant, def.Name, "bf-050")
	if m == nil || !m.approximate || !m.sightedAt.Equal(updatedAt) || m.notBefore == nil || !m.notBefore.Equal(validFrom) ||
		m.entity != "m1" || m.value != "c6" {
		t.Fatalf("bf-050 marker = %+v, want approximate (m1, c6) in [%v, %v]", m, validFrom, updatedAt)
	}
	if m := readMarkerRow(t, pool, tenant, def.Name, "bf-003"); m == nil || m.notBefore == nil || !m.notBefore.Equal(m.sightedAt) {
		t.Fatalf("bf-003 lower bound not capped at sighted_at: %+v", m)
	}
	if got := readMarkerRow(t, pool, tenant, def.Name, "bf-010"); got == nil || got.approximate || !got.sightedAt.Equal(exact.sightedAt) {
		t.Fatalf("exact marker changed: %+v -> %+v", exact, got)
	}
	for _, id := range []string{"bf-001", "bf-002", "bf-nopair"} {
		if got := readMarkerRow(t, pool, tenant, def.Name, id); got != nil {
			t.Fatalf("%s got marker %+v, want none", id, got)
		}
	}
	if state, _, _, _ := markerBackfillProgress(t, pool, other.TenantID.String(), otherDef.ID); state != ingestion.MarkerBackfillNotNeeded {
		t.Fatalf("other tenant state = %s", state)
	}
	if got := readMarkerRow(t, pool, other.TenantID.String(), otherDef.Name, "bf-005"); got == nil || got.approximate || !got.sightedAt.Equal(otherBefore.sightedAt) {
		t.Fatalf("other tenant marker changed: %+v", got)
	}

	// Re-running a complete set is a no-op.
	if again, err := RunSeenValueMarkerBackfill(ctx, pool, models, SeenValueMarkerBackfillOptions{}); err != nil || again.Sets != 0 {
		t.Fatalf("re-run: %+v %v", again, err)
	}
}

// TestSeenValueMarkerIngestReplacesApproximateMarker: a pair change ingested
// after the backfill replaces the approximate marker with an exact one; the
// approximate flag and lower bound do not survive.
func TestSeenValueMarkerIngestReplacesApproximateMarker(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	def := createSeenSet(t, pool, model, 100, 60)
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "ap-1", "merchant_id": "m1", "card_id": "c1"}, t0)
	simulatePre000008(t, pool, tenant, def.ID)
	runMarkerBackfillToCompletion(t, pool, modelsFor(t, pool, model), SeenValueMarkerBackfillOptions{BatchPause: -1})
	if m := readMarkerRow(t, pool, tenant, def.Name, "ap-1"); m == nil || !m.approximate {
		t.Fatalf("backfilled marker = %+v", m)
	}
	t1 := t0.Add(time.Hour)
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "ap-1", "card_id": "c2"}, t1)
	m := readMarkerRow(t, pool, tenant, def.Name, "ap-1")
	if m == nil || m.approximate || m.notBefore != nil || m.value != "c2" || !m.sightedAt.Equal(t1) {
		t.Fatalf("marker after pair change = %+v, want exact (m1, c2) at %v", m, t1)
	}
}

// TestSeenValueMarkerBackfillSkipsDisabledSets: a set disabled before its
// backfill completed is marked skipped and gets no markers.
func TestSeenValueMarkerBackfillSkipsDisabledSets(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	def := createSeenSet(t, pool, model, 100, 60)
	t0 := def.CoverageStartAt.Add(time.Hour)
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "ds-1", "merchant_id": "m1", "card_id": "c1"}, t0)
	simulatePre000008(t, pool, tenant, def.ID)
	if _, err := pool.Exec(ctx, `UPDATE core_ingestion.seen_value_definitions SET status = 'disabled' WHERE tenant_id = $1 AND id = $2`, tenant, def.ID); err != nil {
		t.Fatal(err)
	}
	runMarkerBackfillToCompletion(t, pool, modelsFor(t, pool, model), SeenValueMarkerBackfillOptions{BatchPause: -1})
	if state, _, created, _ := markerBackfillProgress(t, pool, tenant, def.ID); state != ingestion.MarkerBackfillSkipped || created != 0 {
		t.Fatalf("disabled set: state=%s created=%d", state, created)
	}
}

// TestSeenValueMarkerBackfillConcurrentWithIngest runs the backfill while
// ingest changes and clears pairs of the same records, then checks the
// invariant consumers rely on: every record whose current pair is non-NULL
// has a marker naming that pair unless the marker is approximate (an
// approximate marker may name an older pair only if ingest cleared the pair
// after the batch read it, which this test also allows to be repaired by the
// record's next write), and every marker written by ingest is exact.
func TestSeenValueMarkerBackfillConcurrentWithIngest(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	def := createSeenSet(t, pool, model, 1000, 60)
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	const n = 2000
	for i := 0; i < n; i += 100 {
		err := tm.Run(ctx, func(s ports.MutationStore) error {
			for j := i; j < i+100; j++ {
				rec := map[string]any{"object_id": fmt.Sprintf("cc-%04d", j), "merchant_id": fmt.Sprintf("m%d", j%13), "card_id": fmt.Sprintf("c%d", j%17)}
				if _, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions", rec, ingestion.ModeCreate, t0); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	simulatePre000008(t, pool, tenant, def.ID)

	t1 := t0.Add(time.Hour)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < n; j += 7 {
			err := tm.Run(ctx, func(s ports.MutationStore) error {
				_, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions",
					map[string]any{"object_id": fmt.Sprintf("cc-%04d", j), "card_id": fmt.Sprintf("new-%d", j%5)}, ingestion.ModePatch, t1)
				return err
			})
			if err != nil {
				t.Errorf("ingest: %v", err)
				return
			}
		}
	}()
	runMarkerBackfillToCompletion(t, pool, modelsFor(t, pool, model), SeenValueMarkerBackfillOptions{BatchSize: 100, BatchPause: -1})
	wg.Wait()

	table := sanitizeIdentifier(model.SchemaName, "transactions")
	var missing, mismatched, flaggedIngest int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT
			count(*) FILTER (WHERE m.object_id IS NULL),
			count(*) FILTER (WHERE m.object_id IS NOT NULL AND (m.entity_value, m.seen_value) IS DISTINCT FROM (r.merchant_id, r.card_id)),
			count(*) FILTER (WHERE r.card_id LIKE 'new-%%' AND m.sighted_at_approximate)
		FROM %s r
		LEFT JOIN core_ingestion.entity_seen_value_records m
			ON m.tenant_id = $1 AND m.definition_id = $2 AND m.object_id = r.object_id`, table), tenant, def.ID).
		Scan(&missing, &mismatched, &flaggedIngest); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || mismatched != 0 || flaggedIngest != 0 {
		t.Fatalf("missing=%d mismatched=%d approximate-after-ingest=%d", missing, mismatched, flaggedIngest)
	}
}

// TestSeenValueMarkerBackfillDefersOnLockedMarker: a batch whose insert waits
// on an ingest transaction writing the same marker hits lock_timeout, rolls
// back entirely (no marker, no progress), and the next run completes it.
func TestSeenValueMarkerBackfillDefersOnLockedMarker(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	def := createSeenSet(t, pool, model, 100, 60)
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	for i := 0; i < 5; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": fmt.Sprintf("lk-%d", i), "merchant_id": "m1", "card_id": fmt.Sprintf("c%d", i)}, t0)
	}
	simulatePre000008(t, pool, tenant, def.ID)
	models := modelsFor(t, pool, model)

	// An uncommitted ingest-side marker write for lk-3.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
		VALUES ($1, $2, 'lk-3', 'm1', 'c3', $3)`, tenant, def.ID, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	stats, err := RunSeenValueMarkerBackfill(ctx, pool, models, SeenValueMarkerBackfillOptions{LockTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !stats.Deferred || stats.Batches != 0 {
		t.Fatalf("stats = %+v, want a deferred run with no committed batch", stats)
	}
	if state, scanned, created, cursor := markerBackfillProgress(t, pool, tenant, def.ID); state != ingestion.MarkerBackfillPending || scanned != 0 || created != 0 || cursor != nil {
		t.Fatalf("progress after deferral: %s %d %d %v", state, scanned, created, cursor)
	}
	if m := readMarkerRow(t, pool, tenant, def.Name, "lk-0"); m != nil {
		t.Fatalf("rolled-back batch left marker %+v", m)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	runMarkerBackfillToCompletion(t, pool, models, SeenValueMarkerBackfillOptions{BatchPause: -1})
	if state, _, created, _ := markerBackfillProgress(t, pool, tenant, def.ID); state != ingestion.MarkerBackfillComplete || created != 4 {
		t.Fatalf("after retry: %s created=%d, want complete 4", state, created)
	}
	if m := readMarkerRow(t, pool, tenant, def.Name, "lk-3"); m == nil || m.approximate {
		t.Fatalf("ingest marker overwritten: %+v", m)
	}
}

// TestStatisticalHardeningMigrationsDownUp takes a fresh database at the
// latest ingestion migration down through 000016, 000012, 000011 and 000010 and up
// again, checking the 000009 shapes in between and that data written before
// the round trip survives (except approximate markers, which 000011 down
// deletes because without the flag they would read as exact).
func TestStatisticalHardeningMigrationsDownUp(t *testing.T) {
	pool := contractTestDB(t, true)
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata")
	tenant, def := "00000000-0000-0000-0000-0000000000aa", "00000000-0000-0000-0000-0000000000bb"
	for _, stmt := range []string{
		`INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status)
		VALUES ($1, $2, 'transactions', 'merchant_id', 'created_at', 'amount', 'int', 'rev-1', 'ready')`,
		`INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, rows, value_count, value_sum)
		VALUES ($1, $2, 3600, 'm1', '2026-12-01T00:00:00Z', 3, 3, 30)`,
		`INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum, urgent)
		VALUES ($1, $2, 'm1', '2026-12-01T00:10:00Z', 1, 1, 10, true)`,
	} {
		if _, err := pool.Exec(ctx, stmt, tenant, def); err != nil {
			t.Fatal(err)
		}
	}
	columnsOf := func(view string) string {
		var cols string
		if err := pool.QueryRow(ctx, `SELECT string_agg(column_name, ',' ORDER BY ordinal_position) FROM information_schema.columns
			WHERE table_schema = 'core_ingestion' AND table_name = $1`, view).Scan(&cols); err != nil {
			t.Fatal(err)
		}
		return cols
	}
	latest := map[string]string{}
	views := []string{"rollup_buckets_v1", "rollup_pending_deltas_v1", "entity_seen_value_records_v1", "seen_value_definitions_v1"}
	for _, v := range views {
		latest[v] = columnsOf(v)
	}
	// 000016 appends to rollup_buckets_v1 after 000010, so it rolls back
	// first and re-applies last.
	for _, m := range []string{"000016_rollup_all_activity", "000012_seen_value_marker_pair_index", "000011_seen_value_marker_provenance", "000010_statistical_pipeline_hardening"} {
		applyContractSQL(t, pool, filepath.Join(dir, m+".down.sql"))
	}
	if got := columnsOf("rollup_buckets_v1"); strings.Contains(got, "last_changed_at") {
		t.Fatalf("rollup_buckets_v1 after down: %s", got)
	}
	if got := columnsOf("entity_seen_value_records_v1"); strings.Contains(got, "training_excluded") {
		t.Fatalf("entity_seen_value_records_v1 after down: %s", got)
	}
	var rows, pending int
	if err := pool.QueryRow(ctx, `SELECT (SELECT sum(rows) FROM core_ingestion.rollup_buckets WHERE tenant_id = $1),
		(SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1)`, tenant).Scan(&rows, &pending); err != nil || rows != 3 || pending != 1 {
		t.Fatalf("data after down: rows=%d pending=%d %v", rows, pending, err)
	}
	for _, m := range []string{"000010_statistical_pipeline_hardening", "000011_seen_value_marker_provenance", "000012_seen_value_marker_pair_index", "000016_rollup_all_activity"} {
		applyContractSQL(t, pool, filepath.Join(dir, m+".up.sql"))
	}
	for _, v := range views {
		if got := columnsOf(v); got != latest[v] {
			t.Fatalf("%s after up = %s, want %s", v, got, latest[v])
		}
	}
	var urgent bool
	if err := pool.QueryRow(ctx, `SELECT urgent FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, tenant).Scan(&urgent); err != nil || urgent {
		t.Fatalf("urgent after down/up = %v %v (the flag is dropped by down)", urgent, err)
	}
}

// TestSeenValueMarkerBackfillIngestImpact (opt-in) measures single-record
// ingest latency into a seen-value table with and without the marker
// backfill running over the same table.
func TestSeenValueMarkerBackfillIngestImpact(t *testing.T) {
	if os.Getenv("INGESTION_MARKER_BACKFILL_IMPACT") != "1" {
		t.Skip("set INGESTION_MARKER_BACKFILL_IMPACT=1 to measure ingest impact of the marker backfill")
	}
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	def := createSeenSet(t, pool, model, 1000, 400)
	t0 := def.CoverageStartAt.Add(time.Hour)
	const seeded = 200000
	// Records written outside ingest (no markers): the pre-000008 state.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s (id, object_id, merchant_id, card_id, created_at, updated_at)
		SELECT gen_random_uuid(), 'old-' || lpad(g::text, 7, '0'), 'm' || (g %% 3000), 'c' || (g %% 41), $1::timestamptz, $1::timestamptz
		FROM generate_series(1, $2) g`, sanitizeIdentifier(model.SchemaName, "transactions")), t0, seeded); err != nil {
		t.Fatal(err)
	}
	simulatePre000008(t, pool, tenant, def.ID)
	models := modelsFor(t, pool, model)
	median := func(d []time.Duration) (time.Duration, time.Duration) {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[len(d)/2], d[len(d)*99/100]
	}
	measure := func(prefix string, n int) []time.Duration {
		out := make([]time.Duration, 0, n)
		for i := 0; i < n; i++ {
			started := time.Now()
			ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
				"object_id": fmt.Sprintf("%s-%d", prefix, i), "merchant_id": fmt.Sprintf("m%d", i%3000), "card_id": fmt.Sprintf("c%d", i%41),
			}, t0.Add(time.Duration(i)*time.Millisecond))
			out = append(out, time.Since(started))
		}
		return out
	}
	idleP50, idleP99 := median(measure("idle", 2000))
	done := make(chan SeenValueMarkerBackfillStats)
	started := time.Now()
	go func() {
		var total SeenValueMarkerBackfillStats
		for {
			s, err := RunSeenValueMarkerBackfill(ctx, pool, models, SeenValueMarkerBackfillOptions{})
			if err != nil {
				t.Errorf("backfill: %v", err)
				break
			}
			total.Batches += s.Batches
			total.Created += s.Created
			if s.Sets == 0 {
				break
			}
		}
		done <- total
	}()
	busy := measure("busy", 2000)
	total := <-done
	elapsed := time.Since(started)
	busyP50, busyP99 := median(busy)
	t.Logf("ingest idle p50 %v p99 %v; during backfill p50 %v p99 %v; backfill %d batches, %d markers in %v (%.0f records/s with default batch 1000 and 20ms pause)",
		idleP50, idleP99, busyP50, busyP99, total.Batches, total.Created, elapsed.Round(time.Millisecond), float64(seeded)/elapsed.Seconds())
}
