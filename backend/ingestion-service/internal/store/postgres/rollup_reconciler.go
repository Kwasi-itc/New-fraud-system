package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReconcileRollupSample compares rollup_buckets + pending deltas against raw
// tenant table rows in a single REPEATABLE READ snapshot and returns the
// number of mismatching samples of the exclusion-adjusted columns (the
// columns rules and profiles use). On such a mismatch it increments
// rollup_reconcile_mismatch_total and transitions the definition to
// 'disabled' for safe fallback + clean rebuild.
//
// For profile-purpose definitions it also compares the all-activity totals
// (exclusion-adjusted plus excluded columns, migration 000016) of the sampled
// buckets the definition reports as complete (bucket_start >=
// all_activity_from, or all when NULL). An all-activity mismatch does not
// disable the definition, because rules depend on the exclusion-adjusted
// columns, which matched; instead all_activity_from is advanced to now() so
// the all-activity totals are no longer claimed complete for the affected
// buckets, rollup_all_activity_mismatch_total is incremented and a warning is
// logged. A rebuild (backfill) clears the marker.
func ReconcileRollupSample(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
	def ingestion.RollupDefinition,
	sampleLimit int,
) (int, error) {
	res, err := reconcileRollupSample(ctx, pool, cache, model, def, sampleLimit)
	return res.mismatches, err
}

type rollupReconcileResult struct {
	mismatches int
	// allActivityMismatches counts sampled buckets whose all-activity totals
	// differ from the raw rows although the marker claimed them complete.
	allActivityMismatches int
	// allActivityChecked counts the sampled buckets compared for all
	// activity.
	allActivityChecked int
}

type rollupReconcileSample struct {
	res    int32
	gv, pv string
	bstart time.Time
	// Exclusion-adjusted and excluded columns.
	rows, vc, xRows, xVC int64
	vs, vss, xVS, xVSS   string
}

// rollupReconcileTotals is one (rows, value_count, value_sum, value_sum_sq)
// tuple.
type rollupReconcileTotals struct {
	rows, vc int64
	vs, vss  *big.Rat
}

func newReconcileTotals(rows, vc int64, vs, vss string) (rollupReconcileTotals, error) {
	t := rollupReconcileTotals{rows: rows, vc: vc}
	var ok1, ok2 bool
	t.vs, ok1 = new(big.Rat).SetString(vs)
	t.vss, ok2 = new(big.Rat).SetString(vss)
	if !ok1 || !ok2 {
		return t, fmt.Errorf("invalid reconcile numeric (%q, %q)", vs, vss)
	}
	return t, nil
}

func (a rollupReconcileTotals) plus(b rollupReconcileTotals) rollupReconcileTotals {
	return rollupReconcileTotals{
		rows: a.rows + b.rows, vc: a.vc + b.vc,
		vs: new(big.Rat).Add(a.vs, b.vs), vss: new(big.Rat).Add(a.vss, b.vss),
	}
}

func (a rollupReconcileTotals) equal(b rollupReconcileTotals) bool {
	return a.rows == b.rows && a.vc == b.vc && ratsClose(a.vs, b.vs) && ratsClose(a.vss, b.vss)
}

func zeroReconcileTotals() rollupReconcileTotals {
	return rollupReconcileTotals{vs: new(big.Rat), vss: new(big.Rat)}
}

