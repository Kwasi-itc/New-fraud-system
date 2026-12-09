// Package integrationdb coordinates integration tests that share the database
// named by DATA_MODEL_TEST_DATABASE_URL. Those tests drop and re-migrate the
// core, identity and tenant schemas, so tests from different packages (which
// `go test ./...` runs in parallel processes) must not overlap.
package integrationdb

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const lockName = "data-model-service:integration-test-database"

// LockExclusive blocks until the calling test holds an exclusive session-level
// advisory lock on the shared integration database, and keeps it until the
// test and all of its cleanups finish. Call it once per test, before any
// destructive reset.
func LockExclusive(t testing.TB, ctx context.Context, databaseURL string) {
	t.Helper()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect integration database lock: %v", err)
	}
	// Registered before callers' cleanups, so it runs after them (LIFO).
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Closing the session releases the advisory lock.
		_ = conn.Close(closeCtx)
	})
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if _, err := conn.Exec(waitCtx, `SELECT pg_advisory_lock(hashtext($1))`, lockName); err != nil {
		t.Fatalf("acquire integration database lock: %v", err)
	}
}
