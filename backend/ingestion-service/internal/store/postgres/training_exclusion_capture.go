package postgres

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// Ingest-path side of training exclusions (STATISTICAL_INTELLIGENCE_PLAN.md
// section 3.6, Phase 2D). The consumer (training_exclusion_consumer.go) owns
// core_ingestion.training_excluded_records; this file keeps the write path
// consistent with it:
//
//   - Deltas of profile-purpose definitions are flagged excluded for records
//     that are covered at flush time (migration 000016; before it they were
//     dropped). The applier folds them into the buckets' excluded_* columns,
//     never into the profile baseline, so a patch of an excluded record never
//     re-enters the profile while the all-activity totals (baseline plus
//     excluded) follow the record's current values. When the record's last
//     covering exclusion is reversed, the consumer moves its current values
//     back from the excluded columns to the baseline.
//   - Records created in a profiled table, or in a table with an active
//     seen-value set, are checked against active period exclusions of that
//     table and covered when they match (training_exclusion_cover_created,
//     migration 000017).
//
// Lock order (shared with the consumer): tenant row locks first (taken by the
// tenant writes), then the per-table advisory lock, which the ingest path
// takes shared inside training_exclusion_cover_created and never holds while
// waiting for a row lock. The consumer takes the advisory lock exclusive only
// in transactions that hold no tenant row lock, and locks rows NOWAIT once it
// holds it.
//
// Visibility: every statement here is a new READ COMMITTED statement issued
// after the tenant writes (the statements are pipelined, but each still takes
// its own snapshot when it starts), so it sees any consumer transaction that
// committed before this transaction obtained its row locks (patches) or the
// shared advisory lock (creates).

// capturedCreatedRecord is a record created in a table with at least one
// active profile-purpose rollup definition or active seen-value set.
type capturedCreatedRecord struct {
	source captureSource
}

type captureTableKey struct {
	tenantID, tableName string
}

// flushRollupCaptureTx writes the rollup deltas of one ingest transaction,
// applying training exclusions to profile-purpose deltas, as one pipelined
// round trip (see queueRollupCapture). Production writes go through
// TransactionManager, which sends the same statements in the transaction's
// final pipeline together with the audit, outbox and seen-value writes.
func flushRollupCaptureTx(ctx context.Context, tx pgx.Tx, deltas []ingestion.RollupDelta, created []capturedCreatedRecord) error {
	b := &pgx.Batch{}
	if err := queueRollupCapture(b, deltas, created); err != nil {
		return err
	}
	if b.Len() == 0 {
		return nil
	}
	return tx.SendBatch(ctx, b).Close()
}

// queueRollupCapture appends to b the statements that write the rollup
// deltas of one ingest transaction:
//
//  1. per (tenant, table) with created records, in (tenant, table) order so
//     the shared advisory locks are always taken in the same order, one call
//     of training_exclusion_cover_created (migration 000017): it takes the
//     shared per-table advisory lock, re-reads the table's active period
//     exclusions under it and covers the created records that fall in one;
//  2. the delta insert. Statements of a pipeline run in order and each takes
//     its own snapshot, so its cover probe sees the covers written by 1.
//
// Cost: with no profile-purpose deltas and no created records it is exactly
// the insertRollupDeltasTx statement. Otherwise the delta INSERT carries one
// primary-key cover probe per profile-purpose delta, and each table with
// created records adds one function call (the lock and one index probe of
// training_exclusion_state when the table has no active period; one planned
// insert per (entity field, time field) pair when it has). None of these
// statements adds a round trip: the caller sends b once.
func queueRollupCapture(b *pgx.Batch, deltas []ingestion.RollupDelta, created []capturedCreatedRecord) error {
	queueCoverCreatedRecords(b, created)
	if len(deltas) == 0 {
		return nil
	}
	scoped := false
	for _, d := range deltas {
		if d.ExclusionScoped {
			scoped = true
			break
		}
	}
	var (
		sql  string
		args []any
		err  error
	)
	if scoped {
		sql, args, err = capturedRollupDeltasInsert(deltas)
	} else {
		sql, args, err = rollupDeltasInsert(deltas)
	}
	if err != nil {
		return err
	}
	b.Queue(sql, args...)
	return nil
}

