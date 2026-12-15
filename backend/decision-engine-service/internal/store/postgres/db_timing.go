package postgres

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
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
	leases map[*pgx.Conn]dbTimingLease
	paths  map[string]dbTimingPathStats
}

type dbTimingLease struct {
	start     time.Time
	path      string
	acquireUS int64
	sqlUS     int64
	txSQLUS   int64
	sqlCalls  int
}

type dbTimingPathStats struct {
	Acquire  dbTimingStats `json:"acquire"`
	Hold     dbTimingStats `json:"hold"`
	SQLUS    int64         `json:"sql_us"`
	TxSQLUS  int64         `json:"tx_control_sql_us"`
	SQLCalls int           `json:"sql_calls"`
}

func (s *dbTimingStats) add(us int64, failed bool) {
	s.Count++
	if failed {
		s.Errors++
	}
	s.TotalUS += us
	s.MaxUS = max(s.MaxUS, us)
	bucket := sort.Search(len(dbTimingBoundsUS), func(i int) bool { return us <= dbTimingBoundsUS[i] })
	s.Buckets[bucket]++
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
	releaseTimingKey
)

type dbTimingSpan struct {
	start time.Time
	kind  string
}

var _ pgx.QueryTracer = (*dbTimingTracer)(nil)
var _ pgx.BatchTracer = (*dbTimingTracer)(nil)
var _ pgxpool.AcquireTracer = (*dbTimingTracer)(nil)
var _ pgxpool.ReleaseTracer = (*dbTimingTracer)(nil)

func newDBTimingTracer(logger *slog.Logger, now func() time.Time) *dbTimingTracer {
	return &dbTimingTracer{logger: logger, now: now, start: now(), stats: make(map[string]dbTimingStats),
		leases: make(map[*pgx.Conn]dbTimingLease), paths: make(map[string]dbTimingPathStats)}
}

// Rotate on completions, not a background task. A busy pool emits at most one
// event every interval; an idle pool emits nothing until work resumes.
func (t *dbTimingTracer) finish(ctx context.Context, key dbTimingKey, err error, pool *pgxpool.Pool, conn *pgx.Conn) {
	var span dbTimingSpan
	if key != releaseTimingKey {
		var ok bool
		span, ok = ctx.Value(key).(dbTimingSpan)
		if !ok {
			return
		}
	}
	ended := t.now()
	t.mu.Lock()
	now := t.now()
	var previous map[string]dbTimingStats
	var previousPaths map[string]dbTimingPathStats
	var delta dbPoolTimingCounters
	start := t.start
	if t.pool == nil && pool != nil {
		t.pool = pool
		t.last = poolTimingCounters(pool)
	}
	if now.Sub(start) >= dbTimingInterval {
		previous = t.stats
		previousPaths = t.paths
		t.stats = make(map[string]dbTimingStats)
		t.paths = make(map[string]dbTimingPathStats)
		t.start = now
		if t.pool != nil {
			current := poolTimingCounters(t.pool)
			delta = dbPoolTimingCounters{current.EmptyCount - t.last.EmptyCount, current.EmptyUS - t.last.EmptyUS,
				current.Canceled - t.last.Canceled, current.NewConns - t.last.NewConns}
			t.last = current
		}
	}
	if key != releaseTimingKey {
		us := ended.Sub(span.start).Microseconds()
		stats := t.stats[span.kind]
		stats.add(us, err != nil)
		t.stats[span.kind] = stats
		if key == acquireTimingKey && conn != nil && err == nil {
			lease := dbTimingLease{start: ended, acquireUS: us}
			if ports.IsDecisionPersistence(ctx) {
				lease.path = "decision_persistence"
			}
			t.leases[conn] = lease
		} else if lease, ok := t.leases[conn]; ok && key != acquireTimingKey {
			lease.sqlCalls++
			lease.sqlUS += us
			if strings.HasPrefix(span.kind, "tx_") {
				lease.txSQLUS += us
			}
			if lease.path == "" {
				lease.path = dbTimingConnectionPath(span.kind)
			}
			t.leases[conn] = lease
		}
	} else if lease, ok := t.leases[conn]; ok {
		delete(t.leases, conn)
		path := lease.path
		if path == "" {
			path = "unclassified"
		}
		stats := t.paths[path]
		stats.Acquire.add(lease.acquireUS, false)
		stats.Hold.add(ended.Sub(lease.start).Microseconds(), false)
		stats.SQLUS += lease.sqlUS
		stats.TxSQLUS += lease.txSQLUS
		stats.SQLCalls += lease.sqlCalls
		t.paths[path] = stats
	}
	t.mu.Unlock()
	if len(previous) > 0 || len(previousPaths) > 0 {
		t.logger.Info("decision_db_timing", "window_start", start.UTC(), "window_end", now.UTC(),
			"bucket_upper_us", dbTimingBoundsUS, "operations", previous, "pool_counter_deltas", delta,
			"connection_paths", previousPaths)
	}
}

