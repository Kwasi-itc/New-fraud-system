// admin is an explicit operator tool. It never imports email-based identity links.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/auth-service/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "auth admin: operation failed:", err)
		os.Exit(1)
	}
}
func run() error {
	action := flag.String("action", "", "migrate, deployment-info, provision or rebind-issuer")
	fromIssuer := flag.String("from-issuer", "", "previous verified issuer for rebind-issuer")
	userID := flag.String("user", "", "existing platform user UUID for rebind-issuer")
	tenant := flag.String("tenant", "", "existing active tenant UUID")
	issuer := flag.String("issuer", "", "exact trusted OIDC issuer")
	subject := flag.String("subject", "", "verified provider subject")
	name := flag.String("name", "", "display name")
	roles := flag.String("roles", "case_investigator", "comma-separated platform roles")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("invalid database config")
	}
	cfg.MaxConns = 1
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("database unavailable")
	}
	defer db.Close()
	s := platform.Store{DB: db}
	switch *action {
	case "deployment-info":
		version, err := schemaVersion(ctx, db)
		if err != nil {
			return fmt.Errorf("could not read the identity schema version")
		}
		var maxConnections, reservedConnections int
		err = db.QueryRow(ctx, `SELECT current_setting('max_connections')::int,
			current_setting('superuser_reserved_connections')::int +
			COALESCE(current_setting('reserved_connections', true)::int, 0)`).Scan(&maxConnections, &reservedConnections)
		if err != nil {
			return fmt.Errorf("could not read the database connection limits")
		}
		fmt.Println(version, maxConnections, reservedConnections)
	case "migrate":
		if err = s.Migrate(ctx); err != nil {
			return fmt.Errorf("migration failed; verify prerequisites and schema compatibility")
		}
		fmt.Println("Identity schema ready")
	case "provision":
		id, err := uuid.Parse(*tenant)
		if err != nil {
			return fmt.Errorf("invalid tenant")
		}
		user, err := s.Provision(ctx, id, *issuer, *subject, *name, strings.Split(*roles, ","))
		if err != nil {
			return fmt.Errorf("provision failed; verify tenant, identity, roles and existing mapping")
		}
		fmt.Println("Platform user:", user)
	case "rebind-issuer":
		user, err := uuid.Parse(*userID)
		if err != nil || user == uuid.Nil || *issuer == "" || *issuer != os.Getenv("OIDC_ISSUER_URL") {
			return fmt.Errorf("require an existing platform user and the exact configured OIDC issuer")
		}
		if err = s.RebindIssuer(ctx, user, *subject, *fromIssuer, *issuer); err != nil {
			return fmt.Errorf("issuer repair failed; verify original binding, provider subject and destination ownership")
		}
		fmt.Println("Provider issuer updated; user and memberships preserved. Sign in again.")
	default:
		return fmt.Errorf("choose migrate, deployment-info, provision or rebind-issuer")
	}
	return nil
}

func schemaVersion(ctx context.Context, db *pgxpool.Pool) (int, error) {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('identity.schema_migrations') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return 0, err
	}
	var version int
	err := db.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM identity.schema_migrations`).Scan(&version)
	return version, err
}
