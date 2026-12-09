package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// setupStatisticalDB extends the rollup integration tenant with the columns
// used by profiles (partition, segment) and seen-value sets.
func setupStatisticalDB(t *testing.T) (*pgxpool.Pool, ingestion.PublishedDataModel) {
	t.Helper()
	pool, _, model := setupRollupIntegrationDB(t)
	addStatisticalColumns(t, pool, model)
	return pool, model
}

func addStatisticalColumns(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), fmt.Sprintf(`
		ALTER TABLE %s.transactions
			ADD COLUMN IF NOT EXISTS kind TEXT,
			ADD COLUMN IF NOT EXISTS category TEXT,
			ADD COLUMN IF NOT EXISTS card_id TEXT`, sanitizeIdentifier(model.SchemaName))); err != nil {
		t.Fatalf("add columns: %v", err)
	}
	fields := model.Tables["transactions"].Fields
	for _, name := range []string{"kind", "category", "card_id"} {
		fields[name] = ingestion.FieldSchema{Name: name, DataType: "string", Nullable: true}
	}
}

// newTenantModel creates another tenant schema with the same layout.
func newTenantModel(t *testing.T, pool *pgxpool.Pool) ingestion.PublishedDataModel {
	t.Helper()
	tenantID := uuid.New()
	schema := tenantSchemaName(tenantID)
	if _, err := pool.Exec(context.Background(), fmt.Sprintf(`
		CREATE SCHEMA %[1]s;
		CREATE TABLE %[1]s.transactions (
			id UUID NOT NULL PRIMARY KEY,
			object_id TEXT NOT NULL UNIQUE,
			merchant_id TEXT, amount BIGINT, float_amount DOUBLE PRECISION,
			created_at TIMESTAMPTZ, updated_at TIMESTAMPTZ NOT NULL)`, sanitizeIdentifier(schema))); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	model := ingestion.PublishedDataModel{
		TenantID: tenantID, RevisionID: "rev-1", SchemaName: schema, RecordLookupField: "object_id",
		Tables: map[string]ingestion.ObjectSchema{"transactions": {Name: "transactions", Fields: map[string]ingestion.FieldSchema{
			"object_id":    {Name: "object_id", DataType: "string"},
			"merchant_id":  {Name: "merchant_id", DataType: "string", Nullable: true},
			"amount":       {Name: "amount", DataType: "int", Nullable: true},
			"float_amount": {Name: "float_amount", DataType: "float", Nullable: true},
			"created_at":   {Name: "created_at", DataType: "timestamptz", Nullable: true},
		}}},
	}
	addStatisticalColumns(t, pool, model)
	return model
}

func ingestTM(t *testing.T, tm TransactionManager, model ingestion.PublishedDataModel, mode ingestion.Mode, rec map[string]any, now time.Time) {
	t.Helper()
	err := tm.Run(context.Background(), func(s ports.MutationStore) error {
		_, err := s.TenantWriter().UpsertRecord(context.Background(), model, "transactions", rec, mode, now)
		return err
	})
	if err != nil {
		t.Fatalf("ingest %v: %v", rec["object_id"], err)
	}
}

func drainAll(t *testing.T, pool *pgxpool.Pool, tenantID, defID string, now time.Time) {
	t.Helper()
	for {
		n, err := ApplyRollupDeltaBatch(context.Background(), pool, tenantID, defID, 500, now)
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		if n == 0 {
			return
		}
	}
}

func TestHistogramBinSQLMatchesGo(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	rng := rand.New(rand.NewSource(3))
	values := []float64{0, 1e-10, 1e-9, -1e-9, 0.01, 1, -1, 2, 100, 123.45, 1e12, -7.5e5, math.MaxFloat64, -math.MaxFloat64}
	for i := 0; i < 5000; i++ {
		values = append(values, math.Round(math.Exp(rng.NormFloat64()*4)*1e4)/1e4*float64(1-2*rng.Intn(2)))
	}
	rows, err := pool.Query(context.Background(), `
		SELECT v, core_ingestion.rollup_histogram_bin_v1(v) FROM unnest($1::double precision[]) AS v`, values)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	mismatches := 0
	for rows.Next() {
		var v float64
		var bin int32
		if err := rows.Scan(&v, &bin); err != nil {
			t.Fatal(err)
		}
		if got := ingestion.HistogramBin(v); got != bin {
			mismatches++
			t.Errorf("value %v: SQL bin %d, Go bin %d", v, bin, got)
		}
	}
	if mismatches > 0 {
		t.Fatalf("%d bin mismatches between SQL and Go", mismatches)
	}
}

// statisticalFixture creates a partitioned, peer-grouped profile, ingests
// records before and after backfill (including patches that move value,
// partition, segment and entity, and NULLs), applies every delta and
// refreshes profiles.
type statisticalFixture struct {
	pool   *pgxpool.Pool
	model  ingestion.PublishedDataModel
	tm     TransactionManager
	now    time.Time
	entity ProfileWithRollup
	peer   ProfileWithRollup
}

