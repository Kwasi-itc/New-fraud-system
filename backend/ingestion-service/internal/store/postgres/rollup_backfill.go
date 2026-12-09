package postgres

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Rollup backfill: a resumable, chunked, race-free rebuild of one
// definition's buckets and histograms from the tenant table.
//
// A run has three phases.
//
// Start (startRollupBackfillRun):
//  1. Reset the definition to 'capturing' (the applier stays paused while the
//     status is not 'ready'), stamp a new backfill_run_id (the fence) and
//     clear the previous run's progress.
//  2. Wait for the definition-cache TTL barrier across ingestion replicas,
//     then until pg_snapshot_xmin(pg_current_snapshot()) passes the xid taken
//     after it, so every writer that might not capture deltas has finished.
//  3. In one fenced transaction: status 'backfilling', delete the
//     definition's buckets, histograms and old chunks, clear the
//     all-activity marker (all_activity_from), record S0 =
//     pg_current_snapshot() (backfill_snapshot) and the run's reference time
//     (backfill_as_of), and delete every pending delta visible in S0: its
//     effect is in the table as seen by S0 and by every later snapshot.
//
// Chunks (rollupBackfillChunk), each one short REPEATABLE READ transaction:
// lock the definition row (fence: same run id, status 'backfilling'), read
// the next ChunkRows records after backfill_cursor in record lookup key
// order, add their per-resolution buckets and histogram bins, record the
// chunk (its upper key and its snapshot Si) in rollup_backfill_chunks, and
// advance the cursor and counters. A crash loses at most the uncommitted
// chunk; the next call resumes from the cursor.
//
// Finish (finishRollupBackfillRun), one transaction: delete each pending
// delta whose transaction is visible in the snapshot of the chunk that read
// its record (the chunk with the smallest hi_key >= the delta's
// source_object_id), drop the run's chunk rows and flip the definition to
// 'ready'. A delta for a record is either visible in that chunk's snapshot
// (the chunk read the record's state including it: deleted) or not (the
// chunk read the state before it, or no chunk read the record: kept and
// applied by the applier), so no change is counted twice or lost. An update
// moving a record between groups emits two deltas for the same record and is
// judged against the same snapshot. Excluded deltas (000016) are judged the
// same way: a chunk reads the record and its covers in one snapshot, so it
// classifies the record as covered or not exactly as the deltas visible in
// that snapshot left it; the training exclusion consumer writes each
// retraction or re-add together with its excluded mirror in one statement,
// so both are visible in a snapshot or neither. A delta without a source record (written
// by an ingestion binary older than migration 000014 after S0) cannot be
// attributed: the run is restarted from step 1 (ErrRollupBackfillRestarted).
//
// Every write after step 1 is fenced by the run id stamped in step 1
// (backfillFence): if another run of the same definition starts, or the
// definition is disabled, this run's remaining writes fail with
// ErrRollupBackfillSuperseded instead of adding to the newer run's buckets
// or flipping a disabled definition back to 'ready'. Two executors of the
// same run serialise on the definition row lock taken by every chunk; the
// later one fails with a serialization error and stops
// (ErrRollupBackfillBusy), so a chunk is never applied twice. Callers
// additionally hold a per-definition session advisory lock so that two
// executors normally never overlap.

// RollupBackfillOptions bound one backfill call. Zero values take defaults.
type RollupBackfillOptions struct {
	// ChunkRows is the number of records read per chunk transaction.
	ChunkRows int
	// MaxDuration stops the call after the chunk that crosses it (at least
	// one chunk always runs); zero runs the backfill to completion. The run
	// keeps its progress and the next call resumes it.
	MaxDuration time.Duration
	// CacheBarrierWait must exceed the definition-cache TTL of every
	// ingestion replica (used when a call starts a new run).
	CacheBarrierWait time.Duration
	// Now is the reference time of a new run (bucket retention cutoffs) and of
	// the final profile dirty marking. Zero means the current time.
	Now time.Time
	// ChunkStatementTimeout bounds each statement of a chunk transaction.
	ChunkStatementTimeout time.Duration

	// afterChunk is a test hook called after each committed chunk; returning
	// an error stops the call as an interruption would.
	afterChunk func(chunk int) error
	// beforeChunkCommit is a test hook called after a chunk's writes and
	// before its commit; returning an error rolls the chunk back.
	beforeChunkCommit func() error
}

