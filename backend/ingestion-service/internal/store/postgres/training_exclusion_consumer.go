package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// Training exclusion consumer (STATISTICAL_INTELLIGENCE_PLAN.md section 3.6,
// Phase 2D). Reads the decision-engine contract core.training_exclusions_v1 by
// cursor and keeps core_ingestion.training_excluded_records, the set of
// records covered by at least one active exclusion, in step with it. When a
// record gains its first cover the consumer emits retraction deltas for every
// active profile-purpose rollup definition of the record's table; when it
// loses its last cover it emits re-add deltas computed from the record's
// current row. Both go through the ordinary delta ledger, so the applier,
// dirty-entity marking and profile refresh pick them up unchanged.
//
// Transactions and locks:
//   - Every consumer transaction first takes one transaction-level advisory
//     lock, so consumer transactions are serialized even if two runs overlap.
//     Each transaction re-reads the state it acts on.
//   - A feed row is processed in its own transaction, which also advances the
//     cursor. Large entity_period expansions and their reversals proceed in
//     later keyset batches, each its own transaction, tracked on the state row.
//   - Tenant row locks are taken before the per-table advisory lock. The
//     consumer blocks on a tenant row lock only when it holds no other tenant
//     row lock; multi-row batches lock NOWAIT and fall back to one record per
//     transaction. The per-table advisory lock is taken exclusive only in
//     transactions holding no tenant row lock, and rows are locked NOWAIT after
//     it. No lock is held across a network call: data models are fetched
//     before a transaction opens.
//   - State rows are locked FOR NO KEY UPDATE and only non-key columns are
//     updated, so the cover foreign-key checks of ingest transactions (KEY
//     SHARE) never wait on the consumer.
//   - lock_timeout bounds every wait; a timeout defers the work to the next run
//     (the cursor does not advance past an unprocessed row).

// TrainingExclusionConsumerName is the cursor key of the profile consumer.
const TrainingExclusionConsumerName = "ingestion_profiles"

// ErrTrainingExclusionContractMissing is returned when the decision-engine
// read contract is not installed in the shared database.
var ErrTrainingExclusionContractMissing = errors.New("core.training_exclusions_v1 is not available; apply decision-engine migration 000036")

var errTrainingExclusionDeferred = errors.New("training exclusion work deferred: lock not available")

// TrainingExclusionModelReader resolves a tenant's published data model.
type TrainingExclusionModelReader interface {
	GetPublishedDataModel(ctx context.Context, tenantID uuid.UUID) (ingestion.PublishedDataModel, error)
}

// TrainingExclusionConsumerConfig bounds one run. Zero values take defaults.
type TrainingExclusionConsumerConfig struct {
	// FeedBatchSize is the number of feed rows read per cursor query.
	FeedBatchSize int
	// MaxFeedBatches bounds the feed rows processed per run.
	MaxFeedBatches int
	// ExpansionBatchSize is the number of records covered or uncovered per
	// expansion or reversal transaction.
	ExpansionBatchSize int
	// ChunkScanRows bounds the rows read per transaction when an entity_period
	// exclusion has no index leading with its entity field.
	ChunkScanRows int
	// MaxExpansionBatches bounds expansion and reversal transactions per run.
	MaxExpansionBatches int
	// LockTimeout bounds every lock wait of a consumer transaction.
	LockTimeout time.Duration
}

const (
	DefaultTrainingExclusionFeedBatchSize       = 500
	DefaultTrainingExclusionMaxFeedBatches      = 20
	DefaultTrainingExclusionExpansionBatchSize  = 500
	DefaultTrainingExclusionChunkScanRows       = 10000
	DefaultTrainingExclusionMaxExpansionBatches = 200
	DefaultTrainingExclusionLockTimeout         = 5 * time.Second
)

func (c TrainingExclusionConsumerConfig) withDefaults() TrainingExclusionConsumerConfig {
	if c.FeedBatchSize <= 0 {
		c.FeedBatchSize = DefaultTrainingExclusionFeedBatchSize
	}
	if c.MaxFeedBatches <= 0 {
		c.MaxFeedBatches = DefaultTrainingExclusionMaxFeedBatches
	}
	if c.ExpansionBatchSize <= 0 {
		c.ExpansionBatchSize = DefaultTrainingExclusionExpansionBatchSize
	}
	if c.ChunkScanRows <= 0 {
		c.ChunkScanRows = DefaultTrainingExclusionChunkScanRows
	}
	if c.MaxExpansionBatches <= 0 {
		c.MaxExpansionBatches = DefaultTrainingExclusionMaxExpansionBatches
	}
	if c.LockTimeout <= 0 {
		c.LockTimeout = DefaultTrainingExclusionLockTimeout
	}
	return c
}

// TrainingExclusionConsumer applies training exclusions to profile rollups.
type TrainingExclusionConsumer struct {
	pool   *pgxpool.Pool
	models TrainingExclusionModelReader
	cfg    TrainingExclusionConsumerConfig
}

func NewTrainingExclusionConsumer(pool *pgxpool.Pool, models TrainingExclusionModelReader, cfg TrainingExclusionConsumerConfig) *TrainingExclusionConsumer {
	return &TrainingExclusionConsumer{pool: pool, models: models, cfg: cfg.withDefaults()}
}

// TrainingExclusionRunStats summarizes one run.
type TrainingExclusionRunStats struct {
	FeedRows         int
	Applied          int
	Reversed         int
	NoOps            int
	Invalid          int
	RecordsRetracted int
	RecordsReadded   int
	ExpansionBatches int
	// Deferred is true when a lock wait timed out; the remaining work is
	// picked up by the next run.
	Deferred bool
	Cursor   int64
}

// TrainingExclusionChange is one row of core.training_exclusions_v1.
type TrainingExclusionChange struct {
	TenantID    uuid.UUID
	ExclusionID uuid.UUID
	ChangeSeq   int64
	Scope       string
	ObjectType  string
	ObjectID    *string
	EntityField *string
	EntityValue *string
	TimeField   *string
	PeriodStart *time.Time
	PeriodEnd   *time.Time
	Active      bool
}

const (
	exclusionScopeRecord       = "record"
	exclusionScopeEntityPeriod = "entity_period"

	exclusionStateApplied   = "applied"
	exclusionStateExpanding = "expanding"
	exclusionStateReversing = "reversing"
	exclusionStateReversed  = "reversed"
	exclusionStateInvalid   = "invalid"

	expansionModeIndexed = "indexed"
	expansionModeChunked = "chunked"
)

