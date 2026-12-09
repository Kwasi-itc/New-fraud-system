// Package queuetest is a test-only helper package for services that own a
// River schema through platform-queue. Like platform-auth's authtest, it must
// only be imported from _test.go files.
//
// It does not import River: services pin different River versions, so the
// River-specific steps (applying River's migrations to a schema, starting
// clients) are supplied by each service's tests.
package queuetest

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Database creates an isolated throwaway database next to the one named by
// the environment variable env and drops it after the test. The configured
// database itself is never modified. The test is skipped when env is unset.
func Database(t testing.TB, env string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skip(env + " is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "river_schema_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		admin.Close(ctx)
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	cfg.MaxConns = 12
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
		admin.Close(cleanup)
	})
	return db
}

// Table returns the quoted name of a River table in schema; "" is the legacy
// default (search_path) schema that pre-upgrade binaries used.
func Table(schema, table string) string {
	if schema == "" {
		return pgx.Identifier{table}.Sanitize()
	}
	return pgx.Identifier{schema, table}.Sanitize()
}

// WaitFor polls condition until it holds, failing the test after 45 seconds.
func WaitFor(t testing.TB, what string, condition func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		ok, err := condition()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Leader returns the River leader of schema, or "" when none is elected.
func Leader(ctx context.Context, db *pgxpool.Pool, schema string) (string, error) {
	var leader string
	err := db.QueryRow(ctx, "SELECT leader_id FROM "+Table(schema, "river_leader")).Scan(&leader)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return leader, err
}

// CountJobs counts river_job rows in schema matching where.
func CountJobs(t testing.TB, db *pgxpool.Pool, schema, where string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM "+Table(schema, "river_job")+" WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// CountRelations counts relations named name in schema.
func CountRelations(t testing.TB, db *pgxpool.Pool, schema, name string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// AssertRiverConstructorsConfined fails when any non-test Go file under the
// module rooted at moduleRoot calls river.NewClient or rivermigrate.New
// outside allowedFile. Every River client of a service must be created by the
// service's riverjobs.NewClient so the worker and the insert-only API clients
// share the service schema: a client built elsewhere would silently fall back
// to the legacy default schema, where another service's worker holds
// leadership.
func AssertRiverConstructorsConfined(t testing.TB, moduleRoot, allowedFile string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(moduleRoot, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", moduleRoot, err)
	}
	offenders, err := riverConstructorCalls(moduleRoot, allowedFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Fatalf("River clients/migrators must be created through riverjobs.NewClient/Migrate; found direct use in %v", offenders)
	}
}

func riverConstructorCalls(root, allowed string) ([]string, error) {
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || path == allowed {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && ((pkg.Name == "river" && sel.Sel.Name == "NewClient") || (pkg.Name == "rivermigrate" && sel.Sel.Name == "New")) {
				offenders = append(offenders, path)
			}
			return true
		})
		return nil
	})
	return offenders, err
}
