package postgres

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const DefaultRollupApplierBatchSize = 5000

type rollupBucketKey struct {
	resolution     int32
	groupValue     string
	partitionValue string
	bucketStart    time.Time
}

// rollupBucketAccum is the change to one bucket: the exclusion-adjusted
// columns (rows, value_*) and the excluded contribution (excluded_*, deltas
// flagged excluded; migration 000016). The two are kept apart so a profile
// baseline never sees excluded records while rows + excluded rows is the
// all-activity total.
type rollupBucketAccum struct {
	rows       int64
	valueCount int64
	valueSum   *big.Rat
	valueSumSq *big.Rat

	excludedRows       int64
	excludedValueCount int64
	excludedValueSum   *big.Rat
	excludedValueSumSq *big.Rat
}

func newRollupBucketAccum() *rollupBucketAccum {
	return &rollupBucketAccum{
		valueSum: new(big.Rat), valueSumSq: new(big.Rat),
		excludedValueSum: new(big.Rat), excludedValueSumSq: new(big.Rat),
	}
}

// add folds one signed contribution into the exclusion-adjusted or the
// excluded columns.
func (a *rollupBucketAccum) add(excluded bool, rows, valueCount int64, sum, sumSq *big.Rat) {
	if excluded {
		a.excludedRows += rows
		a.excludedValueCount += valueCount
		a.excludedValueSum.Add(a.excludedValueSum, sum)
		a.excludedValueSumSq.Add(a.excludedValueSumSq, sumSq)
		return
	}
	a.rows += rows
	a.valueCount += valueCount
	a.valueSum.Add(a.valueSum, sum)
	a.valueSumSq.Add(a.valueSumSq, sumSq)
}

type rollupHistogramKey struct {
	groupValue     string
	partitionValue string
	bucketStart    time.Time
	bin            int32
}

type profileEntityKey struct {
	groupValue     string
	partitionValue string
}

// ApplyRollupDeltaBatch drains up to batchSize pending deltas of a 'ready'
// rollup definition, oldest first, and folds them into buckets (see
// applyRollupDeltaBatch). It returns the number of deltas drained. Concurrent
// calls for the same definition are safe: deltas are claimed with
// FOR UPDATE SKIP LOCKED and buckets are upserted in key order.
func ApplyRollupDeltaBatch(
	ctx context.Context,
	pool *pgxpool.Pool,
	tenantID, definitionID string,
	batchSize int,
	now time.Time,
) (int, error) {
	res, err := applyRollupDeltaBatch(ctx, pool, tenantID, definitionID, applyBatchOptions{batchSize: batchSize, now: now})
	return res.drained, err
}

type applyBatchOptions struct {
	batchSize int
	// afterID claims only deltas with id > afterID. Within one pass, each
	// batch starts after the previous batch's highest id, so batches do not
	// re-walk index entries of deltas the pass already deleted (which stay in
	// the index until vacuum). Deltas with a lower id that commit later are
	// claimed by the next pass, which starts from afterID 0.
	afterID int64
	// tryLock takes a transaction-level advisory lock on the definition and
	// returns busy instead of waiting when another applier holds it, so
	// concurrent passes partition work by definition instead of contending
	// on the same bucket rows.
	tryLock bool
	now     time.Time
}

type applyBatchResult struct {
	drained int
	maxID   int64
	busy    bool
}

// rollupApplyLockKey is the advisory lock key serializing appliers of one
// definition within a pass (see applyBatchOptions.tryLock).
const rollupApplyLockKeySQL = `hashtextextended('core_ingestion.rollup_apply:' || $1::text || ':' || $2::text, 0)`

