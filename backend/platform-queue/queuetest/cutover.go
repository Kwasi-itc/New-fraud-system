package queuetest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	queue "github.com/Kwasi-itc/New-fraud-system/backend/platform-queue"
)

// Subject is one service's River schema under the shared cut-over
// conformance tests.
type Subject struct {
	// Database returns a fresh, empty throwaway database (see Database).
	Database func(t *testing.T) *pgxpool.Pool
	// Spec returns the service's specification for db; the tests read its
	// Schema, Kinds and RunningStaleAfter.
	Spec func(db *pgxpool.Pool) queue.Spec
	// Migrate is the service's exported migrate entry point.
	Migrate func(ctx context.Context, db *pgxpool.Pool) (queue.MigrateResult, error)
	// MigrateRiverIn applies the service's River migrations to schema ("" is
	// the legacy default schema).
	MigrateRiverIn func(t *testing.T, db *pgxpool.Pool, schema string)
	// LatestRiverMigration is the newest River migration version of the
	// service's River release.
	LatestRiverMigration int
}

// RunCutoverConformance runs the shared cut-over behaviour tests against a
// service's real Migrate entry point.
func RunCutoverConformance(t *testing.T, s Subject) {
	t.Run("WithoutLegacyRiverTablesIsIdempotentAndConcurrent", func(t *testing.T) { migrateFreshDatabase(t, s) })
	t.Run("MovesPendingLegacyJobsIdempotently", func(t *testing.T) { migrateLegacyJobs(t, s) })
}

func migrateFreshDatabase(t *testing.T, s Subject) {
	db := s.Database(t)
	ctx := context.Background()
	schema := s.Spec(db).Schema
	var wg sync.WaitGroup
	errs := make([]error, 3)
	results := make([]queue.MigrateResult, 3)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = s.Migrate(ctx, db)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent migrate %d: %v", i, err)
		}
		if results[i].LegacySchema != "" || results[i].Moved != 0 {
			t.Fatalf("migrate %d reported legacy work on a fresh database: %+v", i, results[i])
		}
	}
	if _, err := s.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.QueryRow(ctx, "SELECT max(version) FROM "+Table(schema, "river_migration")).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != s.LatestRiverMigration {
		t.Fatalf("River migration version in %s = %d, want %d", schema, version, s.LatestRiverMigration)
	}
	if exists := CountRelations(t, db, "public", "river_job"); exists != 0 {
		t.Fatal("Migrate created legacy default-schema River tables")
	}
}