func buildStatisticalFixture(t *testing.T) statisticalFixture {
	t.Helper()
	ctx := context.Background()
	pool, model := setupStatisticalDB(t)
	tm := NewTransactionManager(pool)
	now := time.Now().UTC().Truncate(time.Second)
	rng := rand.New(rand.NewSource(99))

	created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{
			Name: "merchant_amount", SegmentField: "category",
			ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.99, MinSamples: 5,
		},
		Entity: ingestion.RollupDefinition{
			TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "float_amount",
			ValueType: ingestion.RollupValueTypeFloat, PartitionField: "kind", ModelVersion: model.RevisionID,
		},
		MaxPerTable: 4,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	if len(created) != 2 || created[1].Profile.Scope != ingestion.ProfileScopePeerGroup {
		t.Fatalf("expected entity + peer definitions, got %+v", created)
	}

	merchants := []string{"m1", "m2", "m3"}
	kinds := []any{"payout", "collection", nil}
	categories := []any{"retail", "travel", nil}
	record := func(i int) map[string]any {
		var amt any = math.Round(math.Exp(rng.NormFloat64()*1.2+4)*100) / 100
		if rng.Intn(15) == 0 {
			amt = nil
		}
		if rng.Intn(60) == 0 {
			amt = 250000.0 // outliers exercise the cap
		}
		return map[string]any{
			"object_id":    fmt.Sprintf("tx-%d", i),
			"merchant_id":  merchants[rng.Intn(len(merchants))],
			"kind":         kinds[rng.Intn(len(kinds))],
			"category":     categories[rng.Intn(len(categories))],
			"float_amount": amt,
			"created_at":   now.Add(-time.Duration(rng.Int63n(int64(60 * 24 * time.Hour)))).Truncate(time.Second),
		}
	}
	// Records before backfill: captured as deltas, then superseded by the snapshot.
	for i := 0; i < 150; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, record(i), now)
	}
	for _, def := range created {
		if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, model.TenantID.String(), def.Rollup.ID, 20*time.Millisecond, now); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	tm.RollupCache().InvalidateAll()
	for i := 150; i < 400; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, record(i), now)
	}
	// Patches move value, partition, segment and entity of earlier records.
	for i := 0; i < 80; i++ {
		target := rng.Intn(400)
		patch := map[string]any{"object_id": fmt.Sprintf("tx-%d", target)}
		switch rng.Intn(4) {
		case 0:
			patch["float_amount"] = math.Round(rng.Float64()*50000) / 100
		case 1:
			patch["kind"] = kinds[rng.Intn(len(kinds))]
		case 2:
			patch["category"] = categories[rng.Intn(len(categories))]
		default:
			patch["merchant_id"] = merchants[rng.Intn(len(merchants))]
		}
		ingestTM(t, tm, model, ingestion.ModePatch, patch, now)
	}
	for _, def := range created {
		drainAll(t, pool, model.TenantID.String(), def.Rollup.ID, now)
	}
	for _, def := range created {
		ready, err := NewRollupRepository(pool).GetDefinition(ctx, model.TenantID.String(), def.Rollup.ID)
		if err != nil || ready.Status != ingestion.RollupStatusReady {
			t.Fatalf("definition not ready: %v %v", ready.Status, err)
		}
		mismatches, err := ReconcileRollupSample(ctx, pool, tm.RollupCache(), model, ready, 500)
		if err != nil || mismatches != 0 {
			t.Fatalf("reconcile %s: mismatches=%d err=%v", ready.GroupField, mismatches, err)
		}
	}
	stats, err := RefreshProfiles(ctx, pool, now, 2) // tiny batches exercise pagination
	if err != nil || stats.Failed != 0 {
		t.Fatalf("RefreshProfiles: %+v %v", stats, err)
	}
	return statisticalFixture{pool: pool, model: model, tm: tm, now: now, entity: created[0], peer: created[1]}
}

type rawRow struct {
	group, partition string
	value            *float64
	at               time.Time
}