const (
	DefaultRollupBackfillChunkRows             = 5000
	DefaultRollupBackfillChunkStatementTimeout = 2 * time.Minute
	rollupBackfillLockTimeout                  = 5 * time.Second
	rollupBackfillChunkAttempts                = 3
)

func (o RollupBackfillOptions) withDefaults() RollupBackfillOptions {
	if o.ChunkRows <= 0 {
		o.ChunkRows = DefaultRollupBackfillChunkRows
	}
	if o.ChunkStatementTimeout <= 0 {
		o.ChunkStatementTimeout = DefaultRollupBackfillChunkStatementTimeout
	}
	if o.Now.IsZero() {
		o.Now = time.Now().UTC()
	}
	return o
}

// RollupBackfillResult reports one backfill call.
type RollupBackfillResult struct {
	// Started is true when the call started a new run (otherwise it resumed).
	Started bool
	// Done is true when the definition became 'ready' in this call.
	Done     bool
	Chunks   int
	RowsRead int64
}

var (
	// ErrRollupBackfillBusy is returned when another executor is advancing
	// the same run (it committed a chunk after this executor's chunk
	// transaction began). This executor stops; the other continues.
	ErrRollupBackfillBusy = errors.New("rollup backfill run is being advanced by another executor")
	// ErrRollupBackfillRestarted is returned when the run found pending
	// deltas without a source record (an older ingestion binary is still
	// writing) and was reset to start again from scratch.
	ErrRollupBackfillRestarted = errors.New("rollup backfill restarted: pending deltas without a source record")
)

// RunRollupBackfill starts a new backfill run of the definition (superseding
// any run in progress) and runs it to completion.
func RunRollupBackfill(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
	tenantID, definitionID string,
	cacheBarrierWait time.Duration,
	now time.Time,
) error {
	_, err := runRollupBackfill(ctx, pool, cache, model, tenantID, definitionID,
		RollupBackfillOptions{CacheBarrierWait: cacheBarrierWait, Now: now}, true)
	return err
}

// ContinueRollupBackfill resumes the definition's backfill run from its last
// committed chunk, or starts a new run when there is none to resume (status
// 'capturing', or a run left by an older binary), and advances it within
// opts.MaxDuration. A 'ready' or 'disabled' definition is left alone.
func ContinueRollupBackfill(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
	tenantID, definitionID string,
	opts RollupBackfillOptions,
) (RollupBackfillResult, error) {
	return runRollupBackfill(ctx, pool, cache, model, tenantID, definitionID, opts, false)
}

type rollupBackfillRunState struct {
	status   string
	runID    *uuid.UUID
	asOf     *time.Time
	snapshot *string
}

func loadRollupBackfillRunState(ctx context.Context, pool *pgxpool.Pool, tenantID, definitionID string) (rollupBackfillRunState, error) {
	var st rollupBackfillRunState
	err := pool.QueryRow(ctx, `
		SELECT status, backfill_run_id, backfill_as_of, backfill_snapshot::text
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2`, tenantID, definitionID).Scan(&st.status, &st.runID, &st.asOf, &st.snapshot)
	return st, err
}