// coverCreatedRecordsTx covers the created records that fall in an active
// period exclusion of their table (step 1 of queueRollupCapture) in one round
// trip.
func coverCreatedRecordsTx(ctx context.Context, tx pgx.Tx, created []capturedCreatedRecord) error {
	b := &pgx.Batch{}
	queueCoverCreatedRecords(b, created)
	if b.Len() == 0 {
		return nil
	}
	return tx.SendBatch(ctx, b).Close()
}

// coverCreatedRecordsSQL: $1 tenant, $2 table (the covers' object_type and
// the advisory lock key), $3 tenant schema, $4 lookup field, $5 the created
// records' lookup keys.
const coverCreatedRecordsSQL = `SELECT core_ingestion.training_exclusion_cover_created($1::uuid, $2::text, $3::text, $4::text, $5::text[])`

func queueCoverCreatedRecords(b *pgx.Batch, created []capturedCreatedRecord) {
	if len(created) == 0 {
		return
	}
	byTable := map[captureTableKey][]captureSource{}
	for _, c := range created {
		k := captureTableKey{tenantID: c.source.tenantID, tableName: c.source.tableName}
		byTable[k] = append(byTable[k], c.source)
	}
	keys := make([]captureTableKey, 0, len(byTable))
	for k := range byTable {
		keys = append(keys, k)
	}
	// Advisory locks in a consistent order across transactions.
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].tenantID != keys[j].tenantID {
			return keys[i].tenantID < keys[j].tenantID
		}
		return keys[i].tableName < keys[j].tableName
	})
	for _, k := range keys {
		sources := byTable[k]
		ids := make([]string, 0, len(sources))
		seen := make(map[string]struct{}, len(sources))
		for _, s := range sources {
			if _, ok := seen[s.objectID]; ok {
				continue
			}
			seen[s.objectID] = struct{}{}
			ids = append(ids, s.objectID)
		}
		sort.Strings(ids)
		src := sources[0]
		b.Queue(coverCreatedRecordsSQL, src.tenantID, src.tableName, src.schemaName, src.lookupField, ids)
	}
}

// periodEntityPredicate and periodTimePredicate define "an entity_period
// exclusion covers this row" for the consumer's expansion. The ingest path
// evaluates the same predicate inside training_exclusion_cover_created
// (migration 000017), so the created record is matched in the statement that
// takes the advisory lock; TestTrainingExclusionCoverFunctionMatchesExpansion
// pins the two to the same result.
func periodEntityPredicate(alias, entityField, valueExpr string) string {
	return fmt.Sprintf("%s.%s::text = %s", alias, sanitizeIdentifier(entityField), valueExpr)
}

func periodTimePredicate(alias, timeField, startExpr, endExpr string) string {
	col := alias + "." + sanitizeIdentifier(timeField)
	return fmt.Sprintf("%s >= %s AND %s < %s", col, startExpr, col, endExpr)
}

// capturedRollupDeltasInsert is rollupDeltasInsert with training exclusions
// applied to profile-purpose deltas, in the same single statement: a
// profile-purpose delta of a covered record is written with excluded = true
// (and without its histogram bin), so the applier adds it to the bucket's
// excluded columns instead of the profile baseline. The cover probe is the
// primary-key probe the earlier anti-join used; deltas of uncovered records
// and of aggregate-purpose definitions are written exactly as before.
func capturedRollupDeltasInsert(deltas []ingestion.RollupDelta) (string, []any, error) {
	for _, d := range deltas {
		if d.ExclusionScoped && d.SourceTable == "" {
			return "", nil, fmt.Errorf("profile-purpose rollup delta for definition %s has no source record", d.DefinitionID)
		}
		if d.Excluded {
			// Ingest decides the flag in SQL from the covers.
			return "", nil, fmt.Errorf("ingest rollup delta for definition %s is pre-flagged excluded", d.DefinitionID)
		}
	}
	return capturedRollupDeltasInsertSQL, capturedRollupDeltaArgs(deltas), nil
}

