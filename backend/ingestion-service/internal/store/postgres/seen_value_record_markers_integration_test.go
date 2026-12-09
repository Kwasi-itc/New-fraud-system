package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// Record markers (migration 000008): core_ingestion.entity_seen_value_records
// holds each record's current (entity, value) pair per seen-value set and the
// ingestion time of the write that established it. The decision engine reads
// it through entity_seen_value_records_v1 to exclude a record's own sighting.

func TestEntitySeenValueRecordsV1ViewContract(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	assertColumns(t, viewColumns(t, pool, "entity_seen_value_records_v1"), []string{
		"tenant_id:uuid", "set_name:text", "definition_id:uuid", "definition_status:text", "object_id:text",
		"entity_value:text", "seen_value:text", "sighted_at:timestamp with time zone",
		// Appended by 000011.
		"sighted_at_approximate:boolean", "sighted_not_before:timestamp with time zone", "training_excluded:boolean",
	})
}

// readMarker is the reference consumer read of one record marker.
func readMarker(t *testing.T, pool *pgxpool.Pool, tenantID, setName, objectID string) *ingestion.SeenValueRecordMarker {
	t.Helper()
	var m ingestion.SeenValueRecordMarker
	err := pool.QueryRow(context.Background(), `
		SELECT object_id, entity_value, seen_value, sighted_at
		FROM core_ingestion.entity_seen_value_records_v1
		WHERE tenant_id = $1 AND set_name = $2 AND object_id = $3`, tenantID, setName, objectID).
		Scan(&m.ObjectID, &m.EntityValue, &m.SeenValue, &m.SightedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	return &m
}

func assertMarker(t *testing.T, got *ingestion.SeenValueRecordMarker, entity, value string, at time.Time) {
	t.Helper()
	if got == nil {
		t.Fatalf("marker missing, want (%s, %s) at %v", entity, value, at)
	}
	if got.EntityValue != entity || got.SeenValue != value || !got.SightedAt.Equal(at) {
		t.Fatalf("marker = %+v, want (%s, %s) at %v", *got, entity, value, at)
	}
}

func TestSeenValueRecordMarkersFollowTheRecordPair(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	def := createSeenSet(t, pool, model, 100, 400)
	tenant := model.TenantID.String()
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	hour := time.Hour

	// Insert: the marker names the pair and the record's own sighting time,
	// which equals the value row's first_seen_at for a first sighting.
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "mk-1", "merchant_id": "m1", "card_id": "c1"}, t0)
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-1"), "m1", "c1", t0)
	if s := readSeen(t, pool, tenant, "m1", "c1"); s.row == nil || !s.row.FirstSeenAt.Equal(t0) {
		t.Fatalf("value row = %+v", s.row)
	}

	// A write that leaves the pair unchanged does not move the marker.
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "mk-1", "amount": int64(7)}, t0.Add(hour))
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "mk-1", "card_id": "c1"}, t0.Add(2*hour))
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-1"), "m1", "c1", t0)

	// A pair change replaces it with the new pair and the change's time.
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "mk-1", "card_id": "c2"}, t0.Add(3*hour))
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-1"), "m1", "c2", t0.Add(3*hour))

	// A NULL value removes it; a later non-NULL pair re-establishes it.
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "mk-1", "card_id": nil}, t0.Add(4*hour))
	if m := readMarker(t, pool, tenant, def.Name, "mk-1"); m != nil {
		t.Fatalf("NULL value left marker %+v", *m)
	}
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "mk-1", "card_id": "c1"}, t0.Add(5*hour))
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-1"), "m1", "c1", t0.Add(5*hour))
	// The record's earlier use of c1 stays in the value row (it is a genuine
	// earlier use); the marker separates it from the current one.
	if s := readSeen(t, pool, tenant, "m1", "c1"); s.row == nil || !s.row.FirstSeenAt.Equal(t0) {
		t.Fatalf("value row after re-establishment = %+v", s.row)
	}

	// A record created with a NULL value has no marker.
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "mk-null", "merchant_id": "m1"}, t0)
	if m := readMarker(t, pool, tenant, def.Name, "mk-null"); m != nil {
		t.Fatalf("NULL pair created marker %+v", *m)
	}

	// Several writes of one record in one transaction: the last decides.
	err := tm.Run(ctx, func(s ports.MutationStore) error {
		w := s.TenantWriter()
		if _, err := w.UpsertRecord(ctx, model, "transactions", map[string]any{"object_id": "mk-2", "merchant_id": "m2", "card_id": "a"}, ingestion.ModeCreate, t0.Add(6*hour)); err != nil {
			return err
		}
		_, err := w.UpsertRecord(ctx, model, "transactions", map[string]any{"object_id": "mk-2", "card_id": "b"}, ingestion.ModePatch, t0.Add(6*hour))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-2"), "m2", "b", t0.Add(6*hour))
	err = tm.Run(ctx, func(s ports.MutationStore) error {
		w := s.TenantWriter()
		if _, err := w.UpsertRecord(ctx, model, "transactions", map[string]any{"object_id": "mk-2", "card_id": nil}, ingestion.ModePatch, t0.Add(7*hour)); err != nil {
			return err
		}
		_, err := w.UpsertRecord(ctx, model, "transactions", map[string]any{"object_id": "mk-2", "card_id": "z"}, ingestion.ModePatch, t0.Add(7*hour))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-2"), "m2", "z", t0.Add(7*hour))

	// Rolled back with the ingest transaction.
	boom := errors.New("fail after write")
	err = tm.Run(ctx, func(s ports.MutationStore) error {
		if _, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions", map[string]any{"object_id": "mk-rb", "merchant_id": "m3", "card_id": "c"}, ingestion.ModeCreate, t0); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Run error = %v", err)
	}
	if m := readMarker(t, pool, tenant, def.Name, "mk-rb"); m != nil {
		t.Fatalf("rolled-back ingest left marker %+v", *m)
	}

	// Tenant isolation: the same object_id in another tenant is separate.
	other := newTenantModel(t, pool)
	otherDef := createSeenSet(t, pool, other, 100, 400)
	ingestTM(t, NewTransactionManager(pool), other, ingestion.ModeCreate, map[string]any{"object_id": "mk-1", "merchant_id": "m1", "card_id": "other"}, t0.Add(9*hour))
	assertMarker(t, readMarker(t, pool, other.TenantID.String(), otherDef.Name, "mk-1"), "m1", "other", t0.Add(9*hour))
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "mk-1"), "m1", "c1", t0.Add(5*hour))

	// Deleting the definition cascades to its markers.
	if _, err := pool.Exec(ctx, `DELETE FROM core_ingestion.seen_value_definitions WHERE tenant_id = $1 AND id = $2`, other.TenantID.String(), otherDef.ID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_seen_value_records WHERE tenant_id = $1`, other.TenantID.String()); n != 0 {
		t.Fatalf("definition delete left %d markers", n)
	}
}

func TestSeenValueRecordMarkersWrittenForOverflowedEntities(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	tm := NewTransactionManager(pool)
	def := createSeenSet(t, pool, model, 1, 400)
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	for i := 1; i <= 3; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
			"object_id": fmt.Sprintf("ov-%d", i), "merchant_id": "m-ov", "card_id": fmt.Sprintf("v%d", i),
		}, t0.Add(time.Duration(i)*time.Minute))
	}
	if s := readSeen(t, pool, model.TenantID.String(), "m-ov", "v3"); !s.overflowed {
		t.Fatal("entity did not overflow")
	}
	assertMarker(t, readMarker(t, pool, model.TenantID.String(), def.Name, "ov-3"), "m-ov", "v3", t0.Add(3*time.Minute))
}

func TestSeenValueRecordMarkersConcurrentIngests(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	def := createSeenSet(t, pool, model, 100, 400)
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Microsecond)
	const writers = 12
	var wg sync.WaitGroup
	errs := make(chan error, writers*2)
	start := make(chan struct{})
	// Each record is written twice concurrently (create, then a racing patch
	// to another card); different records share the entity and one card.
	for i := 0; i < writers; i++ {
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func(i, j int) {
				defer wg.Done()
				tm := NewTransactionManager(pool)
				<-start
				card := "shared"
				if j == 1 {
					card = fmt.Sprintf("own-%d", i)
				}
				errs <- tm.Run(context.Background(), func(s ports.MutationStore) error {
					_, err := s.TenantWriter().UpsertRecord(context.Background(), model, "transactions", map[string]any{
						"object_id": fmt.Sprintf("cc-%d", i), "merchant_id": "m-cc", "card_id": card,
					}, ingestion.ModeCreate, t0.Add(time.Duration(i*2+j)*time.Millisecond))
					return err
				})
			}(i, j)
		}
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ingest: %v", err)
		}
	}
	// Every marker matches the record's stored pair (the last committed write).
	rows, err := pool.Query(context.Background(), fmt.Sprintf(`
		SELECT t.object_id, t.card_id, r.seen_value
		FROM %s.transactions t
		LEFT JOIN core_ingestion.entity_seen_value_records r
			ON r.tenant_id = $1 AND r.definition_id = $2 AND r.object_id = t.object_id
		WHERE t.object_id LIKE 'cc-%%'`, sanitizeIdentifier(model.SchemaName)), model.TenantID.String(), def.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, stored string
		var marked *string
		if err := rows.Scan(&id, &stored, &marked); err != nil {
			t.Fatal(err)
		}
		if marked == nil || *marked != stored {
			t.Fatalf("%s: stored card %s, marker %v", id, stored, marked)
		}
		n++
	}
	if n != writers {
		t.Fatalf("records = %d, want %d", n, writers)
	}
}

func TestSeenValueRecordMarkersPrunedWithRetention(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	def := createSeenSet(t, pool, model, 100, 60)
	day := 24 * time.Hour
	t0 := def.CoverageStartAt.Add(10 * day).Truncate(time.Microsecond)
	tenant := model.TenantID.String()
	for i := 0; i < 5; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
			"object_id": fmt.Sprintf("pr-old-%d", i), "merchant_id": "m-pr", "card_id": fmt.Sprintf("c%d", i),
		}, t0)
	}
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "pr-new", "merchant_id": "m-pr", "card_id": "fresh"}, t0.Add(30*day))
	if _, err := PruneSeenValues(ctx, pool, t0.Add(61*day), 2); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_seen_value_records WHERE tenant_id = $1 AND object_id LIKE 'pr-old-%'`, tenant); n != 0 {
		t.Fatalf("%d expired markers left", n)
	}
	assertMarker(t, readMarker(t, pool, tenant, def.Name, "pr-new"), "m-pr", "fresh", t0.Add(30*day))
}

func migration000008Path(t *testing.T, direction string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata", "000008_seen_value_record_markers."+direction+".sql")
}

// TestSeenValueRecordMarkersMigrationDownUp: down removes only the marker
// table and view; up is re-runnable.
func TestSeenValueRecordMarkersMigrationDownUp(t *testing.T) {
	pool := contractTestDB(t, true)
	ctx := context.Background()
	exists := func(rel string) bool {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, rel).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !exists("core_ingestion.entity_seen_value_records_v1") {
		t.Fatal("fresh database is not at 000008")
	}
	applyContractSQL(t, pool, migration000008Path(t, "down"))
	if exists("core_ingestion.entity_seen_value_records_v1") || exists("core_ingestion.entity_seen_value_records") {
		t.Fatal("down left the marker table or view")
	}
	if !exists("core_ingestion.entity_seen_values_v1") || !exists("core_ingestion.seen_value_definitions_v1") {
		t.Fatal("down removed a 000005/000007 view")
	}
	applyContractSQL(t, pool, migration000008Path(t, "up"))
	applyContractSQL(t, pool, migration000008Path(t, "up"))
	if len(viewColumns(t, pool, "entity_seen_value_records_v1")) != 8 {
		t.Fatal("up did not restore the view")
	}
}

// TestSeenValueRecordMarkerWriteOverhead measures what the marker adds to the
// ingest write path (single-record ingest transactions into a table with one
// seen-value set). Opt-in: INGESTION_SEEN_MARKER_OVERHEAD=1. It reports the
// median ingest transaction time and, for the same number of fresh rows, the
// median time of the marker upsert executed on its own.
func TestSeenValueRecordMarkerWriteOverhead(t *testing.T) {
	if os.Getenv("INGESTION_SEEN_MARKER_OVERHEAD") != "1" {
		t.Skip("set INGESTION_SEEN_MARKER_OVERHEAD=1 to measure marker write overhead")
	}
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	def := createSeenSet(t, pool, model, 1000, 400)
	t0 := def.CoverageStartAt.Add(time.Hour)
	const n = 3000
	median := func(d []time.Duration) time.Duration {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[len(d)/2]
	}
	ingest := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		started := time.Now()
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
			"object_id": fmt.Sprintf("oh-%d", i), "merchant_id": fmt.Sprintf("m-%d", i%200), "card_id": fmt.Sprintf("c-%d", i%50),
		}, t0.Add(time.Duration(i)*time.Second))
		ingest = append(ingest, time.Since(started))
	}
	// The marker write inside the ingest statement costs no extra round trip
	// or commit; to isolate its server-side cost, time the same upsert inside
	// an open transaction and subtract a trivial statement's round trip.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	marker := make([]time.Duration, 0, n)
	trivial := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		started := time.Now()
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (tenant_id, definition_id, object_id) DO UPDATE SET
				entity_value = EXCLUDED.entity_value, seen_value = EXCLUDED.seen_value, sighted_at = EXCLUDED.sighted_at`,
			model.TenantID.String(), def.ID, fmt.Sprintf("oh-extra-%d", i), fmt.Sprintf("m-%d", i%200), fmt.Sprintf("c-%d", i%50), t0); err != nil {
			t.Fatal(err)
		}
		marker = append(marker, time.Since(started))
		started = time.Now()
		if _, err := tx.Exec(ctx, `SELECT $1::text`, "x"); err != nil {
			t.Fatal(err)
		}
		trivial = append(trivial, time.Since(started))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var size, rowsTotal int64
	if err := pool.QueryRow(ctx, `SELECT pg_total_relation_size('core_ingestion.entity_seen_value_records'), (SELECT COUNT(*) FROM core_ingestion.entity_seen_value_records)`).Scan(&size, &rowsTotal); err != nil {
		t.Fatal(err)
	}
	t.Logf("single-record ingest transaction median %v; marker upsert median %v vs trivial statement %v in the same transaction (server-side marker cost ~%v); marker table %d bytes for %d rows (%.0f B/row incl. both indexes)",
		median(ingest), median(marker), median(trivial), median(marker)-median(trivial), size, rowsTotal, float64(size)/float64(rowsTotal))
}
