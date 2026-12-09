package ports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

type IngestionAuditRepository interface {
	Create(ctx context.Context, audit ingestion.IngestionAudit) error
}

type IdempotencyRepository interface {
	Get(ctx context.Context, tenantID uuid.UUID, key string) (*ingestion.IdempotencyKey, error)
	Create(ctx context.Context, record ingestion.IdempotencyKey) error
}

type OutboxEventRepository interface {
	Create(ctx context.Context, event ingestion.OutboxEvent) error
}

type UploadLogRepository interface {
	Create(ctx context.Context, log ingestion.UploadLog) error
	ListByTenantAndObjectType(ctx context.Context, tenantID uuid.UUID, objectType string) ([]ingestion.UploadLog, error)
	GetByID(ctx context.Context, id uuid.UUID) (ingestion.UploadLog, error)
	Update(ctx context.Context, log ingestion.UploadLog) error
	StartAttempt(ctx context.Context, id uuid.UUID, startedAt time.Time) (ingestion.UploadLog, error)
}

type DeferredIngestRepository interface {
	Create(ctx context.Context, execution ingestion.DeferredIngest) error
	GetByID(ctx context.Context, id uuid.UUID) (ingestion.DeferredIngest, error)
	Update(ctx context.Context, execution ingestion.DeferredIngest) error
	StartAttempt(ctx context.Context, id uuid.UUID, startedAt time.Time) (ingestion.DeferredIngest, error)
	MetricsSnapshot(ctx context.Context, now time.Time) (ingestion.DeferredIngestMetrics, error)
}

type TenantDataWriter interface {
	UpsertRecord(ctx context.Context, model ingestion.PublishedDataModel, objectType string, record map[string]any, mode ingestion.Mode, now time.Time) (string, error)
}

type TenantDataReader interface {
	GetRecord(ctx context.Context, model ingestion.PublishedDataModel, objectType, objectID string) (map[string]any, error)
	ListRecords(ctx context.Context, model ingestion.PublishedDataModel, objectType string, limit int) ([]map[string]any, error)
	QueryRecords(ctx context.Context, model ingestion.PublishedDataModel, objectType, fieldName, value string, limit int) ([]map[string]any, error)
	AggregateRecords(ctx context.Context, model ingestion.PublishedDataModel, query ingestion.AggregateQuery) (any, error)
}

const (
	IdempotencyResponseKindSingle = "single"
	IdempotencyResponseKindBatch  = "batch"
)

type MutationStore interface {
	// RecordIngestion writes the audit row and the outbox event of an
	// ingested record in the transaction. The writes may be deferred to the
	// end of the transaction (the PostgreSQL store pipelines them with the
	// transaction's other derived writes before commit); their errors are
	// then returned by TransactionManager.Run, never silently dropped.
	RecordIngestion(ctx context.Context, audit ingestion.IngestionAudit, event ingestion.OutboxEvent) error
	Audits() IngestionAuditRepository
	Idempotency() IdempotencyRepository
	OutboxEvents() OutboxEventRepository
	UploadLogs() UploadLogRepository
	DeferredIngests() DeferredIngestRepository
	TenantWriter() TenantDataWriter
	TenantReader() TenantDataReader
	RawTx() pgx.Tx
}

type TransactionManager interface {
	Run(ctx context.Context, fn func(MutationStore) error) error
}

type Clock interface {
	Now() time.Time
}

type IDGenerator interface {
	New() uuid.UUID
}
