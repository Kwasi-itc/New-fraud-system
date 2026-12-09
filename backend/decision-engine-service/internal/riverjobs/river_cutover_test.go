package riverjobs

// The cut-over itself lives in backend/platform-queue. This file runs the
// shared conformance tests against this service's real Migrate and keeps the
// River-version-specific helpers (River clients and migrations) that the
// service's river_schema_test.go uses; it is kept identical in every service
// that owns a River schema (ingestion, data-model, decision-engine, screening).
// Service-specific tests live in river_schema_test.go, which also defines
// riverTestDatabaseEnv.

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/Kwasi-itc/New-fraud-system/backend/platform-queue/queuetest"
)

// Every River client of the service must be created by NewClient so the
// worker and the insert-only API clients share Schema. A client built with
// river.NewClient elsewhere would silently fall back to the legacy default
// schema, where another service's worker holds leadership.
func TestRiverClientsAreCreatedOnlyThroughServiceSchema(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	queuetest.AssertRiverConstructorsConfined(t, root, filepath.Join(root, "internal", "riverjobs", "river_schema.go"))
}

func TestNewClientRejectsAnotherSchema(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := NewClient(pool, &river.Config{Schema: "public"}); err == nil {
		t.Fatal("client with a foreign schema accepted")
	}
	config := &river.Config{}
	if _, err := NewClient(pool, config); err != nil || config.Schema != Schema {
		t.Fatalf("insert-only client: schema=%q err=%v", config.Schema, err)
	}
}

func TestMigrateSpecOwnsServiceSchema(t *testing.T) {
	spec := riverSpec(nil)
	if spec.Schema != Schema || spec.LockKey != migrateLockKey || len(spec.Kinds) != len(OwnedJobKinds()) || spec.RunningStaleAfter <= time.Hour {
		t.Fatalf("river spec = %+v", spec)
	}
}

func TestMigrateCutoverConformance(t *testing.T) {
	queuetest.RunCutoverConformance(t, queuetest.Subject{
		Database:             riverTestDatabase,
		Spec:                 riverSpec,
		Migrate:              Migrate,
		MigrateRiverIn:       migrateRiverIn,
		LatestRiverMigration: latestRiverMigration(t),
	})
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

// riverTestDatabase creates an isolated throwaway database next to the one
// named by riverTestDatabaseEnv and drops it after the test. The configured
// database itself is never modified.
func riverTestDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return queuetest.Database(t, riverTestDatabaseEnv)
}

// migrateRiverIn applies River's migrations to schema; "" is the legacy
// default (search_path) schema that pre-upgrade binaries used.
func migrateRiverIn(t *testing.T, db *pgxpool.Pool, schema string) {
	t.Helper()
	ctx := context.Background()
	if schema != "" {
		if _, err := db.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal(err)
		}
	}
	migrator, err := rivermigrate.New(riverpgxv5.New(db), &rivermigrate.Config{Schema: schema})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatal(err)
	}
}

func riverTable(schema, table string) string { return queuetest.Table(schema, table) }

func waitForRiver(t *testing.T, what string, condition func() (bool, error)) {
	t.Helper()
	queuetest.WaitFor(t, what, condition)
}

func countJobs(t *testing.T, db *pgxpool.Pool, schema, where string, args ...any) int {
	t.Helper()
	return queuetest.CountJobs(t, db, schema, where, args...)
}

func countRelations(t *testing.T, db *pgxpool.Pool, schema, name string) int {
	t.Helper()
	return queuetest.CountRelations(t, db, schema, name)
}

type foreignPeriodicArgs struct{}

func (foreignPeriodicArgs) Kind() string { return "foreign_service_periodic" }

type foreignPeriodicWorker struct {
	river.WorkerDefaults[foreignPeriodicArgs]
}

func (foreignPeriodicWorker) Work(context.Context, *river.Job[foreignPeriodicArgs]) error { return nil }

// startForeignLeader starts a River client standing in for another service's
// worker in schema ("" = legacy default schema) and waits until it leads it.
func startForeignLeader(t *testing.T, db *pgxpool.Pool, schema string) {
	t.Helper()
	ctx := context.Background()
	migrateRiverIn(t, db, schema)
	workers := river.NewWorkers()
	river.AddWorker(workers, foreignPeriodicWorker{})
	id := "foreign-service-" + schema
	client, err := river.NewClient(riverpgxv5.New(db), &river.Config{
		ID: id, Schema: schema, Workers: workers,
		Queues: map[string]river.QueueConfig{"foreign_service": {MaxWorkers: 1}},
		PeriodicJobs: []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Hour), func() (river.JobArgs, *river.InsertOpts) {
			return foreignPeriodicArgs{}, &river.InsertOpts{Queue: "foreign_service"}
		}, &river.PeriodicJobOpts{RunOnStart: true})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Stop(stop)
	})
	waitForRiver(t, "foreign leader in "+schema, func() (bool, error) {
		leader, err := queuetest.Leader(ctx, db, schema)
		return leader == id, err
	})
}

// startServiceClient starts a client built by NewClient with the given ID and
// waits until it leads Schema even though foreign clients lead other schemas.
func startServiceClient(t *testing.T, db *pgxpool.Pool, config *river.Config) *river.Client[pgx.Tx] {
	t.Helper()
	ctx := context.Background()
	client, err := NewClient(db, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Stop(stop)
	})
	waitForRiver(t, "service client leadership of "+Schema, func() (bool, error) {
		leader, err := queuetest.Leader(ctx, db, Schema)
		return leader == config.ID, err
	})
	return client
}
