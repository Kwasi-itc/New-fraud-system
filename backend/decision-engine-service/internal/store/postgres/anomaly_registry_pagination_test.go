package postgres

import (
	"context"
	"math"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/google/uuid"
)

func TestListFeatureSetVersionsPaginatesFromInt4Maximum(t *testing.T) {
	db := workflowTestDB(t)
	ctx := context.Background()
	tenantID, setID := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO core.anomaly_feature_sets
		(tenant_id, id, name, object_type, latest_version, created_at, created_by)
		VALUES ($1, $2, 'payments', 'transaction', $3, now(), 'test')`, tenantID, setID, math.MaxInt32); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, math.MaxInt32} {
		if _, err := db.Exec(ctx, `INSERT INTO core.anomaly_feature_set_versions
			(tenant_id, id, feature_set_id, version, object_type, model_revision, features, input_names,
			 content_hash, status, status_changed_at, status_changed_by, created_at, created_by)
			VALUES ($1, $2, $3, $4, 'transaction', 'revision-1', '[{}]'::jsonb, ARRAY['amount'],
			        'sha256:' || repeat('0', 64), 'serving', now(), 'test', now(), 'test')`,
			tenantID, uuid.NewString(), setID, version); err != nil {
			t.Fatal(err)
		}
	}

	registry := NewAnomalyRegistry(db)
	versions, next, err := registry.ListFeatureSetVersions(ctx, tenantID, setID, ports.AnomalyPage{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].Version != math.MaxInt32 || next == "" {
		t.Fatalf("first page = %+v, next = %q; want max int4 and a continuation", versions, next)
	}
	versions, next, err = registry.ListFeatureSetVersions(ctx, tenantID, setID, ports.AnomalyPage{Limit: 1, After: next})
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].Version != 1 || next != "" {
		t.Fatalf("last page = %+v, next = %q; want version 1 and no continuation", versions, next)
	}
}