func loadRawRows(t *testing.T, f statisticalFixture, groupCol string) []rawRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), fmt.Sprintf(`
		SELECT %s, COALESCE(kind, ''), float_amount, created_at
		FROM %s.transactions WHERE %s IS NOT NULL AND created_at IS NOT NULL`,
		sanitizeIdentifier(groupCol), sanitizeIdentifier(f.model.SchemaName), sanitizeIdentifier(groupCol)))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []rawRow
	for rows.Next() {
		var r rawRow
		if err := rows.Scan(&r.group, &r.partition, &r.value, &r.at); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

type viewProfile struct {
	rowCount, sampleCount                   int64
	sufficient                              bool
	mean, variance, valueCap, p50, p95, p99 *float64
	rawMean, rawVariance                    *float64
	how                                     []int64
	hours                                   int
	hc50, hc95, hc99, hs50, hs95, hs99      *float64
	first, last                             *time.Time
	relErr                                  float64
	// Anchors appended by migration 000007.
	p01, p05, p10, p25, p75, p90, vMin, vMax *float64
}

func readViewProfile(t *testing.T, pool *pgxpool.Pool, tenantID, name, scope, entity, partition string) (viewProfile, bool) {
	t.Helper()
	var p viewProfile
	err := pool.QueryRow(context.Background(), `
		SELECT row_count, sample_count, sufficient_history, value_mean, value_variance, value_cap,
			value_p50, value_p95, value_p99, raw_value_mean, raw_value_variance, hour_of_week_counts,
			hourly_window_hours, hourly_count_p50, hourly_count_p95, hourly_count_p99,
			hourly_sum_p50, hourly_sum_p95, hourly_sum_p99, first_activity_at, last_activity_at, histogram_relative_error,
			value_p01, value_p05, value_p10, value_p25, value_p75, value_p90, value_min, value_max
		FROM core_ingestion.entity_profiles_v1
		WHERE tenant_id = $1 AND profile_name = $2 AND profile_scope = $3 AND entity_value = $4 AND partition_value = $5`,
		tenantID, name, scope, entity, partition).Scan(
		&p.rowCount, &p.sampleCount, &p.sufficient, &p.mean, &p.variance, &p.valueCap, &p.p50, &p.p95, &p.p99,
		&p.rawMean, &p.rawVariance, &p.how, &p.hours, &p.hc50, &p.hc95, &p.hc99, &p.hs50, &p.hs95, &p.hs99,
		&p.first, &p.last, &p.relErr,
		&p.p01, &p.p05, &p.p10, &p.p25, &p.p75, &p.p90, &p.vMin, &p.vMax)
	if err != nil {
		if err.Error() == "no rows in result set" {
			return p, false
		}
		t.Fatalf("read profile: %v", err)
	}
	return p, true
}

func approxEqual(a, b, rel float64) bool {
	return math.Abs(a-b) <= rel*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

// TestProfileStatisticsMatchDirectComputationOnRawRows is the plan §7
// property test: every stored statistic equals a direct computation on the
// raw tenant rows, exactly for counts/raw moments/hourly statistics and within
// the documented histogram error for histogram-derived statistics.
func TestProfileStatisticsMatchDirectComputationOnRawRows(t *testing.T) {
	f := buildStatisticalFixture(t)
	alpha := ingestion.HistogramRelativeAccuracy
	valueStart, hourlyStart, hourlyEnd := ingestion.ProfileWindows(f.now, 90, 30)

	for _, scope := range []struct {
		name, groupCol string
	}{{"entity", "merchant_id"}, {"peer_group", "category"}} {
		raw := loadRawRows(t, f, scope.groupCol)
		byKey := map[[2]string][]rawRow{}
		for _, r := range raw {
			k := [2]string{r.group, r.partition}
			byKey[k] = append(byKey[k], r)
		}
		if len(byKey) < 4 {
			t.Fatalf("%s: fixture too small (%d keys)", scope.name, len(byKey))
		}
		for key, rows := range byKey {
			got, ok := readViewProfile(t, f.pool, f.model.TenantID.String(), "merchant_amount", scope.name, key[0], key[1])
			if !ok {
				t.Fatalf("%s %v: profile missing", scope.name, key)
			}
			var values []float64
			var sum, sumSq float64
			how := make([]int64, 168)
			var firstAt, lastAt time.Time
			for i, r := range rows {
				if r.at.Before(valueStart) {
					continue
				}
				if r.value != nil {
					values = append(values, *r.value)
					sum += *r.value
					sumSq += *r.value * *r.value
				}
				how[ingestion.HourOfWeekIndex(r.at)]++
				if i == 0 || r.at.Before(firstAt) {
					firstAt = r.at
				}
				if r.at.After(lastAt) {
					lastAt = r.at
				}
			}
			n := int64(len(values))
			if got.rowCount != int64(len(rows)) || got.sampleCount != n {
				t.Fatalf("%s %v: counts (%d, %d) want (%d, %d)", scope.name, key, got.rowCount, got.sampleCount, len(rows), n)
			}
			if got.sufficient != (n >= 5) {
				t.Fatalf("%s %v: sufficient_history = %v with n=%d", scope.name, key, got.sufficient, n)
			}
			for i := range how {
				if how[i] != got.how[i] {
					t.Fatalf("%s %v: hour-of-week[%d] = %d want %d", scope.name, key, i, got.how[i], how[i])
				}
			}
			if wantFirst := ingestion.AlignRollupBucketUTC(firstAt, ingestion.RollupResolution1d); got.first == nil || !got.first.Equal(wantFirst) {
				t.Fatalf("%s %v: first activity %v want %v", scope.name, key, got.first, wantFirst)
			}
			wantLast := ingestion.AlignRollupBucketUTC(lastAt, ingestion.RollupResolution15m)
			if f.now.Sub(lastAt) > ingestion.RollupRetention15m {
				wantLast = ingestion.AlignRollupBucketUTC(lastAt, ingestion.RollupResolution1d)
			}
			if got.last == nil || !got.last.Equal(wantLast) {
				t.Fatalf("%s %v: last activity %v want %v", scope.name, key, got.last, wantLast)
			}
			if got.relErr != alpha {
				t.Fatalf("histogram_relative_error = %g", got.relErr)
			}
			if n == 0 {
				if got.mean != nil || got.p50 != nil || got.p01 != nil || got.vMin != nil || got.vMax != nil {
					t.Fatalf("%s %v: value stats present without values", scope.name, key)
				}
				continue
			}
			// Exact raw moments.
			rawMean := sum / float64(n)
			if got.rawMean == nil || !approxEqual(*got.rawMean, rawMean, 1e-9) {
				t.Fatalf("%s %v: raw mean %v want %g", scope.name, key, got.rawMean, rawMean)
			}
			if n >= 2 {
				var ss float64
				for _, v := range values {
					ss += (v - rawMean) * (v - rawMean)
				}
				if got.rawVariance == nil || !approxEqual(*got.rawVariance, ss/float64(n-1), 1e-9) {
					t.Fatalf("%s %v: raw variance %v want %g", scope.name, key, got.rawVariance, ss/float64(n-1))
				}
			}
			// Histogram-derived: percentiles within alpha of the exact order statistic.
			sort.Float64s(values)
			exactCap := values[ingestion.QuantileRank(0.99, n)]
			if got.valueCap == nil || math.Abs(*got.valueCap-exactCap) > alpha*exactCap {
				t.Fatalf("%s %v: cap %v want %g ± %g", scope.name, key, got.valueCap, exactCap, alpha)
			}
			for _, pc := range []struct {
				q   float64
				got *float64
			}{{0.01, got.p01}, {0.05, got.p05}, {0.10, got.p10}, {0.25, got.p25}, {0.5, got.p50},
				{0.75, got.p75}, {0.90, got.p90}, {0.95, got.p95}, {0.99, got.p99}} {
				exact := math.Min(values[ingestion.QuantileRank(pc.q, n)], exactCap)
				if pc.got == nil || math.Abs(*pc.got-exact) > alpha*math.Abs(exact)*(1+1e-9) {
					t.Fatalf("%s %v: p%g = %v want %g ± %g%%", scope.name, key, pc.q*100, pc.got, exact, alpha*100)
				}
			}
			// Histogram min/max: within alpha of the exact extremes; the
			// maximum is not winsorized.
			for _, mm := range []struct {
				name  string
				got   *float64
				exact float64
			}{{"min", got.vMin, values[0]}, {"max", got.vMax, values[n-1]}} {
				if mm.got == nil || math.Abs(*mm.got-mm.exact) > alpha*math.Abs(mm.exact)*(1+1e-9) {
					t.Fatalf("%s %v: %s = %v want %g ± %g%%", scope.name, key, mm.name, mm.got, mm.exact, alpha*100)
				}
			}
			// Anchors are ordered, so interpolating between them is sound.
			ordered := []*float64{got.vMin, got.p01, got.p05, got.p10, got.p25, got.p50, got.p75, got.p90, got.p95, got.p99}
			for i := 1; i < len(ordered); i++ {
				if *ordered[i] < *ordered[i-1] {
					t.Fatalf("%s %v: anchors not monotone at %d", scope.name, key, i)
				}
			}
			if *got.vMax < *got.p99 {
				t.Fatalf("%s %v: max %g below p99 %g", scope.name, key, *got.vMax, *got.p99)
			}
			// Winsorized moments within the documented bounds.
			var wSum, wAbs, wSq float64
			w := make([]float64, n)
			for i, v := range values {
				w[i] = math.Min(v, exactCap)
				wSum += w[i]
				wAbs += math.Abs(w[i])
				wSq += w[i] * w[i]
			}
			wMean := wSum / float64(n)
			if got.mean == nil || math.Abs(*got.mean-wMean) > alpha*wAbs/float64(n)*(1+1e-9) {
				t.Fatalf("%s %v: winsorized mean %v want %g", scope.name, key, got.mean, wMean)
			}
			if n >= 2 {
				var ss float64
				for _, x := range w {
					ss += (x - wMean) * (x - wMean)
				}
				bound := alpha * math.Sqrt(wSq/float64(n-1))
				if got.variance == nil || math.Abs(math.Sqrt(*got.variance)-math.Sqrt(ss/float64(n-1))) > bound*(1+1e-9) {
					t.Fatalf("%s %v: winsorized sd %v want %g ± %g", scope.name, key, got.variance, math.Sqrt(ss/float64(n-1)), bound)
				}
			}
			// Hourly statistics: exact, zero hours included from first activity.
			start := hourlyStart
			if firstDay := ingestion.AlignRollupBucketUTC(firstAt, ingestion.RollupResolution1d); firstDay.After(hourlyStart) {
				earliest := hourlyEnd
				for _, r := range rows {
					if !r.at.Before(hourlyStart) && r.at.Before(earliest) {
						earliest = r.at
					}
				}
				start = ingestion.AlignRollupBucketUTC(earliest, ingestion.RollupResolution1h)
			}
			hours := int(hourlyEnd.Sub(start) / time.Hour)
			counts := make([]float64, hours)
			sums := make([]float64, hours)
			for _, r := range rows {
				if r.at.Before(start) || !r.at.Before(hourlyEnd) {
					continue
				}
				idx := int(r.at.Sub(start) / time.Hour)
				counts[idx]++
				if r.value != nil {
					sums[idx] += *r.value
				}
			}
			if got.hours != hours {
				t.Fatalf("%s %v: hourly window hours %d want %d", scope.name, key, got.hours, hours)
			}
			for _, hc := range []struct {
				q   float64
				got *float64
				src []float64
			}{{0.5, got.hc50, counts}, {0.95, got.hc95, counts}, {0.99, got.hc99, counts}, {0.5, got.hs50, sums}, {0.95, got.hs95, sums}, {0.99, got.hs99, sums}} {
				exact := ingestion.ExactQuantile(hc.src, hc.q)
				if hc.got == nil || !approxEqual(*hc.got, exact, 1e-9) {
					t.Fatalf("%s %v: hourly q%g = %v want %g", scope.name, key, hc.q, hc.got, exact)
				}
			}
		}
	}

	// The exact-aggregate planner never selects profile-purpose definitions.
	defs := []ingestion.RollupDefinition{f.entity.Rollup}
	defs[0].Status = ingestion.RollupStatusReady
	_, reason := checkRollupEligibility(f.model, f.model.Tables["transactions"], ingestion.AggregateQuery{
		ObjectType: "transactions", Aggregate: "sum", Field: "float_amount",
		Filter: &ingestion.AggregateFilter{Kind: ingestion.AggregateFilterKindGroup, Operator: "and", Children: []ingestion.AggregateFilter{
			{Kind: ingestion.AggregateFilterKindPredicate, Field: "merchant_id", Op: "eq", Value: "m1"},
			{Kind: ingestion.AggregateFilterKindPredicate, Field: "created_at", Op: "gte", Value: f.now.Add(-48 * time.Hour)},
		}},
	}, defs, f.now)
	if reason != "no_matching_definition" {
		t.Fatalf("planner reason = %q, want no_matching_definition", reason)
	}
}

func TestProfileRefreshKeepsDirtyMarkUpdatedDuringRecompute(t *testing.T) {
	f := buildStatisticalFixture(t)
	ctx := context.Background()
	tenant, defID := f.model.TenantID.String(), f.entity.Rollup.ID
	key := profileEntityKey{groupValue: "m1", partitionValue: "payout"}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := markProfileEntitiesDirtyTx(ctx, tx, tenant, defID, map[profileEntityKey]bool{key: false}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var observed int64
	if err := f.pool.QueryRow(ctx, `SELECT mark FROM core_ingestion.profile_dirty_entities WHERE tenant_id=$1 AND definition_id=$2 AND group_value='m1' AND partition_value='payout'`, tenant, defID).Scan(&observed); err != nil {
		t.Fatal(err)
	}
	// The applier re-dirties the entity after the refresh read its mark.
	tx, _ = f.pool.Begin(ctx)
	if err := markProfileEntitiesDirtyTx(ctx, tx, tenant, defID, map[profileEntityKey]bool{key: false}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit(ctx)
	var stats ProfileRefreshStats
	if err := recomputeProfileBatch(ctx, f.pool, f.entity, []profileTarget{{key: key, mark: &observed}}, f.now, &stats); err != nil {
		t.Fatal(err)
	}
	var remaining int
	_ = f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM core_ingestion.profile_dirty_entities WHERE tenant_id=$1 AND definition_id=$2`, tenant, defID).Scan(&remaining)
	if remaining != 1 {
		t.Fatalf("dirty marks remaining = %d, want 1 (newer mark must survive)", remaining)
	}
}

func viewColumns(t *testing.T, pool *pgxpool.Pool, view string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT column_name || ':' || data_type
		FROM information_schema.columns
		WHERE table_schema = 'core_ingestion' AND table_name = $1
		ORDER BY ordinal_position`, view)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		_ = rows.Scan(&c)
		out = append(out, c)
	}
	return out
}

// Contract tests: the _v1 views are read by the decision engine. Columns may
// only be appended in a compatible way; renames, removals and type changes
// require a _v2 view.
func TestEntityProfilesV1ViewContract(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	want := []string{
		"tenant_id:uuid", "profile_name:text", "profile_scope:text", "definition_id:uuid", "entity_definition_id:uuid",
		"definition_status:text", "definition_model_version:text", "table_name:text", "entity_field:text", "time_field:text",
		"value_field:text", "value_type:text", "partition_field:text", "segment_field:text", "value_window_days:integer",
		"hourly_window_days:integer", "cap_quantile:double precision", "min_samples:integer", "entity_value:text",
		"partition_value:text", "row_count:bigint", "sample_count:bigint", "sufficient_history:boolean",
		"value_mean:double precision", "value_variance:double precision", "value_cap:double precision",
		"value_p50:double precision", "value_p95:double precision", "value_p99:double precision",
		"raw_value_mean:double precision", "raw_value_variance:double precision", "hour_of_week_counts:ARRAY",
		"hourly_window_hours:integer", "hourly_count_p50:double precision", "hourly_count_p95:double precision",
		"hourly_count_p99:double precision", "hourly_sum_p50:double precision", "hourly_sum_p95:double precision",
		"hourly_sum_p99:double precision", "first_activity_at:timestamp with time zone",
		"last_activity_at:timestamp with time zone", "value_window_start:timestamp with time zone",
		"value_window_end:timestamp with time zone", "histogram_relative_error:double precision",
		"profile_model_version:text", "computed_at:timestamp with time zone",
		// Appended by migration 000007 (compatible: nullable, at the end).
		"value_p01:double precision", "value_p05:double precision", "value_p10:double precision",
		"value_p25:double precision", "value_p75:double precision", "value_p90:double precision",
		"value_min:double precision", "value_max:double precision",
	}
	assertColumns(t, viewColumns(t, pool, "entity_profiles_v1"), want)
}

func TestEntitySeenValuesV1ViewContract(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	assertColumns(t, viewColumns(t, pool, "entity_seen_values_v1"), []string{
		"tenant_id:uuid", "set_name:text", "definition_id:uuid", "definition_status:text", "table_name:text",
		"entity_field:text", "value_field:text", "coverage_start_at:timestamp with time zone", "retention_days:integer",
		"entity_value:text", "seen_value:text", "first_seen_at:timestamp with time zone",
		"last_seen_at:timestamp with time zone", "previous_last_seen_at:timestamp with time zone",
		"last_seen_throttle_seconds:integer",
	})
	assertColumns(t, viewColumns(t, pool, "entity_seen_value_entities_v1"), []string{
		"tenant_id:uuid", "set_name:text", "definition_id:uuid", "definition_status:text",
		"coverage_start_at:timestamp with time zone", "retention_days:integer", "entity_value:text",
		"value_count:bigint", "cardinality_cap:integer", "overflowed_at:timestamp with time zone", "overflowed:boolean",
	})
}

func assertColumns(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("view has %d columns, contract has %d:\n got %v\nwant %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("column %d = %s, contract %s", i, got[i], want[i])
		}
	}
}

// seenFixture creates a seen-value set (merchant -> card) for a tenant.
func createSeenSet(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel, capN, retentionDays int) ingestion.SeenValueDefinition {
	t.Helper()
	def, err := NewSeenValueRepository(pool).CreateDefinition(context.Background(), ingestion.SeenValueDefinition{
		TenantID: model.TenantID.String(), ID: uuid.NewString(), Name: "merchant_cards", TableName: "transactions",
		EntityField: "merchant_id", ValueField: "card_id", CardinalityCap: capN, RetentionDays: retentionDays,
		ModelVersion: model.RevisionID,
	}, nil)
	if err != nil {
		t.Fatalf("CreateDefinition: %v", err)
	}
	return def
}

type seenState struct {
	row        *ingestion.SeenValueRow
	overflowed bool
	count      int64
}

// readSeen is the reference consumer query: one round trip over both views.
func readSeen(t *testing.T, pool *pgxpool.Pool, tenantID, entity, value string) seenState {
	t.Helper()
	var s seenState
	var first, last, prev *time.Time
	var overflowed *bool
	var count *int64
	err := pool.QueryRow(context.Background(), `
		SELECT e.overflowed, e.value_count, v.first_seen_at, v.last_seen_at, v.previous_last_seen_at
		FROM (SELECT 1) one
		LEFT JOIN core_ingestion.entity_seen_value_entities_v1 e
			ON e.tenant_id = $1 AND e.set_name = 'merchant_cards' AND e.entity_value = $2
		LEFT JOIN core_ingestion.entity_seen_values_v1 v
			ON v.tenant_id = $1 AND v.set_name = 'merchant_cards' AND v.entity_value = $2 AND v.seen_value = $3`,
		tenantID, entity, value).Scan(&overflowed, &count, &first, &last, &prev)
	if err != nil {
		t.Fatalf("read seen: %v", err)
	}
	if first != nil {
		s.row = &ingestion.SeenValueRow{FirstSeenAt: *first, LastSeenAt: *last, PreviousLastSeenAt: prev}
	}
	if overflowed != nil {
		s.overflowed = *overflowed
	}
	if count != nil {
		s.count = *count
	}
	return s
}

func seenAnswer(def ingestion.SeenValueDefinition, s seenState, te time.Time, lookback time.Duration) *bool {
	return ingestion.SeenBefore(ingestion.SeenValueQuery{
		Row: s.row, EntityOverflowed: s.overflowed, CoverageStart: def.CoverageStartAt,
		RetentionDays: def.RetentionDays, TriggerIngestedAt: te, Lookback: lookback,
	})
}

func boolPtrString(b *bool) string {
	if b == nil {
		return "null"
	}
	return fmt.Sprint(*b)
}

func TestSeenValuesFirstSightingLookbackThrottleAndRetention(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	def := createSeenSet(t, pool, model, 100, 60)
	day := 24 * time.Hour
	t0 := def.CoverageStartAt.Add(100 * day).Truncate(time.Second)
	lookback := 30 * day
	tenant := model.TenantID.String()
	rec := func(id, merchant, card string) map[string]any {
		return map[string]any{"object_id": id, "merchant_id": merchant, "card_id": card, "created_at": t0}
	}

	// First sighting: the trigger is excluded, so the value is novel.
	ingestTM(t, tm, model, ingestion.ModeCreate, rec("r1", "m1", "c1"), t0)
	if got := seenAnswer(def, readSeen(t, pool, tenant, "m1", "c1"), t0, lookback); got == nil || *got {
		t.Fatalf("first sighting: got %s, want false", boolPtrString(got))
	}
	// Second record two hours later: seen before (throttled, no row update).
	ingestTM(t, tm, model, ingestion.ModeCreate, rec("r2", "m1", "c1"), t0.Add(2*time.Hour))
	s := readSeen(t, pool, tenant, "m1", "c1")
	if !s.row.LastSeenAt.Equal(t0) || s.row.PreviousLastSeenAt != nil {
		t.Fatalf("throttle violated: %+v", *s.row)
	}
	if got := seenAnswer(def, s, t0.Add(2*time.Hour), lookback); got == nil || !*got {
		t.Fatalf("repeat sighting: got %s, want true", boolPtrString(got))
	}
	// A patch that does not change (entity, value) is not a sighting.
	ingestTM(t, tm, model, ingestion.ModePatch, map[string]any{"object_id": "r2", "amount": int64(5)}, t0.Add(3*day))
	if s := readSeen(t, pool, tenant, "m1", "c1"); !s.row.LastSeenAt.Equal(t0) {
		t.Fatalf("unrelated patch moved last_seen_at to %v", s.row.LastSeenAt)
	}

	// Sighting older than the lookback: c2 seen 40 days before the trigger.
	ingestTM(t, tm, model, ingestion.ModeCreate, rec("r3", "m1", "c2"), t0.Add(-40*day))
	te := t0
	ingestTM(t, tm, model, ingestion.ModeCreate, rec("r4", "m1", "c2"), te)
	s = readSeen(t, pool, tenant, "m1", "c2")
	if !s.row.LastSeenAt.Equal(te) || s.row.PreviousLastSeenAt == nil || !s.row.PreviousLastSeenAt.Equal(t0.Add(-40*day)) {
		t.Fatalf("throttled update did not keep previous_last_seen_at: %+v", *s.row)
	}
	if got := seenAnswer(def, s, te, lookback); got == nil || *got {
		t.Fatalf("older than lookback: got %s, want false", boolPtrString(got))
	}
	if got := seenAnswer(def, s, te, 50*day); got == nil || !*got {
		t.Fatalf("within 50-day lookback: got %s, want true", boolPtrString(got))
	}

	// Retention prune removes rows unseen for 60 days and decrements counts.
	// The database is shared with other tests, so the rows pruned for this
	// tenant are counted directly rather than taken from the global total.
	before := readSeen(t, pool, tenant, "m1", "c1").count
	rowsBefore := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_seen_values WHERE tenant_id = $1`, tenant)
	if _, err := PruneSeenValues(ctx, pool, t0.Add(61*day), 1); err != nil {
		t.Fatalf("prune: %v", err)
	}
	pruned := int64(rowsBefore - countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_seen_values WHERE tenant_id = $1`, tenant))
	if pruned < 1 {
		t.Fatalf("pruned %d rows, want >= 1", pruned)
	}
	after := readSeen(t, pool, tenant, "m1", "c1")
	if after.row != nil || after.count != before-pruned {
		t.Fatalf("after prune: row=%v count=%d (before %d, pruned %d)", after.row, after.count, before, pruned)
	}
}