// rollupDeltaDrainSQL claims and deletes the next batch of a definition's
// pending deltas: $1 tenant, $2 definition, $3 batch size, $4 backfill
// snapshot (or NULL), $5 keyset (exclusive lower id bound). The ctid array is
// computed once (InitPlan) and the delete is a Tid Scan, whatever the
// planner estimates for the tenant (TestRollupDeltaDrainPlanIgnoresStaleStatistics).
// The outer DELETE deliberately has no tenant/definition predicate: with one,
// a stale one-row estimate makes the planner prefer an index scan over the
// definition's whole backlog filtered by ctid (linear in the backlog per
// batch). The ctids are those of rows this statement has just locked FOR
// UPDATE, so they cannot move before the delete reads them.
const rollupDeltaDrainSQL = `
		DELETE FROM core_ingestion.rollup_deltas d
		WHERE d.ctid = ANY (ARRAY(
				SELECT ctid
				FROM core_ingestion.rollup_deltas
				WHERE tenant_id = $1 AND definition_id = $2 AND id > $5
				ORDER BY id
				LIMIT $3
				FOR UPDATE SKIP LOCKED
			))
		RETURNING d.id, d.group_value, d.partition_value, d.event_time, d.d_rows, d.d_value_count, d.d_value_sum::text,
			d.d_value_sum_sq::text, d.value_bin, d.urgent, d.excluded,
			($4::pg_snapshot IS NOT NULL AND pg_visible_in_snapshot(d.xid, $4::pg_snapshot)) AS pre_snapshot
	`

