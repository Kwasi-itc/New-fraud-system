package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// TestMonitorReadViewsV1Contract pins the columns of the read views that
// decision-engine monitors consume (migration 000009; columns appended by 000010 and 000016). Renames, removals,
// reorders and type changes require _v2 views.
func TestMonitorReadViewsV1Contract(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	assertColumns(t, viewColumns(t, pool, "rollup_definitions_v1"), []string{
		"tenant_id:uuid", "definition_id:uuid", "definition_status:text", "purpose:text", "table_name:text",
		"group_field:text", "partition_field:text", "time_field:text", "value_field:text", "value_type:text",
		"model_version:text", "profile_name:text", "profile_scope:text",
		"created_at:timestamp with time zone", "updated_at:timestamp with time zone",
		// Appended by 000016.
		"all_activity_from:timestamp with time zone",
	})
	assertColumns(t, viewColumns(t, pool, "rollup_buckets_v1"), []string{
		"tenant_id:uuid", "definition_id:uuid", "resolution:integer", "group_value:text",
		"bucket_start:timestamp with time zone", "partition_value:text", "rows:bigint", "value_count:bigint",
		"value_sum:numeric", "value_sum_sq:numeric",
		// Appended by 000010.
		"last_changed_at:timestamp with time zone",
		// Appended by 000016.
		"all_rows:bigint", "all_value_count:bigint", "all_value_sum:numeric", "all_value_sum_sq:numeric",
	})
	assertColumns(t, viewColumns(t, pool, "rollup_pending_deltas_v1"), []string{
		"tenant_id:uuid", "definition_id:uuid", "event_time:timestamp with time zone",
		// Appended by 000010.
		"captured_at:timestamp with time zone",
	})
}

// TestMonitorReadViewsMapBaseTablesAndIsolateTenants: the definition view
// names the backing profile (entity and peer scopes) and leaves plain
// aggregate rollups unnamed; the bucket view is a projection of the bucket
// rows; pending deltas are visible until the applier folds them; nothing of
// one tenant is visible under another.
func TestMonitorReadViewsMapBaseTablesAndIsolateTenants(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	other := newTenantModel(t, pool)
	now := time.Now().UTC().Truncate(time.Hour)

	created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{
			Name: "merchant_payouts", SegmentField: "category",
			ValueWindowDays: 30, HourlyWindowDays: 14, CapQuantile: 0.999, MinSamples: 5,
		},
		Entity: ingestion.RollupDefinition{
			TenantID: tenant, ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "float_amount",
			ValueType: ingestion.RollupValueTypeFloat, PartitionField: "kind", ModelVersion: model.RevisionID,
		},
		MaxPerTable: 4,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	plain := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO core_ingestion.rollup_definitions
		(tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status)
		VALUES ($1, $2, 'transactions', 'merchant_id', 'created_at', 'amount', 'int', $3, 'ready')`, tenant, plain, model.RevisionID); err != nil {
		t.Fatal(err)
	}

	type defRow struct{ status, purpose, group, partition, profile, scope string }
	readDefs := func(tenantID string) map[string]defRow {
		rows, err := pool.Query(ctx, `SELECT definition_id::text, definition_status, purpose, group_field, partition_field, profile_name, profile_scope
			FROM core_ingestion.rollup_definitions_v1 WHERE tenant_id = $1`, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]defRow{}
		for rows.Next() {
			var id string
			var r defRow
			if err := rows.Scan(&id, &r.status, &r.purpose, &r.group, &r.partition, &r.profile, &r.scope); err != nil {
				t.Fatal(err)
			}
			out[id] = r
		}
		return out
	}
	defs := readDefs(tenant)
	if len(defs) != 3 {
		t.Fatalf("rollup_definitions_v1 rows = %d (%v), want entity, peer group and plain", len(defs), defs)
	}
	entity, peer := defs[created[0].Rollup.ID], defs[created[1].Rollup.ID]
	if entity.profile != "merchant_payouts" || entity.scope != "entity" || entity.purpose != "profile" || entity.partition != "kind" || entity.group != "merchant_id" {
		t.Fatalf("entity definition row = %+v", entity)
	}
	if peer.profile != "merchant_payouts" || peer.scope != "peer_group" || peer.group != "category" {
		t.Fatalf("peer definition row = %+v", peer)
	}
	if p := defs[plain]; p.profile != "" || p.scope != "" || p.purpose != "aggregate" || p.partition != "" || p.status != "ready" {
		t.Fatalf("plain definition row = %+v", p)
	}

	bucket := now.Add(-time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO core_ingestion.rollup_buckets
		(tenant_id, definition_id, resolution, group_value, bucket_start, partition_value, rows, value_count, value_sum, value_sum_sq)
		VALUES ($1, $2, 3600, 'm-1', $3, 'payout', 7, 6, 120.5, 4000.25)`, tenant, created[0].Rollup.ID, bucket); err != nil {
		t.Fatal(err)
	}
	var rows, valueCount int64
	var sum, sumSq float64
	var partition string
	if err := pool.QueryRow(ctx, `SELECT partition_value, rows, value_count, value_sum::float8, value_sum_sq::float8
		FROM core_ingestion.rollup_buckets_v1
		WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 3600 AND group_value = 'm-1' AND bucket_start = $3`,
		tenant, created[0].Rollup.ID, bucket).Scan(&partition, &rows, &valueCount, &sum, &sumSq); err != nil {
		t.Fatal(err)
	}
	if partition != "payout" || rows != 7 || valueCount != 6 || sum != 120.5 || sumSq != 4000.25 {
		t.Fatalf("bucket view row = %s %d %d %v %v", partition, rows, valueCount, sum, sumSq)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO core_ingestion.rollup_deltas
		(tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		VALUES ($1, $2, 'm-1', $3, 1, 1, 10)`, tenant, plain, bucket.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	pendingBefore := func(tenantID, definitionID string, end time.Time) bool {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core_ingestion.rollup_pending_deltas_v1
			WHERE tenant_id = $1 AND definition_id = $2 AND event_time < $3)`, tenantID, definitionID, end).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		return exists
	}
	if !pendingBefore(tenant, plain, bucket.Add(time.Hour)) {
		t.Fatal("pending delta before the window end is not visible")
	}
	if pendingBefore(tenant, plain, bucket) {
		t.Fatal("pending delta after the window end reported as before it")
	}

	// Tenant isolation.
	otherTenant := other.TenantID.String()
	if got := readDefs(otherTenant); len(got) != 0 {
		t.Fatalf("other tenant sees %d definitions", len(got))
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.rollup_buckets_v1 WHERE tenant_id = $1`, otherTenant); n != 0 {
		t.Fatalf("other tenant sees %d buckets", n)
	}
	if pendingBefore(otherTenant, plain, bucket.Add(time.Hour)) {
		t.Fatal("other tenant sees pending deltas")
	}
}