func reconcileRollupSample(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
	def ingestion.RollupDefinition,
	sampleLimit int,
) (rollupReconcileResult, error) {
	var out rollupReconcileResult
	if def.Status != ingestion.RollupStatusReady {
		return out, nil
	}
	if sampleLimit <= 0 {
		sampleLimit = 50
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return out, err
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	// The marker and run id as of this snapshot: a backfill run that starts
	// later clears the marker, and must not have it advanced by this result.
	var allActivityFrom *time.Time
	var runID *uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT all_activity_from, backfill_run_id FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2 AND status = 'ready'`, def.TenantID, def.ID).Scan(&allActivityFrom, &runID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, nil
		}
		return out, err
	}

	rows, err := tx.Query(ctx, `
		SELECT resolution, group_value, partition_value, bucket_start, rows, value_count, value_sum::text, value_sum_sq::text,
			excluded_rows, excluded_value_count, excluded_value_sum::text, excluded_value_sum_sq::text
		FROM core_ingestion.rollup_buckets
		WHERE tenant_id = $1 AND definition_id = $2
		ORDER BY bucket_start DESC, group_value
		LIMIT $3
	`, def.TenantID, def.ID, sampleLimit)
	if err != nil {
		return out, err
	}
	var samples []rollupReconcileSample
	for rows.Next() {
		var s rollupReconcileSample
		if err := rows.Scan(&s.res, &s.gv, &s.pv, &s.bstart, &s.rows, &s.vc, &s.vs, &s.vss, &s.xRows, &s.xVC, &s.xVS, &s.xVSS); err != nil {
			rows.Close()
			return out, err
		}
		samples = append(samples, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	schemaName := schemaNameForModel(model)
	qualifiedTable := sanitizeIdentifier(schemaName, def.TableName)
	cols := rollupSourceColumns(def)
	// Raw rows of one bucket, split by cover (always uncovered for
	// definitions that count every record).
	rawQuery := fmt.Sprintf(`
		SELECT %s AS ex, COUNT(*)::bigint, COUNT(%s)::bigint, %s::text, %s::text
		FROM %s
		WHERE %s::text = $1 AND %s = $4 AND %s >= $2 AND %s < $3
		GROUP BY 1
	`, exclusionCoveredSQL(def, model.RecordLookupField, qualifiedTable, 5, 6),
		cols.value, cols.sumExpr, cols.sumSqExpr, qualifiedTable, cols.group, cols.partition, cols.time, cols.time)
	checkAll := def.ExcludedFromTraining()

	for _, s := range samples {
		bend := s.bstart.UTC().Add(time.Duration(s.res) * time.Second)

		var dRows, dVC, dxRows, dxVC int64
		var dVS, dVSS, dxVS, dxVSS string
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(d_rows) FILTER (WHERE NOT excluded), 0)::bigint,
				COALESCE(SUM(d_value_count) FILTER (WHERE NOT excluded), 0)::bigint,
				COALESCE(SUM(d_value_sum) FILTER (WHERE NOT excluded), 0)::text,
				COALESCE(SUM(d_value_sum_sq) FILTER (WHERE NOT excluded), 0)::text,
				COALESCE(SUM(d_rows) FILTER (WHERE excluded), 0)::bigint,
				COALESCE(SUM(d_value_count) FILTER (WHERE excluded), 0)::bigint,
				COALESCE(SUM(d_value_sum) FILTER (WHERE excluded), 0)::text,
				COALESCE(SUM(d_value_sum_sq) FILTER (WHERE excluded), 0)::text
			FROM core_ingestion.rollup_deltas
			WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3 AND partition_value = $7
				AND event_time >= $4 AND event_time < $5
				AND ($6::pg_snapshot IS NULL OR NOT pg_visible_in_snapshot(xid, $6::pg_snapshot))
		`, def.TenantID, def.ID, s.gv, s.bstart.UTC(), bend, def.BackfillSnapshot, s.pv).Scan(
			&dRows, &dVC, &dVS, &dVSS, &dxRows, &dxVC, &dxVS, &dxVSS); err != nil {
			return out, err
		}

		rawArgs := []any{s.gv, s.bstart.UTC(), bend, s.pv}
		if def.ExcludedFromTraining() {
			rawArgs = append(rawArgs, def.TenantID, def.TableName)
		}
		raw := map[bool]rollupReconcileTotals{false: zeroReconcileTotals(), true: zeroReconcileTotals()}
		rr, err := tx.Query(ctx, rawQuery, rawArgs...)
		if err != nil {
			return out, err
		}
		for rr.Next() {
			var ex bool
			var n, vc int64
			var vs, vss string
			if err := rr.Scan(&ex, &n, &vc, &vs, &vss); err != nil {
				rr.Close()
				return out, err
			}
			t, err := newReconcileTotals(n, vc, vs, vss)
			if err != nil {
				rr.Close()
				return out, err
			}
			raw[ex] = t
		}
		rr.Close()
		if err := rr.Err(); err != nil {
			return out, err
		}

		bucket, err := newReconcileTotals(s.rows, s.vc, s.vs, s.vss)
		if err != nil {
			return out, err
		}
		pending, err := newReconcileTotals(dRows, dVC, dVS, dVSS)
		if err != nil {
			return out, err
		}
		included := bucket.plus(pending)
		if !included.equal(raw[false]) {
			out.mismatches++
		}
		if !checkAll || (allActivityFrom != nil && s.bstart.Before(*allActivityFrom)) {
			continue
		}
		xBucket, err := newReconcileTotals(s.xRows, s.xVC, s.xVS, s.xVSS)
		if err != nil {
			return out, err
		}
		xPending, err := newReconcileTotals(dxRows, dxVC, dxVS, dxVSS)
		if err != nil {
			return out, err
		}
		out.allActivityChecked++
		if !included.plus(xBucket).plus(xPending).equal(raw[false].plus(raw[true])) {
			out.allActivityMismatches++
		}
	}

	if def.MaintainsHistogram() {
		n, err := reconcileHistogramSample(ctx, tx, def, model.RecordLookupField, qualifiedTable, cols, sampleLimit)
		if err != nil {
			return out, err
		}
		out.mismatches += n
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}

	if out.mismatches > 0 {
		recordRollupReconcileMismatch()
		_ = NewRollupRepository(pool).UpdateDefinitionStatus(ctx, def.TenantID, def.ID, ingestion.RollupStatusDisabled, nil)
		if cache != nil {
			cache.Invalidate(def.TenantID, def.TableName)
		}
	}
	if out.allActivityMismatches > 0 {
		recordRollupAllActivityMismatch()
		advanced, err := advanceAllActivityFrom(ctx, pool, def.TenantID, def.ID, runID)
		if err != nil {
			return out, err
		}
		slog.Default().Warn("rollup all-activity totals mismatch; all_activity_from advanced, definition kept ready",
			"tenant_id", def.TenantID, "definition_id", def.ID, "mismatches", out.allActivityMismatches,
			"checked", out.allActivityChecked, "all_activity_from", advanced)
	}
	return out, nil
}