func runRollupBackfill(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
	tenantID, definitionID string,
	opts RollupBackfillOptions,
	fresh bool,
) (RollupBackfillResult, error) {
	opts = opts.withDefaults()
	var res RollupBackfillResult
	repo := NewRollupRepository(pool)
	def, err := repo.GetDefinition(ctx, tenantID, definitionID)
	if err != nil {
		return res, err
	}
	var fence backfillFence
	if !fresh {
		st, err := loadRollupBackfillRunState(ctx, pool, tenantID, definitionID)
		if err != nil {
			return res, err
		}
		switch {
		case st.status == string(ingestion.RollupStatusReady) || st.status == string(ingestion.RollupStatusDisabled):
			return res, nil
		case st.status == string(ingestion.RollupStatusBackfilling) && st.runID != nil && st.asOf != nil && st.snapshot != nil:
			fence = backfillFence{tenantID: tenantID, definitionID: definitionID, runID: *st.runID}
		default:
			fresh = true
		}
	}
	if fresh {
		f, err := startRollupBackfillRun(ctx, pool, cache, model, def, opts)
		if err != nil {
			return res, err
		}
		fence = f
		res.Started = true
	}

	q, err := newRollupChunkQueries(model, def)
	if err != nil {
		return res, err
	}
	started := time.Now()
	for {
		if opts.MaxDuration > 0 && res.Chunks > 0 && time.Since(started) >= opts.MaxDuration {
			return res, nil
		}
		n, err := runRollupBackfillChunkWithRetry(ctx, pool, fence, def, q, opts)
		if err != nil {
			return res, err
		}
		if n > 0 {
			res.Chunks++
			res.RowsRead += n
			if opts.afterChunk != nil {
				if err := opts.afterChunk(res.Chunks); err != nil {
					return res, err
				}
			}
		}
		if n < int64(opts.ChunkRows) {
			break
		}
	}
	if err := finishRollupBackfillRun(ctx, pool, cache, def, fence, opts.Now); err != nil {
		return res, err
	}
	res.Done = true
	return res, nil
}

// startRollupBackfillRun runs steps 1-3 of a new run and returns its fence.
func startRollupBackfillRun(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *RollupDefinitionCache,
	model ingestion.PublishedDataModel,
	def ingestion.RollupDefinition,
	opts RollupBackfillOptions,
) (backfillFence, error) {
	tenantID, definitionID := def.TenantID, def.ID
	repo := NewRollupRepository(pool)
	fence := backfillFence{tenantID: tenantID, definitionID: definitionID, runID: uuid.New()}
	if err := repo.ResetDefinitionToCapturing(ctx, tenantID, definitionID, fence.runID); err != nil {
		return fence, err
	}
	if cache != nil {
		cache.Invalidate(tenantID, def.TableName)
	}
	if opts.CacheBarrierWait > 0 {
		select {
		case <-ctx.Done():
			return fence, ctx.Err()
		case <-time.After(opts.CacheBarrierWait):
		}
	}

	// Barrier: wait until pg_snapshot_xmin(pg_current_snapshot()) >= xidAtExpiry.
	var xidAtExpiry uint64
	if err := pool.QueryRow(ctx, `SELECT pg_current_xact_id()::text::bigint`).Scan(&xidAtExpiry); err != nil {
		return fence, err
	}
	for {
		var xmin uint64
		if err := pool.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint`).Scan(&xmin); err != nil {
			return fence, err
		}
		if xmin >= xidAtExpiry {
			break
		}
		select {
		case <-ctx.Done():
			return fence, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}

	// Every writer now captures for this definition, so creates in its table
	// are checked against active period exclusions at ingest time. Records
	// created earlier, while the table may have had no profile definition (and
	// so no ingest-time check), are covered by re-running the expansion of
	// the table's active period exclusions (training_exclusion_consumer.go).
	if def.ExcludedFromTraining() {
		if err := requeuePeriodExpansions(ctx, pool, tenantID, def.TableName); err != nil {
			return fence, err
		}
	}

	qualifiedTable := sanitizeIdentifier(schemaNameForModel(model), def.TableName)
	var estimate *int64
	if err := pool.QueryRow(ctx, `
		SELECT CASE WHEN c.reltuples < 0 THEN NULL ELSE c.reltuples::bigint END
		FROM pg_class c WHERE c.oid = to_regclass($1)`, qualifiedTable).Scan(&estimate); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fence, err
	}

	// Step 3: 'backfilling', S0, clear the previous contents and the pending
	// deltas S0 already reflects, in one fenced transaction. The rebuilt
	// buckets carry the complete excluded contribution, so the all-activity
	// completeness marker is cleared in the same transaction.
	err := fence.write(ctx, pool, "capturing", func(tx pgx.Tx) error {
		var s0 string
		if err := tx.QueryRow(ctx, `
			UPDATE core_ingestion.rollup_definitions
			SET status = 'backfilling', backfill_snapshot = pg_current_snapshot(), backfill_as_of = $3,
				backfill_started_at = clock_timestamp(), backfill_rows_estimate = $4, updated_at = NOW(),
				all_activity_from = NULL
			WHERE tenant_id = $1 AND id = $2
			RETURNING backfill_snapshot::text`, tenantID, definitionID, opts.Now.UTC(), estimate).Scan(&s0); err != nil {
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM core_ingestion.rollup_buckets WHERE tenant_id = $1 AND definition_id = $2`,
			`DELETE FROM core_ingestion.rollup_histograms WHERE tenant_id = $1 AND definition_id = $2`,
			`DELETE FROM core_ingestion.rollup_backfill_chunks WHERE tenant_id = $1 AND definition_id = $2`,
		} {
			if _, err := tx.Exec(ctx, stmt, tenantID, definitionID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, rollupBackfillDeleteS0DeltasSQL, tenantID, definitionID, s0)
		return err
	})
	return fence, err
}

