package service

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// TestIntegrationDecisionReadProfile compares two high-cardinality reads from
// the EC2 investigation. Each sample is a pair of repository calls. There is no
// HTTP, ingestion, persistence or background traffic in these timings.
func TestIntegrationDecisionReadProfile(t *testing.T) {
	if os.Getenv("DECISION_READ_PROFILE") != "1" {
		t.Skip("set DECISION_READ_PROFILE=1 to run the disposable read experiment")
	}
	setup, dsn := riskIntegrationPool(t)
	f := statsFixture{pool: setup, ctx: t.Context()}
	tenant, def := uuid.NewString(), uuid.NewString()
	end := time.Now().UTC().Truncate(time.Hour).Add(-29 * time.Minute)
	start := end.Add(-14 * 24 * time.Hour)
	// Compare both migration states inside the disposable database only.
	runSQLFile(t, setup, "000060_risk_signals_presence.down.sql")
	seedReadProfile(t, f, tenant, def, start, end)

	model, query := merchantReadQuery(start, end)
	for _, candidate := range []bool{false, true} {
		cases := []readProfileCase{
			{"summary_raw", 4, false, false},
			{"exists_raw", 4, true, false},
			{"summary_rollup", 4, false, true},
			{"exists_rollup", 4, true, true},
			{"exists_rollup", 6, true, true},
		}
		if candidate {
			runSQLFile(t, setup, "000060_risk_signals_presence.up.sql")
			cases = cases[3:]
		}
		// Reverse order between passes to avoid always giving the same case
		// the first or last slot. Each case warms a fresh capped pool.
		for pass := 1; pass <= 3; pass++ {
			for _, c := range cases {
				t.Run(fmt.Sprintf("candidate=%t/pass=%d/%s/pool=%d", candidate, pass, c.name, c.connections), func(t *testing.T) {
					c.run(t, dsn, tenant, end, model, query, pass == 1)
				})
				if t.Failed() {
					t.FailNow()
				}
			}
			slices.Reverse(cases)
		}
	}
}