// RunOnce consumes the feed from the stored cursor, then advances pending
// expansions and reversals, within the configured bounds.
func (c *TrainingExclusionConsumer) RunOnce(ctx context.Context) (TrainingExclusionRunStats, error) {
	var stats TrainingExclusionRunStats
	var installed bool
	if err := c.pool.QueryRow(ctx, `SELECT to_regclass('core.training_exclusions_v1') IS NOT NULL`).Scan(&installed); err != nil {
		return stats, err
	}
	if !installed {
		return stats, ErrTrainingExclusionContractMissing
	}
	if _, err := c.pool.Exec(ctx, `
		INSERT INTO core_ingestion.training_exclusion_cursors (consumer) VALUES ($1)
		ON CONFLICT (consumer) DO NOTHING`, TrainingExclusionConsumerName); err != nil {
		return stats, err
	}
	models := map[uuid.UUID]ingestion.PublishedDataModel{}
	if err := c.consumeFeed(ctx, models, &stats); err != nil {
		return stats, err
	}
	if err := c.runPendingWork(ctx, models, &stats); err != nil {
		return stats, err
	}
	return stats, nil
}

func (c *TrainingExclusionConsumer) model(ctx context.Context, cache map[uuid.UUID]ingestion.PublishedDataModel, tenantID uuid.UUID) (ingestion.PublishedDataModel, error) {
	if m, ok := cache[tenantID]; ok {
		return m, nil
	}
	m, err := c.models.GetPublishedDataModel(ctx, tenantID)
	if err != nil {
		return ingestion.PublishedDataModel{}, fmt.Errorf("published model for tenant %s: %w", tenantID, err)
	}
	if m.TenantID != uuid.Nil && m.TenantID != tenantID {
		return ingestion.PublishedDataModel{}, fmt.Errorf("published model for tenant %s belongs to tenant %s", tenantID, m.TenantID)
	}
	m.TenantID = tenantID
	if strings.TrimSpace(m.RecordLookupField) == "" {
		return ingestion.PublishedDataModel{}, fmt.Errorf("published model for tenant %s has no record lookup field", tenantID)
	}
	cache[tenantID] = m
	return m, nil
}

func (c *TrainingExclusionConsumer) consumeFeed(ctx context.Context, models map[uuid.UUID]ingestion.PublishedDataModel, stats *TrainingExclusionRunStats) error {
	for batch := 0; batch < c.cfg.MaxFeedBatches; batch++ {
		var cursor int64
		if err := c.pool.QueryRow(ctx, `
			SELECT last_change_seq FROM core_ingestion.training_exclusion_cursors WHERE consumer = $1`,
			TrainingExclusionConsumerName).Scan(&cursor); err != nil {
			return err
		}
		stats.Cursor = cursor
		changes, err := c.readFeed(ctx, cursor)
		if err != nil {
			return err
		}
		for _, ch := range changes {
			model, err := c.model(ctx, models, ch.TenantID)
			if err != nil {
				return err
			}
			var plan periodPlan
			if ch.Scope == exclusionScopeEntityPeriod && ch.Active {
				if plan, err = c.planPeriod(ctx, model, ch); err != nil {
					return err
				}
			}
			err = c.processChange(ctx, model, ch, plan, stats)
			if errors.Is(err, errTrainingExclusionDeferred) {
				stats.Deferred = true
				return nil
			}
			if err != nil {
				return fmt.Errorf("training exclusion %s (change_seq %d): %w", ch.ExclusionID, ch.ChangeSeq, err)
			}
			stats.FeedRows++
			stats.Cursor = ch.ChangeSeq
		}
		if len(changes) < c.cfg.FeedBatchSize {
			return nil
		}
	}
	return nil
}

func (c *TrainingExclusionConsumer) readFeed(ctx context.Context, cursor int64) ([]TrainingExclusionChange, error) {
	rows, err := c.pool.Query(ctx, `
		SELECT tenant_id, exclusion_id, change_seq, scope, object_type, object_id,
			entity_field, entity_value, time_field, period_start, period_end, active
		FROM core.training_exclusions_v1
		WHERE change_seq > $1
		ORDER BY change_seq
		LIMIT $2`, cursor, c.cfg.FeedBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrainingExclusionChange
	for rows.Next() {
		var ch TrainingExclusionChange
		if err := rows.Scan(&ch.TenantID, &ch.ExclusionID, &ch.ChangeSeq, &ch.Scope, &ch.ObjectType, &ch.ObjectID,
			&ch.EntityField, &ch.EntityValue, &ch.TimeField, &ch.PeriodStart, &ch.PeriodEnd, &ch.Active); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

// periodPlan is how an entity_period exclusion is evaluated against the
// tenant table, decided from the model and the catalog before the
// transaction opens.
type periodPlan struct {
	invalidReason string
	mode          string
}

func (c *TrainingExclusionConsumer) planPeriod(ctx context.Context, model ingestion.PublishedDataModel, ch TrainingExclusionChange) (periodPlan, error) {
	if ch.EntityField == nil || ch.TimeField == nil || ch.EntityValue == nil || ch.PeriodStart == nil || ch.PeriodEnd == nil {
		return periodPlan{invalidReason: "entity_period row is missing entity or period fields"}, nil
	}
	table, ok := model.Tables[ch.ObjectType]
	if !ok {
		return periodPlan{invalidReason: "object_type is not a table of the published model"}, nil
	}
	for _, f := range []string{*ch.EntityField, *ch.TimeField} {
		if _, ok := table.Fields[f]; !ok && f != model.RecordLookupField {
			return periodPlan{invalidReason: fmt.Sprintf("field %q is not in the published model", f)}, nil
		}
	}
	qualified := sanitizeIdentifier(schemaNameForModel(model), table.Name)
	rows, err := c.pool.Query(ctx, `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod)
		FROM pg_attribute a
		WHERE a.attrelid = to_regclass($1) AND a.attname = ANY($2::text[]) AND a.attnum > 0 AND NOT a.attisdropped`,
		qualified, []string{*ch.EntityField, *ch.TimeField})
	if err != nil {
		return periodPlan{}, err
	}
	types := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			rows.Close()
			return periodPlan{}, err
		}
		types[name] = typ
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return periodPlan{}, err
	}
	entityType, ok := types[*ch.EntityField]
	if !ok {
		return periodPlan{invalidReason: fmt.Sprintf("column %q does not exist on the tenant table", *ch.EntityField)}, nil
	}
	if timeType, ok := types[*ch.TimeField]; !ok || timeType != "timestamp with time zone" {
		return periodPlan{invalidReason: fmt.Sprintf("time field %q must be a timestamptz column", *ch.TimeField)}, nil
	}
	// The indexed plan needs a valid, non-partial index whose first key is
	// the entity column, and a text-like entity column so the shared
	// predicate (entity::text = value) can use it.
	var indexed bool
	if err := c.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_index i
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
			WHERE i.indrelid = to_regclass($1) AND i.indisvalid AND i.indisready AND i.indpred IS NULL
				AND a.attname = $2)`, qualified, *ch.EntityField).Scan(&indexed); err != nil {
		return periodPlan{}, err
	}
	textLike := entityType == "text" || strings.HasPrefix(entityType, "character varying")
	if indexed && textLike {
		return periodPlan{mode: expansionModeIndexed}, nil
	}
	return periodPlan{mode: expansionModeChunked}, nil
}

// beginConsumerTx opens a consumer transaction with a bounded lock wait and
// the consumer-wide serialization lock.
func (c *TrainingExclusionConsumer) beginConsumerTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", c.cfg.LockTimeout.Milliseconds())); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('core_ingestion.training_exclusion_consumer', 0))`); err != nil {
		_ = tx.Rollback(ctx)
		return nil, classifyLockError(err)
	}
	return tx, nil
}