// Not-yet-finalised legacy jobs of the service's kinds move into the service
// schema with their state, attempts and schedule intact; running jobs stay
// until they are finished or abandoned; finalised jobs and other services'
// kinds stay put.
func migrateLegacyJobs(t *testing.T, s Subject) {
	db := s.Database(t)
	ctx := context.Background()
	s.MigrateRiverIn(t, db, "")
	spec := s.Spec(db)
	schema, kinds := spec.Schema, spec.Kinds
	kind := func(i int) string { return kinds[i%len(kinds)] }
	stale := (spec.RunningStaleAfter + time.Minute).Seconds()
	insert := func(label, kind, state, extra string) {
		t.Helper()
		columns, values := "args, kind, max_attempts, queue, state", fmt.Sprintf(`'{"label":%q}', %s, 5, 'legacy_queue', %s`, label, quote(kind), quote(state))
		if extra != "" {
			parts := strings.SplitN(extra, "|", 2)
			columns, values = columns+", "+parts[0], values+", "+parts[1]
		}
		if _, err := db.Exec(ctx, "INSERT INTO river_job ("+columns+") VALUES ("+values+")"); err != nil {
			t.Fatalf("insert %s: %v", label, err)
		}
	}
	insert("available", kind(0), "available", "")
	insert("scheduled", kind(1), "scheduled", "scheduled_at|now() + interval '1 day'")
	insert("retryable", kind(2), "retryable", `attempt, attempted_at, attempted_by, errors|2, now() - interval '1 minute', '{legacy-worker}', ARRAY['{"at":"2026-01-01T00:00:00Z","attempt":1,"error":"boom"}'::jsonb]`)
	insert("pending", kind(3), "pending", "")
	insert("running_fresh", kind(4), "running", "attempt, attempted_at, attempted_by|1, now(), '{legacy-worker}'")
	insert("running_stale", kind(5), "running", fmt.Sprintf("attempt, attempted_at, attempted_by|1, now() - make_interval(secs => %f), '{legacy-worker}'", stale))
	insert("completed", kind(0), "completed", "attempt, attempted_at, finalized_at|1, now(), now()")
	insert("discarded", kind(0), "discarded", "attempt, attempted_at, finalized_at|5, now(), now()")
	insert("foreign", "foreign_service_job", "available", "")
	insert("duplicate", kind(0), "available", `unique_key, unique_states|'\x0102'::bytea, B'11111111'`)

	result, err := s.Migrate(ctx, db) // creates the schema and moves the legacy rows
	if err != nil {
		t.Fatal(err)
	}
	if result.LegacySchema != "public" || result.Moved != 6 || result.DroppedDuplicates != 0 || result.RemainingRunning != 1 || result.RemainingQueued != 0 {
		t.Fatalf("first migrate result = %+v", result)
	}
	if result.RunningStaleAfter != spec.RunningStaleAfter {
		t.Fatalf("result RunningStaleAfter = %s, want %s", result.RunningStaleAfter, spec.RunningStaleAfter)
	}
	// Re-create the duplicate situation: the service schema already holds the
	// unique job when a legacy API replica inserts the same unique job.
	insert("duplicate_late", kind(0), "available", `unique_key, unique_states|'\x0102'::bytea, B'11111111'`)
	result, err = s.Migrate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if result.LegacySchema != "public" || result.Moved != 0 || result.DroppedDuplicates != 1 || result.RemainingRunning != 1 || result.RemainingQueued != 0 {
		t.Fatalf("second migrate result = %+v", result)
	}
	moved := labels(t, db, "SELECT args->>'label', state::text FROM "+Table(schema, "river_job"))
	want := map[string]string{"available": "available", "scheduled": "scheduled", "retryable": "retryable", "pending": "pending", "running_stale": "running", "duplicate": "available"}
	if fmt.Sprint(moved) != fmt.Sprint(want) {
		t.Fatalf("jobs in %s = %v, want %v", schema, moved, want)
	}
	var attempt, errorsCount int
	var future bool
	if err := db.QueryRow(ctx, "SELECT attempt, cardinality(errors), (SELECT scheduled_at > now() FROM "+Table(schema, "river_job")+" WHERE args->>'label' = 'scheduled') FROM "+Table(schema, "river_job")+" WHERE args->>'label' = 'retryable'").Scan(&attempt, &errorsCount, &future); err != nil {
		t.Fatal(err)
	}
	if attempt != 2 || errorsCount != 1 || !future {
		t.Fatalf("moved job lost state: attempt=%d errors=%d scheduled_in_future=%t", attempt, errorsCount, future)
	}
	legacy := labels(t, db, "SELECT args->>'label', state::text FROM river_job")
	if fmt.Sprint(legacy) != fmt.Sprint(map[string]string{"running_fresh": "running", "completed": "completed", "discarded": "discarded", "foreign": "available"}) {
		t.Fatalf("legacy jobs left = %v", legacy)
	}

	// A legacy worker finishes the running job and fails it into retryable;
	// the next run moves it and leaves nothing owned behind.
	if _, err := db.Exec(ctx, "UPDATE river_job SET state = 'retryable', scheduled_at = now() WHERE args->>'label' = 'running_fresh'"); err != nil {
		t.Fatal(err)
	}
	result, err = s.Migrate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if result.Moved != 1 || result.RemainingRunning != 0 || result.RemainingQueued != 0 {
		t.Fatalf("final migrate result = %+v", result)
	}
	if n := CountJobs(t, db, schema, "args->>'label' = 'running_fresh' AND state = 'retryable'"); n != 1 {
		t.Fatalf("finished legacy job not moved: %d", n)
	}
}

func labels(t *testing.T, db *pgxpool.Pool, query string) map[string]string {
	t.Helper()
	rows, err := db.Query(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var label, state string
		if err := rows.Scan(&label, &state); err != nil {
			t.Fatal(err)
		}
		out[label] = state
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func quote(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
