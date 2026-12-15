package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type RollupRepository struct {
	pool *pgxpool.Pool
}

func NewRollupRepository(pool *pgxpool.Pool) RollupRepository {
	return RollupRepository{pool: pool}
}

var ErrRollupDefinitionDisabled = errors.New("rollup definition is disabled; explicit reactivation is required")

// RegisterAggregateDefinition admits only unpartitioned aggregate definitions.
// Equivalent active definitions are returned unchanged even at cap. Only the
// operator API may explicitly reactivate a disabled definition.
func (r RollupRepository) RegisterAggregateDefinition(ctx context.Context, def ingestion.RollupDefinition, maxPerTable int, reactivate bool) (ingestion.RollupDefinition, bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ingestion.RollupDefinition{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := lockRollupDefinitionTable(ctx, tx, def.TenantID, def.TableName); err != nil {
		return ingestion.RollupDefinition{}, false, err
	}
	// An equivalent active definition is a read, not a write; do not wait
	// for a backfill chunk holding the definition row lock.
	existing, err := scanRollupDefinition(tx.QueryRow(ctx, `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND table_name = $2 AND group_field = $3 AND time_field = $4 AND value_field = $5
			AND purpose = 'aggregate' AND partition_field = ''`, def.TenantID, def.TableName, def.GroupField, def.TimeField, def.ValueField))
	switch {
	case err == nil && existing.Status != ingestion.RollupStatusDisabled:
		return existing, false, tx.Commit(ctx)
	case err == nil && !reactivate:
		return ingestion.RollupDefinition{}, false, ErrRollupDefinitionDisabled
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return ingestion.RollupDefinition{}, false, err
	}
	active, err := countActiveRollupsByTable(ctx, tx, def.TenantID, def.TableName)
	if err != nil {
		return ingestion.RollupDefinition{}, false, err
	}
	if active >= maxPerTable {
		return ingestion.RollupDefinition{}, false, ErrRollupTableCapExceeded
	}
	def.Purpose, def.PartitionField, def.Status = ingestion.RollupPurposeAggregate, "", ingestion.RollupStatusCapturing
	registered, err := upsertRollupDefinition(ctx, tx, def)
	if err != nil {
		return ingestion.RollupDefinition{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ingestion.RollupDefinition{}, false, err
	}
	return registered, true, nil
}

// Creation paths share this narrow lock, including profiles whose definitions
// count toward the same table cap. No network calls occur under it.
func lockRollupDefinitionTable(ctx context.Context, tx pgx.Tx, tenantID, tableName string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('rollup_definitions:' || $1::text || ':' || $2::text))`, tenantID, tableName)
	return err
}

func (r RollupRepository) UpsertDefinition(ctx context.Context, def ingestion.RollupDefinition) (ingestion.RollupDefinition, error) {
	return upsertRollupDefinition(ctx, r.pool, def)
}

// upsertRollupDefinition inserts or re-activates a definition identified by
// (tenant, table, group, time, value, purpose, partition_field).
func upsertRollupDefinition(ctx context.Context, q txExecutor, def ingestion.RollupDefinition) (ingestion.RollupDefinition, error) {
	const stmt = `
		INSERT INTO core_ingestion.rollup_definitions (
			tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $11, $12, $8, $9, NULL, $10, $10)
		ON CONFLICT (tenant_id, table_name, group_field, time_field, value_field, purpose, partition_field)
		DO UPDATE SET
			value_type = EXCLUDED.value_type,
			model_version = EXCLUDED.model_version,
			status = CASE
				WHEN core_ingestion.rollup_definitions.status = 'disabled' THEN 'capturing'
				ELSE core_ingestion.rollup_definitions.status
			END,
			updated_at = EXCLUDED.updated_at
		RETURNING tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
	`
	now := def.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	purpose := def.Purpose
	if purpose == "" {
		purpose = ingestion.RollupPurposeAggregate
	}
	return scanRollupDefinition(q.QueryRow(
		ctx, stmt,
		def.TenantID, def.ID, def.TableName, def.GroupField, def.TimeField, def.ValueField,
		string(def.ValueType), def.ModelVersion, string(def.Status), now,
		string(purpose), def.PartitionField,
	))
}

func (r RollupRepository) GetDefinition(ctx context.Context, tenantID, id string) (ingestion.RollupDefinition, error) {
	const stmt = `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2
	`
	return scanRollupDefinition(r.pool.QueryRow(ctx, stmt, tenantID, id))
}

// ListDefinitionsByTenant returns the tenant's definitions with their
// backfill progress (the rollup definitions API).
func (r RollupRepository) ListDefinitionsByTenant(ctx context.Context, tenantID string) ([]ingestion.RollupDefinition, error) {
	stmt := `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from,
			` + rollupBackfillProgressColumns("") + `
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1
		ORDER BY table_name, created_at
	`
	rows, err := r.pool.Query(ctx, stmt, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ingestion.RollupDefinition
	for rows.Next() {
		def, err := scanRollupDefinitionWithProgress(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, def)
	}
	return out, rows.Err()
}

// GetDefinitionWithProgress is GetDefinition with the backfill progress.
func (r RollupRepository) GetDefinitionWithProgress(ctx context.Context, tenantID, id string) (ingestion.RollupDefinition, error) {
	return scanRollupDefinitionWithProgress(r.pool.QueryRow(ctx, `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from,
			`+rollupBackfillProgressColumns("")+`
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

func (r RollupRepository) ListDefinitionsByTable(ctx context.Context, tenantID, tableName string) ([]ingestion.RollupDefinition, error) {
	const stmt = `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND table_name = $2
		ORDER BY created_at
	`
	return r.listDefinitions(ctx, stmt, tenantID, tableName)
}

func (r RollupRepository) ListAllReadyDefinitions(ctx context.Context) ([]ingestion.RollupDefinition, error) {
	const stmt = `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
		FROM core_ingestion.rollup_definitions
		WHERE status = 'ready'
		ORDER BY tenant_id, id
	`
	return r.listDefinitions(ctx, stmt)
}

func (r RollupRepository) UpdateDefinitionStatus(ctx context.Context, tenantID, id string, status ingestion.RollupStatus, backfillSnapshot *string) error {
	const stmt = `
		UPDATE core_ingestion.rollup_definitions
		SET status = $3,
			backfill_snapshot = CASE WHEN $4::text IS NULL THEN backfill_snapshot ELSE $4::pg_snapshot END,
			updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2
	`
	_, err := r.pool.Exec(ctx, stmt, tenantID, id, string(status), backfillSnapshot)
	return err
}

// ResetDefinitionToCapturing starts a backfill run: the definition returns to
// 'capturing' and is stamped with runID (the backfill fence, see
// RunRollupBackfill). A disabled definition is left alone and
// ErrRollupBackfillSuperseded is returned.
func (r RollupRepository) ResetDefinitionToCapturing(ctx context.Context, tenantID, id string, runID uuid.UUID) error {
	const stmt = `
		UPDATE core_ingestion.rollup_definitions
		SET status = 'capturing',
			backfill_snapshot = NULL,
			backfill_run_id = $3,
			backfill_as_of = NULL,
			backfill_started_at = NULL,
			backfill_cursor = NULL,
			backfill_rows_scanned = 0,
			backfill_rows_estimate = NULL,
			backfill_chunks = 0,
			backfill_updated_at = NULL,
			backfill_completed_at = NULL,
			updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2 AND status <> 'disabled'
	`
	tag, err := r.pool.Exec(ctx, stmt, tenantID, id, runID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRollupBackfillSuperseded
	}
	return nil
}

func (r RollupRepository) FastForwardModelVersion(ctx context.Context, tenantID, id, modelVersion string) error {
	const stmt = `
		UPDATE core_ingestion.rollup_definitions
		SET model_version = $3,
			updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2
	`
	_, err := r.pool.Exec(ctx, stmt, tenantID, id, modelVersion)
	return err
}

func countActiveRollupsByTable(ctx context.Context, q txExecutor, tenantID, tableName string) (int, error) {
	const stmt = `
		SELECT COUNT(*)
		FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND table_name = $2 AND status <> 'disabled'
	`
	var count int
	err := q.QueryRow(ctx, stmt, tenantID, tableName).Scan(&count)
	return count, err
}

func (r RollupRepository) CountDefinitionsByStatus(ctx context.Context) (map[string]int, error) {
	const stmt = `
		SELECT status, COUNT(*)
		FROM core_ingestion.rollup_definitions
		GROUP BY status
	`
	rows, err := r.pool.Query(ctx, stmt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		out[status] = count
	}
	return out, rows.Err()
}

// PendingDeltasCountCap bounds CountPendingDeltas, so that a metrics scrape
// never scans an arbitrarily large backlog.
const PendingDeltasCountCap = 1_000_000

// CountPendingDeltas counts pending deltas across all definitions, up to
// PendingDeltasCountCap.
func (r RollupRepository) CountPendingDeltas(ctx context.Context) (int64, error) {
	const stmt = `SELECT count(*) FROM (SELECT 1 FROM core_ingestion.rollup_deltas LIMIT $1) b`
	var count int64
	err := r.pool.QueryRow(ctx, stmt, PendingDeltasCountCap).Scan(&count)
	return count, err
}

// PipelineMetrics reads the database-backed pipeline snapshot.
func (r RollupRepository) PipelineMetrics(ctx context.Context) (RollupPipelineMetrics, error) {
	return ReadRollupPipelineMetrics(ctx, r.pool)
}

func (r RollupRepository) listDefinitions(ctx context.Context, stmt string, args ...any) ([]ingestion.RollupDefinition, error) {
	rows, err := r.pool.Query(ctx, stmt, args...)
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

// rollupBackfillProgressColumns are the progress columns read by
// scanRollupDefinitionWithProgress, after the base definition columns.
func rollupBackfillProgressColumns(prefix string) string {
	cols := []string{"backfill_run_id", "backfill_started_at", "backfill_updated_at", "backfill_completed_at",
		"backfill_rows_scanned", "backfill_rows_estimate", "backfill_chunks"}
	for i, c := range cols {
		cols[i] = prefix + c
	}
	return strings.Join(cols, ", ")
}

type rollupBackfillProgressScan struct {
	runID                          *uuid.UUID
	startedAt, updatedAt, complete *time.Time
	scanned                        int64
	estimate                       *int64
	chunks                         int
}

func (p *rollupBackfillProgressScan) dest() []any {
	return []any{&p.runID, &p.startedAt, &p.updatedAt, &p.complete, &p.scanned, &p.estimate, &p.chunks}
}

func (p rollupBackfillProgressScan) progress() *ingestion.RollupBackfillProgress {
	if p.runID == nil || p.startedAt == nil {
		return nil
	}
	return &ingestion.RollupBackfillProgress{
		RunID: p.runID.String(), StartedAt: p.startedAt.UTC(), UpdatedAt: p.updatedAt, CompletedAt: p.complete,
		RowsScanned: p.scanned, RowsEstimate: p.estimate, Chunks: p.chunks,
	}
}

func scanRollupDefinitionWithProgress(row pgx.Row) (ingestion.RollupDefinition, error) {
	var def ingestion.RollupDefinition
	var valueType, purpose, status string
	var p rollupBackfillProgressScan
	dest := append([]any{
		&def.TenantID, &def.ID, &def.TableName, &def.GroupField, &def.TimeField, &def.ValueField,
		&valueType, &purpose, &def.PartitionField, &def.ModelVersion, &status, &def.BackfillSnapshot, &def.CreatedAt, &def.UpdatedAt,
		&def.AllActivityFrom,
	}, p.dest()...)
	if err := row.Scan(dest...); err != nil {
		return ingestion.RollupDefinition{}, err
	}
	def.ValueType = ingestion.RollupValueType(valueType)
	def.Purpose = ingestion.RollupPurpose(purpose)
	def.Status = ingestion.RollupStatus(status)
	def.Backfill = p.progress()
	return def, nil
}

func scanRollupDefinition(row pgx.Row) (ingestion.RollupDefinition, error) {
	var def ingestion.RollupDefinition
	var valueType string
	var purpose string
	var status string
	err := row.Scan(
		&def.TenantID, &def.ID, &def.TableName, &def.GroupField, &def.TimeField, &def.ValueField,
		&valueType, &purpose, &def.PartitionField, &def.ModelVersion, &status, &def.BackfillSnapshot, &def.CreatedAt, &def.UpdatedAt,
		&def.AllActivityFrom,
	)
	if err != nil {
		return ingestion.RollupDefinition{}, err
	}
	def.ValueType = ingestion.RollupValueType(valueType)
	def.Purpose = ingestion.RollupPurpose(purpose)
	def.Status = ingestion.RollupStatus(status)
	return def, nil
}

// insertRollupDeltasTx writes every delta of an ingest transaction in one
// statement. Arrays keep the parameter count fixed regardless of batch size.
func insertRollupDeltasTx(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	sql, args, err := rollupDeltasInsert(deltas)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

// rollupDeltasInsert returns the statement of insertRollupDeltasTx, for
// callers that send it in a pipeline. deltas must not be empty.
func rollupDeltasInsert(deltas []ingestion.RollupDelta) (string, []any, error) {
	n := len(deltas)
	tenantIDs := make([]string, n)
	definitionIDs := make([]string, n)
	groups := make([]string, n)
	partitions := make([]string, n)
	eventTimes := make([]time.Time, n)
	dRows := make([]int64, n)
	dValueCounts := make([]int64, n)
	dSums := make([]string, n)
	dSumSqs := make([]string, n)
	bins := make([]*int32, n)
	urgent := make([]bool, n)
	excluded := make([]bool, n)
	sources := make([]*string, n)
	flagged := false
	for i, d := range deltas {
		if d.Excluded {
			// Excluded deltas exist only for profile-purpose definitions: the
			// exact Aggregator path reads aggregate-purpose deltas without
			// looking at the flag (rollup_planner.go, branch 2).
			if !d.ExclusionScoped {
				return "", nil, fmt.Errorf("excluded rollup delta for definition %s, which is not profile-purpose", d.DefinitionID)
			}
			if d.ValueBin != nil {
				return "", nil, fmt.Errorf("excluded rollup delta for definition %s carries a histogram bin", d.DefinitionID)
			}
		}
		if d.SourceObjectID != "" {
			src := d.SourceObjectID
			sources[i] = &src
		}
		urgent[i] = d.Urgent
		excluded[i] = d.Excluded
		flagged = flagged || d.Urgent || d.Excluded
		tenantIDs[i] = d.TenantID
		definitionIDs[i] = d.DefinitionID
		groups[i] = d.GroupValue
		partitions[i] = d.PartitionValue
		eventTimes[i] = d.EventTime.UTC()
		dRows[i] = d.DRows
		dValueCounts[i] = d.DValueCount
		dSums[i] = nonEmptyNumeric(d.DValueSum)
		dSumSqs[i] = nonEmptyNumeric(d.DValueSumSq)
		bins[i] = d.ValueBin
	}
	if flagged {
		// Only the training exclusion consumer writes urgent or excluded
		// deltas through this function (ingest flags excluded deltas in
		// insertCapturedRollupDeltasTx); the ingest path keeps the statement
		// below and the column defaults.
		return `
			INSERT INTO core_ingestion.rollup_deltas (
				tenant_id, definition_id, group_value, partition_value, event_time,
				d_rows, d_value_count, d_value_sum, d_value_sum_sq, value_bin, urgent, excluded, source_object_id
			)
			SELECT * FROM unnest(
				$1::uuid[], $2::uuid[], $3::text[], $4::text[], $5::timestamptz[],
				$6::bigint[], $7::bigint[], $8::numeric[], $9::numeric[], $10::integer[], $11::boolean[], $12::boolean[], $13::text[]
			)
		`, []any{tenantIDs, definitionIDs, groups, partitions, eventTimes, dRows, dValueCounts, dSums, dSumSqs, bins, urgent, excluded, sources}, nil
	}
	return `
		INSERT INTO core_ingestion.rollup_deltas (
			tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, value_bin, source_object_id
		)
		SELECT * FROM unnest(
			$1::uuid[], $2::uuid[], $3::text[], $4::text[], $5::timestamptz[],
			$6::bigint[], $7::bigint[], $8::numeric[], $9::numeric[], $10::integer[], $11::text[]
		)
	`, []any{tenantIDs, definitionIDs, groups, partitions, eventTimes, dRows, dValueCounts, dSums, dSumSqs, bins, sources}, nil
}

func nonEmptyNumeric(s string) string {
	if strings.TrimSpace(s) == "" {
		return "0"
	}
	return s
}

// ListDefinitionsNeedingBackfill returns definitions (all tenants) whose
// buckets must be (re)built: new or re-activated ('capturing') and
// interrupted ('backfilling').
func (r RollupRepository) ListDefinitionsNeedingBackfill(ctx context.Context) ([]ingestion.RollupDefinition, error) {
	const stmt = `
		SELECT tenant_id, id, table_name, group_field, time_field, value_field,
			value_type, purpose, partition_field, model_version, status, backfill_snapshot::text, created_at, updated_at, all_activity_from
		FROM core_ingestion.rollup_definitions
		WHERE status IN ('capturing', 'backfilling')
		ORDER BY created_at
	`
	return r.listDefinitions(ctx, stmt)
}

// ListTenantsWithStatisticalDefinitions returns tenants owning any rollup,
// profile or seen-value definition that is not disabled.
func ListTenantsWithStatisticalDefinitions(ctx context.Context, pool *pgxpool.Pool) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx, `
		SELECT tenant_id FROM core_ingestion.rollup_definitions WHERE status <> 'disabled'
		UNION
		SELECT tenant_id FROM core_ingestion.seen_value_definitions WHERE status = 'active'
		ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