func seedReadProfile(t *testing.T, f statsFixture, tenant, def string, start, end time.Time) {
	t.Helper()
	schema := "tenant_" + strings.ReplaceAll(tenant, "-", "")
	table := pgx.Identifier{schema, "transactions"}.Sanitize()
	f.exec(t, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	f.exec(t, "CREATE TABLE "+table+` (object_id text PRIMARY KEY, merchant_id text NOT NULL, created_at timestamptz NOT NULL)`)
	// 52k rows per merchant, with exact start and end boundary records.
	f.exec(t, "INSERT INTO "+table+`
		SELECT g::text, 'm' || (g % 10), $1::timestamptz + interval '336 hours' * (g / 520000.0)
		FROM generate_series(0, 520000) g`, start)
	f.exec(t, "CREATE INDEX ON "+table+" (merchant_id, created_at) INCLUDE (object_id)")
	f.rollupDefinition(t, tenant, def, "merchant_id", "object_id", "lookup_count", "ready", "aggregate", "")
	f.exec(t, `INSERT INTO core_ingestion.rollup_buckets
		(tenant_id, definition_id, resolution, group_value, bucket_start, rows, value_count, value_sum)
		SELECT $1, $2, seconds, merchant_id, date_bin(make_interval(secs => seconds), created_at, 'epoch'),
		       count(*), count(object_id), 0
		FROM `+table+` CROSS JOIN unnest(ARRAY[900,3600,86400]) seconds GROUP BY 3,4,5`, tenant, def)
	// The first delta was already included in the snapshot. The second
	// arrived after backfill and must count once even before the next drain.
	delta := `INSERT INTO core_ingestion.rollup_deltas
		(tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		VALUES ($1, $2, 'm0', $3, 1, 1, 0)`
	f.exec(t, delta, tenant, def, end.Add(-7*24*time.Hour))
	f.exec(t, `UPDATE core_ingestion.rollup_definitions SET backfill_snapshot = pg_current_snapshot()
		WHERE tenant_id = $1 AND id = $2`, tenant, def)
	pending := end.Add(-6 * time.Hour)
	f.exec(t, "INSERT INTO "+table+" VALUES ('pending', 'm0', $1)", pending)
	f.exec(t, delta, tenant, def, pending)
	f.exec(t, "VACUUM ANALYZE "+table)
	f.exec(t, "VACUUM ANALYZE core_ingestion.rollup_buckets")
	f.exec(t, `INSERT INTO core.risk_signals
		(tenant_id,id,subject_type,subject_value,signal_name,weight,source_decision_id,source_workflow_action_id,created_at,expires_at)
		SELECT $1, gen_random_uuid(), 'api_key', CASE WHEN g <= 30000 THEN 'hot' ELSE 'k' || g % 5000 END,
		       CASE WHEN g % 3 = 0 THEN 'present' ELSE 'other' END, 1, gen_random_uuid(), gen_random_uuid(),
		       $2::timestamptz - interval '1 day', $2::timestamptz + (1 + g % 60) * interval '1 minute'
		FROM generate_series(1,230000) g`, tenant, end)
	f.exec(t, "VACUUM ANALYZE core.risk_signals")
}

type readProfileCase struct {
	name        string
	connections int32
	exists      bool
	rollup      bool
}

// A rollup error can transparently fall back to raw SQL. Require evidence
// that every measured request actually took the intended route.
type readProfileTrace struct {
	rollups atomic.Int64
	raw     atomic.Int64
	plans   map[string]pgx.TraceQueryStartData // only during single-threaded warmup
}

func (p *readProfileTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	switch {
	case strings.Contains(q.SQL, "core_ingestion.rollup_buckets"):
		p.rollups.Add(1)
	case strings.Contains(q.SQL, `."transactions"`):
		p.raw.Add(1)
	case !strings.Contains(q.SQL, "core.risk_signals"):
		return ctx
	}
	if p.plans != nil {
		p.plans[q.SQL] = q
	}
	return ctx
}

func (*readProfileTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c readProfileCase) run(t *testing.T, dsn, tenant string, at time.Time, model ports.TenantModel, query ports.AggregateQuery, explain bool) {
	t.Helper()
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	trace := &readProfileTrace{plans: make(map[string]pgx.TraceQueryStartData)}
	cfg.MaxConns, cfg.ConnConfig.Tracer = c.connections, trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repo := storepostgres.NewRiskSignalRepository(pool)
	reader := storepostgres.NewTenantDataReader(pool, dataModelReaderStub{model: model}).
		WithStatementTimeout(500*time.Millisecond).
		WithRollups(storepostgres.NewDirectDBRollupCache(pool, time.Minute), c.rollup, false)
	read := func(hit bool) error {
		signal := "missing"
		if hit {
			signal = "present"
		}
		found := false
		if c.exists {
			v, err := repo.HasActiveSignal(ctx, tenant, "api_key", "hot", signal, at)
			if err != nil {
				return err
			}
			found = v
		} else {
			summary, err := repo.ActiveSummary(ctx, tenant, "api_key", "hot", at)
			if err != nil {
				return err
			}
			for _, item := range summary.Signals {
				found = found || item.Name == signal
			}
		}
		if found != hit {
			return fmt.Errorf("signal %q returned %t", signal, found)
		}
		count, err := reader.AggregateRecords(ctx, tenant, query)
		if err != nil {
			return err
		}
		if count != int64(52001) {
			return fmt.Errorf("merchant count %v, want 52001", count)
		}
		return nil
	}
	for _, hit := range []bool{true, false} {
		if err := read(hit); err != nil {
			t.Fatal(err)
		}
	}
	plans := trace.plans
	trace.plans = nil
	if explain {
		for _, q := range plans {
			rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+q.SQL, q.Args...)
			if err != nil {
				t.Fatal(err)
			}
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			t.Log(strings.Join(lines, "\n"))
		}
	}
	// Establish every connection before starting the clock.
	conns := make([]*pgxpool.Conn, c.connections)
	for i := range conns {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			for _, open := range conns[:i] {
				open.Release()
			}
			t.Fatal(err)
		}
		conns[i] = conn
	}
	for _, conn := range conns {
		conn.Release()
	}
	trace.raw.Store(0)
	trace.rollups.Store(0)
	const workers = 8
	var samples [workers][]time.Duration
	before := pool.Stat()
	begin := time.Now()
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			for time.Since(begin) < 3*time.Second {
				start := time.Now()
				if err := read((i+len(samples[i]))%2 == 0); err != nil {
					t.Error(err)
					return
				}
				samples[i] = append(samples[i], time.Since(start))
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(begin)
	after := pool.Stat()
	times := slices.Concat(samples[:]...)
	n := len(times)
	if n == 0 || t.Failed() {
		t.Fatal("incomplete read profile")
	}
	raw, buckets := trace.raw.Load(), trace.rollups.Load()
	wantBuckets := int64(0)
	if c.rollup {
		wantBuckets = int64(n)
	}
	if raw != int64(n)-wantBuckets || buckets != wantBuckets {
		t.Fatalf("unexpected query paths for %d pairs: raw=%d rollup=%d", n, raw, buckets)
	}
	slices.Sort(times)
	wait := after.EmptyAcquireWaitTime() - before.EmptyAcquireWaitTime()
	t.Logf("pairs=%d pairs/s=%.1f p50_ms=%.3f p95_ms=%.3f wait_ms/pair=%.3f raw=%d rollup=%d",
		n, float64(n)/elapsed.Seconds(), times[(n-1)/2].Seconds()*1000, times[(95*n-1)/100].Seconds()*1000,
		wait.Seconds()*1000/float64(n), raw, buckets)
}