// rollupBackfillDeleteS0DeltasSQL deletes the pending deltas a run's start
// snapshot S0 already reflects.
const rollupBackfillDeleteS0DeltasSQL = `
	DELETE FROM core_ingestion.rollup_deltas
	WHERE tenant_id = $1 AND definition_id = $2
		AND pg_visible_in_snapshot(xid, $3::pg_snapshot)`

// rollupChunkQueries are the per-definition statements of a chunk.
type rollupChunkQueries struct {
	boundsFirst, boundsNext string
	// buckets[i] / histogram are indexed by [0] first chunk, [1] later chunk.
	buckets   [2][]string
	histogram [2]string
	excluded  bool
}

// newRollupChunkQueries builds a chunk's statements. Records are visited in
// order of the record lookup key read as text (the key ingest captures as a
// delta's source_object_id), which the lookup field's unique index serves.
// Bucket statements take $1 resolution seconds, $2 retention cutoff, $3 low
// key (later chunks only, exclusive), $4 high key (inclusive) and, for
// profile-purpose definitions, $5 tenant and $6 table for the cover probe;
// histogram statements take $1 cutoff, $2 low key, $3 high key, $4 tenant,
// $5 table. Unused low-key parameters are passed as NULL.
//
// Bucket rows carry a final boolean column ex: for profile-purpose
// definitions the records are grouped by whether a training exclusion covers
// them, and covered records go to the excluded_* columns (the all-activity
// complement, migration 000016) instead of being left out; for other
// definitions ex is always false. Histograms keep the anti-join: excluded
// records never enter them.
func newRollupChunkQueries(model ingestion.PublishedDataModel, def ingestion.RollupDefinition) (rollupChunkQueries, error) {
	if model.RecordLookupField == "" {
		return rollupChunkQueries{}, errors.New("published model has no record lookup field")
	}
	qualifiedTable := sanitizeIdentifier(schemaNameForModel(model), def.TableName)
	key := qualifiedTable + "." + sanitizeIdentifier(model.RecordLookupField) + "::text"
	cols := rollupSourceColumns(def)
	q := rollupChunkQueries{excluded: def.ExcludedFromTraining()}
	q.boundsFirst = fmt.Sprintf(`
		SELECT max(k), count(*) FROM (
			SELECT %[1]s AS k FROM %[2]s ORDER BY %[1]s LIMIT $1) s`, key, qualifiedTable)
	q.boundsNext = fmt.Sprintf(`
		SELECT max(k), count(*) FROM (
			SELECT %[1]s AS k FROM %[2]s WHERE %[1]s > $1::text ORDER BY %[1]s LIMIT $2) s`, key, qualifiedTable)
	ranges := [2]func(lo, hi int) string{
		func(_, hi int) string { return fmt.Sprintf("($%d::text IS NULL) AND %s <= $%d::text", hi-1, key, hi) },
		func(lo, hi int) string { return fmt.Sprintf("%s > $%d::text AND %s <= $%d::text", key, lo, key, hi) },
	}
	for i, rng := range ranges {
		for range ingestion.RollupResolutions {
			q.buckets[i] = append(q.buckets[i], fmt.Sprintf(`
				SELECT %s::text AS gv,
					%s AS pv,
					date_bin(make_interval(secs => $1::int), %s, TIMESTAMPTZ '2000-01-01 00:00:00+00') AS bstart,
					COUNT(*)::bigint AS rows,
					COUNT(%s)::bigint AS vc,
					%s::text AS vs,
					%s::text AS vss,
					%s AS ex
				FROM %s
				WHERE %s AND %s IS NOT NULL AND %s IS NOT NULL AND %s >= $2
				GROUP BY 1, 2, 3, 8`,
				cols.group, cols.partition, cols.time, cols.value, cols.sumExpr, cols.sumSqExpr,
				exclusionCoveredSQL(def, model.RecordLookupField, qualifiedTable, 5, 6),
				qualifiedTable, rng(3, 4), cols.group, cols.time, cols.time))
		}
		if def.MaintainsHistogram() {
			q.histogram[i] = fmt.Sprintf(`
				SELECT %s::text AS gv,
					%s AS pv,
					date_bin(INTERVAL '1 day', %s, TIMESTAMPTZ '2000-01-01 00:00:00+00') AS bstart,
					core_ingestion.rollup_histogram_bin_v1(%s::double precision) AS bin,
					COUNT(*)::bigint AS n
				FROM %s
				WHERE %s AND %s IS NOT NULL AND %s IS NOT NULL AND %s IS NOT NULL AND %s >= $1%s
				GROUP BY 1, 2, 3, 4`,
				cols.group, cols.partition, cols.time, cols.value,
				qualifiedTable, rng(2, 3), cols.group, cols.time, cols.value, cols.time,
				exclusionAntiJoinSQL(def, model.RecordLookupField, qualifiedTable, 4, 5))
		}
	}
	return q, nil
}

