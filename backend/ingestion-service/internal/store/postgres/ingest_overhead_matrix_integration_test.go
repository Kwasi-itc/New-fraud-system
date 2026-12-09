package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// TestStatisticalIngestOverheadMatrix extends the opt-in ingest-path
// measurements (TestTrainingExclusionCaptureOverhead,
// TestSeenValueRecordMarkerWriteOverhead) from single statements to whole
// ingest requests: it drives service.IngestService (the production
// transaction: record write, audit and outbox, statistical capture, commit)
// against five tables of one tenant that have the same layout and the same
// history, and differ only in their statistical configuration:
//
//	a  no statistical definitions
//	b  one profile (entity + peer rollups, histogram)
//	c  b plus one seen-value set
//	d  c plus training-exclusion history (applied, then reversed, period and
//	   record exclusions), nothing active on the table
//	e  c plus active period exclusions and record covers; "e" creates are not
//	   covered, "e_cov" creates fall in an active period (and "e_cov" patches
//	   hit covered records)
//
// Rounds interleave the configurations (rotated per round) so the ratios are
// measured back to back. Opt-in: INGESTION_INGEST_OVERHEAD=1. Sizes:
// OVERHEAD_ROWS (history rows per table, default 200000), OVERHEAD_N
// (requests per block, default 1000), OVERHEAD_ROUNDS (default 3),
// OVERHEAD_CONC (default "1,8,32"), OVERHEAD_OPS (default
// "create,patch,batch"), OVERHEAD_BATCH (records per batch request, default
// 100), OVERHEAD_DIAG=1 adds the per-request breakdown (statements, round
// trips, pg_stat_statements time and WAL, locks held before commit;
// OVERHEAD_SKIP_TIMING=1 stops after it).
func TestStatisticalIngestOverheadMatrix(t *testing.T) {
	if os.Getenv("INGESTION_INGEST_OVERHEAD") != "1" {
		t.Skip("set INGESTION_INGEST_OVERHEAD=1 to measure whole-request ingest overhead")
	}
	envInt := func(name string, def int) int {
		if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
			return v
		}
		return def
	}
	envList := func(name, def string) []string {
		v := os.Getenv(name)
		if v == "" {
			v = def
		}
		return strings.Split(v, ",")
	}
	rows := envInt("OVERHEAD_ROWS", 200000)
	n := envInt("OVERHEAD_N", 1000)
	rounds := envInt("OVERHEAD_ROUNDS", 3)
	batchSize := envInt("OVERHEAD_BATCH", 100)
	var concs []int
	for _, c := range envList("OVERHEAD_CONC", "1,8,32") {
		v, err := strconv.Atoi(c)
		if err != nil {
			t.Fatal(err)
		}
		concs = append(concs, v)
	}
	ops := envList("OVERHEAD_OPS", "create,patch,batch")

	base := exclusionTestDB(t)
	ctx := context.Background()
	cfg := base.Config().Copy()
	cfg.MaxConns = 64
	if mode := os.Getenv("OVERHEAD_PLAN_CACHE_MODE"); mode != "" {
		// Experiment only: session-wide plan_cache_mode for every statement.
		cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = mode
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	m := setupOverheadMatrix(t, pool, rows)
	t.Logf("setup: %s", m.describe(t))

	svc := overheadIngester{tm: NewTransactionManager(pool), model: m.model}
	variants := []overheadVariant{
		{"a", "cfg_a", false}, {"b", "cfg_b", false}, {"c", "cfg_c", false},
		{"d", "cfg_d", false}, {"e", "cfg_e", false}, {"e_cov", "cfg_e", true},
	}

	if os.Getenv("OVERHEAD_PLANS") == "1" {
		m.genericPlans(t)
	}
	if os.Getenv("OVERHEAD_DIAG") == "1" {
		m.diagnose(t, svc, variants, ops, batchSize)
		if os.Getenv("OVERHEAD_SKIP_TIMING") == "1" {
			return
		}
	}

	// Warm-up: every variant and op once, untimed.
	for _, v := range variants {
		for _, op := range ops {
			m.runBlock(t, svc, v, op, 1, 200/opWeight(op, batchSize), batchSize)
		}
	}
	type key struct {
		variant, op string
		conc        int
	}
	results := map[key][]blockResult{}
	for r := 0; r < rounds; r++ {
		for _, op := range ops {
			for _, c := range concs {
				for i := range variants {
					v := variants[(i+r)%len(variants)]
					blockN := n / opWeight(op, batchSize)
					if c > 1 {
						blockN *= 2
					}
					res := m.runBlock(t, svc, v, op, c, blockN, batchSize)
					results[key{v.name, op, c}] = append(results[key{v.name, op, c}], res)
				}
			}
		}
		m.drainDeltas(t)
	}
	var lines []string
	lines = append(lines, "op\tconc\tvariant\tp50_us(med[min-max])\tp95_us\tp99_us\tthroughput_req_s\tratio_p50_vs_a\tratio_thr_vs_a")
	for _, op := range ops {
		for _, c := range concs {
			baseRes := results[key{"a", op, c}]
			for _, v := range variants {
				rs := results[key{v.name, op, c}]
				lines = append(lines, fmt.Sprintf("%s\t%d\t%s\t%s\t%s\t%s\t%s\t%.3f\t%.3f", op, c, v.name,
					spread(rs, func(b blockResult) float64 { return b.p50 }),
					spread(rs, func(b blockResult) float64 { return b.p95 }),
					spread(rs, func(b blockResult) float64 { return b.p99 }),
					spread(rs, func(b blockResult) float64 { return b.thr }),
					medianOf(rs, func(b blockResult) float64 { return b.p50 })/medianOf(baseRes, func(b blockResult) float64 { return b.p50 }),
					medianOf(rs, func(b blockResult) float64 { return b.thr })/medianOf(baseRes, func(b blockResult) float64 { return b.thr })))
			}
		}
	}
	t.Logf("wait events of active ingest backends (share of samples, c>1):\n%s", m.waitReport())
	t.Logf("results (%d rounds, %d requests per c=1 block, 2x at c>1, batch=%d records):\n%s", rounds, n, batchSize, strings.Join(lines, "\n"))
	if out := os.Getenv("OVERHEAD_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func opWeight(op string, batchSize int) int {
	if op == "batch" {
		// A batch request carries batchSize records; keep blocks comparable
		// in records written.
		return max(1, batchSize/10)
	}
	return 1
}

type overheadVariant struct {
	name, table string
	covered     bool
}

type blockResult struct {
	p50, p95, p99, thr float64
}

func spread(rs []blockResult, f func(blockResult) float64) string {
	if len(rs) == 0 {
		return "-"
	}
	v := make([]float64, len(rs))
	for i, r := range rs {
		v[i] = f(r)
	}
	sort.Float64s(v)
	return fmt.Sprintf("%.0f[%.0f-%.0f]", v[len(v)/2], v[0], v[len(v)-1])
}

func medianOf(rs []blockResult, f func(blockResult) float64) float64 {
	v := make([]float64, len(rs))
	for i, r := range rs {
		v[i] = f(r)
	}
	sort.Float64s(v)
	return v[len(v)/2]
}

type overheadMatrix struct {
	pool    *pgxpool.Pool
	models  *stubModelReader
	model   ingestion.PublishedDataModel
	rows    int
	now     time.Time
	seq     atomic.Int64
	defIDs  []string
	periods int
	covers  int

	waitMu sync.Mutex
	// waits counts sampled pg_stat_activity wait events of active ingest
	// backends per "variant op c" (c > 1), "cpu" when not waiting.
	waits map[string]map[string]int
}

const (
	overheadMerchants = 5000
	overheadAccounts  = 20000
	overheadPeriods   = 50
	overheadCovered   = 5000
)

func setupOverheadMatrix(t *testing.T, pool *pgxpool.Pool, rows int) *overheadMatrix {
	t.Helper()
	ctx := context.Background()
	started := time.Now()
	tenantID := uuid.New()
	schema := tenantSchemaName(tenantID)
	now := time.Now().UTC().Truncate(time.Second)
	fields := map[string]ingestion.FieldSchema{
		"object_id":   {Name: "object_id", DataType: "string"},
		"merchant_id": {Name: "merchant_id", DataType: "string", Nullable: true},
		"account_id":  {Name: "account_id", DataType: "string", Nullable: true},
		"card_id":     {Name: "card_id", DataType: "string", Nullable: true},
		"kind":        {Name: "kind", DataType: "string", Nullable: true},
		"category":    {Name: "category", DataType: "string", Nullable: true},
		"amount":      {Name: "amount", DataType: "float", Nullable: true},
		"created_at":  {Name: "created_at", DataType: "timestamp", Nullable: true},
	}
	model := ingestion.PublishedDataModel{TenantID: tenantID, RevisionID: "rev-1", SchemaName: schema,
		RecordLookupField: "object_id", Writable: true, Tables: map[string]ingestion.ObjectSchema{}}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA %s`, sanitizeIdentifier(schema))); err != nil {
		t.Fatal(err)
	}
	tables := []string{"cfg_a", "cfg_b", "cfg_c", "cfg_d", "cfg_e"}
	for _, table := range tables {
		model.Tables[table] = ingestion.ObjectSchema{Name: table, Fields: fields}
		q := sanitizeIdentifier(schema, table)
		// The history is identical in every table: same keys, same values.
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			CREATE TABLE %[1]s (
				id UUID NOT NULL PRIMARY KEY,
				object_id TEXT NOT NULL UNIQUE,
				merchant_id TEXT, account_id TEXT, card_id TEXT, kind TEXT, category TEXT,
				amount DOUBLE PRECISION, created_at TIMESTAMPTZ,
				updated_at TIMESTAMPTZ NOT NULL);
			CREATE INDEX ON %[1]s (account_id, created_at);
			INSERT INTO %[1]s (id, object_id, merchant_id, account_id, card_id, kind, category, amount, created_at, updated_at)
			SELECT gen_random_uuid(), 'h-' || g,
				'm' || ((g * 7919) %% %[2]d),
				'a' || ((g * 104729) %% %[3]d),
				'c' || ((((g * 7919) %% %[2]d) * 8 + (g / %[2]d) %% 16) %% 40000),
				(ARRAY['payout','collection','transfer'])[1 + g %% 3],
				(ARRAY['retail','travel','gaming','food'])[1 + (g * 31) %% 4],
				round((exp(((g * 2654435761) %% 1000) / 250.0) * 10)::numeric, 2)::float8,
				'%[5]s'::timestamptz - ((g * 48271) %% (60 * 86400)) * interval '1 second',
				'%[5]s'::timestamptz
			FROM generate_series(1::bigint, %[4]d::bigint) g;
			ANALYZE %[1]s`, q, overheadMerchants, overheadAccounts, rows, now.Format(time.RFC3339))); err != nil {
			t.Fatal(err)
		}
	}
	models := newModels()
	models.mu.Lock()
	models.models[tenantID] = model
	models.mu.Unlock()
	mx := &overheadMatrix{pool: pool, models: models, model: model, rows: rows, now: now}

	tm := NewTransactionManager(pool)
	for _, table := range tables[1:] {
		created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
			Settings: ingestion.ProfileDefinition{Name: "amount_" + table, SegmentField: "category",
				ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.99, MinSamples: 3},
			Entity: ingestion.RollupDefinition{TenantID: tenantID.String(), ID: uuid.NewString(), TableName: table,
				GroupField: "merchant_id", TimeField: "created_at", ValueField: "amount",
				ValueType: ingestion.RollupValueTypeFloat, PartitionField: "kind", ModelVersion: model.RevisionID},
			MaxPerTable: 4, Now: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range created {
			mx.defIDs = append(mx.defIDs, p.Rollup.ID)
			if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenantID.String(), p.Rollup.ID, 0, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, table := range tables[2:] {
		def, err := NewSeenValueRepository(pool).CreateDefinition(ctx, ingestion.SeenValueDefinition{
			TenantID: tenantID.String(), ID: uuid.NewString(), Name: "merchant_cards_" + table, TableName: table,
			EntityField: "merchant_id", ValueField: "card_id", CardinalityCap: 1000, RetentionDays: 400,
			ModelVersion: model.RevisionID,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// History state as ingest would have left it: one value row per
		// (merchant, card), one counter per merchant, one marker per record.
		q := sanitizeIdentifier(model.SchemaName, table)
		if _, err := pool.Exec(ctx, strings.NewReplacer("$1", "'"+tenantID.String()+"'", "$2", "'"+def.ID+"'", "$3", "'"+now.Format(time.RFC3339)+"'").Replace(fmt.Sprintf(`
			INSERT INTO core_ingestion.entity_seen_values (tenant_id, definition_id, entity_value, seen_value, first_seen_at, last_seen_at)
			SELECT $1::uuid, $2::uuid, merchant_id, card_id, min(created_at), max(created_at)
			FROM %[1]s WHERE merchant_id IS NOT NULL AND card_id IS NOT NULL GROUP BY merchant_id, card_id;
			INSERT INTO core_ingestion.entity_seen_value_entities (tenant_id, definition_id, entity_value, value_count, cardinality_cap, updated_at)
			SELECT $1::uuid, $2::uuid, merchant_id, count(DISTINCT card_id), 1000, $3::timestamptz
			FROM %[1]s WHERE merchant_id IS NOT NULL AND card_id IS NOT NULL GROUP BY merchant_id;
			INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
			SELECT $1::uuid, $2::uuid, object_id, merchant_id, card_id, created_at
			FROM %[1]s WHERE merchant_id IS NOT NULL AND card_id IS NOT NULL`, q))); err != nil {
			t.Fatal(err)
		}
	}

	consumer := NewTrainingExclusionConsumer(pool, models, TrainingExclusionConsumerConfig{})
	// d: exclusions that were applied and then reversed (state rows remain,
	// no cover, nothing active).
	var reversals []uuid.UUID
	for i := 0; i < overheadPeriods; i++ {
		reversals = append(reversals, insertPeriodExclusion(t, pool, tenantID.String(), "cfg_d", "account_id",
			fmt.Sprintf("a%d", i), "created_at", now.Add(-7*24*time.Hour), now.Add(24*time.Hour)))
	}
	for i := 0; i < 200; i++ {
		reversals = append(reversals, insertManualExclusion(t, pool, tenantID.String(), "cfg_d", fmt.Sprintf("h-%d", 1+i)))
	}
	// e: active periods on accounts a0..a49 for the last 7 days (and the
	// next day), and one record exclusion whose state row carries the bulk
	// covers below.
	for i := 0; i < overheadPeriods; i++ {
		insertPeriodExclusion(t, pool, tenantID.String(), "cfg_e", "account_id",
			fmt.Sprintf("a%d", i), "created_at", now.Add(-7*24*time.Hour), now.Add(24*time.Hour))
	}
	coverID := insertManualExclusion(t, pool, tenantID.String(), "cfg_e", "h-0")
	sequence(t, pool)
	consumeAll(t, consumer)
	for _, id := range reversals {
		reverseExclusion(t, pool, tenantID.String(), id)
	}
	sequence(t, pool)
	consumeAll(t, consumer)
	// Record covers: h-1..h-5000 of cfg_e (the covered patches), plus 45,000
	// covers of another table so the covers index is not trivially small.
	if _, err := pool.Exec(ctx, `
		INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1::uuid, 'cfg_e', 'h-' || g, $2::uuid FROM generate_series(1, $3::int) g
		UNION ALL SELECT $1::uuid, 'other_table', 'o-' || g, $2::uuid FROM generate_series(1, 45000) g
		ON CONFLICT DO NOTHING`, tenantID, coverID, overheadCovered); err != nil {
		t.Fatal(err)
	}
	mx.periods = overheadPeriods
	mx.drainDeltas(t)
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Logf("setup took %v", time.Since(started).Round(time.Second))
	return mx
}

func (m *overheadMatrix) describe(t *testing.T) string {
	t.Helper()
	q := func(sql string, args ...any) int64 {
		var v int64
		if err := m.pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	tenant := m.model.TenantID
	return fmt.Sprintf("%d history rows per table (5 tables), %d merchants, %d accounts; rollup definitions %d (2 per profiled table); "+
		"buckets %d; histogram rows %d; seen values %d; seen entities %d; markers %d; exclusion state rows %d (active periods on cfg_e %d); covers %d (cfg_e %d)",
		m.rows, overheadMerchants, overheadAccounts,
		q(`SELECT count(*) FROM core_ingestion.rollup_definitions WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.rollup_buckets WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.rollup_histograms WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.entity_seen_values WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.entity_seen_value_entities WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.entity_seen_value_records WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.training_exclusion_state WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.training_exclusion_state WHERE tenant_id = $1 AND object_type = 'cfg_e' AND scope = 'entity_period' AND state IN ('expanding','applied')`, tenant),
		q(`SELECT count(*) FROM core_ingestion.training_excluded_records WHERE tenant_id = $1`, tenant),
		q(`SELECT count(*) FROM core_ingestion.training_excluded_records WHERE tenant_id = $1 AND object_type = 'cfg_e'`, tenant))
}

func (m *overheadMatrix) drainDeltas(t *testing.T) {
	t.Helper()
	for _, id := range m.defIDs {
		drainAll(t, m.pool, m.model.TenantID.String(), id, m.now)
	}
}

// record builds a create payload as the HTTP handler would decode it.
func (m *overheadMatrix) record(rng *rand.Rand, v overheadVariant) map[string]any {
	merchant := rng.Intn(overheadMerchants)
	account := rng.Intn(overheadAccounts)
	if v.covered {
		account = rng.Intn(m.periods)
	} else if account < m.periods {
		account += m.periods
	}
	return map[string]any{
		"object_id":   fmt.Sprintf("n-%d", m.seq.Add(1)),
		"merchant_id": fmt.Sprintf("m%d", merchant),
		"account_id":  fmt.Sprintf("a%d", account),
		// Half the pairs are already in the set.
		"card_id":    fmt.Sprintf("c%d", (merchant*8+rng.Intn(32))%40000),
		"kind":       []string{"payout", "collection", "transfer"}[rng.Intn(3)],
		"category":   []string{"retail", "travel", "gaming", "food"}[rng.Intn(4)],
		"amount":     json.Number(strconv.FormatFloat(math.Round(math.Exp(rng.NormFloat64()+4)*100)/100, 'f', 2, 64)),
		"created_at": time.Now().UTC().Add(-time.Duration(rng.Int63n(int64(time.Hour)))).Format(time.RFC3339),
	}
}

func (m *overheadMatrix) patch(rng *rand.Rand, v overheadVariant) map[string]any {
	var id int
	if v.covered {
		id = 1 + rng.Intn(overheadCovered)
	} else {
		id = overheadCovered + 1 + rng.Intn(m.rows-overheadCovered)
	}
	merchant := rng.Intn(overheadMerchants)
	return map[string]any{
		"object_id": fmt.Sprintf("h-%d", id),
		"amount":    json.Number(strconv.FormatFloat(math.Round(math.Exp(rng.NormFloat64()+4)*100)/100, 'f', 2, 64)),
		"card_id":   fmt.Sprintf("c%d", (merchant*8+rng.Intn(32))%40000),
	}
}

func (m *overheadMatrix) do(ctx context.Context, svc overheadIngester, rng *rand.Rand, v overheadVariant, op string, batchSize int) error {
	switch op {
	case "create":
		return svc.ingest(ctx, v.table, ingestion.ModeCreate, []map[string]any{m.record(rng, v)})
	case "patch":
		return svc.ingest(ctx, v.table, ingestion.ModePatch, []map[string]any{m.patch(rng, v)})
	case "batch":
		recs := make([]map[string]any, batchSize)
		for i := range recs {
			recs[i] = m.record(rng, v)
		}
		return svc.ingest(ctx, v.table, ingestion.ModeCreate, recs)
	}
	return fmt.Errorf("unknown op %q", op)
}

// overheadIngester is the database transaction of service.IngestService
// (Ingest for one record, BatchIngest for several; no idempotency key):
// validate, then in one transaction per request UpsertRecord and
// RecordIngestion per record, a batch completion event for batches, and the
// TransactionManager's statistical flush before commit.
type overheadIngester struct {
	tm    TransactionManager
	model ingestion.PublishedDataModel
}

func (s overheadIngester) ingest(ctx context.Context, table string, mode ingestion.Mode, payloads []map[string]any) error {
	type validated struct {
		rec      map[string]any
		objectID string
	}
	recs := make([]validated, len(payloads))
	for i, p := range payloads {
		rec, objectID, verrs := ingestion.ValidateRecord(s.model, table, p, mode)
		if len(verrs) > 0 {
			return fmt.Errorf("validation: %+v", verrs[0])
		}
		recs[i] = validated{rec, objectID}
	}
	now := time.Now().UTC()
	return s.tm.Run(ctx, func(store ports.MutationStore) error {
		for _, r := range recs {
			action, err := store.TenantWriter().UpsertRecord(ctx, s.model, table, r.rec, mode, now)
			if err != nil {
				return err
			}
			payload, _ := json.Marshal(map[string]any{"tenant_id": s.model.TenantID, "object_type": table, "object_id": r.objectID,
				"mode": mode, "revision_id": s.model.RevisionID, "action": action, "record": r.rec, "ingested_at": now})
			if err := store.RecordIngestion(ctx, ingestion.IngestionAudit{
				ID: uuid.NewString(), TenantID: s.model.TenantID.String(), ObjectType: table, ObjectID: r.objectID, Mode: mode,
				RevisionID: s.model.RevisionID, Status: "succeeded", Payload: ingestion.MarshalPayload(r.rec),
				ValidationError: []byte("[]"), CreatedAt: now,
			}, ingestion.OutboxEvent{
				ID: uuid.NewString(), TenantID: s.model.TenantID.String(), EventType: "record.ingested", AggregateType: table,
				AggregateKey: r.objectID, Payload: payload, Status: "pending", CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		if len(recs) > 1 {
			payload, _ := json.Marshal(map[string]any{"tenant_id": s.model.TenantID, "object_type": table, "count": len(recs), "ingested_at": now})
			return store.OutboxEvents().Create(ctx, ingestion.OutboxEvent{
				ID: uuid.NewString(), TenantID: s.model.TenantID.String(), EventType: "batch.ingestion.completed", AggregateType: table,
				AggregateKey: table, Payload: payload, Status: "pending", CreatedAt: now,
			})
		}
		return nil
	})
}

func (m *overheadMatrix) runBlock(t *testing.T, svc overheadIngester, v overheadVariant, op string, conc, total, batchSize int) blockResult {
	t.Helper()
	ctx := context.Background()
	lat := make([]time.Duration, total)
	var next atomic.Int64
	var wg sync.WaitGroup
	var firstErr atomic.Value
	started := time.Now()
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			for {
				i := int(next.Add(1)) - 1
				if i >= total {
					return
				}
				s := time.Now()
				if err := m.do(ctx, svc, rng, v, op, batchSize); err != nil {
					firstErr.CompareAndSwap(nil, err)
					return
				}
				lat[i] = time.Since(s)
			}
		}(time.Now().UnixNano() + int64(w))
	}
	stopSampler := m.sampleWaits(fmt.Sprintf("%s %s c=%d", v.name, op, conc), conc)
	wg.Wait()
	elapsed := time.Since(started)
	stopSampler()
	if err, ok := firstErr.Load().(error); ok && err != nil {
		t.Fatalf("%s %s c=%d: %v", v.name, op, conc, err)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	us := func(d time.Duration) float64 { return float64(d) / float64(time.Microsecond) }
	pick := func(q float64) float64 { return us(lat[min(len(lat)-1, int(float64(len(lat))*q))]) }
	return blockResult{p50: pick(0.50), p95: pick(0.95), p99: pick(0.99), thr: float64(total) / elapsed.Seconds()}
}

// stmtTracer records every statement and pipelined batch a connection sends
// (one entry per network round trip) with its client-observed duration.
type stmtTracer struct {
	mu      sync.Mutex
	enabled bool
	entries []tracedStmt
}

type tracedStmt struct {
	sql string
	dur time.Duration
}

type stmtTraceKey struct{}

func (s *stmtTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, stmtTraceKey{}, tracedStmt{sql: data.SQL, dur: time.Duration(time.Now().UnixNano())})
}

func (s *stmtTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	s.end(ctx)
}

func (s *stmtTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	var parts []string
	for _, q := range data.Batch.QueuedQueries {
		parts = append(parts, summarizeSQL(q.SQL))
	}
	return context.WithValue(ctx, stmtTraceKey{}, tracedStmt{sql: "PIPELINE[" + strings.Join(parts, " | ") + "]", dur: time.Duration(time.Now().UnixNano())})
}

func (s *stmtTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (s *stmtTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchEndData) {
	s.end(ctx)
}

func (s *stmtTracer) end(ctx context.Context) {
	st, ok := ctx.Value(stmtTraceKey{}).(tracedStmt)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled {
		s.entries = append(s.entries, tracedStmt{sql: summarizeSQL(st.sql), dur: time.Duration(time.Now().UnixNano()) - st.dur})
	}
}

func (s *stmtTracer) take() []tracedStmt {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.entries
	s.entries = nil
	return out
}

func summarizeSQL(sql string) string {
	f := strings.Fields(sql)
	if len(f) == 0 {
		return ""
	}
	out := strings.Join(f, " ")
	if len(out) > 90 {
		out = out[:90]
	}
	return out
}

// diagnose reports, per variant and op at concurrency 1: client-side
// statements (round trips) per request with their median client time,
// pg_stat_statements server time and WAL per statement, WAL bytes per
// request, and the locks a request holds just before commit.
func (m *overheadMatrix) diagnose(t *testing.T, _ overheadIngester, variants []overheadVariant, ops []string, batchSize int) {
	t.Helper()
	ctx := context.Background()
	tracer := &stmtTracer{}
	cfg := m.pool.Config().Copy()
	cfg.MaxConns = 2
	cfg.ConnConfig.Tracer = tracer
	tp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.Close()
	svc := overheadIngester{tm: NewTransactionManager(tp), model: m.model}
	if _, err := m.pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS pg_stat_statements`); err != nil {
		t.Logf("pg_stat_statements unavailable: %v", err)
	}
	const reqs = 300
	for _, op := range ops {
		for _, v := range variants {
			k := reqs
			if op == "batch" {
				k = 30
			}
			rng := rand.New(rand.NewSource(7))
			// Same starting point for every variant: full-page images after a
			// checkpoint otherwise dominate the WAL of whichever runs first.
			if _, err := m.pool.Exec(ctx, `CHECKPOINT`); err != nil {
				t.Fatal(err)
			}
			// Warm the definition caches and the connection's statement cache.
			for i := 0; i < 20; i++ {
				if err := m.do(ctx, svc, rng, v, op, batchSize); err != nil {
					t.Fatal(err)
				}
			}
			_, _ = m.pool.Exec(ctx, `SELECT pg_stat_statements_reset()`)
			var lsn0 string
			if err := m.pool.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn0); err != nil {
				t.Fatal(err)
			}
			tracer.mu.Lock()
			tracer.enabled = true
			tracer.entries = nil
			tracer.mu.Unlock()
			for i := 0; i < k; i++ {
				if err := m.do(ctx, svc, rng, v, op, batchSize); err != nil {
					t.Fatal(err)
				}
			}
			tracer.mu.Lock()
			tracer.enabled = false
			tracer.mu.Unlock()
			entries := tracer.take()
			var walBytes int64
			if err := m.pool.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, lsn0).Scan(&walBytes); err != nil {
				t.Fatal(err)
			}
			byStmt := map[string][]time.Duration{}
			var order []string
			for _, e := range entries {
				if _, ok := byStmt[e.sql]; !ok {
					order = append(order, e.sql)
				}
				byStmt[e.sql] = append(byStmt[e.sql], e.dur)
			}
			var lines []string
			for _, s := range order {
				d := byStmt[s]
				sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
				lines = append(lines, fmt.Sprintf("    %5.2f/req  client p50 %6.0fus  %s", float64(len(d))/float64(k), float64(d[len(d)/2])/1e3, s))
			}
			pgss := m.pgssSummary(t, k)
			t.Logf("DIAG %s %s: %.2f round trips/request, WAL %.0f B/request (all sessions)\n%s\n  server (pg_stat_statements, per request):\n%s",
				op, v.name, float64(len(entries))/float64(k), float64(walBytes)/float64(k), strings.Join(lines, "\n"), pgss)
		}
	}
	// Locks held just before commit, one create and one patch per variant.
	for _, v := range variants {
		for _, op := range []string{"create", "patch"} {
			t.Logf("LOCKS %s %s: %s", op, v.name, m.locksBeforeCommit(t, v, op))
		}
	}
}

func (m *overheadMatrix) pgssSummary(t *testing.T, k int) string {
	t.Helper()
	rows, err := m.pool.Query(context.Background(), `
		SELECT calls, total_exec_time, total_plan_time, wal_bytes, shared_blks_hit + shared_blks_read + shared_blks_dirtied, regexp_replace(query, '\s+', ' ', 'g')
		FROM pg_stat_statements
		WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND query NOT ILIKE '%pg_stat_statements%' AND query NOT ILIKE '%pg_current_wal_lsn%'
		ORDER BY total_exec_time DESC LIMIT 14`)
	if err != nil {
		return "    (unavailable: " + err.Error() + ")"
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var calls int64
		var total, plan float64
		var wal, blks int64
		var q string
		if err := rows.Scan(&calls, &total, &plan, &wal, &blks, &q); err != nil {
			t.Fatal(err)
		}
		if len(q) > 90 {
			q = q[:90]
		}
		lines = append(lines, fmt.Sprintf("    %5.2f calls  %7.1fus exec  %6.1fus plan  %6.0f B WAL  %5.0f blks  %s",
			float64(calls)/float64(k), total*1000/float64(k), plan*1000/float64(k), float64(wal)/float64(k), float64(blks)/float64(k), q))
	}
	return strings.Join(lines, "\n")
}

// locksBeforeCommit runs one request's transaction through the production
// TransactionManager path and lists the locks it holds just before commit.
func (m *overheadMatrix) locksBeforeCommit(t *testing.T, v overheadVariant, op string) string {
	t.Helper()
	ctx := context.Background()
	tm := NewTransactionManager(m.pool)
	rng := rand.New(rand.NewSource(11))
	rec := m.record(rng, v)
	mode := ingestion.ModeCreate
	if op == "patch" {
		rec, mode = m.patch(rng, v), ingestion.ModePatch
	}
	var locks string
	err := tm.runWithHook(ctx, func(s ports.MutationStore) error {
		_, err := s.TenantWriter().UpsertRecord(ctx, m.model, v.table, normalizeForWriter(rec), mode, time.Now().UTC())
		return err
	}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT string_agg(name || ':' || mode || CASE WHEN n > 1 THEN 'x' || n ELSE '' END, ', ' ORDER BY name, mode) FROM (
				SELECT CASE WHEN l.locktype = 'relation' THEN l.relation::regclass::text ELSE l.locktype END AS name, l.mode, count(*) AS n
				FROM pg_locks l WHERE l.pid = pg_backend_pid() AND l.locktype <> 'virtualxid'
					AND NOT (l.locktype = 'relation' AND l.relation::regclass::text LIKE 'pg_%')
				GROUP BY 1, 2) s`).Scan(&locks)
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(locks, sanitizeIdentifier(m.model.SchemaName)+".", "")
}

// normalizeForWriter converts an HTTP-shaped payload to the writer's input
// (what ValidateRecord produces) for the lock probe.
func normalizeForWriter(rec map[string]any) map[string]any {
	out := make(map[string]any, len(rec))
	for k, v := range rec {
		switch x := v.(type) {
		case json.Number:
			f, _ := x.Float64()
			out[k] = f
		default:
			out[k] = v
		}
		if k == "created_at" {
			ts, _ := time.Parse(time.RFC3339, v.(string))
			out[k] = ts
		}
	}
	return out
}

// genericPlans prints the generic plans (the plans a prepared statement uses
// once PostgreSQL stops re-planning it per execution) of the statements the
// ingest transaction's final pipeline sends, at the fixture's volumes.
func (m *overheadMatrix) genericPlans(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	tenant := m.model.TenantID.String()
	now := time.Now().UTC()
	sightings := []ingestion.SeenValueSighting{{TenantID: tenant, DefinitionID: uuid.NewString(), ObjectID: "x", EntityValue: "m1", SeenValue: "c1", SeenAt: now, CardinalityCap: 1000}}
	seenSQL, _, err := seenValuesUpsert(sightings)
	if err != nil {
		t.Fatal(err)
	}
	deltas := []ingestion.RollupDelta{{TenantID: tenant, DefinitionID: uuid.NewString(), GroupValue: "m1", EventTime: now, DRows: 1,
		DValueSum: "1", DValueSumSq: "1", SourceTable: "cfg_e", SourceObjectID: "x", ExclusionScoped: true}}
	capturedSQL, _, err := capturedRollupDeltasInsert(deltas)
	if err != nil {
		t.Fatal(err)
	}
	deltas[0].ExclusionScoped = false
	plainSQL, _, err := rollupDeltasInsert(deltas)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct{ name, sql string }{
		{"seen-value upsert", seenSQL},
		{"profile delta insert with cover probe", capturedSQL},
		{"delta insert", plainSQL},
	} {
		t.Logf("GENERIC PLAN %s:\n%s", q.name, rawExplain(t, m.pool, "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+q.sql))
	}
	// The cover function's dynamic statement for cfg_e (active periods on
	// account_id/created_at), as EXECUTE plans it (with values), run inside
	// a rolled-back transaction.
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	t.Logf("PLAN cover function statement (cfg_e, one created record):\n%s", explainLines(t, tx, fmt.Sprintf(`EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF, SUMMARY OFF)
		INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1, $2, r.object_id::text, s.exclusion_id
		FROM %s r
		JOIN core_ingestion.training_exclusion_state s
			ON s.tenant_id = $1 AND s.object_type = $2 AND s.scope = 'entity_period'
			AND s.state IN ('expanding', 'applied') AND s.entity_field = $4 AND s.time_field = $5
			AND r.account_id::text = s.entity_value AND r.created_at >= s.period_start AND r.created_at < s.period_end
		WHERE r.object_id = ANY ($3)
		ORDER BY 3, 4
		ON CONFLICT (tenant_id, object_type, object_id, exclusion_id) DO NOTHING`, sanitizeIdentifier(m.model.SchemaName, "cfg_e")),
		m.model.TenantID, "cfg_e", []string{"h-7"}, "account_id", "created_at"))
	t.Logf("PLAN cover function, table without active periods:\n%s", explainLines(t, tx, `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF, SUMMARY OFF)
		SELECT DISTINCT s.entity_field, s.time_field FROM core_ingestion.training_exclusion_state s
		WHERE s.tenant_id = $1 AND s.object_type = $2 AND s.scope = 'entity_period' AND s.state IN ('expanding', 'applied')
		ORDER BY s.entity_field, s.time_field`, m.model.TenantID, "cfg_d"))
}

// rawExplain sends stmt as a simple-protocol query without client-side
// parameter handling (EXPLAIN (GENERIC_PLAN) keeps $n placeholders unbound).
func rawExplain(t *testing.T, pool *pgxpool.Pool, stmt string) string {
	t.Helper()
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	results, err := conn.Conn().PgConn().Exec(context.Background(), stmt).ReadAll()
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var lines []string
	for _, r := range results {
		for _, row := range r.Rows {
			lines = append(lines, string(row[0]))
		}
	}
	return strings.Join(lines, "\n")
}

// sampleWaits samples, every 2 ms until stopped, the wait events of this
// database's active backends (the ingest transactions of the block).
func (m *overheadMatrix) sampleWaits(label string, conc int) func() {
	if conc <= 1 {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		counts := map[string]int{}
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				m.waitMu.Lock()
				if m.waits == nil {
					m.waits = map[string]map[string]int{}
				}
				if m.waits[label] == nil {
					m.waits[label] = map[string]int{}
				}
				for k, v := range counts {
					m.waits[label][k] += v
				}
				m.waitMu.Unlock()
				return
			case <-ticker.C:
				rows, err := m.pool.Query(context.Background(), `
					SELECT COALESCE(wait_event_type || ':' || wait_event, 'cpu'), count(*)
					FROM pg_stat_activity
					WHERE datname = current_database() AND state = 'active' AND pid <> pg_backend_pid()
					GROUP BY 1`)
				if err != nil {
					continue
				}
				for rows.Next() {
					var k string
					var n int
					if rows.Scan(&k, &n) == nil {
						counts[k] += n
					}
				}
				rows.Close()
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

func (m *overheadMatrix) waitReport() string {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	labels := make([]string, 0, len(m.waits))
	for l := range m.waits {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	var lines []string
	for _, l := range labels {
		total := 0
		type kv struct {
			k string
			n int
		}
		var kvs []kv
		for k, n := range m.waits[l] {
			total += n
			kvs = append(kvs, kv{k, n})
		}
		sort.Slice(kvs, func(i, j int) bool { return kvs[i].n > kvs[j].n })
		var parts []string
		for i, e := range kvs {
			if i == 6 {
				break
			}
			parts = append(parts, fmt.Sprintf("%s %.0f%%", e.k, 100*float64(e.n)/float64(total)))
		}
		lines = append(lines, fmt.Sprintf("%-22s samples=%-6d %s", l, total, strings.Join(parts, ", ")))
	}
	return strings.Join(lines, "\n")
}