func TestSeenValuesConcurrentFirstSightings(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	def := createSeenSet(t, pool, model, 100, 400)
	t0 := def.CoverageStartAt.Add(time.Hour).Truncate(time.Millisecond)
	const writers = 12
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tm := NewTransactionManager(pool)
			<-start
			errs <- tm.Run(context.Background(), func(s ports.MutationStore) error {
				_, err := s.TenantWriter().UpsertRecord(context.Background(), model, "transactions", map[string]any{
					"object_id": fmt.Sprintf("c-%d", i), "merchant_id": "m-conc", "card_id": "card-x",
				}, ingestion.ModeCreate, t0.Add(time.Duration(writers-i)*time.Millisecond))
				return err
			})
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ingest: %v", err)
		}
	}
	s := readSeen(t, pool, model.TenantID.String(), "m-conc", "card-x")
	if s.row == nil || s.count != 1 {
		t.Fatalf("want exactly one row and value_count 1, got row=%v count=%d", s.row, s.count)
	}
	earliest := t0.Add(time.Millisecond)
	if !s.row.FirstSeenAt.Equal(earliest) {
		t.Fatalf("first_seen_at = %v, want earliest sighting %v", s.row.FirstSeenAt, earliest)
	}
	// The earliest ingestion is novel; every later one has a prior sighting.
	// The lookback must lie inside coverage (t0 is one hour after coverage start).
	lookback := 30 * time.Minute
	if got := seenAnswer(def, s, earliest, lookback); got == nil || *got {
		t.Fatalf("earliest writer: %s, want false", boolPtrString(got))
	}
	if got := seenAnswer(def, s, earliest.Add(5*time.Millisecond), lookback); got == nil || !*got {
		t.Fatalf("later writer: %s, want true", boolPtrString(got))
	}
}