func runRollupBackfillChunkWithRetry(ctx context.Context, pool *pgxpool.Pool, fence backfillFence, def ingestion.RollupDefinition, q rollupChunkQueries, opts RollupBackfillOptions) (int64, error) {
	var lastErr error
	for attempt := 0; attempt < rollupBackfillChunkAttempts; attempt++ {
		n, err := rollupBackfillChunk(ctx, pool, fence, def, q, opts)
		if err == nil || !isRetryableChunkError(err) {
			return n, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 50 * time.Millisecond):
		}
	}
	if isSerializationFailure(lastErr) {
		// Still conflicting: another executor keeps advancing the run, or
		// the definition row keeps changing; leave it to the next call.
		return 0, ErrRollupBackfillBusy
	}
	return 0, lastErr
}

func isSerializationFailure(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40001"
}

func isRetryableChunkError(err error) bool {
	return isSerializationFailure(err) || isLockNotAvailable(err)
}

// rollupBackfillChunk reads and writes one chunk in one REPEATABLE READ
// transaction and returns the number of records it read (0: the scan is
// complete).
func rollupBackfillChunk(ctx context.Context, pool *pgxpool.Pool, fence backfillFence, def ingestion.RollupDefinition, q rollupChunkQueries, opts RollupBackfillOptions) (int64, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", opts.ChunkStatementTimeout.Milliseconds())); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", rollupBackfillLockTimeout.Milliseconds())); err != nil {
		return 0, err
	}
	// The snapshot is taken by the first statement above; locking the row
	// here fails with a serialization error if another transaction (a chunk
	// of another executor, a reset or a disable) changed it since.
	var cursor *string
	var asOf time.Time
	err = tx.QueryRow(ctx, `
		SELECT backfill_cursor, backfill_as_of FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2 AND backfill_run_id = $3 AND status = 'backfilling'
		FOR NO KEY UPDATE`, fence.tenantID, fence.definitionID, fence.runID).Scan(&cursor, &asOf)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrRollupBackfillSuperseded
	}
	if err != nil {
		return 0, err
	}

	var hi *string
	var n int64
	variant := 0
	if cursor == nil {
		err = tx.QueryRow(ctx, q.boundsFirst, opts.ChunkRows).Scan(&hi, &n)
	} else {
		variant = 1
		err = tx.QueryRow(ctx, q.boundsNext, *cursor, opts.ChunkRows).Scan(&hi, &n)
	}
	if err != nil {
		return 0, err
	}
	if n == 0 || hi == nil {
		return 0, tx.Commit(ctx)
	}

	var keys []rollupBucketKey
	folded := map[rollupBucketKey]*rollupBucketAccum{}
	for i, res := range ingestion.RollupResolutions {
		args := []any{int(res), asOf.UTC().Add(-ingestion.RollupRetentionForResolution(res)), cursor, *hi}
		if q.excluded {
			args = append(args, fence.tenantID, def.TableName)
		}
		if err := collectChunkBuckets(ctx, tx, q.buckets[variant][i], args, res, &keys, folded); err != nil {
			return 0, err
		}
	}
	if err := upsertRollupBucketsTx(ctx, tx, fence.tenantID, fence.definitionID, keys, folded); err != nil {
		return 0, err
	}
	if q.histogram[variant] != "" {
		args := []any{asOf.UTC().Add(-ingestion.RollupHistogramRetention), cursor, *hi}
		if q.excluded {
			args = append(args, fence.tenantID, def.TableName)
		}
		hist, err := collectChunkHistogram(ctx, tx, q.histogram[variant], args)
		if err != nil {
			return 0, err
		}
		if err := upsertRollupHistogramsTx(ctx, tx, fence.tenantID, fence.definitionID, hist); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO core_ingestion.rollup_backfill_chunks (tenant_id, definition_id, run_id, hi_key, snapshot, rows_read)
		VALUES ($1, $2, $3, $4, pg_current_snapshot(), $5)`, fence.tenantID, fence.definitionID, fence.runID, *hi, n); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_ingestion.rollup_definitions
		SET backfill_cursor = $3, backfill_rows_scanned = backfill_rows_scanned + $4,
			backfill_chunks = backfill_chunks + 1, backfill_updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id = $2`, fence.tenantID, fence.definitionID, *hi, n); err != nil {
		return 0, err
	}
	if opts.beforeChunkCommit != nil {
		if err := opts.beforeChunkCommit(); err != nil {
			return 0, err
		}
	}
	return n, tx.Commit(ctx)
}