// capturedRollupDeltasInsertSQL: $1-$10 the delta columns, $11 source table,
// $12 source record key, $13 exclusion scope (profile-purpose). OFFSET 0
// keeps the lateral subquery from being pulled up: pulled up, its EXISTS is
// planned twice (once for value_bin, once for excluded), doubling the cover
// probes (TestTrainingExclusionQueryPlans).
const capturedRollupDeltasInsertSQL = `
		INSERT INTO core_ingestion.rollup_deltas (
			tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, value_bin, source_object_id, excluded
		)
		SELECT d.tenant_id, d.definition_id, d.group_value, d.partition_value, d.event_time,
			d.d_rows, d.d_value_count, d.d_value_sum, d.d_value_sum_sq,
			CASE WHEN x.excluded THEN NULL ELSE d.value_bin END, NULLIF(d.source_object_id, ''), x.excluded
		FROM unnest(
			$1::uuid[], $2::uuid[], $3::text[], $4::text[], $5::timestamptz[],
			$6::bigint[], $7::bigint[], $8::numeric[], $9::numeric[], $10::integer[],
			$11::text[], $12::text[], $13::boolean[]
		) AS d(tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, value_bin,
			source_table, source_object_id, scoped)
		CROSS JOIN LATERAL (
			SELECT d.scoped AND EXISTS (
				SELECT 1 FROM core_ingestion.training_excluded_records e
				WHERE e.tenant_id = d.tenant_id AND e.object_type = d.source_table AND e.object_id = d.source_object_id
			) AS excluded
			OFFSET 0
		) x
	`

func capturedRollupDeltaArgs(deltas []ingestion.RollupDelta) []any {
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
	tables := make([]string, n)
	objectIDs := make([]string, n)
	scoped := make([]bool, n)
	for i, d := range deltas {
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
		tables[i] = d.SourceTable
		objectIDs[i] = d.SourceObjectID
		scoped[i] = d.ExclusionScoped
	}
	return []any{tenantIDs, definitionIDs, groups, partitions, eventTimes, dRows, dValueCounts, dSums, dSumSqs, bins, tables, objectIDs, scoped}
}

// exclusionAntiJoinSQL returns the predicate that leaves covered records out
// of a profile-purpose definition's backfill and reconcile reads, or "" for
// definitions that count every record. outerRef is the outer table's alias or
// already-quoted qualified name; it is required because the excluded-records
// table has its own object_id column, which an unqualified reference would
// resolve to. tenantParam and tableParam are the positional parameters
// holding the tenant id and table name.
func exclusionAntiJoinSQL(def ingestion.RollupDefinition, lookupField, outerRef string, tenantParam, tableParam int) string {
	if !def.ExcludedFromTraining() {
		return ""
	}
	if outerRef == "" {
		panic("exclusionAntiJoinSQL: outer table reference is required")
	}
	col := outerRef + "." + sanitizeIdentifier(lookupField)
	return fmt.Sprintf(` AND NOT EXISTS (
		SELECT 1 FROM core_ingestion.training_excluded_records xr
		WHERE xr.tenant_id = $%d::uuid AND xr.object_type = $%d::text AND xr.object_id = %s::text)`,
		tenantParam, tableParam, col)
}

// exclusionCoveredSQL returns a boolean expression that is true for a row of
// a profile-purpose definition's table covered by a training exclusion (the
// same primary-key probe as exclusionAntiJoinSQL), or "false" for
// definitions that count every record. Backfill and reconciliation group by
// it to compute the exclusion-adjusted and the excluded contributions in one
// read. Arguments as for exclusionAntiJoinSQL.
func exclusionCoveredSQL(def ingestion.RollupDefinition, lookupField, outerRef string, tenantParam, tableParam int) string {
	if !def.ExcludedFromTraining() {
		return "false"
	}
	if outerRef == "" {
		panic("exclusionCoveredSQL: outer table reference is required")
	}
	col := outerRef + "." + sanitizeIdentifier(lookupField)
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM core_ingestion.training_excluded_records xr
		WHERE xr.tenant_id = $%d::uuid AND xr.object_type = $%d::text AND xr.object_id = %s::text)`,
		tenantParam, tableParam, col)
}
