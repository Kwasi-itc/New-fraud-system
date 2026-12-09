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

// Schema is the PostgreSQL schema that holds ingestion-service's River tables
// (river_job, river_leader, river_queue, ...) inside the shared application
// database. River elects one leader per schema, and only the leader runs the
// periodic-job enqueuer, rescuer, scheduler and cleaners — and it enqueues
// only the periodic jobs configured on its own client. A dedicated schema
// therefore keeps ingestion's rollup/profile/training-exclusion periodic jobs
// and stuck-job rescue independent of every other service's River workers.
//
// Contract: only ingestion-service inserts into or works jobs in this schema.
// Other services must not enqueue ingestion job kinds directly.
const Schema = "ingestion_queue"

// NewClient creates a River client bound to Schema. Every ingestion River
// client — the worker and the API's insert-only client — must be created here
// so InsertTx writes exactly the rows the worker fetches, and so every client
// that can become the schema's leader rescues stuck jobs only after
// RescueStuckJobsAfter, which exceeds every worker Timeout. A nil config creates
// an insert-only client. As with River itself, db may be nil only for an
// insert-only client that is used exclusively through InsertTx.
func NewClient(db *pgxpool.Pool, config *river.Config) (*river.Client[pgx.Tx], error) {
	if config == nil {
		config = &river.Config{}
	}
	if config.Schema != "" && config.Schema != Schema {
		return nil, fmt.Errorf("ingestion River clients must use schema %q, not %q", Schema, config.Schema)
	}
	config.Schema = Schema
	// Every client sets the same rescue threshold: only the schema's leader
	// rescues, and any client may become leader.
	if config.RescueStuckJobsAfter == 0 {
		config.RescueStuckJobsAfter = RescueStuckJobsAfter
	}
	if config.RescueStuckJobsAfter < longestWorkerTimeout()+rescueMargin {
		return nil, fmt.Errorf("RescueStuckJobsAfter %s must be at least the longest worker timeout %s plus %s",
			config.RescueStuckJobsAfter, longestWorkerTimeout(), rescueMargin)
	}
	return river.NewClient(riverpgxv5.New(db), config)
}

// OwnedJobKinds lists every River job kind ingestion-service inserts and works.
// The legacy cut-over moves exactly these kinds; add new kinds here.
func OwnedJobKinds() []string {
	return []string{
		UploadLogArgs{}.Kind(), DeferredIngestArgs{}.Kind(),
		RollupApplyArgs{}.Kind(), RollupApplyPassArgs{}.Kind(), RollupBackfillPassArgs{}.Kind(),
		RollupReconcileArgs{}.Kind(), RollupRetentionArgs{}.Kind(), ProfileRefreshArgs{}.Kind(),
		TrainingExclusionConsumeArgs{}.Kind(), ProfileUrgentRefreshArgs{}.Kind(), SeenValueMarkerBackfillArgs{}.Kind(),
	}
}

// legacyLongestWorkerTimeout is the longest worker Timeout of binaries that
// predate the ingestion_queue schema (RollupBackfillPassWorker, 2h).
const legacyLongestWorkerTimeout = 2 * time.Hour

// migrateLockKey serializes concurrent ingestion migrate runs.
const migrateLockKey = "ingestion_queue.river_migrate"

// Migrate creates Schema, applies River's migrations to it and moves
// not-yet-finalised ingestion jobs out of the legacy default-schema River
// tables. It is idempotent: re-run it after every legacy ingestion process has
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
		Schema:  Schema,
		LockKey: migrateLockKey,
		Kinds:   OwnedJobKinds(),
		// Legacy running jobs older than this cannot still be legitimately
		// executing: the legacy binaries' longest worker timeout was 2h.
		RunningStaleAfter: legacyLongestWorkerTimeout + time.Hour,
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