// applyRollupDeltaBatch drains up to batchSize pending deltas for a 'ready'
// rollup definition, discards pre-backfill-snapshot deltas, folds across
// {900, 3600, 86400} UTC buckets, and upserts them in deterministic
// (resolution, group_value, bucket_start) order. Entities of profile
// definitions are marked dirty; deltas flagged urgent mark them urgent.
//
// The claim is planned to be independent of table statistics: the batch's
// row ids are locked in an InitPlan on the drain index and deleted by TID.
// The previous form (DELETE ... WHERE id IN (SELECT ... FOR UPDATE SKIP
// LOCKED)) was planned as a nested-loop semi join that re-ran the locking
// subquery per outer row whenever the planner estimated one row for the
// tenant, which is the case for a tenant that is not in the column
// statistics yet (a new tenant): one batch then took minutes on 30,000
// deltas (TestRollupDeltaDrainPlanIgnoresStaleStatistics).
func applyRollupDeltaBatch(
	ctx context.Context,
	pool *pgxpool.Pool,
	tenantID, definitionID string,
	opts applyBatchOptions,
) (applyBatchResult, error) {
	batchSize := opts.batchSize
	if batchSize <= 0 {
		batchSize = DefaultRollupApplierBatchSize
	}
	now := opts.now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return applyBatchResult{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if opts.tryLock {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+rollupApplyLockKeySQL+`)`, tenantID, definitionID).Scan(&locked); err != nil {
			return applyBatchResult{}, err
		}
		if !locked {
			return applyBatchResult{busy: true}, nil
		}
	}

	var status string
	var purpose string
	var valueType string
	var backfillSnapshot *string
	err = tx.QueryRow(ctx, `
		SELECT status, purpose, value_type, backfill_snapshot::text
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, definitionID).Scan(&status, &purpose, &valueType, &backfillSnapshot)
	if err != nil {
		return applyBatchResult{}, err
	}
	if status != string(ingestion.RollupStatusReady) {
		return applyBatchResult{}, nil
	}

	rows, err := tx.Query(ctx, rollupDeltaDrainSQL, tenantID, definitionID, batchSize, backfillSnapshot, opts.afterID)
	if err != nil {
		return applyBatchResult{}, err
	}

	type drainedRow struct {
		id             int64
		groupValue     string
		partitionValue string
		eventTime      time.Time
		dRows          int64
		dValueCount    int64
		dValueSum      string
		dValueSumSq    string
		valueBin       *int32
		urgent         bool
		excluded       bool
		preSnapshot    bool
	}
	var drained []drainedRow
	var maxID int64
	for rows.Next() {
		var r drainedRow
		if err := rows.Scan(&r.id, &r.groupValue, &r.partitionValue, &r.eventTime, &r.dRows, &r.dValueCount, &r.dValueSum, &r.dValueSumSq, &r.valueBin, &r.urgent, &r.excluded, &r.preSnapshot); err != nil {
			rows.Close()
			return applyBatchResult{}, err
		}
		if r.id > maxID {
			maxID = r.id
		}
		drained = append(drained, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return applyBatchResult{}, err
	}
	rows.Close()

	if len(drained) == 0 {
		return applyBatchResult{}, tx.Commit(ctx)
	}

	def := ingestion.RollupDefinition{Purpose: ingestion.RollupPurpose(purpose), ValueType: ingestion.RollupValueType(valueType)}
	isProfile := def.Purpose == ingestion.RollupPurposeProfile
	histograms := def.MaintainsHistogram()
	folded := make(map[rollupBucketKey]*rollupBucketAccum)
	hist := make(map[rollupHistogramKey]int64)
	dirty := make(map[profileEntityKey]bool) // value: urgent
	histCutoff := now.UTC().Add(-ingestion.RollupHistogramRetention)
	for _, r := range drained {
		if r.preSnapshot {
			continue
		}
		deltaSum := new(big.Rat)
		if _, ok := deltaSum.SetString(strings.TrimSpace(r.dValueSum)); !ok {
			return applyBatchResult{}, fmt.Errorf("invalid delta numeric sum %q", r.dValueSum)
		}
		deltaSumSq := new(big.Rat)
		if _, ok := deltaSumSq.SetString(strings.TrimSpace(r.dValueSumSq)); !ok {
			return applyBatchResult{}, fmt.Errorf("invalid delta numeric sum of squares %q", r.dValueSumSq)
		}
		if r.excluded && !isProfile {
			// Excluded deltas are written for profile-purpose definitions
			// only (insertRollupDeltasTx, insertCapturedRollupDeltasTx); the
			// exact Aggregator path relies on it.
			return applyBatchResult{}, fmt.Errorf("excluded rollup delta %d for %s-purpose definition %s", r.id, purpose, definitionID)
		}
		// An excluded delta changes only the excluded columns: it never
		// reaches histograms or the profile baseline, so it does not mark
		// the entity dirty.
		if isProfile && !r.excluded {
			k := profileEntityKey{groupValue: r.groupValue, partitionValue: r.partitionValue}
			dirty[k] = dirty[k] || r.urgent
		}
		if histograms && !r.excluded && r.valueBin != nil && !r.eventTime.UTC().Before(histCutoff) {
			hk := rollupHistogramKey{
				groupValue:     r.groupValue,
				partitionValue: r.partitionValue,
				bucketStart:    ingestion.AlignRollupBucketUTC(r.eventTime, ingestion.RollupResolution1d),
				bin:            *r.valueBin,
			}
			hist[hk] += r.dValueCount
		}
		for _, res := range ingestion.RollupResolutions {
			retention := ingestion.RollupRetentionForResolution(res)
			if retention > 0 && r.eventTime.UTC().Before(now.UTC().Add(-retention)) {
				continue
			}
			bucketStart := ingestion.AlignRollupBucketUTC(r.eventTime, res)
			key := rollupBucketKey{
				resolution:     res,
				groupValue:     r.groupValue,
				partitionValue: r.partitionValue,
				bucketStart:    bucketStart,
			}
			acc := folded[key]
			if acc == nil {
				acc = newRollupBucketAccum()
				folded[key] = acc
			}
			acc.add(r.excluded, r.dRows, r.dValueCount, deltaSum, deltaSumSq)
		}
	}

	if len(folded) > 0 {
		keys := make([]rollupBucketKey, 0, len(folded))
		for k := range folded {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].resolution != keys[j].resolution {
				return keys[i].resolution < keys[j].resolution
			}
			if keys[i].groupValue != keys[j].groupValue {
				return keys[i].groupValue < keys[j].groupValue
			}
			if !keys[i].bucketStart.Equal(keys[j].bucketStart) {
				return keys[i].bucketStart.Before(keys[j].bucketStart)
			}
			return keys[i].partitionValue < keys[j].partitionValue
		})

		if err := upsertRollupBucketsTx(ctx, tx, tenantID, definitionID, keys, folded); err != nil {
			return applyBatchResult{}, err
		}
	}
	if len(hist) > 0 {
		if err := upsertRollupHistogramsTx(ctx, tx, tenantID, definitionID, hist); err != nil {
			return applyBatchResult{}, err
		}
	}
	if len(dirty) > 0 {
		if err := markProfileEntitiesDirtyTx(ctx, tx, tenantID, definitionID, dirty); err != nil {
			return applyBatchResult{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return applyBatchResult{}, err
	}
	return applyBatchResult{drained: len(drained), maxID: maxID}, nil
}

// rollupBucketUpsertSQL adds folded changes to buckets: $1 tenant, $2
// definition, $3-$6 keys, $7-$10 exclusion-adjusted changes, $11-$14 excluded
// changes. last_changed_at becomes the transaction start time on any change,
// including a pure move between the exclusion-adjusted and the excluded
// columns (a training exclusion applied or reversed), which leaves the
// all-activity total unchanged: a revision poller re-reads such a bucket and
// finds the same all-activity value, which is safe.
const rollupBucketUpsertSQL = `
			INSERT INTO core_ingestion.rollup_buckets (
				tenant_id, definition_id, resolution, group_value, bucket_start, partition_value,
				rows, value_count, value_sum, value_sum_sq,
				excluded_rows, excluded_value_count, excluded_value_sum, excluded_value_sum_sq
			)
			SELECT $1::uuid, $2::uuid, t.resolution, t.group_value, t.bucket_start, t.partition_value,
				t.rows, t.value_count, t.value_sum, t.value_sum_sq,
				t.x_rows, t.x_value_count, t.x_value_sum, t.x_value_sum_sq
			FROM unnest($3::integer[], $4::text[], $5::timestamptz[], $6::text[],
				$7::bigint[], $8::bigint[], $9::numeric[], $10::numeric[],
				$11::bigint[], $12::bigint[], $13::numeric[], $14::numeric[]) WITH ORDINALITY
				AS t(resolution, group_value, bucket_start, partition_value, rows, value_count, value_sum, value_sum_sq,
					x_rows, x_value_count, x_value_sum, x_value_sum_sq, ord)
			ORDER BY t.ord
			ON CONFLICT (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value)
			DO UPDATE SET
				rows = core_ingestion.rollup_buckets.rows + EXCLUDED.rows,
				value_count = core_ingestion.rollup_buckets.value_count + EXCLUDED.value_count,
				value_sum = core_ingestion.rollup_buckets.value_sum + EXCLUDED.value_sum,
				value_sum_sq = core_ingestion.rollup_buckets.value_sum_sq + EXCLUDED.value_sum_sq,
				excluded_rows = core_ingestion.rollup_buckets.excluded_rows + EXCLUDED.excluded_rows,
				excluded_value_count = core_ingestion.rollup_buckets.excluded_value_count + EXCLUDED.excluded_value_count,
				excluded_value_sum = core_ingestion.rollup_buckets.excluded_value_sum + EXCLUDED.excluded_value_sum,
				excluded_value_sum_sq = core_ingestion.rollup_buckets.excluded_value_sum_sq + EXCLUDED.excluded_value_sum_sq,
				last_changed_at = now()
		`

// rollupBucketUpsertBaselineSQL is rollupBucketUpsertSQL for chunks without
// any excluded change (every aggregate-purpose batch, and most profile
// batches): it leaves the excluded columns alone, which keeps the statement
// as cheap as before migration 000016 (the full statement costs about 12%
// more per 5,000 buckets, TestRollupBucketUpsertAllActivityCost). Arguments
// are the first ten of rollupBucketUpsertSQL.
const rollupBucketUpsertBaselineSQL = `
			INSERT INTO core_ingestion.rollup_buckets (
				tenant_id, definition_id, resolution, group_value, bucket_start, partition_value,
				rows, value_count, value_sum, value_sum_sq
			)
			SELECT $1::uuid, $2::uuid, t.resolution, t.group_value, t.bucket_start, t.partition_value,
				t.rows, t.value_count, t.value_sum, t.value_sum_sq
			FROM unnest($3::integer[], $4::text[], $5::timestamptz[], $6::text[],
				$7::bigint[], $8::bigint[], $9::numeric[], $10::numeric[]) WITH ORDINALITY
				AS t(resolution, group_value, bucket_start, partition_value, rows, value_count, value_sum, value_sum_sq, ord)
			ORDER BY t.ord
			ON CONFLICT (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value)
			DO UPDATE SET
				rows = core_ingestion.rollup_buckets.rows + EXCLUDED.rows,
				value_count = core_ingestion.rollup_buckets.value_count + EXCLUDED.value_count,
				value_sum = core_ingestion.rollup_buckets.value_sum + EXCLUDED.value_sum,
				value_sum_sq = core_ingestion.rollup_buckets.value_sum_sq + EXCLUDED.value_sum_sq,
				last_changed_at = now()
		`

// upsertRollupBucketsTx adds folded deltas to buckets and sets last_changed_at
// to the transaction start time (a new row takes the column default, also
// now()). keys must already be in primary-key order so concurrent appliers
// lock rows consistently.
func upsertRollupBucketsTx(
	ctx context.Context,
	tx pgx.Tx,
	tenantID, definitionID string,
	keys []rollupBucketKey,
	folded map[rollupBucketKey]*rollupBucketAccum,
) error {
	const chunkSize = 5000
	for start := 0; start < len(keys); start += chunkSize {
		end := min(start+chunkSize, len(keys))
		chunk := keys[start:end]
		args := rollupBucketUpsertArgs(tenantID, definitionID, chunk, folded)
		stmt := rollupBucketUpsertSQL
		if !anyExcludedChange(chunk, folded) {
			stmt, args = rollupBucketUpsertBaselineSQL, args[:10]
		}
		if _, err := tx.Exec(ctx, stmt, args...); err != nil {
			return err
		}
	}
	return nil
}

func anyExcludedChange(chunk []rollupBucketKey, folded map[rollupBucketKey]*rollupBucketAccum) bool {
	for _, k := range chunk {
		a := folded[k]
		if a.excludedRows != 0 || a.excludedValueCount != 0 || a.excludedValueSum.Sign() != 0 || a.excludedValueSumSq.Sign() != 0 {
			return true
		}
	}
	return false
}

func rollupBucketUpsertArgs(tenantID, definitionID string, chunk []rollupBucketKey, folded map[rollupBucketKey]*rollupBucketAccum) []any {
	n := len(chunk)
	resolutions := make([]int32, n)
	groups := make([]string, n)
	partitions := make([]string, n)
	starts := make([]time.Time, n)
	rowsArr := make([]int64, n)
	vcs := make([]int64, n)
	sums := make([]string, n)
	sumSqs := make([]string, n)
	xRows := make([]int64, n)
	xVCs := make([]int64, n)
	xSums := make([]string, n)
	xSumSqs := make([]string, n)
	for i, k := range chunk {
		acc := folded[k]
		resolutions[i] = k.resolution
		groups[i] = k.groupValue
		partitions[i] = k.partitionValue
		starts[i] = k.bucketStart.UTC()
		rowsArr[i] = acc.rows
		vcs[i] = acc.valueCount
		sums[i] = formatBigRatNumeric(acc.valueSum)
		sumSqs[i] = formatBigRatNumeric(acc.valueSumSq)
		xRows[i] = acc.excludedRows
		xVCs[i] = acc.excludedValueCount
		xSums[i] = formatBigRatNumeric(acc.excludedValueSum)
		xSumSqs[i] = formatBigRatNumeric(acc.excludedValueSumSq)
	}
	return []any{tenantID, definitionID, resolutions, groups, starts, partitions, rowsArr, vcs, sums, sumSqs, xRows, xVCs, xSums, xSumSqs}
}

// upsertRollupHistogramsTx adds signed bin counts in primary-key order.
func upsertRollupHistogramsTx(ctx context.Context, tx pgx.Tx, tenantID, definitionID string, hist map[rollupHistogramKey]int64) error {
	keys := make([]rollupHistogramKey, 0, len(hist))
	for k, v := range hist {
		if v != 0 {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.groupValue != b.groupValue {
			return a.groupValue < b.groupValue
		}
		if a.partitionValue != b.partitionValue {
			return a.partitionValue < b.partitionValue
		}
		if !a.bucketStart.Equal(b.bucketStart) {
			return a.bucketStart.Before(b.bucketStart)
		}
		return a.bin < b.bin
	})
	n := len(keys)
	groups, partitions := make([]string, n), make([]string, n)
	starts := make([]time.Time, n)
	bins := make([]int32, n)
	counts := make([]int64, n)
	for i, k := range keys {
		groups[i], partitions[i], starts[i], bins[i], counts[i] = k.groupValue, k.partitionValue, k.bucketStart.UTC(), k.bin, hist[k]
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core_ingestion.rollup_histograms (tenant_id, definition_id, group_value, partition_value, bucket_start, bin, count)
		SELECT $1::uuid, $2::uuid, t.group_value, t.partition_value, t.bucket_start, t.bin, t.count
		FROM unnest($3::text[], $4::text[], $5::timestamptz[], $6::integer[], $7::bigint[]) WITH ORDINALITY
			AS t(group_value, partition_value, bucket_start, bin, count, ord)
		ORDER BY t.ord
		ON CONFLICT (tenant_id, definition_id, group_value, partition_value, bucket_start, bin)
		DO UPDATE SET count = core_ingestion.rollup_histograms.count + EXCLUDED.count
	`, tenantID, definitionID, groups, partitions, starts, bins, counts)
	return err
}

