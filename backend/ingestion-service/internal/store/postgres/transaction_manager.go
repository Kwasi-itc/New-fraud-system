package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

type TransactionManager struct {
	db          *pgxpool.Pool
	rollupCache *RollupDefinitionCache
	seenCache   *SeenValueDefinitionCache
}

func NewTransactionManager(db *pgxpool.Pool) TransactionManager {
	var cache *RollupDefinitionCache
	var seenCache *SeenValueDefinitionCache
	if db != nil {
		cache = NewRollupDefinitionCache(db, DefaultRollupDefinitionCacheTTL)
		seenCache = NewSeenValueDefinitionCache(db, DefaultRollupDefinitionCacheTTL)
	}
	return TransactionManager{db: db, rollupCache: cache, seenCache: seenCache}
}

func (m TransactionManager) RollupCache() *RollupDefinitionCache {
	return m.rollupCache
}

func (m TransactionManager) SeenValueCache() *SeenValueDefinitionCache {
	return m.seenCache
}

func (m TransactionManager) Run(ctx context.Context, fn func(ports.MutationStore) error) error {
	return m.runWithHook(ctx, fn, nil)
}

// runWithHook is Run with an optional callback after the derived writes and
// before commit (tests inspect the transaction there).
func (m TransactionManager) runWithHook(ctx context.Context, fn func(ports.MutationStore) error, beforeCommit func(pgx.Tx) error) error {
	tx, err := m.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	deltaBuf := &[]ingestion.RollupDelta{}
	createdBuf := &[]capturedCreatedRecord{}
	seenBuf := &[]ingestion.SeenValueSighting{}
	final := &pgx.Batch{}
	store := mutationStore{tx: tx, rollupCache: m.rollupCache, deltaBuf: deltaBuf, createdBuf: createdBuf,
		seenCache: m.seenCache, seenBuf: seenBuf, final: final}
	if err := fn(store); err != nil {
		return err
	}
	// The transaction's final pipeline, sent as one round trip after every
	// tenant write: the audit and outbox rows queued by RecordIngestion, then
	// the derived statistical writes of the whole transaction (single record
	// or batch), each only when needed: the training exclusion check of
	// created records (one call per table), the rollup delta insert and the
	// seen-value upsert. Statements of a pipeline run in order, each with its
	// own snapshot, and the first error aborts the transaction.
	if len(*deltaBuf) > 0 || len(*createdBuf) > 0 || len(*seenBuf) > 0 {
		// The derived statements bind their rows as arrays. With per-execution
		// (custom) plans PostgreSQL re-plans them on every call, because a
		// custom plan sized to the actual array always looks cheaper than the
		// generic one; planning the seen-value upsert alone cost more server
		// time than executing it. Their generic plans are the same index
		// paths (documentation/statistical-definition-query-plans.txt), so
		// the rest of this transaction, which is only these statements and
		// the commit, uses the cached generic plan.
		final.Queue(genericPlansForRestOfTransactionSQL)
	}
	if len(*deltaBuf) > 0 || len(*createdBuf) > 0 {
		if err := queueRollupCapture(final, *deltaBuf, *createdBuf); err != nil {
			return err
		}
	}
	if len(*seenBuf) > 0 {
		sql, args, err := seenValuesUpsert(*seenBuf)
		if err != nil {
			return err
		}
		final.Queue(sql, args...)
	}
	if final.Len() > 0 {
		if err := tx.SendBatch(ctx, final).Close(); err != nil {
			return err
		}
	}

	if beforeCommit != nil {
		if err := beforeCommit(tx); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// genericPlansForRestOfTransactionSQL is queued in the final pipeline before
// the derived statistical writes (see Run).
const genericPlansForRestOfTransactionSQL = `SET LOCAL plan_cache_mode = force_generic_plan`

type mutationStore struct {
	tx          pgx.Tx
	rollupCache *RollupDefinitionCache
	deltaBuf    *[]ingestion.RollupDelta
	createdBuf  *[]capturedCreatedRecord
	seenCache   *SeenValueDefinitionCache
	seenBuf     *[]ingestion.SeenValueSighting
	// final is sent once, before commit (Run).
	final *pgx.Batch
}

// RecordIngestion queues the audit row and the outbox event in the
// transaction's final pipeline, which Run sends before commit together with
// the derived statistical writes, so a single-record ingest pays one round
// trip for all of them. An error of either insert is returned by Run, and
// the transaction rolls back the record as well as both supporting writes.
func (s mutationStore) RecordIngestion(_ context.Context, audit ingestion.IngestionAudit, event ingestion.OutboxEvent) error {
	s.final.Queue(insertAuditSQL, auditArgs(audit)...)
	s.final.Queue(insertOutboxSQL, outboxArgs(event)...)
	return nil
}

func (s mutationStore) Audits() ports.IngestionAuditRepository {
	return NewIngestionAuditRepository(s.tx)
}
func (s mutationStore) Idempotency() ports.IdempotencyRepository {
	return NewIdempotencyRepository(s.tx)
}
func (s mutationStore) OutboxEvents() ports.OutboxEventRepository {
	return NewOutboxEventRepository(s.tx)
}
func (s mutationStore) UploadLogs() ports.UploadLogRepository { return NewUploadLogRepository(s.tx) }
func (s mutationStore) DeferredIngests() ports.DeferredIngestRepository {
	return NewDeferredIngestRepository(s.tx)
}
func (s mutationStore) TenantWriter() ports.TenantDataWriter {
	return NewTenantDataWriterWithRollups(s.tx, s.rollupCache, s.deltaBuf).
		withCreatedRecords(s.createdBuf).
		WithSeenValues(s.seenCache, s.seenBuf)
}
func (s mutationStore) TenantReader() ports.TenantDataReader { return NewTenantDataReader(s.tx) }
func (s mutationStore) RawTx() pgx.Tx                        { return s.tx }