func TestSeenValuesCardinalityCapOverflowReturnsNull(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	tm := NewTransactionManager(pool)
	def := createSeenSet(t, pool, model, 3, 400)
	t0 := def.CoverageStartAt.Add(time.Hour)
	tenant := model.TenantID.String()
	for i := 1; i <= 5; i++ {
		ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
			"object_id": fmt.Sprintf("cap-%d", i), "merchant_id": "m-cap", "card_id": fmt.Sprintf("v%d", i),
		}, t0.Add(time.Duration(i)*time.Minute))
	}
	s5 := readSeen(t, pool, tenant, "m-cap", "v5")
	if !s5.overflowed || s5.count != 4 || s5.row != nil {
		t.Fatalf("after 5 values with cap 3: overflowed=%v count=%d v5row=%v; want true, 4, nil", s5.overflowed, s5.count, s5.row)
	}
	if got := seenAnswer(def, s5, t0.Add(5*time.Minute), 30*24*time.Hour); got != nil {
		t.Fatalf("overflowed entity answered %v, want null", *got)
	}
	if got := seenAnswer(def, readSeen(t, pool, tenant, "m-cap", "v1"), t0.Add(time.Hour), 30*24*time.Hour); got != nil {
		t.Fatalf("overflowed entity (known value) answered %v, want null", *got)
	}
	// Other entities are unaffected.
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{"object_id": "cap-other", "merchant_id": "m-ok", "card_id": "v1"}, t0)
	if s := readSeen(t, pool, tenant, "m-ok", "v1"); s.overflowed || s.row == nil {
		t.Fatalf("unrelated entity affected: %+v", s)
	}
}