// advanceAllActivityFrom moves a definition's all-activity marker forward to
// now(), never backwards, unless a backfill run started since the
// reconciler's snapshot (the run id moved), whose rebuild is complete.
func advanceAllActivityFrom(ctx context.Context, pool *pgxpool.Pool, tenantID, definitionID string, runID *uuid.UUID) (*time.Time, error) {
	var advanced *time.Time
	err := pool.QueryRow(ctx, `
		UPDATE core_ingestion.rollup_definitions
		SET all_activity_from = GREATEST(COALESCE(all_activity_from, '-infinity'::timestamptz), now())
		WHERE tenant_id = $1 AND id = $2 AND purpose = 'profile' AND backfill_run_id IS NOT DISTINCT FROM $3
		RETURNING all_activity_from`, tenantID, definitionID, runID).Scan(&advanced)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return advanced, err
}

func ratsClose(a, b *big.Rat) bool {
	if a.Cmp(b) == 0 {
		return true
	}
	diff := new(big.Rat).Sub(a, b)
	diff.Abs(diff)
	return diff.Cmp(new(big.Rat).SetFrac64(1, 1_000_000_000)) <= 0 // 1e-9
}

// reconcileHistogramSample compares the most recent daily histograms (plus
// pending deltas) with bins recomputed from raw rows by the same SQL bin
// function, for up to sampleLimit (entity, partition, day) cells.
func reconcileHistogramSample(ctx context.Context, tx pgx.Tx, def ingestion.RollupDefinition, lookupField, qualifiedTable string, cols rollupSourceCols, sampleLimit int) (int, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT group_value, partition_value, bucket_start
		FROM core_ingestion.rollup_histograms
		WHERE tenant_id = $1 AND definition_id = $2
		ORDER BY bucket_start DESC, group_value, partition_value
		LIMIT $3
	`, def.TenantID, def.ID, sampleLimit)
	if err != nil {
		return 0, err
	}
	type cell struct {
		gv, pv string
		day    time.Time
	}
	var cells []cell
	for rows.Next() {
		var c cell
		if err := rows.Scan(&c.gv, &c.pv, &c.day); err != nil {
			rows.Close()
			return 0, err
		}
		cells = append(cells, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	rawQuery := fmt.Sprintf(`
		SELECT core_ingestion.rollup_histogram_bin_v1(%s::double precision), COUNT(*)::bigint
		FROM %s
		WHERE %s::text = $1 AND %s = $2 AND %s >= $3 AND %s < $4 AND %s IS NOT NULL%s
		GROUP BY 1
	`, cols.value, qualifiedTable, cols.group, cols.partition, cols.time, cols.time, cols.value,
		exclusionAntiJoinSQL(def, lookupField, qualifiedTable, 5, 6))
	rawArgs := func(c cell, end time.Time) []any {
		args := []any{c.gv, c.pv, c.day.UTC(), end}
		if def.ExcludedFromTraining() {
			args = append(args, def.TenantID, def.TableName)
		}
		return args
	}
	mismatches := 0
	for _, c := range cells {
		end := c.day.UTC().Add(24 * time.Hour)
		stored := map[int32]int64{}
		r, err := tx.Query(ctx, `
			SELECT bin, SUM(n)::bigint FROM (
				SELECT bin, count AS n FROM core_ingestion.rollup_histograms
				WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3 AND partition_value = $4 AND bucket_start = $5
				UNION ALL
				SELECT value_bin, d_value_count FROM core_ingestion.rollup_deltas
				WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3 AND partition_value = $4
					AND event_time >= $5 AND event_time < $6 AND value_bin IS NOT NULL AND NOT excluded
					AND ($7::pg_snapshot IS NULL OR NOT pg_visible_in_snapshot(xid, $7::pg_snapshot))
			) x GROUP BY bin
		`, def.TenantID, def.ID, c.gv, c.pv, c.day.UTC(), end, def.BackfillSnapshot)
		if err != nil {
			return mismatches, err
		}
		for r.Next() {
			var bin int32
			var n int64
			if err := r.Scan(&bin, &n); err != nil {
				r.Close()
				return mismatches, err
			}
			if n != 0 {
				stored[bin] = n
			}
		}
		r.Close()
		if err := r.Err(); err != nil {
			return mismatches, err
		}
		raw := map[int32]int64{}
		rr, err := tx.Query(ctx, rawQuery, rawArgs(c, end)...)
		if err != nil {
			return mismatches, err
		}
		for rr.Next() {
			var bin int32
			var n int64
			if err := rr.Scan(&bin, &n); err != nil {
				rr.Close()
				return mismatches, err
			}
			raw[bin] = n
		}
		rr.Close()
		if err := rr.Err(); err != nil {
			return mismatches, err
		}
		if !binCountsEqual(stored, raw) {
			mismatches++
		}
	}
	return mismatches, nil
}

func binCountsEqual(a, b map[int32]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// PruneExpiredRollupHistograms deletes daily histogram rows older than
// RollupHistogramRetention per definition, in bounded batches.
func PruneExpiredRollupHistograms(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().Add(-ingestion.RollupHistogramRetention)
	rows, err := pool.Query(ctx, `
		SELECT tenant_id::text, id::text FROM core_ingestion.rollup_definitions
		WHERE purpose = 'profile' ORDER BY tenant_id, id`)
	if err != nil {
		return 0, err
	}
	type defKey struct{ tenant, id string }
	var defs []defKey
	for rows.Next() {
		var k defKey
		if err := rows.Scan(&k.tenant, &k.id); err != nil {
			rows.Close()
			return 0, err
		}
		defs = append(defs, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var total int64
	for _, d := range defs {
		for {
			tag, err := pool.Exec(ctx, `
				DELETE FROM core_ingestion.rollup_histograms
				WHERE ctid IN (
					SELECT ctid FROM core_ingestion.rollup_histograms
					WHERE tenant_id = $1 AND definition_id = $2 AND bucket_start < $3
					LIMIT 10000
				)`, d.tenant, d.id, cutoff)
			if err != nil {
				return total, err
			}
			total += tag.RowsAffected()
			if tag.RowsAffected() < 10000 {
				break
			}
		}
	}
	return total, nil
}

// PruneExpiredRollupBuckets deletes expired buckets in bounded batches (LIMIT 10000).
func PruneExpiredRollupBuckets(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var total int64
	for _, res := range ingestion.RollupResolutions {
		cutoff := now.UTC().Add(-ingestion.RollupRetentionForResolution(res))
		for {
			tag, err := pool.Exec(ctx, `
				DELETE FROM core_ingestion.rollup_buckets
				WHERE ctid IN (
					SELECT ctid
					FROM core_ingestion.rollup_buckets
					WHERE resolution = $1 AND bucket_start < $2
					LIMIT 10000
				)
			`, res, cutoff)
			if err != nil {
				return total, err
			}
			n := tag.RowsAffected()
			total += n
			if n < 10000 {
				break
			}
		}
	}
	return total, nil
}

// RevalidateRollupDefinitionsAgainstModel enforces §6.2 schema change invalidation:
// disables definitions whose (table_name, group_field, time_field, value_field) were dropped,
// archived, or retyped incompatibly, and fast-forwards model_version on unrelated model changes.
func RevalidateRollupDefinitionsAgainstModel(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
) error {
	repo := NewRollupRepository(pool)
	defs, err := repo.ListDefinitionsByTenant(ctx, model.TenantID.String())
	if err != nil {
		return err
	}
	for _, def := range defs {
		if def.Status == ingestion.RollupStatusDisabled || def.ModelVersion == model.RevisionID {
			continue
		}
		if rollupSignatureValidForModel(model, def) {
			if err := repo.FastForwardModelVersion(ctx, def.TenantID, def.ID, model.RevisionID); err != nil {
				return err
			}
		} else {
			if err := repo.UpdateDefinitionStatus(ctx, def.TenantID, def.ID, ingestion.RollupStatusDisabled, nil); err != nil {
				return err
			}
		}
		if cache != nil {
			cache.Invalidate(def.TenantID, def.TableName)
		}
	}
	return nil
}

func rollupSignatureValidForModel(model ingestion.PublishedDataModel, def ingestion.RollupDefinition) bool {
	table, ok := model.Tables[def.TableName]
	if !ok {
		return false
	}
	if _, ok := table.Fields[def.GroupField]; !ok {
		return false
	}
	if def.PartitionField != "" {
		if f, ok := table.Fields[def.PartitionField]; !ok || f.Archived {
			return false
		}
	}
	tf, ok := table.Fields[def.TimeField]
	if !ok || !isTimestampDataType(tf.DataType) {
		return false
	}
	if def.ValueType == ingestion.RollupValueTypeLookupCount {
		return def.ValueField == model.RecordLookupField
	}
	vf, ok := table.Fields[def.ValueField]
	if !ok {
		return false
	}
	dt := stringsToLowerTrim(vf.DataType)
	switch def.ValueType {
	case ingestion.RollupValueTypeInt:
		return dt == "int" || dt == "integer" || dt == "int4" || dt == "int8" || dt == "bigint"
	case ingestion.RollupValueTypeFloat:
		return dt == "float" || dt == "float8" || dt == "double precision" || dt == "numeric"
	default:
		return false
	}
}

func stringsToLowerTrim(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			out = append(out, c)
		}
	}
	return string(out)
}
