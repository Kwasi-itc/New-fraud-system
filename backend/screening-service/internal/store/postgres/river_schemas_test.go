package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/riverjobs"
)

// decisionRiverSchema is decision-engine-service's River schema (its
// internal/riverjobs.Schema). Journey tests run decision-engine API and worker
// binaries against the disposable database, so they apply that service's River
// migrations to its schema the way `decision-engine-migrate up` does. Both
// River versions in use (0.26 here, 0.31 in decision-engine) share River
// migration version 6, so the tables are identical.
const decisionRiverSchema = "decision_queue"

// Unqualified River tables in journey SQL must name the owning service's
// schema: screening kinds live in riverjobs.Schema, decision kinds
// (screening_execution) in decisionRiverSchema.
const (
	screeningRiverJobs = riverjobs.Schema + ".river_job"
	decisionRiverJobs  = decisionRiverSchema + ".river_job"
	// allRiverJobs spans both services' queues for whole-journey accounting.
	// Each schema defines its own river_job_state enum, so state is compared
	// as text.
	allRiverJobs = `(SELECT state::text AS state, attempt FROM ` + screeningRiverJobs + ` UNION ALL SELECT state::text AS state, attempt FROM ` + decisionRiverJobs + `) AS river_jobs`
)

func migrateJourneyRiverSchemas(t testing.TB, ctx context.Context, db *pgxpool.Pool) {
	t.Helper()
	if _, err := riverjobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+decisionRiverSchema); err != nil {
		t.Fatal(err)
	}
	migrator, err := rivermigrate.New(riverpgxv5.New(db), &rivermigrate.Config{Schema: decisionRiverSchema})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatal(err)
	}
}