func collectChunkBuckets(ctx context.Context, tx pgx.Tx, query string, args []any, res int32, keys *[]rollupBucketKey, folded map[rollupBucketKey]*rollupBucketAccum) error {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var gv, pv, vs, vss string
		var bstart time.Time
		var nRows, vc int64
		var excluded bool
		if err := rows.Scan(&gv, &pv, &bstart, &nRows, &vc, &vs, &vss, &excluded); err != nil {
			return err
		}
		sum, ok1 := new(big.Rat).SetString(vs)
		sumSq, ok2 := new(big.Rat).SetString(vss)
		if !ok1 || !ok2 {
			return fmt.Errorf("invalid backfill numeric (%q, %q)", vs, vss)
		}
		k := rollupBucketKey{resolution: res, groupValue: gv, partitionValue: pv, bucketStart: bstart.UTC()}
		acc := folded[k]
		if acc == nil {
			// A bucket appears at most twice (covered and uncovered records).
			acc = newRollupBucketAccum()
			folded[k] = acc
			*keys = append(*keys, k)
		}
		acc.add(excluded, nRows, vc, sum, sumSq)
	}
	return rows.Err()
}

func collectChunkHistogram(ctx context.Context, tx pgx.Tx, query string, args []any) (map[rollupHistogramKey]int64, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[rollupHistogramKey]int64{}
	for rows.Next() {
		var k rollupHistogramKey
		var n int64
		if err := rows.Scan(&k.groupValue, &k.partitionValue, &k.bucketStart, &k.bin, &n); err != nil {
			return nil, err
		}
		k.bucketStart = k.bucketStart.UTC()
		out[k] = n
	}
	return out, rows.Err()
}

