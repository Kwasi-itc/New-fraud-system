package ports

import (
	"context"
	"time"
)

type TenantModel struct {
	RevisionID          string
	RecordLookupField   string
	ManagedSystemFields []string
	Tables              map[string]TenantModelTable
}

type ManagedIndexJob struct {
	ID             string
	TableName      string
	IndexType      string
	Status         string
	Columns        []string
	IncludeColumns []string
	CompletedAt    *time.Time
}

type TenantModelTable struct {
	ID            string
	Name          string
	Archived      bool
	Fields        map[string]TenantModelField
	LinksToSingle map[string]TenantModelLink
}

type TenantModelField struct {
	Name       string
	Type       string
	Nullable   bool
	Archived   bool
	IsEnum     bool
	EnumValues []string
}

type TenantModelLink struct {
	Name            string
	ParentTableName string
	ParentFieldName string
	ChildTableName  string
	ChildFieldName  string
}

type DataModelReader interface {
	GetTenantModel(ctx context.Context, tenantID string) (TenantModel, error)
	CreateIndexJob(ctx context.Context, tenantID, tableID, indexType string, columns []string, requestedByOperation string) (ManagedIndexJob, error)
	ListIndexJobs(ctx context.Context, tenantID string) ([]ManagedIndexJob, error)
	RetryIndexJob(ctx context.Context, tenantID, jobID string) error
}

type CoveringIndexCreator interface {
	CreateCoveringIndexJob(ctx context.Context, tenantID, tableID, indexType string, columns, includeColumns []string, requestedByOperation string) (ManagedIndexJob, error)
}

// RollupDefinitionRequest identifies an ingestion-owned aggregate rollup.
type RollupDefinitionRequest struct {
	TableName  string `json:"table_name"`
	GroupField string `json:"group_field"`
	TimeField  string `json:"time_field"`
	ValueField string `json:"value_field"`
}
