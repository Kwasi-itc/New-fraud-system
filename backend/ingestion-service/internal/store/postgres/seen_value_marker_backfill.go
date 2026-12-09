package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// Seen-value record marker backfill.
//
// Records whose (entity, value) pair was set before migration 000008 have no
// marker, so the decision engine anchors is_novel for them at decision time
// and counts the record's own earlier sighting as "seen". This job visits
// each such set's tenant table once, in keyset order of the record lookup
// key, and creates an approximate marker for every record that has a
// non-NULL pair and no marker:
//
//   - sighted_at = the record's updated_at: the ingestion time of its last
//     write, which is at or after the write that gave it its pair (the exact
//     time of that write is not stored anywhere that can be read in bounded
//     time);
//   - sighted_not_before = LEAST(valid_from, updated_at): the database time
//     at the record's creation, so the true sighting time lies in
//     [sighted_not_before, sighted_at]; NULL if the table has no valid_from;
//   - sighted_at_approximate = true.
//
// A record is skipped when its updated_at is before the set's
// coverage_start_at (its pair was set before the set recorded sightings, so
// it has no sighting to anchor, as for exact markers) or older than the
// set's retention (the marker would be pruned at once). An existing marker
// is never touched (ON CONFLICT DO NOTHING): ingest always wins.
//
// Bounded and resumable: each batch is one short transaction that locks the
// set's definition row (SKIP LOCKED, so concurrent runs never work on the
// same set), reads the next batch of records by key, inserts their markers,
// and stores the cursor and counters on the definition. A run stops after
// MaxDuration and the next run resumes from the cursor. lock_timeout bounds
// any wait on an ingest transaction that is writing the same marker; on a
// timeout the batch is retried by the next run.
//
// Concurrency with ingest: the batch reads records in one snapshot. If an
// ingest commits a pair change of a record after that snapshot, the insert
// either finds the ingest's exact marker (and does nothing) or, if the new
// pair was cleared to NULL (no marker), writes a marker naming the old pair.
// Such a marker names a pair the record no longer holds; consumers only use
// a marker whose pair matches the record being evaluated, and the record's
// next pair change replaces it.

// SeenValueMarkerBackfillOptions bound one run. Zero values take defaults.
type SeenValueMarkerBackfillOptions struct {
	BatchSize   int
	MaxDuration time.Duration
	// BatchPause is slept between batches to cap the job's share of I/O.
	BatchPause  time.Duration
	LockTimeout time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

const (
	DefaultSeenValueMarkerBackfillBatchSize   = 1000
	DefaultSeenValueMarkerBackfillMaxDuration = 2 * time.Minute
	DefaultSeenValueMarkerBackfillBatchPause  = 20 * time.Millisecond
	DefaultSeenValueMarkerBackfillLockTimeout = 200 * time.Millisecond
)

func (o SeenValueMarkerBackfillOptions) withDefaults() SeenValueMarkerBackfillOptions {
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultSeenValueMarkerBackfillBatchSize
	}
	if o.MaxDuration <= 0 {
		o.MaxDuration = DefaultSeenValueMarkerBackfillMaxDuration
	}
	if o.BatchPause < 0 {
		o.BatchPause = 0
	} else if o.BatchPause == 0 {
		o.BatchPause = DefaultSeenValueMarkerBackfillBatchPause
	}
	if o.LockTimeout <= 0 {
		o.LockTimeout = DefaultSeenValueMarkerBackfillLockTimeout
	}
	if o.Now == nil {
		o.Now = func() time.Time { return time.Now().UTC() }
	}
	return o
}

// SeenValueMarkerBackfillStats summarizes one run.
type SeenValueMarkerBackfillStats struct {
	Sets      int
	Batches   int
	Scanned   int64
	Created   int64
	Completed int
	// Deferred is true when a batch hit the lock timeout; the next run
	// retries it.
	Deferred bool
}

// PublishedModelReader resolves a tenant's published data model.
type PublishedModelReader interface {
	GetPublishedDataModel(ctx context.Context, tenantID uuid.UUID) (ingestion.PublishedDataModel, error)
}

type markerBackfillSet struct {
	tenantID, id, status string
}