// rollupBackfillUnattributedDeltasSQL finds a pending delta without a source
// record (pre-000014 binary); the partial rollup_deltas_unattributed_idx
// (000015) holds only such deltas, so this is a probe of a normally empty
// index.
const rollupBackfillUnattributedDeltasSQL = `
	SELECT EXISTS (
		SELECT 1 FROM core_ingestion.rollup_deltas
		WHERE tenant_id = $1 AND definition_id = $2 AND source_object_id IS NULL)`

// rollupBackfillReconcileDeltasSQL deletes the pending deltas the chunk that
// read their record already counted. The chunk of a record is the one with
// the smallest hi_key at or above its key (a primary-key probe per delta); a
// record beyond the last chunk was read by no chunk and keeps its delta.
const rollupBackfillReconcileDeltasSQL = `
	DELETE FROM core_ingestion.rollup_deltas d
	WHERE d.tenant_id = $1 AND d.definition_id = $2 AND d.source_object_id IS NOT NULL
		AND pg_visible_in_snapshot(d.xid, (
			SELECT c.snapshot FROM core_ingestion.rollup_backfill_chunks c
			WHERE c.tenant_id = $1 AND c.definition_id = $2 AND c.run_id = $3 AND c.hi_key >= d.source_object_id
			ORDER BY c.hi_key
			LIMIT 1))`

