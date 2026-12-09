package riverjobs

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	queue "github.com/Kwasi-itc/New-fraud-system/backend/platform-queue"
)

// Schema is the PostgreSQL schema that holds screening-service's River tables
// (river_job, river_leader, river_queue, ...) inside the shared application
// database. River elects one leader per schema, and only the leader runs the
// periodic-job enqueuer, rescuer, scheduler and cleaners — and it enqueues
// only the periodic jobs configured on its own client. A dedicated schema
// keeps the rescue and maintenance of screening dispatch, monitored-object and
// dataset jobs under a screening leader that knows those kinds (a foreign
// leader's rescuer discards kinds it has no worker for), and keeps screening
// from holding leadership that other services' periodic jobs depend on.
//
// Contract: only screening-service inserts into or works jobs in this schema.
// Other services must not enqueue its job kinds directly.
const Schema = "screening_queue"

// NewClient creates a River client bound to Schema. Every screening-service River
// client — the worker and the insert-only clients — must be created here so
// InsertTx writes exactly the rows the worker fetches. A nil config creates
// an insert-only client. As with River itself, db may be nil only for an
// insert-only client that is used exclusively through InsertTx.
func NewClient(db *pgxpool.Pool, config *river.Config) (*river.Client[pgx.Tx], error) {
	if config == nil {
		config = &river.Config{}
	}
	if config.Schema != "" && config.Schema != Schema {
		return nil, fmt.Errorf("screening-service River clients must use schema %q, not %q", Schema, config.Schema)
	}
	config.Schema = Schema
	return river.NewClient(riverpgxv5.New(db), config)
}

// OwnedJobKinds lists every River job kind screening-service inserts and works.
// The legacy cut-over moves exactly these kinds; add new kinds here.
func OwnedJobKinds() []string {
	return []string{
		ScreeningArgs{}.Kind(), MonitoredObjectArgs{}.Kind(), DatasetJobArgs{}.Kind(),
	}
}

// longestWorkerTimeout is the largest Timeout of any screening worker
// (ScreeningWorker, MonitoredObjectWorker, DatasetJobWorker). Legacy running jobs older than this plus an hour — River's
// own rescue margin — cannot still be legitimately executing.
const longestWorkerTimeout = 5 * time.Minute

// migrateLockKey serializes concurrent screening-service migrate runs.
const migrateLockKey = "screening_queue.river_migrate"

// Migrate creates Schema, applies River's migrations to it and moves
// not-yet-finalised screening-service jobs out of the legacy default-schema River
// tables. It is idempotent: re-run it after every legacy screening-service process has
// stopped to sweep jobs that were still running or were inserted by legacy API
// replicas during a rolling deploy. It never drops or migrates the legacy
// tables, which other consumers may still use.
func Migrate(ctx context.Context, db *pgxpool.Pool) (RiverMigrateResult, error) {
	return queue.MigrateSchema(ctx, db, riverSpec(db))
}

// RiverMigrateResult reports what Migrate changed.
type RiverMigrateResult = queue.MigrateResult

// riverSpec is this service's River schema specification for the shared
// platform-queue cut-over. River's migrations run with this service's own
// River version.
func riverSpec(db *pgxpool.Pool) queue.Spec {
	return queue.Spec{
		Schema:            Schema,
		LockKey:           migrateLockKey,
		Kinds:             OwnedJobKinds(),
		RunningStaleAfter: longestWorkerTimeout + time.Hour,
		Migrate: func(ctx context.Context) error {
			migrator, err := rivermigrate.New(riverpgxv5.New(db), &rivermigrate.Config{Schema: Schema})
			if err != nil {
				return err
			}
			_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
			return err
		},
	}
}