func merchantReadQuery(start, end time.Time) (ports.TenantModel, ports.AggregateQuery) {
	model := ports.TenantModel{RevisionID: "rev-1", RecordLookupField: "object_id",
		Tables: map[string]ports.TenantModelTable{"transactions": {
			Name: "transactions", Fields: map[string]ports.TenantModelField{
				"object_id":   {Name: "object_id", Type: "string"},
				"merchant_id": {Name: "merchant_id", Type: "string"},
				"created_at":  {Name: "created_at", Type: "timestamptz"},
			},
		}},
	}
	query := ports.AggregateQuery{ObjectType: "transactions", Aggregate: "count", Field: "object_id",
		Filter: &ports.AggregateFilter{Kind: "group", Operator: "and", Children: []ports.AggregateFilter{
			{Kind: "predicate", Field: "merchant_id", Op: "eq", Value: "m0"},
			{Kind: "predicate", Field: "created_at", Op: "gte", Value: start},
			{Kind: "predicate", Field: "created_at", Op: "lt", Value: end},
		}},
	}
	return model, query
}

func TestIntegrationCachedRollupFreshness(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	f := statsFixture{pool: pool, ctx: t.Context()}
	tenant, def := uuid.NewString(), uuid.NewString()
	table := pgx.Identifier{"tenant_" + strings.ReplaceAll(tenant, "-", ""), "transactions"}
	f.exec(t, "CREATE SCHEMA "+table[:1].Sanitize())
	f.exec(t, "CREATE TABLE "+table.Sanitize()+" (object_id text PRIMARY KEY, merchant_id text, created_at timestamptz)")
	end := time.Now().UTC().Truncate(time.Hour)
	start := end.Add(-4 * time.Hour)
	at := end.Add(-2 * time.Hour)
	f.rollupDefinition(t, tenant, def, "merchant_id", "object_id", "lookup_count", "ready", "aggregate", "")
	f.exec(t, "INSERT INTO "+table.Sanitize()+" VALUES ('a','m0',$1)", at)
	delta := `INSERT INTO core_ingestion.rollup_deltas
		(tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		VALUES ($1, $2, 'm0', $3, 1, 1, 0)`
	f.exec(t, delta, tenant, def, at)
	f.exec(t, `UPDATE core_ingestion.rollup_definitions SET backfill_snapshot=pg_current_snapshot() WHERE tenant_id=$1 AND id=$2`, tenant, def)
	f.exec(t, `INSERT INTO core_ingestion.rollup_buckets
		(tenant_id, definition_id, resolution, group_value, bucket_start, rows, value_count, value_sum)
		SELECT $1,$2,s,'m0',$3,1,1,0 FROM unnest(ARRAY[900,3600]) s`, tenant, def, at)
	model, query := merchantReadQuery(start, end)
	reader := storepostgres.NewTenantDataReader(pool, dataModelReaderStub{model: model}).
		WithStatementTimeout(500*time.Millisecond).
		WithRollups(storepostgres.NewDirectDBRollupCache(pool, time.Hour), true, false)
	check := func(want int64) {
		t.Helper()
		got, err := reader.AggregateRecords(t.Context(), tenant, query)
		if err != nil || got != want {
			t.Fatalf("merchant count %v, want %d: %v", got, want, err)
		}
	}
	check(1)
	f.exec(t, "INSERT INTO "+table.Sanitize()+" VALUES ('b','m0',$1)", at)
	f.exec(t, delta, tenant, def, at)
	check(2)
	// Change the snapshot while the cached entry is still live. The newly
	// committed row must be read from the primary even without a cache refresh.
	f.exec(t, `UPDATE core_ingestion.rollup_definitions SET backfill_snapshot=pg_current_snapshot() WHERE tenant_id=$1 AND id=$2`, tenant, def)
	f.exec(t, "INSERT INTO "+table.Sanitize()+" VALUES ('c','m0',$1)", at)
	check(3)
	f.exec(t, `UPDATE core_ingestion.rollup_definitions SET status='disabled' WHERE tenant_id=$1 AND id=$2`, tenant, def)
	f.exec(t, "INSERT INTO "+table.Sanitize()+" VALUES ('d','m0',$1)", at)
	check(4)
}
