package queue_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	queue "github.com/Kwasi-itc/New-fraud-system/backend/platform-queue"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-queue/queuetest"
)

// The shared module's own tests use River only to create River tables; the
// production package never imports River.
const testDatabaseEnv = "PLATFORM_QUEUE_TEST_DATABASE_URL"

const testSchema = "platform_queue_test_queue"

var testKinds = []string{"kind_a", "kind_b", "kind_c"}

func migrateRiverIn(t *testing.T, db *pgxpool.Pool, schema string) {
	t.Helper()
	if err := riverMigrate(context.Background(), db, schema); err != nil {
		t.Fatal(err)
	}
}

func riverMigrate(ctx context.Context, db *pgxpool.Pool, schema string) error {
	if schema != "" {
		if _, err := db.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schema}.Sanitize()); err != nil {
			return err
		}
	}
	migrator, err := rivermigrate.New(riverpgxv5.New(db), &rivermigrate.Config{Schema: schema})
	if err != nil {
		return err
	}
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	return err
}

func testSpec(db *pgxpool.Pool) queue.Spec {
	return queue.Spec{
		Schema:            testSchema,
		LockKey:           testSchema + ".river_migrate",
		Kinds:             testKinds,
		RunningStaleAfter: 90 * time.Minute,
		Migrate:           func(ctx context.Context) error { return riverMigrate(ctx, db, testSchema) },
	}
}

func latestRiverMigration(t *testing.T) int {
	t.Helper()
	migrator, err := rivermigrate.New(riverpgxv5.New(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	all := migrator.AllVersions()
	return all[len(all)-1].Version
}

func TestMigrateSchemaConformance(t *testing.T) {
	queuetest.RunCutoverConformance(t, queuetest.Subject{
		Database: func(t *testing.T) *pgxpool.Pool { return queuetest.Database(t, testDatabaseEnv) },
		Spec:     testSpec,
		Migrate: func(ctx context.Context, db *pgxpool.Pool) (queue.MigrateResult, error) {
			return queue.MigrateSchema(ctx, db, testSpec(db))
		},
		MigrateRiverIn:       migrateRiverIn,
		LatestRiverMigration: latestRiverMigration(t),
	})
}

func TestMigrateSchemaRejectsIncompleteSpecWithoutTouchingTheDatabase(t *testing.T) {
	// An unreachable pool: validation must fail before any connection attempt.
	pool, err := pgxpool.New(context.Background(), "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	complete := testSpec(pool)
	for name, mutate := range map[string]func(*queue.Spec){
		"schema":   func(s *queue.Spec) { s.Schema = "" },
		"lock key": func(s *queue.Spec) { s.LockKey = "" },
		"kinds":    func(s *queue.Spec) { s.Kinds = nil },
		"stale":    func(s *queue.Spec) { s.RunningStaleAfter = 0 },
		"migrate":  func(s *queue.Spec) { s.Migrate = nil },
	} {
		spec := complete
		mutate(&spec)
		if _, err := queue.MigrateSchema(context.Background(), pool, spec); err == nil || err.Error() != "incomplete River schema specification" {
			t.Fatalf("%s missing: err = %v", name, err)
		}
	}
}

// A failing River migration surfaces as an error and still releases the
// advisory lock, so the next run can proceed.
func TestMigrateSchemaReleasesLockAfterRiverMigrationFailure(t *testing.T) {
	db := queuetest.Database(t, testDatabaseEnv)
	ctx := context.Background()
	failing := testSpec(db)
	boom := errors.New("boom")
	failing.Migrate = func(context.Context) error { return boom }
	if _, err := queue.MigrateSchema(ctx, db, failing); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want wrapped boom", err)
	}
	var held int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Fatalf("%d advisory locks still held after a failed migrate", held)
	}
	if _, err := queue.MigrateSchema(ctx, db, testSpec(db)); err != nil {
		t.Fatal(err)
	}
}

// When the connection's search_path resolves river_job to the service schema
// itself there is no legacy table to sweep.
func TestMigrateSchemaTreatsOwnSchemaOnSearchPathAsNoLegacy(t *testing.T) {
	db := queuetest.Database(t, testDatabaseEnv)
	ctx := context.Background()
	if _, err := queue.MigrateSchema(ctx, db, testSpec(db)); err != nil {
		t.Fatal(err)
	}
	cfg := db.Config().Copy()
	cfg.ConnConfig.RuntimeParams["search_path"] = testSchema
	scoped, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer scoped.Close()
	var migrations atomic.Int32
	spec := testSpec(scoped)
	inner := spec.Migrate
	spec.Migrate = func(ctx context.Context) error { migrations.Add(1); return inner(ctx) }
	result, err := queue.MigrateSchema(ctx, scoped, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result != (queue.MigrateResult{}) || migrations.Load() != 1 {
		t.Fatalf("result = %+v, migrations = %d", result, migrations.Load())
	}
}

// Legacy batches larger than one transaction's batch size are all moved.
func TestMigrateSchemaMovesMoreThanOneBatch(t *testing.T) {
	db := queuetest.Database(t, testDatabaseEnv)
	ctx := context.Background()
	migrateRiverIn(t, db, "")
	const jobs = 2500
	if _, err := db.Exec(ctx, `INSERT INTO river_job (args, kind, max_attempts, queue, state)
		SELECT '{}', 'kind_b', 5, 'legacy_queue', 'available' FROM generate_series(1, $1)`, jobs); err != nil {
		t.Fatal(err)
	}
	result, err := queue.MigrateSchema(ctx, db, testSpec(db))
	if err != nil {
		t.Fatal(err)
	}
	if result.Moved != jobs || result.RemainingQueued != 0 {
		t.Fatalf("result = %+v", result)
	}
	if n := queuetest.CountJobs(t, db, testSchema, "kind = 'kind_b'"); n != jobs {
		t.Fatalf("moved %d jobs, want %d", n, jobs)
	}
}

func TestAssertRiverConstructorsConfinedDetectsDirectUse(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.test/svc\n")
	allowed := filepath.Join(root, "internal", "riverjobs", "river_schema.go")
	write("internal/riverjobs/river_schema.go", "package riverjobs\nfunc f() { river.NewClient(nil, nil); rivermigrate.New(nil, nil) }\n")
	write("internal/x/x_test.go", "package x\nfunc g() { river.NewClient(nil, nil) }\n")
	queuetest.AssertRiverConstructorsConfined(t, root, allowed)

	write("internal/y/y.go", "package y\nfunc h() { rivermigrate.New(nil, nil) }\n")
	probe := &recordingTB{TB: t}
	func() {
		defer func() { _ = recover() }()
		queuetest.AssertRiverConstructorsConfined(probe, root, allowed)
	}()
	if !probe.failed {
		t.Fatal("direct rivermigrate.New outside the allowed file was not reported")
	}
}

// recordingTB records Fatalf instead of failing the enclosing test.
type recordingTB struct {
	testing.TB
	failed bool
}

func (r *recordingTB) Fatalf(string, ...any) { r.failed = true; panic("fatal") }
func (r *recordingTB) Fatal(...any)          { r.failed = true; panic("fatal") }
func (r *recordingTB) Helper()               {}