func TestStatisticalWritesRollBackWithIngestTransaction(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	createSeenSet(t, pool, model, 10, 400)
	def, err := NewRollupRepository(pool).UpsertDefinition(ctx, ingestion.RollupDefinition{
		TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions", GroupField: "merchant_id",
		TimeField: "created_at", ValueField: "float_amount", ValueType: ingestion.RollupValueTypeFloat,
		Purpose: ingestion.RollupPurposeProfile, ModelVersion: model.RevisionID, Status: ingestion.RollupStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("fail after write")
	err = tm.Run(ctx, func(s ports.MutationStore) error {
		if _, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions", map[string]any{
			"object_id": "rb-1", "merchant_id": "m-rb", "card_id": "c", "float_amount": 12.5, "created_at": time.Now().UTC(),
		}, ingestion.ModeCreate, time.Now().UTC()); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Run error = %v", err)
	}
	var deltas, seen int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM core_ingestion.rollup_deltas WHERE tenant_id=$1 AND definition_id=$2`, model.TenantID.String(), def.ID).Scan(&deltas)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM core_ingestion.entity_seen_values WHERE tenant_id=$1`, model.TenantID.String()).Scan(&seen)
	if deltas != 0 || seen != 0 {
		t.Fatalf("rolled-back ingest left deltas=%d seen=%d", deltas, seen)
	}
	// A committed ingest emits one delta carrying sum of squares and a bin.
	ingestTM(t, tm, model, ingestion.ModeCreate, map[string]any{
		"object_id": "rb-2", "merchant_id": "m-rb", "card_id": "c", "float_amount": 12.5, "created_at": time.Now().UTC(),
	}, time.Now().UTC())
	var sumSq string
	var bin *int32
	if err := pool.QueryRow(ctx, `SELECT d_value_sum_sq::text, value_bin FROM core_ingestion.rollup_deltas WHERE tenant_id=$1 AND definition_id=$2`, model.TenantID.String(), def.ID).Scan(&sumSq, &bin); err != nil {
		t.Fatal(err)
	}
	if sumSq != "156.25" || bin == nil || *bin != ingestion.HistogramBin(12.5) {
		t.Fatalf("delta sum_sq=%s bin=%v", sumSq, bin)
	}
}