// RunSeenValueMarkerBackfill advances the marker backfill of every set with
// outstanding work (state pending or running), within opts.MaxDuration.
func RunSeenValueMarkerBackfill(ctx context.Context, pool *pgxpool.Pool, models PublishedModelReader, opts SeenValueMarkerBackfillOptions) (SeenValueMarkerBackfillStats, error) {
	opts = opts.withDefaults()
	var stats SeenValueMarkerBackfillStats
	started := time.Now()
	sets, err := listMarkerBackfillSets(ctx, pool)
	if err != nil {
		return stats, err
	}
	var errs []error
	for _, set := range sets {
		if stats.Sets > 0 && time.Since(started) >= opts.MaxDuration {
			break
		}
		stats.Sets++
		if err := backfillSetMarkers(ctx, pool, models, set, opts, started, &stats); err != nil {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			errs = append(errs, fmt.Errorf("seen-value set %s/%s: %w", set.tenantID, set.id, err))
		}
	}
	return stats, errors.Join(errs...)
}

func listMarkerBackfillSets(ctx context.Context, pool *pgxpool.Pool) ([]markerBackfillSet, error) {
	rows, err := pool.Query(ctx, `
		SELECT tenant_id::text, id::text, status
		FROM core_ingestion.seen_value_definitions
		WHERE marker_backfill_state IN ('pending', 'running')
		ORDER BY tenant_id, id
		LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []markerBackfillSet
	for rows.Next() {
		var s markerBackfillSet
		if err := rows.Scan(&s.tenantID, &s.id, &s.status); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func backfillSetMarkers(ctx context.Context, pool *pgxpool.Pool, models PublishedModelReader, set markerBackfillSet, opts SeenValueMarkerBackfillOptions, started time.Time, stats *SeenValueMarkerBackfillStats) error {
	if set.status != string(ingestion.SeenValueStatusActive) {
		_, err := pool.Exec(ctx, `
			UPDATE core_ingestion.seen_value_definitions
			SET marker_backfill_state = 'skipped', marker_backfill_updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND marker_backfill_state IN ('pending', 'running')`, set.tenantID, set.id)
		return err
	}
	def, err := NewSeenValueRepository(pool).GetDefinition(ctx, set.tenantID, set.id)
	if err != nil {
		return err
	}
	tenantUUID, err := uuid.Parse(set.tenantID)
	if err != nil {
		return err
	}
	// Network call before any transaction opens.
	model, err := models.GetPublishedDataModel(ctx, tenantUUID)
	if err != nil {
		return err
	}
	stmt, err := markerBackfillStatement(ctx, pool, model, def)
	if err != nil {
		return err
	}
	// At least one batch per visit, so every run makes progress; no batch
	// starts after MaxDuration.
	for first := true; first || time.Since(started) < opts.MaxDuration; first = false {
		done, deferred, err := markerBackfillBatch(ctx, pool, def, stmt, opts, stats)
		if err != nil || done {
			return err
		}
		if deferred {
			stats.Deferred = true
			return nil
		}
		if opts.BatchPause > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(opts.BatchPause):
			}
		}
	}
	return nil
}

// markerBackfillStatement builds the batch statement for a set's table. The
// pair columns are read as text exactly as ingest capture reads them
// (watchedSelectExpr, kind text).
func markerBackfillStatement(ctx context.Context, pool *pgxpool.Pool, model ingestion.PublishedDataModel, def ingestion.SeenValueDefinition) (string, error) {
	table, ok := model.Tables[def.TableName]
	if !ok {
		return "", fmt.Errorf("table %q is not in the published model", def.TableName)
	}
	schema := schemaNameForModel(model)
	var hasValidFrom, hasUpdatedAt bool
	if err := pool.QueryRow(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 AND column_name = 'valid_from'
				AND data_type = 'timestamp with time zone'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 AND column_name = 'updated_at'
				AND data_type = 'timestamp with time zone')`,
		schema, table.Name).Scan(&hasValidFrom, &hasUpdatedAt); err != nil {
		return "", err
	}
	if !hasUpdatedAt {
		return "", fmt.Errorf("table %s.%s has no updated_at column", schema, table.Name)
	}
	lower := "NULL::timestamptz"
	if hasValidFrom {
		lower = "LEAST(r." + sanitizeIdentifier("valid_from") + ", r." + sanitizeIdentifier("updated_at") + ")"
	}
	lookup := "r." + sanitizeIdentifier(model.RecordLookupField)
	return fmt.Sprintf(`
		WITH src AS (
			SELECT %[1]s::text AS object_id,
				%[2]s AS entity_value,
				%[3]s AS seen_value,
				r.%[4]s AS upper_at,
				%[5]s AS lower_at
			FROM %[6]s r
			WHERE ($3::text IS NULL OR %[1]s > $3::text)
			ORDER BY %[1]s
			LIMIT $4
		),
		ins AS (
			INSERT INTO core_ingestion.entity_seen_value_records AS m
				(tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at, sighted_at_approximate, sighted_not_before)
			SELECT $1::uuid, $2::uuid, s.object_id, s.entity_value, s.seen_value, s.upper_at, true, s.lower_at
			FROM src s
			WHERE s.entity_value IS NOT NULL AND s.seen_value IS NOT NULL
				AND s.upper_at >= $5::timestamptz AND s.upper_at >= $6::timestamptz
			ORDER BY s.object_id
			ON CONFLICT (tenant_id, definition_id, object_id) DO NOTHING
			RETURNING 1
		)
		SELECT (SELECT max(object_id) FROM src), (SELECT count(*) FROM src), (SELECT count(*) FROM ins)`,
		lookup,
		watchedSelectExpr("r", watchedField{name: def.EntityField, kind: watchedFieldText}),
		watchedSelectExpr("r", watchedField{name: def.ValueField, kind: watchedFieldText}),
		sanitizeIdentifier("updated_at"),
		lower,
		sanitizeIdentifier(schema, table.Name)), nil
}

