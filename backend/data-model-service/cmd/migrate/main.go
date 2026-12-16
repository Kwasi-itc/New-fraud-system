package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/app"
	"github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/riverjobs"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: go run ./cmd/migrate [up|down|version|connection-limits] [steps]")
	}

	cfg, err := app.LoadConfig()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	if os.Args[1] == "connection-limits" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Fatal("invalid database configuration")
		}
		defer pool.Close()
		var max, reserved int
		err = pool.QueryRow(ctx, `SELECT current_setting('max_connections')::int,
			current_setting('superuser_reserved_connections')::int +
			coalesce(current_setting('reserved_connections', true)::int, 0)`).Scan(&max, &reserved)
		if err != nil {
			log.Fatal("cannot read connection limits")
		}
		fmt.Println(max, reserved)
		return
	}

	wd, err := os.Getwd()
	if err != nil {
		log.Fatalf("get working directory: %v", err)
	}
	migrationsPath := "file://" + filepath.ToSlash(filepath.Join(wd, "internal", "migrations", "metadata"))

	m, err := migrate.New(migrationsPath, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("create migrate client: %v", err)
	}

	cmd := os.Args[1]
	switch cmd {
	case "up":
		err = m.Up()
		if err != nil && !errors.Is(err, migrate.ErrNoChange) {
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
		steps := 1
		if len(os.Args) > 2 {
			steps, err = strconv.Atoi(os.Args[2])
			if err != nil {
				log.Fatalf("parse down steps: %v", err)
			}
		}
		err = m.Steps(-steps)
		if err != nil && !errors.Is(err, migrate.ErrNoChange) {
			log.Fatalf("migrate down: %v", err)
		}
	case "version":
		version, dirty, err := m.Version()
		if err != nil {
			if errors.Is(err, migrate.ErrNilVersion) {
				fmt.Println("version: none")
				return
			}
			log.Fatalf("migrate version: %v", err)
		}
		fmt.Printf("version: %d dirty: %t\n", version, dirty)
	default:
		log.Fatalf("unknown command: %s", cmd)
	}
}

// runRiverMigrations applies River's migrations to the data-model-owned River
// schema and moves pending data-model jobs out of the legacy default schema.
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
		log.Printf("legacy data-model River jobs remain in %q; re-run `migrate up` after every pre-upgrade data-model API and worker process has stopped (running jobs move once finished, or once attempted more than %s ago)", result.LegacySchema, result.RunningStaleAfter)
	}
	return nil
}