func TestStatisticalDefinitionsAndDataAreTenantIsolated(t *testing.T) {
	f := buildStatisticalFixture(t)
	ctx := context.Background()
	other := newTenantModel(t, f.pool)
	tmOther := NewTransactionManager(f.pool)

	// Same names are independent per tenant.
	if _, err := NewProfileRepository(f.pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{Name: "merchant_amount", ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 1, MinSamples: 1},
		Entity: ingestion.RollupDefinition{TenantID: other.TenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "float_amount",
			ValueType: ingestion.RollupValueTypeFloat, ModelVersion: other.RevisionID},
		MaxPerTable: 4,
	}); err != nil {
		t.Fatalf("other tenant CreateProfile: %v", err)
	}
	// Duplicate name inside a tenant is rejected.
	_, err := NewProfileRepository(f.pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{Name: "merchant_amount", ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 1, MinSamples: 1},
		Entity: ingestion.RollupDefinition{TenantID: f.model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "amount",
			ValueType: ingestion.RollupValueTypeInt, ModelVersion: f.model.RevisionID},
		MaxPerTable: 4,
	})
	if !errors.Is(err, ErrDefinitionNameTaken) {
		t.Fatalf("duplicate name err = %v", err)
	}
	createSeenSet(t, f.pool, f.model, 10, 400)
	otherSet := createSeenSet(t, f.pool, other, 10, 400)
	t0 := otherSet.CoverageStartAt.Add(time.Hour)
	ingestTM(t, tmOther, other, ingestion.ModeCreate, map[string]any{"object_id": "iso-1", "merchant_id": "m1", "card_id": "shared-card", "float_amount": 1.0, "created_at": t0}, t0)

	if s := readSeen(t, f.pool, f.model.TenantID.String(), "m1", "shared-card"); s.row != nil {
		t.Fatal("tenant A sees tenant B's seen value")
	}
	if s := readSeen(t, f.pool, other.TenantID.String(), "m1", "shared-card"); s.row == nil {
		t.Fatal("tenant B lost its own seen value")
	}
	var n int
	_ = f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1`, other.TenantID.String()).Scan(&n)
	if n != 0 {
		t.Fatalf("tenant B has %d profiles before any refresh of its own data", n)
	}
	if _, ok := readViewProfile(t, f.pool, other.TenantID.String(), "merchant_amount", "entity", "m1", ""); ok {
		t.Fatal("tenant A profile visible under tenant B")
	}
	list, _, err := NewProfileRepository(f.pool).ListByTenantPage(ctx, other.TenantID.String(), nil, 100)
	if err != nil || len(list) != 1 {
		t.Fatalf("tenant B profile definitions = %d (%v), want 1", len(list), err)
	}
	sets, err := NewSeenValueRepository(f.pool).ListDefinitionsByTenant(ctx, other.TenantID.String())
	if err != nil || len(sets) != 1 || sets[0].ID != otherSet.ID {
		t.Fatalf("tenant B seen sets = %+v (%v)", sets, err)
	}
}

func TestProfileSchemaChangeInvalidation(t *testing.T) {
	f := buildStatisticalFixture(t)
	ctx := context.Background()
	model := f.model
	model.RevisionID = "rev-2"
	if err := RevalidateRollupDefinitionsAgainstModel(ctx, f.pool, f.tm.RollupCache(), model); err != nil {
		t.Fatal(err)
	}
	def, _ := NewRollupRepository(f.pool).GetDefinition(ctx, model.TenantID.String(), f.entity.Rollup.ID)
	if def.Status != ingestion.RollupStatusReady || def.ModelVersion != "rev-2" {
		t.Fatalf("unrelated revision: got %s/%s", def.Status, def.ModelVersion)
	}
	fields := model.Tables["transactions"].Fields
	kind := fields["kind"]
	kind.Archived = true
	fields["kind"] = kind
	model.RevisionID = "rev-3"
	if err := RevalidateRollupDefinitionsAgainstModel(ctx, f.pool, f.tm.RollupCache(), model); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{f.entity.Rollup.ID, f.peer.Rollup.ID} {
		d, _ := NewRollupRepository(f.pool).GetDefinition(ctx, model.TenantID.String(), id)
		if d.Status != ingestion.RollupStatusDisabled {
			t.Fatalf("partition field archived but %s is %s", d.GroupField, d.Status)
		}
	}
}