// markerBackfillBatch runs one batch in one short transaction and stores the
// progress in it. done reports that the set needs no more batches.
func markerBackfillBatch(ctx context.Context, pool *pgxpool.Pool, def ingestion.SeenValueDefinition, stmt string, opts SeenValueMarkerBackfillOptions, stats *SeenValueMarkerBackfillStats) (done, deferred bool, err error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", opts.LockTimeout.Milliseconds())); err != nil {
		return false, false, err
	}
	var state, status string
	var cursor *string
	var coverage time.Time
	var retentionDays int
	err = tx.QueryRow(ctx, `
		SELECT marker_backfill_state, marker_backfill_cursor, status, coverage_start_at, retention_days
		FROM core_ingestion.seen_value_definitions
		WHERE tenant_id = $1 AND id = $2
		FOR NO KEY UPDATE SKIP LOCKED`, def.TenantID, def.ID).Scan(&state, &cursor, &status, &coverage, &retentionDays)
	if errors.Is(err, pgx.ErrNoRows) {
		// Another run holds the set (or it was deleted): leave it to that run.
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if state != ingestion.MarkerBackfillPending && state != ingestion.MarkerBackfillRunning {
		return true, false, tx.Commit(ctx)
	}
	if status != string(ingestion.SeenValueStatusActive) {
		_, err := tx.Exec(ctx, `
			UPDATE core_ingestion.seen_value_definitions
			SET marker_backfill_state = 'skipped', marker_backfill_updated_at = now()
			WHERE tenant_id = $1 AND id = $2`, def.TenantID, def.ID)
		if err != nil {
			return false, false, err
		}
		return true, false, tx.Commit(ctx)
	}
	retentionCutoff := opts.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	var last *string
	var scanned, created int64
	if err := tx.QueryRow(ctx, stmt, def.TenantID, def.ID, cursor, opts.BatchSize, coverage, retentionCutoff).Scan(&last, &scanned, &created); err != nil {
		if isLockNotAvailable(err) {
			return false, true, nil
		}
		return false, false, err
	}
	done = scanned < int64(opts.BatchSize)
	nextCursor := cursor
	if last != nil {
		nextCursor = last
	}
	newState := ingestion.MarkerBackfillRunning
	if done {
		newState = ingestion.MarkerBackfillComplete
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_ingestion.seen_value_definitions
		SET marker_backfill_state = $3,
			marker_backfill_cursor = $4,
			marker_backfill_scanned = marker_backfill_scanned + $5,
			marker_backfill_created = marker_backfill_created + $6,
			marker_backfill_updated_at = now(),
			marker_backfill_completed_at = CASE WHEN $3 = 'complete' THEN now() ELSE NULL END
		WHERE tenant_id = $1 AND id = $2`, def.TenantID, def.ID, newState, nextCursor, scanned, created); err != nil {
		return false, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		if isLockNotAvailable(err) {
			return false, true, nil
		}
		return false, false, err
	}
	stats.Batches++
	stats.Scanned += scanned
	stats.Created += created
	if done {
		stats.Completed++
	}
	return done, false, nil
}
