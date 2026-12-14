package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDBTimingRealPoolSeparatesConsecutiveLeases(t *testing.T) {
	socket := os.Getenv("DECISION_DB_TIMING_TEST_SOCKET")
	if socket == "" {
		t.Skip("set DECISION_DB_TIMING_TEST_SOCKET to a disposable PostgreSQL socket directory")
	}
	if !filepath.IsAbs(socket) {
		t.Fatal("test socket must be an absolute path")
	}
	var log bytes.Buffer
	start := time.Now()
	now := start
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	cfg, err := poolConfig("postgres:///postgres?sslmode=disable", PoolConfig{MaxConns: 1, TimingLogger: logger})
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Host = socket
	cfg.ConnConfig.Port = 55483
	cfg.ConnConfig.User = "timing_fixture"
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.Tracer = newDBTimingTracer(logger, func() time.Time { return now })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.BeginTx(ports.WithDecisionPersistence(ctx), pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	now = start.Add(time.Millisecond)
	if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	now = start.Add(5 * time.Millisecond)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	now = start.Add(6 * time.Second)
	if _, err := pool.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	var row struct {
		Paths map[string]dbTimingPathStats `json:"connection_paths"`
	}
	if err := json.Unmarshal(log.Bytes(), &row); err != nil {
		t.Fatalf("parse timing: %v; log=%s", err, log.String())
	}
	persist, other := row.Paths["decision_persistence"], row.Paths["other"]
	if persist.Hold.TotalUS != 5000 || persist.Hold.Count != 1 || persist.SQLCalls != 3 || other.Hold.Count != 1 || other.SQLCalls != 1 {
		t.Fatalf("unexpected paths: persistence=%+v other=%+v", persist, other)
	}
}