func (t *dbTimingTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, acquireTimingKey, dbTimingSpan{t.now(), "pool_acquire"})
}

func (t *dbTimingTracer) TraceAcquireEnd(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	t.finish(ctx, acquireTimingKey, data.Err, pool, data.Conn)
}

func (t *dbTimingTracer) TraceRelease(pool *pgxpool.Pool, data pgxpool.TraceReleaseData) {
	t.finish(context.Background(), releaseTimingKey, nil, pool, data.Conn)
}

func (t *dbTimingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryTimingKey, dbTimingSpan{t.now(), dbTimingKind(data.SQL)})
}

func (t *dbTimingTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	t.finish(ctx, queryTimingKey, data.Err, nil, conn)
}

func (t *dbTimingTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	kind := "sql_batch"
	for _, query := range data.Batch.QueuedQueries {
		if dbTimingKind(query.SQL) == "anomaly_feature_log_write" {
			kind = "anomaly_feature_log_batch"
			break
		}
	}
	return context.WithValue(ctx, batchTimingKey, dbTimingSpan{t.now(), kind})
}

func (t *dbTimingTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (t *dbTimingTracer) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchEndData) {
	t.finish(ctx, batchTimingKey, data.Err, nil, conn)
}

// Untagged leases are attributed using their first business statement, not BEGIN/SET/COMMIT.
func dbTimingConnectionPath(kind string) string {
	switch kind {
	case "wallet_sum", "wallet_count_key", "wallet_count_distinct", "wallet_count_merchant", "tenant_raw_aggregate":
		return "raw_aggregate"
	case "profile_read", "seen_value_read", "rollup_definition", "rollup_aggregate", "scenario_metadata", "risk_signal_read", "risk_signal_exists":
		return kind
	default:
		if strings.HasPrefix(kind, "tx_") {
			return ""
		}
		return "other"
	}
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
	case strings.HasPrefix(s, "savepoint "), strings.HasPrefix(s, "release savepoint "), strings.HasPrefix(s, "rollback to "):
		return "tx_savepoint"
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
	}
	if strings.HasPrefix(s, "select ") && strings.Contains(s, `from "tenant_`) &&
		(strings.Contains(s, "count(") || strings.Contains(s, "sum(") || strings.Contains(s, "avg(") ||
			strings.Contains(s, "min(") || strings.Contains(s, "max(")) {
		return "tenant_raw_aggregate"
	}
	for _, op := range [...]struct{ table, label string }{
		{"core.decisions", "decision_write"},
		{"core.rule_executions", "rule_execution_write"},
		{"core.risk_signals", "risk_signal_write"},
		{"core.workflow_executions", "workflow_write"},
		{"core.outbox_events", "outbox_write"},
		{"core.anomaly_feature_log", "anomaly_feature_log_write"},
		{"core.training_exclusions", "training_exclusion_write"},
		{"core.screening_executions", "screening_execution_write"},
		{"core.scoring_requests", "scoring_request_write"},
		{"decision_queue.river_job", "queue_job_write"},
	} {
		if hasSQLRelation(s, "insert into "+op.table) || hasSQLRelation(s, "update "+op.table) || hasSQLRelation(s, "delete from "+op.table) {
			return op.label
		}
	}
	if hasSQLRelation(s, "from core.risk_signals") {
		if strings.HasPrefix(s, "select exists") {
			return "risk_signal_exists"
		}
		return "risk_signal_read"
	}
	for _, table := range [...]string{"core.scenarios", "core.scenario_iterations", "core.rules", "core.snooze_groups"} {
		if hasSQLRelation(s, "from "+table) {
			return "scenario_metadata"
		}
	}
	switch {
	case strings.HasPrefix(s, "with "), strings.HasPrefix(s, "with\n"):
		return "cte_other"
	case strings.HasPrefix(s, "select"):
		return "other_read"
	case strings.HasPrefix(s, "insert"), strings.HasPrefix(s, "update"), strings.HasPrefix(s, "delete"):
		return "write"
	default:
		return "other_sql"
	}
}

// Match known SQL templates without mistaking, e.g., decisions_shadow for decisions.
func hasSQLRelation(sql, relation string) bool {
	for rest := sql; ; {
		_, after, found := strings.Cut(rest, relation)
		if !found {
			return false
		}
		if after == "" || strings.ContainsRune(" 	\r\n(,;)", rune(after[0])) {
			return true
		}
		rest = after
	}
}