func classifyLockError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return fmt.Errorf("%w: %v", errTrainingExclusionDeferred, err)
	}
	return err
}

func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

type exclusionStateRow struct {
	state          string
	scope          string
	objectType     string
	objectID       *string
	entityField    *string
	entityValue    *string
	timeField      *string
	periodStart    *time.Time
	periodEnd      *time.Time
	expansionMode  *string
	cursorTime     *time.Time
	cursorObjectID *string
}

// lockExclusionStateTx locks the state row FOR NO KEY UPDATE, never FOR
// UPDATE: ingest inserts covers referencing period state rows, and the
// foreign-key check's KEY SHARE lock must not wait on a consumer transaction
// that is itself waiting for the per-table advisory lock held by that ingest.
func lockExclusionStateTx(ctx context.Context, tx pgx.Tx, tenantID, exclusionID uuid.UUID) (exclusionStateRow, bool, error) {
	var s exclusionStateRow
	err := tx.QueryRow(ctx, `
		SELECT state, scope, object_type, object_id, entity_field, entity_value, time_field,
			period_start, period_end, expansion_mode, cursor_time, cursor_object_id
		FROM core_ingestion.training_exclusion_state
		WHERE tenant_id = $1 AND exclusion_id = $2
		FOR NO KEY UPDATE`, tenantID, exclusionID).Scan(&s.state, &s.scope, &s.objectType, &s.objectID, &s.entityField,
		&s.entityValue, &s.timeField, &s.periodStart, &s.periodEnd, &s.expansionMode, &s.cursorTime, &s.cursorObjectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

// processChange applies one feed row and advances the cursor to it, in one
// transaction.
func (c *TrainingExclusionConsumer) processChange(ctx context.Context, model ingestion.PublishedDataModel, ch TrainingExclusionChange, plan periodPlan, stats *TrainingExclusionRunStats) error {
	tx, err := c.beginConsumerTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var cursor int64
	if err := tx.QueryRow(ctx, `
		SELECT last_change_seq FROM core_ingestion.training_exclusion_cursors WHERE consumer = $1 FOR UPDATE`,
		TrainingExclusionConsumerName).Scan(&cursor); err != nil {
		return err
	}
	if ch.ChangeSeq <= cursor {
		// An overlapping run already processed this row.
		return tx.Commit(ctx)
	}
	st, found, err := lockExclusionStateTx(ctx, tx, ch.TenantID, ch.ExclusionID)
	if err != nil {
		return err
	}
	var effects exclusionEffects
	switch {
	case ch.Active && !found:
		if ch.Scope == exclusionScopeRecord {
			effects, err = c.applyRecord(ctx, tx, model, ch)
		} else {
			effects, err = c.applyPeriod(ctx, tx, ch, plan)
		}
		if plan.invalidReason != "" {
			stats.Invalid++
		} else {
			stats.Applied++
		}
	case !ch.Active && found && (st.state == exclusionStateApplied || st.state == exclusionStateExpanding):
		if ch.Scope == exclusionScopeRecord {
			effects, err = c.reverseRecord(ctx, tx, model, ch)
		} else {
			err = c.reversePeriod(ctx, tx, ch)
		}
		stats.Reversed++
	case !ch.Active && found && st.state == exclusionStateInvalid:
		err = setExclusionStateTx(ctx, tx, ch.TenantID, ch.ExclusionID, exclusionStateReversed, ch.ChangeSeq)
		stats.Reversed++
	default:
		// Already applied, already reversed, or reversed before it was ever
		// applied: the row's state is already reflected.
		stats.NoOps++
	}
	if err != nil {
		return classifyLockError(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_ingestion.training_exclusion_cursors
		SET last_change_seq = $2, updated_at = NOW()
		WHERE consumer = $1`, TrainingExclusionConsumerName, ch.ChangeSeq); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return classifyLockError(err)
	}
	stats.RecordsRetracted += effects.retracted
	stats.RecordsReadded += effects.readded
	return nil
}

type exclusionEffects struct {
	retracted, readded int
}

func setExclusionStateTx(ctx context.Context, tx pgx.Tx, tenantID, exclusionID uuid.UUID, state string, changeSeq int64) error {
	_, err := tx.Exec(ctx, `
		UPDATE core_ingestion.training_exclusion_state
		SET state = $3, last_change_seq = GREATEST(last_change_seq, $4), updated_at = NOW()
		WHERE tenant_id = $1 AND exclusion_id = $2`, tenantID, exclusionID, state, changeSeq)
	return err
}

func insertExclusionStateTx(ctx context.Context, tx pgx.Tx, ch TrainingExclusionChange, state, invalidReason, mode string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO core_ingestion.training_exclusion_state (
			tenant_id, exclusion_id, scope, object_type, object_id, entity_field, entity_value, time_field,
			period_start, period_end, state, invalid_reason, expansion_mode, applied_change_seq, last_change_seq
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, ''), NULLIF($13, ''), $14, $14)`,
		ch.TenantID, ch.ExclusionID, ch.Scope, ch.ObjectType, ch.ObjectID, ch.EntityField, ch.EntityValue, ch.TimeField,
		ch.PeriodStart, ch.PeriodEnd, state, invalidReason, mode, ch.ChangeSeq)
	return err
}

// profileDefinitionsTx returns the profile-purpose definitions that capture
// deltas for the table (the same statuses the write path captures for), read
// without the cache so a just-created definition is not missed.
func profileDefinitionsTx(ctx context.Context, tx pgx.Tx, tenantID, tableName string) ([]ingestion.RollupDefinition, error) {
	rows, err := tx.Query(ctx, `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND table_name = $2 AND purpose = 'profile'
			AND status IN ('capturing', 'backfilling', 'ready')
		ORDER BY created_at, id`, tenantID, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ingestion.RollupDefinition
	for rows.Next() {
		def, err := scanRollupDefinition(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, def)
	}
	return out, rows.Err()
}

// lockedRecord is a tenant row locked FOR UPDATE with its watched values.
type lockedRecord struct {
	objectID string
	at       *time.Time // time field value (expansion keyset), when selected
	vals     watchedValues
}

// recordSelectList builds "lookup::text[, time::timestamptz], watched..." for
// alias r, and the scan targets for one row.
func recordSelectList(lookupField, timeField string, watched []watchedField) string {
	parts := []string{"r." + sanitizeIdentifier(lookupField) + "::text"}
	if timeField != "" {
		parts = append(parts, "r."+sanitizeIdentifier(timeField))
	}
	for _, wf := range watched {
		parts = append(parts, watchedSelectExpr("r", wf))
	}
	return strings.Join(parts, ", ")
}

func scanLockedRecords(rows pgx.Rows, withTime bool, watched []watchedField) ([]lockedRecord, error) {
	defer rows.Close()
	var out []lockedRecord
	for rows.Next() {
		var rec lockedRecord
		holders := make([]watchedFieldHolder, len(watched))
		dest := []any{&rec.objectID}
		if withTime {
			dest = append(dest, &rec.at)
		}
		for i, wf := range watched {
			dest = append(dest, holders[i].scanTarget(wf.kind))
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		rec.vals = watchedValuesMap(watched, holders)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// lockRecordsByIDTx locks tenant rows by lookup key in key order.
func lockRecordsByIDTx(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, tableName string, watched []watchedField, ids []string, nowait bool) (map[string]lockedRecord, error) {
	lockClause := "FOR UPDATE OF r"
	if nowait {
		lockClause += " NOWAIT"
	}
	lookup := sanitizeIdentifier(model.RecordLookupField)
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM %s r
		WHERE r.%s = ANY($1::text[])
		ORDER BY r.%s
		%s`,
		recordSelectList(model.RecordLookupField, "", watched),
		sanitizeIdentifier(schemaNameForModel(model), tableName), lookup, lookup, lockClause), ids)
	if err != nil {
		return nil, err
	}
	recs, err := scanLockedRecords(rows, false, watched)
	if err != nil {
		return nil, err
	}
	out := make(map[string]lockedRecord, len(recs))
	for _, r := range recs {
		out[r.objectID] = r
	}
	return out, nil
}

// lockRecordForExclusionTx locks one record for a record-scope exclusion. A
// record that does not exist yet may be being created concurrently: the
// per-table advisory lock (exclusive) waits for every in-flight create in
// that table, after which the row is re-read NOWAIT. The transaction holds no
// tenant row lock when it takes the advisory lock.
func lockRecordForExclusionTx(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, ch TrainingExclusionChange, watched []watchedField) (*lockedRecord, error) {
	table, ok := model.Tables[ch.ObjectType]
	if !ok {
		return nil, nil
	}
	ids := []string{*ch.ObjectID}
	recs, err := lockRecordsByIDTx(ctx, tx, model, table.Name, watched, ids, false)
	if err != nil {
		return nil, err
	}
	if rec, ok := recs[*ch.ObjectID]; ok {
		return &rec, nil
	}
	if err := lockTableExclusiveTx(ctx, tx, ch.TenantID, ch.ObjectType); err != nil {
		return nil, err
	}
	recs, err = lockRecordsByIDTx(ctx, tx, model, table.Name, watched, ids, true)
	if err != nil {
		return nil, err
	}
	if rec, ok := recs[*ch.ObjectID]; ok {
		return &rec, nil
	}
	return nil, nil
}

func lockTableExclusiveTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, objectType string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(core_ingestion.training_exclusion_table_lock_key($1::uuid, $2::text))`, tenantID, objectType)
	return err
}

// addCoversTx covers records with one exclusion and returns those that had no
// other cover before (their contribution must be retracted).
func addCoversTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, objectType string, exclusionID uuid.UUID, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	sorted := sortedUnique(ids)
	// The CTE's inserts are not visible to the outer NOT EXISTS (one
	// snapshot), so it sees exactly the covers that existed before.
	rows, err := tx.Query(ctx, `
		WITH ins AS (
			INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
			SELECT $1::uuid, $2::text, t.object_id, $3::uuid
			FROM unnest($4::text[]) WITH ORDINALITY AS t(object_id, ord)
			ORDER BY t.ord
			ON CONFLICT (tenant_id, object_type, object_id, exclusion_id) DO NOTHING
			RETURNING object_id
		)
		SELECT i.object_id FROM ins i
		WHERE NOT EXISTS (
			SELECT 1 FROM core_ingestion.training_excluded_records e
			WHERE e.tenant_id = $1 AND e.object_type = $2 AND e.object_id = i.object_id AND e.exclusion_id <> $3
		)`, tenantID, objectType, exclusionID, sorted)
	if err != nil {
		return nil, err
	}
	return scanIDSet(rows)
}

// removeCoversTx removes one exclusion's covers and returns the records left
// with no cover (their current values must be re-added).
func removeCoversTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, objectType string, exclusionID uuid.UUID, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		WITH del AS (
			DELETE FROM core_ingestion.training_excluded_records
			WHERE tenant_id = $1 AND object_type = $2 AND exclusion_id = $3 AND object_id = ANY($4::text[])
			RETURNING object_id
		)
		SELECT d.object_id FROM del d
		WHERE NOT EXISTS (
			SELECT 1 FROM core_ingestion.training_excluded_records e
			WHERE e.tenant_id = $1 AND e.object_type = $2 AND e.object_id = d.object_id AND e.exclusion_id <> $3
		)`, tenantID, objectType, exclusionID, sortedUnique(ids))
	if err != nil {
		return nil, err
	}
	return scanIDSet(rows)
}

func scanIDSet(rows pgx.Rows) (map[string]bool, error) {
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func sortedUnique(ids []string) []string {
	set := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := set[id]; ok {
			continue
		}
		set[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// emitExclusionDeltasTx writes sign-signed deltas (-1 retract, +1 re-add) of
// the given records for every profile definition, derived exactly as the
// write path derives them, together with their mirrors flagged excluded
// (+1 excluded on retraction, -1 excluded on re-add): the record's
// contribution moves between a bucket's exclusion-adjusted columns and its
// excluded_* columns, so the all-activity total (their sum) is unchanged.
// Both deltas of a pair are written by the same statement, so a backfill
// chunk snapshot sees both or neither. Records with a NULL entity or time
// contribute nothing, as on the write path.
func emitExclusionDeltasTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, defs []ingestion.RollupDefinition, recs []lockedRecord, sign int64) error {
	var deltas []ingestion.RollupDelta
	for _, rec := range recs {
		for _, def := range defs {
			if !def.ExcludedFromTraining() {
				return fmt.Errorf("training exclusion deltas for definition %s, which is not profile-purpose", def.ID)
			}
			d, ok, err := buildSignedTupleDelta(tenantID.String(), def, rec.vals, sign)
			if err != nil {
				return err
			}
			if ok {
				// Urgent: the applier marks the entity for the urgent
				// profile refresh, so the exclusion reaches profiles within
				// seconds instead of at the next hourly refresh.
				d.Urgent = true
				// The source record lets a chunked backfill reconcile this
				// delta with the chunk that read the record.
				d.SourceObjectID = rec.objectID
				deltas = append(deltas, d, excludedMirror(d))
			}
		}
	}
	return insertRollupDeltasTx(ctx, tx, deltas)
}

// excludedMirror is the opposite of an exclusion delta in the excluded
// columns. It does not touch profiles (not urgent, no histogram bin).
func excludedMirror(d ingestion.RollupDelta) ingestion.RollupDelta {
	m := d
	m.Excluded = true
	m.Urgent = false
	m.ValueBin = nil
	m.DRows = -d.DRows
	m.DValueCount = -d.DValueCount
	m.DValueSum = signedNumeric(nonEmptyNumeric(d.DValueSum), -1)
	m.DValueSumSq = signedNumeric(nonEmptyNumeric(d.DValueSumSq), -1)
	return m
}

func watchedForProfiles(defs []ingestion.RollupDefinition) []watchedField {
	return collectWatchedFields(captureDefs{rollups: defs})
}

func (c *TrainingExclusionConsumer) applyRecord(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, ch TrainingExclusionChange) (exclusionEffects, error) {
	if ch.ObjectID == nil {
		return exclusionEffects{}, fmt.Errorf("record exclusion without object_id")
	}
	if err := insertExclusionStateTx(ctx, tx, ch, exclusionStateApplied, "", ""); err != nil {
		return exclusionEffects{}, err
	}
	defs, err := profileDefinitionsTx(ctx, tx, ch.TenantID.String(), ch.ObjectType)
	if err != nil {
		return exclusionEffects{}, err
	}
	rec, err := lockRecordForExclusionTx(ctx, tx, model, ch, watchedForProfiles(defs))
	if err != nil {
		return exclusionEffects{}, err
	}
	// The cover is recorded even when the record does not exist yet, so a
	// later ingest of it is excluded from the start.
	first, err := addCoversTx(ctx, tx, ch.TenantID, ch.ObjectType, ch.ExclusionID, []string{*ch.ObjectID})
	if err != nil {
		return exclusionEffects{}, err
	}
	if rec == nil || !first[*ch.ObjectID] {
		return exclusionEffects{}, nil
	}
	if err := emitExclusionDeltasTx(ctx, tx, ch.TenantID, defs, []lockedRecord{*rec}, -1); err != nil {
		return exclusionEffects{}, err
	}
	return exclusionEffects{retracted: 1}, nil
}

func (c *TrainingExclusionConsumer) reverseRecord(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, ch TrainingExclusionChange) (exclusionEffects, error) {
	if ch.ObjectID == nil {
		return exclusionEffects{}, fmt.Errorf("record exclusion without object_id")
	}
	if err := setExclusionStateTx(ctx, tx, ch.TenantID, ch.ExclusionID, exclusionStateReversed, ch.ChangeSeq); err != nil {
		return exclusionEffects{}, err
	}
	defs, err := profileDefinitionsTx(ctx, tx, ch.TenantID.String(), ch.ObjectType)
	if err != nil {
		return exclusionEffects{}, err
	}
	rec, err := lockRecordForExclusionTx(ctx, tx, model, ch, watchedForProfiles(defs))
	if err != nil {
		return exclusionEffects{}, err
	}
	uncovered, err := removeCoversTx(ctx, tx, ch.TenantID, ch.ObjectType, ch.ExclusionID, []string{*ch.ObjectID})
	if err != nil {
		return exclusionEffects{}, err
	}
	if rec == nil || !uncovered[*ch.ObjectID] {
		return exclusionEffects{}, nil
	}
	// Current values: an update made while the record was excluded is
	// re-added as it stands now.
	if err := emitExclusionDeltasTx(ctx, tx, ch.TenantID, defs, []lockedRecord{*rec}, 1); err != nil {
		return exclusionEffects{}, err
	}
	return exclusionEffects{readded: 1}, nil
}

// applyPeriod starts an entity_period exclusion. The exclusive per-table
// advisory lock makes this commit the cut: creates that committed before it
// are covered by the expansion batches (they see this commit's snapshot or
// later), and creates whose flush runs after it see the period at ingest time.
func (c *TrainingExclusionConsumer) applyPeriod(ctx context.Context, tx pgx.Tx, ch TrainingExclusionChange, plan periodPlan) (exclusionEffects, error) {
	if plan.invalidReason != "" {
		return exclusionEffects{}, insertExclusionStateTx(ctx, tx, ch, exclusionStateInvalid, plan.invalidReason, "")
	}
	if err := lockTableExclusiveTx(ctx, tx, ch.TenantID, ch.ObjectType); err != nil {
		return exclusionEffects{}, err
	}
	return exclusionEffects{}, insertExclusionStateTx(ctx, tx, ch, exclusionStateExpanding, "", plan.mode)
}

// reversePeriod stops ingest-time covering for the exclusion (under the
// exclusive per-table lock, so no in-flight create can still add a cover for
// it) and queues the removal of its covers.
func (c *TrainingExclusionConsumer) reversePeriod(ctx context.Context, tx pgx.Tx, ch TrainingExclusionChange) error {
	if err := lockTableExclusiveTx(ctx, tx, ch.TenantID, ch.ObjectType); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		UPDATE core_ingestion.training_exclusion_state
		SET state = 'reversing', cursor_time = NULL, cursor_object_id = NULL,
			last_change_seq = GREATEST(last_change_seq, $3), updated_at = NOW()
		WHERE tenant_id = $1 AND exclusion_id = $2`, ch.TenantID, ch.ExclusionID, ch.ChangeSeq)
	return err
}

type pendingExclusion struct {
	tenantID, exclusionID uuid.UUID
}

// runPendingWork advances expansions and reversals in bounded batches.
func (c *TrainingExclusionConsumer) runPendingWork(ctx context.Context, models map[uuid.UUID]ingestion.PublishedDataModel, stats *TrainingExclusionRunStats) error {
	rows, err := c.pool.Query(ctx, `
		SELECT tenant_id, exclusion_id FROM core_ingestion.training_exclusion_state
		WHERE state IN ('expanding', 'reversing')
		ORDER BY tenant_id, exclusion_id
		LIMIT 1000`)
	if err != nil {
		return err
	}
	var pending []pendingExclusion
	for rows.Next() {
		var p pendingExclusion
		if err := rows.Scan(&p.tenantID, &p.exclusionID); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	budget := c.cfg.MaxExpansionBatches
	for _, p := range pending {
		model, err := c.model(ctx, models, p.tenantID)
		if err != nil {
			return err
		}
		for budget > 0 {
			budget--
			stats.ExpansionBatches++
			done, err := c.workBatch(ctx, model, p, stats)
			if errors.Is(err, errTrainingExclusionDeferred) {
				stats.Deferred = true
				break
			}
			if err != nil {
				return fmt.Errorf("training exclusion %s batch: %w", p.exclusionID, err)
			}
			if done {
				break
			}
		}
		if budget == 0 {
			return nil
		}
	}
	return nil
}

// workBatch runs one expansion or reversal batch. It returns done when the
// exclusion has no outstanding work.
func (c *TrainingExclusionConsumer) workBatch(ctx context.Context, model ingestion.PublishedDataModel, p pendingExclusion, stats *TrainingExclusionRunStats) (bool, error) {
	tx, err := c.beginConsumerTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	st, found, err := lockExclusionStateTx(ctx, tx, p.tenantID, p.exclusionID)
	if err != nil {
		return false, classifyLockError(err)
	}
	if !found || (st.state != exclusionStateExpanding && st.state != exclusionStateReversing) {
		return true, tx.Commit(ctx)
	}
	defs, err := profileDefinitionsTx(ctx, tx, p.tenantID.String(), st.objectType)
	if err != nil {
		return false, err
	}
	watched := watchedForProfiles(defs)
	var res batchResult
	if st.state == exclusionStateExpanding {
		res, err = c.expandBatchTx(ctx, tx, model, p, st, defs, watched)
	} else {
		res, err = c.reverseBatchTx(ctx, tx, model, p, st, defs, watched)
	}
	if isLockNotAvailable(err) && (res.candidates != nil || res.needCandidates) {
		// A row of the batch is locked by a live write. Retry the batch one
		// record per transaction, waiting on each single row lock.
		_ = tx.Rollback(ctx)
		if res.needCandidates {
			if res.candidates, err = c.expansionCandidates(ctx, model, st, res.chunkEnd); err != nil {
				return false, err
			}
		}
		return c.batchOneByOne(ctx, model, p, st, res, stats)
	}
	if err != nil {
		return false, classifyLockError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, classifyLockError(err)
	}
	stats.RecordsRetracted += res.effects.retracted
	stats.RecordsReadded += res.effects.readded
	return res.done, nil
}

// batchResult is the outcome of one batch. On a NOWAIT lock failure,
// candidates lists the records of the batch (read without locks) and
// endCursor the position after the batch.
type batchResult struct {
	done       bool
	effects    exclusionEffects
	candidates []batchCandidate
	endTime    *time.Time
	endID      *string
	exhausted  bool
	// needCandidates asks the caller to read the expansion candidates
	// (bounded by chunkEnd in chunked mode) after rolling back.
	needCandidates bool
	chunkEnd       *string
}

type batchCandidate struct {
	objectID string
	at       *time.Time
}

// expansionQuery returns the SELECT (without lock clause) for one expansion
// batch and its arguments.
func expansionQuery(model ingestion.PublishedDataModel, st exclusionStateRow, watched []watchedField, batchSize, chunkRows int, chunkEnd *string) (string, []any) {
	tableName := st.objectType
	if t, ok := model.Tables[st.objectType]; ok {
		tableName = t.Name
	}
	qualified := sanitizeIdentifier(schemaNameForModel(model), tableName)
	lookup := "r." + sanitizeIdentifier(model.RecordLookupField)
	tcol := "r." + sanitizeIdentifier(*st.timeField)
	entityPred := periodEntityPredicate("r", *st.entityField, "$1::text")
	timePred := periodTimePredicate("r", *st.timeField, "$2::timestamptz", "$3::timestamptz")
	if st.expansionMode != nil && *st.expansionMode == expansionModeIndexed {
		// Keyset over (time, lookup). The explicit lower time bound keeps the
		// index range starting at the cursor, so each batch reads only its
		// own rows.
		q := fmt.Sprintf(`
			SELECT %s FROM %s r
			WHERE %s AND %s
				AND %s >= COALESCE($4::timestamptz, $2::timestamptz)
				AND ($4::timestamptz IS NULL OR (%s, %s::text) > ($4::timestamptz, $5::text))
			ORDER BY %s, %s::text
			LIMIT $6`,
			recordSelectList(model.RecordLookupField, *st.timeField, watched), qualified,
			entityPred, timePred, tcol, tcol, lookup, tcol, lookup)
		return q, []any{*st.entityValue, st.periodStart.UTC(), st.periodEnd.UTC(), st.cursorTime, st.cursorObjectID, batchSize}
	}
	// Chunked: rows (cursor, chunkEnd] of the lookup unique index, which the
	// caller bounded to chunkRows rows.
	q := fmt.Sprintf(`
		SELECT %s FROM %s r
		WHERE ($4::text IS NULL OR %s > $4::text) AND %s <= $5::text AND %s AND %s
		ORDER BY %s`,
		recordSelectList(model.RecordLookupField, *st.timeField, watched), qualified,
		lookup, lookup, entityPred, timePred, lookup)
	return q, []any{*st.entityValue, st.periodStart.UTC(), st.periodEnd.UTC(), st.cursorObjectID, chunkEnd}
}

// chunkEndTx returns the last lookup key of the next chunkRows rows after the
// cursor, and how many rows the chunk has.
func chunkEndTx(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, tableName string, cursor *string, chunkRows int) (*string, int, error) {
	lookup := sanitizeIdentifier(model.RecordLookupField)
	var end *string
	var n int
	err := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT max(k), count(*) FROM (
			SELECT r.%s::text AS k FROM %s r
			WHERE ($1::text IS NULL OR r.%s > $1::text)
			ORDER BY r.%s
			LIMIT $2
		) s`, lookup, sanitizeIdentifier(schemaNameForModel(model), tableName), lookup, lookup), cursor, chunkRows).Scan(&end, &n)
	return end, n, err
}

func (c *TrainingExclusionConsumer) expandBatchTx(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, p pendingExclusion, st exclusionStateRow, defs []ingestion.RollupDefinition, watched []watchedField) (batchResult, error) {
	table, ok := model.Tables[st.objectType]
	if !ok {
		// The table left the model: no records can be matched any more.
		return batchResult{done: true}, setExclusionStateTx(ctx, tx, p.tenantID, p.exclusionID, exclusionStateApplied, 0)
	}
	var res batchResult
	indexed := st.expansionMode != nil && *st.expansionMode == expansionModeIndexed
	var chunkEnd *string
	if !indexed {
		end, n, err := chunkEndTx(ctx, tx, model, table.Name, st.cursorObjectID, c.cfg.ChunkScanRows)
		if err != nil {
			return res, err
		}
		if n == 0 {
			res.done = true
			return res, finishExpansionTx(ctx, tx, p, nil, st.cursorObjectID, true)
		}
		chunkEnd = end
		res.endID = end
		res.exhausted = n < c.cfg.ChunkScanRows
	}
	q, args := expansionQuery(model, st, watched, c.cfg.ExpansionBatchSize, c.cfg.ChunkScanRows, chunkEnd)
	var recs []lockedRecord
	rows, err := tx.Query(ctx, q+"\nFOR UPDATE OF r NOWAIT", args...)
	if err == nil {
		recs, err = scanLockedRecords(rows, true, watched)
	}
	if err != nil {
		if isLockNotAvailable(err) {
			// Candidates are read after this transaction rolls back, so the
			// consumer never holds two connections.
			res.needCandidates = true
			res.chunkEnd = chunkEnd
		}
		return res, err
	}
	if indexed {
		res.exhausted = len(recs) < c.cfg.ExpansionBatchSize
		if len(recs) > 0 {
			last := recs[len(recs)-1]
			res.endTime, res.endID = last.at, &last.objectID
		} else {
			res.endTime, res.endID = st.cursorTime, st.cursorObjectID
		}
	}
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = r.objectID
	}
	first, err := addCoversTx(ctx, tx, p.tenantID, st.objectType, p.exclusionID, ids)
	if err != nil {
		return res, err
	}
	var retract []lockedRecord
	for _, r := range recs {
		if first[r.objectID] {
			retract = append(retract, r)
		}
	}
	if err := emitExclusionDeltasTx(ctx, tx, p.tenantID, defs, retract, -1); err != nil {
		return res, err
	}
	res.effects.retracted = len(retract)
	res.done = res.exhausted
	return res, finishExpansionTx(ctx, tx, p, res.endTime, res.endID, res.exhausted)
}

// expansionCandidates reads the batch without row locks, after the failed
// transaction has rolled back, for the one-by-one fallback.
func (c *TrainingExclusionConsumer) expansionCandidates(ctx context.Context, model ingestion.PublishedDataModel, st exclusionStateRow, chunkEnd *string) ([]batchCandidate, error) {
	q, args := expansionQuery(model, st, nil, c.cfg.ExpansionBatchSize, c.cfg.ChunkScanRows, chunkEnd)
	rows, err := c.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	recs, err := scanLockedRecords(rows, true, nil)
	if err != nil {
		return nil, err
	}
	out := make([]batchCandidate, len(recs))
	for i, r := range recs {
		out[i] = batchCandidate{objectID: r.objectID, at: r.at}
	}
	if out == nil {
		out = []batchCandidate{}
	}
	return out, nil
}

func finishExpansionTx(ctx context.Context, tx pgx.Tx, p pendingExclusion, cursorTime *time.Time, cursorID *string, exhausted bool) error {
	state := exclusionStateExpanding
	if exhausted {
		state = exclusionStateApplied
	}
	_, err := tx.Exec(ctx, `
		UPDATE core_ingestion.training_exclusion_state
		SET state = $3, cursor_time = $4, cursor_object_id = $5, updated_at = NOW()
		WHERE tenant_id = $1 AND exclusion_id = $2`, p.tenantID, p.exclusionID, state, cursorTime, cursorID)
	return err
}

func (c *TrainingExclusionConsumer) reverseBatchTx(ctx context.Context, tx pgx.Tx, model ingestion.PublishedDataModel, p pendingExclusion, st exclusionStateRow, defs []ingestion.RollupDefinition, watched []watchedField) (batchResult, error) {
	var res batchResult
	rows, err := tx.Query(ctx, `
		SELECT object_id FROM core_ingestion.training_excluded_records
		WHERE tenant_id = $1 AND exclusion_id = $2 AND ($3::text IS NULL OR object_id > $3::text)
		ORDER BY object_id
		LIMIT $4`, p.tenantID, p.exclusionID, st.cursorObjectID, c.cfg.ExpansionBatchSize)
	if err != nil {
		return res, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return res, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	res.exhausted = len(ids) < c.cfg.ExpansionBatchSize
	res.endID = st.cursorObjectID
	if len(ids) > 0 {
		res.endID = &ids[len(ids)-1]
	}
	locked := map[string]lockedRecord{}
	if table, ok := model.Tables[st.objectType]; ok && len(ids) > 0 {
		locked, err = lockRecordsByIDTx(ctx, tx, model, table.Name, watched, ids, true)
		if err != nil {
			if isLockNotAvailable(err) {
				res.candidates = make([]batchCandidate, len(ids))
				for i, id := range ids {
					res.candidates[i] = batchCandidate{objectID: id}
				}
			}
			return res, err
		}
	}
	uncovered, err := removeCoversTx(ctx, tx, p.tenantID, st.objectType, p.exclusionID, ids)
	if err != nil {
		return res, err
	}
	var readd []lockedRecord
	for _, id := range sortedUnique(ids) {
		if rec, ok := locked[id]; ok && uncovered[id] {
			readd = append(readd, rec)
		}
	}
	if err := emitExclusionDeltasTx(ctx, tx, p.tenantID, defs, readd, 1); err != nil {
		return res, err
	}
	res.effects.readded = len(readd)
	res.done = res.exhausted
	return res, finishReversalTx(ctx, tx, p, res.endID, res.exhausted)
}

func finishReversalTx(ctx context.Context, tx pgx.Tx, p pendingExclusion, cursorID *string, exhausted bool) error {
	state := exclusionStateReversing
	if exhausted {
		state = exclusionStateReversed
	}
	_, err := tx.Exec(ctx, `
		UPDATE core_ingestion.training_exclusion_state
		SET state = $3, cursor_time = NULL, cursor_object_id = $4, updated_at = NOW()
		WHERE tenant_id = $1 AND exclusion_id = $2`, p.tenantID, p.exclusionID, state, cursorID)
	return err
}

// batchOneByOne processes a batch whose multi-row NOWAIT lock failed, one
// record per transaction with a blocking single-row lock (the transaction
// holds no other tenant row lock, so it cannot be part of a deadlock). Each
// transaction re-checks that the exclusion is still in the state and at the
// cursor position the batch started from, and advances the cursor past its
// record; an overlapping run or a reversal therefore stops the fallback.
func (c *TrainingExclusionConsumer) batchOneByOne(ctx context.Context, model ingestion.PublishedDataModel, p pendingExclusion, start exclusionStateRow, res batchResult, stats *TrainingExclusionRunStats) (bool, error) {
	expectTime, expectID := start.cursorTime, start.cursorObjectID
	for i, cand := range res.candidates {
		var nextTime *time.Time
		var nextID *string
		indexed := start.expansionMode != nil && *start.expansionMode == expansionModeIndexed
		if start.state == exclusionStateExpanding && indexed {
			nextTime, nextID = cand.at, &res.candidates[i].objectID
		} else if start.state == exclusionStateReversing {
			nextID = &res.candidates[i].objectID
		} else {
			// Chunked expansion: the cursor moves to the chunk end only after
			// the last candidate; intermediate steps keep the chunk start.
			nextID = expectID
		}
		ok, err := c.oneRecordTx(ctx, model, p, start, expectTime, expectID, cand.objectID, nextTime, nextID, stats)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		expectTime, expectID = nextTime, nextID
	}
	// Close the batch: move to the batch end position and finish if exhausted.
	tx, err := c.beginConsumerTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	st, found, err := lockExclusionStateTx(ctx, tx, p.tenantID, p.exclusionID)
	if err != nil {
		return false, classifyLockError(err)
	}
	if !found || st.state != start.state || !sameCursor(st, expectTime, expectID) {
		return false, tx.Commit(ctx)
	}
	if start.state == exclusionStateExpanding {
		endTime, endID := res.endTime, res.endID
		if start.expansionMode != nil && *start.expansionMode == expansionModeIndexed {
			endTime, endID = expectTime, expectID
			res.exhausted = len(res.candidates) < c.cfg.ExpansionBatchSize
		}
		err = finishExpansionTx(ctx, tx, p, endTime, endID, res.exhausted)
	} else {
		err = finishReversalTx(ctx, tx, p, expectID, res.exhausted)
	}
	if err != nil {
		return false, err
	}
	return res.exhausted, classifyLockError(tx.Commit(ctx))
}

func sameCursor(st exclusionStateRow, t *time.Time, id *string) bool {
	if (st.cursorTime == nil) != (t == nil) || (st.cursorObjectID == nil) != (id == nil) {
		return false
	}
	if t != nil && !st.cursorTime.Equal(*t) {
		return false
	}
	return id == nil || *st.cursorObjectID == *id
}

// oneRecordTx covers (expansion) or uncovers (reversal) one record.
func (c *TrainingExclusionConsumer) oneRecordTx(ctx context.Context, model ingestion.PublishedDataModel, p pendingExclusion, start exclusionStateRow, expectTime *time.Time, expectID *string, objectID string, nextTime *time.Time, nextID *string, stats *TrainingExclusionRunStats) (bool, error) {
	tx, err := c.beginConsumerTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	st, found, err := lockExclusionStateTx(ctx, tx, p.tenantID, p.exclusionID)
	if err != nil {
		return false, classifyLockError(err)
	}
	if !found || st.state != start.state || !sameCursor(st, expectTime, expectID) {
		return false, tx.Commit(ctx)
	}
	defs, err := profileDefinitionsTx(ctx, tx, p.tenantID.String(), st.objectType)
	if err != nil {
		return false, err
	}
	watched := watchedForProfiles(defs)
	table, inModel := model.Tables[st.objectType]
	var effects exclusionEffects
	if st.state == exclusionStateExpanding {
		if !inModel {
			return false, tx.Commit(ctx)
		}
		// Lock by key and re-check the period predicate on the locked row
		// version (READ COMMITTED re-evaluates it after a lock wait).
		q := fmt.Sprintf(`
			SELECT %s FROM %s r
			WHERE r.%s = $4::text AND %s AND %s
			FOR UPDATE OF r`,
			recordSelectList(model.RecordLookupField, "", watched),
			sanitizeIdentifier(schemaNameForModel(model), table.Name),
			sanitizeIdentifier(model.RecordLookupField),
			periodEntityPredicate("r", *st.entityField, "$1::text"),
			periodTimePredicate("r", *st.timeField, "$2::timestamptz", "$3::timestamptz"))
		rows, err := tx.Query(ctx, q, *st.entityValue, st.periodStart.UTC(), st.periodEnd.UTC(), objectID)
		if err != nil {
			return false, classifyLockError(err)
		}
		recs, err := scanLockedRecords(rows, false, watched)
		if err != nil {
			return false, classifyLockError(err)
		}
		if len(recs) == 1 {
			first, err := addCoversTx(ctx, tx, p.tenantID, st.objectType, p.exclusionID, []string{objectID})
			if err != nil {
				return false, err
			}
			if first[objectID] {
				if err := emitExclusionDeltasTx(ctx, tx, p.tenantID, defs, recs, -1); err != nil {
					return false, err
				}
				effects.retracted = 1
			}
		}
		if err := finishExpansionTx(ctx, tx, p, nextTime, nextID, false); err != nil {
			return false, err
		}
	} else {
		var recs map[string]lockedRecord
		if inModel {
			recs, err = lockRecordsByIDTx(ctx, tx, model, table.Name, watched, []string{objectID}, false)
			if err != nil {
				return false, classifyLockError(err)
			}
		}
		uncovered, err := removeCoversTx(ctx, tx, p.tenantID, st.objectType, p.exclusionID, []string{objectID})
		if err != nil {
			return false, err
		}
		if rec, ok := recs[objectID]; ok && uncovered[objectID] {
			if err := emitExclusionDeltasTx(ctx, tx, p.tenantID, defs, []lockedRecord{rec}, 1); err != nil {
				return false, err
			}
			effects.readded = 1
		}
		if err := finishReversalTx(ctx, tx, p, nextID, false); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, classifyLockError(err)
	}
	stats.RecordsRetracted += effects.retracted
	stats.RecordsReadded += effects.readded
	return true, nil
}

// requeuePeriodExpansions restarts the expansion of every active
// entity_period exclusion of a table. The backfill of a profile-purpose
// definition calls it after its definition-cache barrier: from then on every
// create in the table is checked at ingest time, and the re-expansion covers
// records created before, when the table may have had no profile definition
// and therefore no ingest-time check. Re-expansion is idempotent (existing
// covers are kept and emit nothing). Rows being reversed are left alone: the
// row lock serializes this update with the consumer's reversal.
func requeuePeriodExpansions(ctx context.Context, pool *pgxpool.Pool, tenantID, tableName string) error {
	_, err := pool.Exec(ctx, `
		UPDATE core_ingestion.training_exclusion_state
		SET state = 'expanding', cursor_time = NULL, cursor_object_id = NULL, updated_at = NOW()
		WHERE tenant_id = $1 AND object_type = $2 AND scope = 'entity_period' AND state IN ('applied', 'expanding')`,
		tenantID, tableName)
	return err
}