// finishRollupBackfillRun reconciles pending deltas with the chunks and makes
// the definition 'ready'.
func finishRollupBackfillRun(ctx context.Context, pool *pgxpool.Pool, cache *RollupDefinitionCache, def ingestion.RollupDefinition, fence backfillFence, now time.Time) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", rollupBackfillLockTimeout.Milliseconds())); err != nil {
		return err
	}
	if err := fence.checkTx(ctx, tx, "backfilling", "FOR NO KEY UPDATE"); err != nil {
		return err
	}
	var unattributed bool
	if err := tx.QueryRow(ctx, rollupBackfillUnattributedDeltasSQL, fence.tenantID, fence.definitionID).Scan(&unattributed); err != nil {
		return err
	}
	if unattributed {
		_ = tx.Rollback(ctx)
		if err := NewRollupRepository(pool).ResetDefinitionToCapturing(ctx, fence.tenantID, fence.definitionID, uuid.New()); err != nil {
			return err
		}
		return ErrRollupBackfillRestarted
	}
	if _, err := tx.Exec(ctx, rollupBackfillReconcileDeltasSQL, fence.tenantID, fence.definitionID, fence.runID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM core_ingestion.rollup_backfill_chunks
		WHERE tenant_id = $1 AND definition_id = $2 AND run_id = $3`, fence.tenantID, fence.definitionID, fence.runID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_ingestion.rollup_definitions
		SET status = 'ready', backfill_completed_at = clock_timestamp(), updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2
	`, fence.tenantID, fence.definitionID); err != nil {
		return err
	}
	if def.Purpose == ingestion.RollupPurposeProfile {
		// Every entity with data in the longest profile window must be
		// (re)computed; the applier only marks entities it touches later.
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_ingestion.profile_dirty_entities (tenant_id, definition_id, group_value, partition_value)
			SELECT DISTINCT tenant_id, definition_id, group_value, partition_value
			FROM core_ingestion.rollup_buckets
			WHERE tenant_id = $1 AND definition_id = $2 AND resolution = $3 AND bucket_start >= $4
			ORDER BY group_value, partition_value
			ON CONFLICT (tenant_id, definition_id, group_value, partition_value)
			DO UPDATE SET mark = nextval('core_ingestion.profile_dirty_mark_seq')
		`, fence.tenantID, fence.definitionID, ingestion.RollupResolution1d,
			ingestion.AlignRollupBucketUTC(now, ingestion.RollupResolution1d).Add(-time.Duration(ingestion.MaxProfileWindowDays)*24*time.Hour)); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if cache != nil {
		cache.Invalidate(fence.tenantID, def.TableName)
	}
	return nil
}

// rollupSourceColumns returns the SQL expressions that reproduce, from raw
// tenant rows, exactly what delta capture emits for a definition.
type rollupSourceCols struct {
	group, time, value, partition, sumExpr, sumSqExpr string
}

func rollupSourceColumns(def ingestion.RollupDefinition) rollupSourceCols {
	c := rollupSourceCols{
		group:     sanitizeIdentifier(def.GroupField),
		time:      sanitizeIdentifier(def.TimeField),
		value:     sanitizeIdentifier(def.ValueField),
		partition: "''::text",
		sumExpr:   "0::numeric",
		sumSqExpr: "0::numeric",
	}
	if def.PartitionField != "" {
		c.partition = fmt.Sprintf("COALESCE(%s::text, '')", sanitizeIdentifier(def.PartitionField))
	}
	if def.ValueType == ingestion.RollupValueTypeInt || def.ValueType == ingestion.RollupValueTypeFloat {
		c.sumExpr = fmt.Sprintf("COALESCE(SUM(%s::numeric), 0)", c.value)
		c.sumSqExpr = fmt.Sprintf("COALESCE(SUM(%s::numeric * %s::numeric), 0)", c.value, c.value)
	}
	return c
}

// ErrRollupBackfillSuperseded is returned by a backfill run whose definition
// was claimed by a newer run (the fence moved on) or was disabled: the run
// stops without writing anything further. It is not a failure of the
// definition.
var ErrRollupBackfillSuperseded = errors.New("rollup backfill superseded by a newer run or a disable")

// backfillFence makes every write of one backfill run conditional on the
// definition still carrying the run's id (rollup_definitions.backfill_run_id)
// and the expected status. The check locks the definition row FOR SHARE in
// the writing transaction, so a newer run's reset (an UPDATE of that row)
// either commits before the check (and the old run's write fails) or waits
// until the old run's write has committed (and the newer run then deletes
// what it wrote, in its own step 3). Two runs can therefore never both add
// to the buckets. FOR SHARE does not conflict with ingest's foreign-key
// checks (KEY SHARE) and is held only for one short batch transaction.
type backfillFence struct {
	tenantID, definitionID string
	runID                  uuid.UUID
}

func (f backfillFence) checkTx(ctx context.Context, tx pgx.Tx, status, lock string) error {
	var ok bool
	err := tx.QueryRow(ctx, `
		SELECT true FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2 AND backfill_run_id = $3 AND status = $4
		`+lock, f.tenantID, f.definitionID, f.runID, status).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRollupBackfillSuperseded
	}
	return err
}

func (f backfillFence) write(ctx context.Context, pool *pgxpool.Pool, status string, fn func(pgx.Tx) error) error {
	return writeInTx(ctx, pool, func(tx pgx.Tx) error {
		if err := f.checkTx(ctx, tx, status, "FOR SHARE"); err != nil {
			return err
		}
		return fn(tx)
	})
}

func writeInTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
