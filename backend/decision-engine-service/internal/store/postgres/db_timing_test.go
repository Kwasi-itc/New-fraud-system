package postgres

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDBTimingSeparatesAcquireAndSQLWithoutLoggingQueries(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	start := time.Unix(100, 0)
	now := start
	tracer := newDBTimingTracer(logger, func() time.Time { return now })
	ctx := tracer.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	now = start.Add(18 * time.Millisecond)
	tracer.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{})
	ctx = tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{
		SQL:  `SELECT COUNT(DISTINCT "key_id") FROM "tenant_private"."wallet_transactions" WHERE "source_ip" = $1`,
		Args: []any{"private-arg"},
	})
	now = now.Add(9 * time.Millisecond)
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	ctx = tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "commit"})
	now = now.Add(time.Millisecond)
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	if log.Len() != 0 {
		t.Fatal("trace emitted a per-operation log")
	}
	now = start.Add(6 * time.Second)
	ctx = tracer.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	tracer.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{})
	for _, expected := range []string{`"msg":"decision_db_timing"`, `"pool_acquire"`, `"wallet_count_distinct"`, `"tx_commit"`, `"total_us":18000`, `"total_us":9000`, `"total_us":1000`, `"buckets"`} {
		if !strings.Contains(log.String(), expected) {
			t.Fatalf("missing %s: %s", expected, log.String())
		}
	}
	for _, secret := range []string{"tenant_private", "private-arg", "SELECT COUNT"} {
		if strings.Contains(log.String(), secret) {
			t.Fatalf("trace leaked SQL or arguments: %s", log.String())
		}
	}
}
