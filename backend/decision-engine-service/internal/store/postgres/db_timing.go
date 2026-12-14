package postgres

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const dbTimingInterval = 5 * time.Second

var dbTimingBoundsUS = [...]int64{50, 100, 250, 500, 1000, 2000, 5000, 10000, 20000, 50000, 100000, 250000, 500000, 1000000}

type dbTimingStats struct {
	Count   int                            `json:"count"`
	Errors  int                            `json:"errors"`
	TotalUS int64                          `json:"total_us"`
	MaxUS   int64                          `json:"max_us"`
	Buckets [len(dbTimingBoundsUS) + 1]int `json:"buckets"`
}

type dbTimingTracer struct {
	logger *slog.Logger
	now    func() time.Time
	mu     sync.Mutex
	start  time.Time
	stats  map[string]dbTimingStats
	pool   *pgxpool.Pool
	last   dbPoolTimingCounters
}

type dbPoolTimingCounters struct {
	EmptyCount int64 `json:"empty_acquires"`
	EmptyUS    int64 `json:"empty_wait_us"`
	Canceled   int64 `json:"canceled_acquires"`
	NewConns   int64 `json:"new_connections"`
}

func poolTimingCounters(pool *pgxpool.Pool) dbPoolTimingCounters {
	s := pool.Stat()
	return dbPoolTimingCounters{s.EmptyAcquireCount(), s.EmptyAcquireWaitTime().Microseconds(), s.CanceledAcquireCount(), s.NewConnsCount()}
}

type dbTimingKey uint8

const (
	acquireTimingKey dbTimingKey = iota
	queryTimingKey
	batchTimingKey
)

type dbTimingSpan struct {
	start time.Time
	kind  string
}

var _ pgx.QueryTracer = (*dbTimingTracer)(nil)
var _ pgx.BatchTracer = (*dbTimingTracer)(nil)
var _ pgxpool.AcquireTracer = (*dbTimingTracer)(nil)

func newDBTimingTracer(logger *slog.Logger, now func() time.Time) *dbTimingTracer {
	return &dbTimingTracer{logger: logger, now: now, start: now(), stats: make(map[string]dbTimingStats)}
}

// Rotate on completions, not a background task. A busy pool emits at most one
// event every interval; an idle pool emits nothing until work resumes.
func (t *dbTimingTracer) finish(ctx context.Context, key dbTimingKey, err error, pool *pgxpool.Pool) {
	span, ok := ctx.Value(key).(dbTimingSpan)
	if !ok {
		return
	}
	t.mu.Lock()
	now := t.now()
	var previous map[string]dbTimingStats
	var delta dbPoolTimingCounters
	start := t.start
	if t.pool == nil && pool != nil {
		t.pool = pool
		t.last = poolTimingCounters(pool)
	}
	if now.Sub(start) >= dbTimingInterval {
		previous = t.stats
		t.stats = make(map[string]dbTimingStats)
		t.start = now
		if t.pool != nil {
			current := poolTimingCounters(t.pool)
			delta = dbPoolTimingCounters{current.EmptyCount - t.last.EmptyCount, current.EmptyUS - t.last.EmptyUS,
				current.Canceled - t.last.Canceled, current.NewConns - t.last.NewConns}
			t.last = current
		}
	}
	us := now.Sub(span.start).Microseconds()
	stats := t.stats[span.kind]
	stats.Count++
	if err != nil {
		stats.Errors++
	}
	stats.TotalUS += us
	stats.MaxUS = max(stats.MaxUS, us)
	bucket := sort.Search(len(dbTimingBoundsUS), func(i int) bool { return us <= dbTimingBoundsUS[i] })
	stats.Buckets[bucket]++
	t.stats[span.kind] = stats
	t.mu.Unlock()
	if len(previous) > 0 {
		t.logger.Info("decision_db_timing", "window_start", start.UTC(), "window_end", now.UTC(),
			"bucket_upper_us", dbTimingBoundsUS, "operations", previous, "pool_counter_deltas", delta)
	}
}

func (t *dbTimingTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, acquireTimingKey, dbTimingSpan{t.now(), "pool_acquire"})
}

func (t *dbTimingTracer) TraceAcquireEnd(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	t.finish(ctx, acquireTimingKey, data.Err, pool)
}

func (t *dbTimingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryTimingKey, dbTimingSpan{t.now(), dbTimingKind(data.SQL)})
}

func (t *dbTimingTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	t.finish(ctx, queryTimingKey, data.Err, nil)
}

func (t *dbTimingTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return context.WithValue(ctx, batchTimingKey, dbTimingSpan{t.now(), "sql_batch"})
}

func (t *dbTimingTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (t *dbTimingTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	t.finish(ctx, batchTimingKey, data.Err, nil)
}

// Do not put SQL, parameters, database errors or schema names in the log.
func dbTimingKind(sql string) string {
	s := strings.ToLower(strings.TrimSpace(sql))
	switch {
	case strings.HasPrefix(s, "begin"):
		return "tx_begin"
	case s == "commit":
		return "tx_commit"
	case s == "rollback":
		return "tx_rollback"
	case strings.HasPrefix(s, "set local statement_timeout"):
		return "tx_set_timeout"
	case strings.Contains(s, "core_ingestion.rollup_buckets"):
		return "rollup_aggregate"
	case strings.Contains(s, "core_ingestion.rollup_definitions"):
		return "rollup_definition"
	case strings.Contains(s, "core_ingestion.profile_definitions_v1"), strings.Contains(s, "core_ingestion.entity_profiles_v1"):
		return "profile_read"
	case strings.Contains(s, "core_ingestion.seen_value_"):
		return "seen_value_read"
	case strings.HasPrefix(s, "select") && strings.Contains(s, `."wallet_transactions"`):
		switch {
		case strings.Contains(s, "count(distinct "):
			return "wallet_count_distinct"
		case strings.Contains(s, "count(") && strings.Contains(s, `"merchant_id"`):
			return "wallet_count_merchant"
		case strings.Contains(s, "count(") && strings.Contains(s, `"key_id"`):
			return "wallet_count_key"
		case strings.Contains(s, "sum("):
			return "wallet_sum"
		}
		return "wallet_other_read"
	case strings.HasPrefix(s, "select"):
		return "other_read"
	case strings.HasPrefix(s, "insert"), strings.HasPrefix(s, "update"), strings.HasPrefix(s, "delete"):
		return "write"
	default:
		return "other_sql"
	}
}