// markProfileEntitiesDirtyTx records that these entities changed so the next
// profile refresh recomputes them. A fresh mark replaces the old one so a
// refresh that read the old mark cannot clear the newer change.
//
// urgent (the map value) marks the entity for the urgent profile refresh. An
// urgent mark stays urgent until a refresh consumes the mark.
func markProfileEntitiesDirtyTx(ctx context.Context, tx pgx.Tx, tenantID, definitionID string, dirty map[profileEntityKey]bool) error {
	keys := make([]profileEntityKey, 0, len(dirty))
	for k := range dirty {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].groupValue != keys[j].groupValue {
			return keys[i].groupValue < keys[j].groupValue
		}
		return keys[i].partitionValue < keys[j].partitionValue
	})
	groups, partitions := make([]string, len(keys)), make([]string, len(keys))
	urgent := make([]bool, len(keys))
	for i, k := range keys {
		groups[i], partitions[i], urgent[i] = k.groupValue, k.partitionValue, dirty[k]
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core_ingestion.profile_dirty_entities AS p (tenant_id, definition_id, group_value, partition_value, urgent)
		SELECT $1::uuid, $2::uuid, t.group_value, t.partition_value, t.urgent
		FROM unnest($3::text[], $4::text[], $5::boolean[]) WITH ORDINALITY AS t(group_value, partition_value, urgent, ord)
		ORDER BY t.ord
		ON CONFLICT (tenant_id, definition_id, group_value, partition_value)
		DO UPDATE SET mark = nextval('core_ingestion.profile_dirty_mark_seq'), urgent = p.urgent OR EXCLUDED.urgent
	`, tenantID, definitionID, groups, partitions, urgent)
	return err
}

func formatBigRatNumeric(r *big.Rat) string {
	if r == nil || r.Sign() == 0 {
		return "0"
	}
	if r.IsInt() {
		return r.Num().String()
	}
	return r.FloatString(18)
}
