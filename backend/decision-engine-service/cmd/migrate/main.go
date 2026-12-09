package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"github.com/golang-migrate/migrate/v4"
	migratepostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/lib/pq"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/app"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/riverjobs"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatalf("usage: go run ./cmd/migrate [up|down]")
	}

	cfg, err := app.LoadConfig()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	migrationsPath := "file://" + filepath.ToSlash(filepath.Join("internal", "migrations", "metadata"))
	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("open database connection: %v", err)
	}
	defer db.Close()

	driver, err := migratepostgres.WithInstance(db, &migratepostgres.Config{
		MigrationsTable: "schema_migrations_decision_engine",
	})
	if err != nil {
		log.Fatalf("create postgres migration driver: %v", err)
	}

	m, err := migrate.NewWithDatabaseInstance(migrationsPath, "postgres", driver)
	if err != nil {
		log.Fatalf("create migrate client: %v", err)
	}
	defer func() {
		_, _ = m.Close()
	}()

	switch os.Args[1] {
	case "up":
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			log.Fatalf("migrate up: %v", err)
		}
		if err := runRiverMigrations(context.Background(), cfg.DatabaseURL); err != nil {
			log.Fatalf("river migrate up: %v", err)
		}
	case "down":
		// River tables in riverjobs.Schema are left in place: rolling back the
		// service's SQL migrations must not destroy queued work, and the legacy
		// default-schema River tables are shared with other services' old
		// binaries, so they are never migrated down here.
		if err := m.Steps(-1); err != nil && err != migrate.ErrNoChange {
			log.Fatalf("migrate down: %v", err)
		}
	case "force":
		if len(os.Args) < 3 {
			log.Fatalf("usage: go run ./cmd/migrate force <version>")
		}
		version, err := strconv.Atoi(os.Args[2])
		if err != nil {
			log.Fatalf("parse force version: %v", err)
		}
		if err := m.Force(version); err != nil {
			log.Fatalf("migrate force: %v", err)
		}
	default:
		log.Fatalf("unsupported migrate command %q", os.Args[1])
	}

	fmt.Println("migration command completed")
}

// runRiverMigrations applies River's migrations to the decision-engine-owned River
// schema and moves pending decision-engine jobs out of the legacy default schema.
func runRiverMigrations(ctx context.Context, databaseURL string) error {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("open river migration database: %w", err)
	}
	defer pool.Close()

	result, err := riverjobs.Migrate(ctx, pool)
	if err != nil {
		return err
	}
	log.Printf("river schema %s migrated; legacy schema %q: moved=%d dropped_duplicates=%d remaining_running=%d remaining_queued=%d",
		riverjobs.Schema, result.LegacySchema, result.Moved, result.DroppedDuplicates, result.RemainingRunning, result.RemainingQueued)
	if result.RemainingRunning > 0 || result.RemainingQueued > 0 {
		log.Printf("legacy decision-engine River jobs remain in %q; re-run `migrate up` after every pre-upgrade decision-engine API and worker process has stopped (running jobs move once finished, or once attempted more than %s ago)", result.LegacySchema, result.RunningStaleAfter)
	}
	return nil
}
