package postgres

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestTrainingExclusionCoverFunctionMatchesExpansion pins the two definitions
// of "an entity_period exclusion covers this row": the consumer's expansion
// (periodEntityPredicate / periodTimePredicate, built in Go) and the ingest
// path's training_exclusion_cover_created (migration 000017, built in SQL).
// For entity columns of several types, values whose text form is easy to get
// wrong, NULLs and both period boundaries, the function must cover exactly
// the rows the expansion predicate selects.
func TestTrainingExclusionCoverFunctionMatchesExpansion(t *testing.T) {
	pool := exclusionTestDB(t)
	ctx := context.Background()
	tenantID := uuid.New()
	schema := tenantSchemaName(tenantID)
	table := sanitizeIdentifier(schema, "events")
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(48 * time.Hour)
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE SCHEMA %[1]s;
		CREATE TABLE %[2]s (
			id UUID PRIMARY KEY, object_id TEXT NOT NULL UNIQUE,
			txt TEXT, num INTEGER, big BIGINT, flt DOUBLE PRECISION, dec NUMERIC, ref UUID, flag BOOLEAN, "Mixed Case" TEXT,
			at TIMESTAMPTZ, updated_at TIMESTAMPTZ NOT NULL)`, sanitizeIdentifier(schema), table)); err != nil {
		t.Fatal(err)
	}
	ref := uuid.MustParse("6f1c2a52-3c1d-4a8e-9a3e-0b5f2b0f7c11")
	type row struct {
		id  string
		txt any
		num any
		big any
		flt any
		dec any
		ref any
		flg any
		mix any
		at  any
	}
	inside := start.Add(time.Hour)
	rows := []row{
		{"r-1", "a1", 7, int64(9007199254740993), 0.1, "1.50", ref, true, "x y", inside},
		{"r-2", "a1", 7, int64(1), 1e20, "1.5", ref, false, "x y", start},                           // at period_start: covered
		{"r-3", "a1", 7, int64(1), 0.1, "1.50", ref, true, "x y", end},                              // at period_end: not covered
		{"r-4", "a1", 7, int64(1), 0.1, "1.50", ref, true, "x y", start.Add(-time.Microsecond)},     // before
		{"r-5", nil, nil, nil, nil, nil, nil, nil, nil, inside},                                     // NULL entities
		{"r-6", "a1", 7, int64(1), 0.1, "1.50", ref, true, "x y", nil},                              // NULL time
		{"r-7", "A1", -7, int64(-1), math.Copysign(0, -1), "-0", uuid.New(), false, "x  y", inside}, // near misses
		{"r-8", " a1", 70, int64(10), 0.10000000000000002, "1.500", ref, true, "x y ", end.Add(-time.Microsecond)},
	}
	for _, r := range rows {
		if _, err := pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (id, object_id, txt, num, big, flt, dec, ref, flag, "Mixed Case", at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8, $9, $10, $11, now())`, table),
			uuid.New(), r.id, r.txt, r.num, r.big, r.flt, r.dec, r.ref, r.flg, r.mix, r.at); err != nil {
			t.Fatal(err)
		}
	}
	allIDs := make([]string, len(rows))
	for i, r := range rows {
		allIDs[i] = r.id
	}

	cases := []struct{ field, value string }{
		{"txt", "a1"}, {"num", "7"}, {"num", "-7"}, {"big", "9007199254740993"}, {"flt", "0.1"}, {"flt", "1e+20"},
		{"flt", "-0"}, {"dec", "1.50"}, {"dec", "1.5"}, {"ref", ref.String()}, {"flag", "true"}, {"flag", "false"},
		{"Mixed Case", "x y"}, {"txt", "nothing"},
	}
	for _, c := range cases {
		t.Run(c.field+"="+c.value, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			exclusionID := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO core_ingestion.training_exclusion_state
				(tenant_id, exclusion_id, scope, object_type, entity_field, entity_value, time_field, period_start, period_end,
				 state, applied_change_seq, last_change_seq)
				VALUES ($1, $2, 'entity_period', 'events', $3, $4, 'at', $5, $6, 'applied', 1, 1)`,
				tenantID, exclusionID, c.field, c.value, start, end); err != nil {
				t.Fatal(err)
			}
			expected := queryIDs(t, tx, fmt.Sprintf(`SELECT r.object_id FROM %s r WHERE %s AND %s`, table,
				periodEntityPredicate("r", c.field, "$1::text"), periodTimePredicate("r", "at", "$2::timestamptz", "$3::timestamptz")),
				c.value, start, end)
			var covered int
			if err := tx.QueryRow(ctx, coverCreatedRecordsSQL, tenantID, "events", schema, "object_id", allIDs).Scan(&covered); err != nil {
				t.Fatal(err)
			}
			got := queryIDs(t, tx, `SELECT object_id FROM core_ingestion.training_excluded_records
				WHERE tenant_id = $1 AND object_type = 'events' AND exclusion_id = $2`, tenantID, exclusionID)
			if strings.Join(got, ",") != strings.Join(expected, ",") || covered != len(expected) {
				t.Fatalf("cover function covered %v (reported %d), expansion predicate selects %v", got, covered, expected)
			}
			if c.value != "nothing" && len(expected) == 0 {
				t.Fatalf("case selects no row; it does not exercise the predicate")
			}
		})
	}

	// Only the created records passed in are considered, and a second call
	// (a record covered already, e.g. by expansion) is a no-op.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exclusionID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO core_ingestion.training_exclusion_state
		(tenant_id, exclusion_id, scope, object_type, entity_field, entity_value, time_field, period_start, period_end,
		 state, applied_change_seq, last_change_seq)
		VALUES ($1, $2, 'entity_period', 'events', 'txt', 'a1', 'at', $3, $4, 'applied', 1, 1)`, tenantID, exclusionID, start, end); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 0} {
		var covered int
		if err := tx.QueryRow(ctx, coverCreatedRecordsSQL, tenantID, "events", schema, "object_id", []string{"r-2", "r-3"}).Scan(&covered); err != nil {
			t.Fatal(err)
		}
		if covered != want {
			t.Fatalf("call %d covered %d, want %d", i, covered, want)
		}
	}
	if got := queryIDs(t, tx, `SELECT object_id FROM core_ingestion.training_excluded_records WHERE tenant_id = $1 AND exclusion_id = $2`,
		tenantID, exclusionID); strings.Join(got, ",") != "r-2" {
		t.Fatalf("covers %v, want [r-2]", got)
	}
	// A reversed (inactive) period covers nothing.
	if _, err := tx.Exec(ctx, `UPDATE core_ingestion.training_exclusion_state SET state = 'reversed' WHERE tenant_id = $1 AND exclusion_id = $2`,
		tenantID, exclusionID); err != nil {
		t.Fatal(err)
	}
	var covered int
	if err := tx.QueryRow(ctx, coverCreatedRecordsSQL, tenantID, "events", schema, "object_id", []string{"r-1"}).Scan(&covered); err != nil || covered != 0 {
		t.Fatalf("reversed period covered %d (%v)", covered, err)
	}
}

func queryIDs(t *testing.T, tx pgx.Tx, sql string, args ...any) []string {
	t.Helper()
	rows, err := tx.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	return ids
}

// TestIngestCaptureCoverFunctionMigrationDownUp: 000017 is additive. Down
// drops only the new function; the function older binaries call during a
// rolling deployment (training_exclusion_capture_periods) exists before and
// after, and up is re-runnable.
func TestIngestCaptureCoverFunctionMigrationDownUp(t *testing.T) {
	pool := contractTestDB(t, true)
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	base := filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata", "000017_ingest_capture_cover_function")
	exists := func(name string) bool {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = 'core_ingestion' AND p.proname = $1)`, name).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !exists("training_exclusion_cover_created") || !exists("training_exclusion_capture_periods") {
		t.Fatal("latest migrations must provide both functions")
	}
	applyContractSQL(t, pool, base+".down.sql")
	if exists("training_exclusion_cover_created") || !exists("training_exclusion_capture_periods") {
		t.Fatal("down must drop only the new function")
	}
	applyContractSQL(t, pool, base+".up.sql")
	applyContractSQL(t, pool, base+".up.sql")
	if !exists("training_exclusion_cover_created") {
		t.Fatal("up did not restore the function")
	}
}
