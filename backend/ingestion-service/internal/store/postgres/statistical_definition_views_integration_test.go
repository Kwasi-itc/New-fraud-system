package postgres

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// Contract tests for the definition-level views added by migration 000007.
// They are read by the decision engine; renames, removals and type changes
// require a _v2 view.
func TestProfileDefinitionsV1ViewContract(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	assertColumns(t, viewColumns(t, pool, "profile_definitions_v1"), []string{
		"tenant_id:uuid", "profile_name:text", "profile_scope:text", "definition_id:uuid", "entity_definition_id:uuid",
		"definition_status:text", "definition_model_version:text", "table_name:text", "entity_field:text", "time_field:text",
		"value_field:text", "value_type:text", "partition_field:text", "segment_field:text", "value_window_days:integer",
		"hourly_window_days:integer", "cap_quantile:double precision", "min_samples:integer",
		"last_refreshed_at:timestamp with time zone",
	})
}

func TestSeenValueDefinitionsV1ViewContract(t *testing.T) {
	pool, _, _ := setupRollupIntegrationDB(t)
	assertColumns(t, viewColumns(t, pool, "seen_value_definitions_v1"), []string{
		"tenant_id:uuid", "set_name:text", "definition_id:uuid", "definition_status:text", "table_name:text",
		"entity_field:text", "value_field:text", "cardinality_cap:integer", "retention_days:integer",
		"coverage_start_at:timestamp with time zone", "model_version:text",
		// Appended by 000011.
		"marker_backfill_state:text", "marker_backfill_completed_at:timestamp with time zone",
	})
}

type profileDefinitionViewRow struct {
	scope, definitionID, status, modelVersion, table, entityField, timeField, valueField, valueType string
	partitionField, segmentField                                                                    string
	entityDefinitionID                                                                              *string
	valueWindowDays, hourlyWindowDays, minSamples                                                   int
	capQuantile                                                                                     float64
	lastRefreshedAt                                                                                 *time.Time
}

func readProfileDefinitionsView(t *testing.T, pool *pgxpool.Pool, tenantID, name string) map[string]profileDefinitionViewRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT profile_scope, definition_id::text, entity_definition_id::text, definition_status, definition_model_version,
			table_name, entity_field, time_field, value_field, value_type, partition_field, segment_field,
			value_window_days, hourly_window_days, cap_quantile, min_samples, last_refreshed_at
		FROM core_ingestion.profile_definitions_v1
		WHERE tenant_id = $1 AND profile_name = $2`, tenantID, name)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]profileDefinitionViewRow{}
	for rows.Next() {
		var r profileDefinitionViewRow
		if err := rows.Scan(&r.scope, &r.definitionID, &r.entityDefinitionID, &r.status, &r.modelVersion,
			&r.table, &r.entityField, &r.timeField, &r.valueField, &r.valueType, &r.partitionField, &r.segmentField,
			&r.valueWindowDays, &r.hourlyWindowDays, &r.capQuantile, &r.minSamples, &r.lastRefreshedAt); err != nil {
			t.Fatal(err)
		}
		out[r.scope] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

type seenSetDefinitionViewRow struct {
	definitionID, status, table, entityField, valueField, modelVersion string
	cardinalityCap, retentionDays                                      int
	coverageStartAt                                                    time.Time
}

func readSeenSetDefinitionView(t *testing.T, pool *pgxpool.Pool, tenantID, name string) (seenSetDefinitionViewRow, bool) {
	t.Helper()
	var r seenSetDefinitionViewRow
	err := pool.QueryRow(context.Background(), `
		SELECT definition_id::text, definition_status, table_name, entity_field, value_field, cardinality_cap,
			retention_days, coverage_start_at, model_version
		FROM core_ingestion.seen_value_definitions_v1
		WHERE tenant_id = $1 AND set_name = $2`, tenantID, name).Scan(
		&r.definitionID, &r.status, &r.table, &r.entityField, &r.valueField, &r.cardinalityCap,
		&r.retentionDays, &r.coverageStartAt, &r.modelVersion)
	if err == pgx.ErrNoRows {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestStatisticalDefinitionViewsShowEmptyDefinitionsAndAreTenantIsolated:
// a definition with no rows is visible with its status through every
// lifecycle step (capturing -> ready -> disabled), metadata maps to the base
// tables, and one tenant never sees another tenant's definitions.
func TestStatisticalDefinitionViewsShowEmptyDefinitionsAndAreTenantIsolated(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tm := NewTransactionManager(pool)
	tenant := model.TenantID.String()
	other := newTenantModel(t, pool)
	now := time.Now().UTC().Truncate(time.Second)

	created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{
			Name: "merchant_amount", SegmentField: "category",
			ValueWindowDays: 60, HourlyWindowDays: 14, CapQuantile: 0.995, MinSamples: 7,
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
	set := createSeenSet(t, pool, model, 25, 120)

	// Defined, no rows yet: visible in the definition views, absent from the row views.
	defs := readProfileDefinitionsView(t, pool, tenant, "merchant_amount")
	if len(defs) != 2 {
		t.Fatalf("profile_definitions_v1 rows = %d, want entity + peer_group", len(defs))
	}
	entity, peer := defs["entity"], defs["peer_group"]
	if entity.definitionID != created[0].Rollup.ID || peer.definitionID != created[1].Rollup.ID {
		t.Fatalf("definition ids = %s/%s, want %s/%s", entity.definitionID, peer.definitionID, created[0].Rollup.ID, created[1].Rollup.ID)
	}
	if entity.status != "capturing" || peer.status != "capturing" {
		t.Fatalf("new profile status = %s/%s, want capturing", entity.status, peer.status)
	}
	if entity.entityDefinitionID != nil || peer.entityDefinitionID == nil || *peer.entityDefinitionID != entity.definitionID {
		t.Fatalf("entity_definition_id = %v/%v", entity.entityDefinitionID, peer.entityDefinitionID)
	}
	if entity.entityField != "merchant_id" || entity.segmentField != "category" || peer.entityField != "category" || peer.segmentField != "" {
		t.Fatalf("entity/segment fields: entity (%s, %s) peer (%s, %s)", entity.entityField, entity.segmentField, peer.entityField, peer.segmentField)
	}
	for _, d := range []profileDefinitionViewRow{entity, peer} {
		if d.table != "transactions" || d.timeField != "created_at" || d.valueField != "float_amount" || d.valueType != "float" ||
			d.partitionField != "kind" || d.modelVersion != model.RevisionID || d.valueWindowDays != 60 || d.hourlyWindowDays != 14 ||
			d.capQuantile != 0.995 || d.minSamples != 7 || d.lastRefreshedAt != nil {
			t.Fatalf("%s definition metadata = %+v", d.scope, d)
		}
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1`, tenant); n != 0 {
		t.Fatalf("entity_profiles_v1 has %d rows for a profile without data", n)
	}
	gotSet, ok := readSeenSetDefinitionView(t, pool, tenant, "merchant_cards")
	if !ok || gotSet.definitionID != set.ID || gotSet.status != "active" || gotSet.table != "transactions" ||
		gotSet.entityField != "merchant_id" || gotSet.valueField != "card_id" || gotSet.cardinalityCap != 25 ||
		gotSet.retentionDays != 120 || !gotSet.coverageStartAt.Equal(set.CoverageStartAt) || gotSet.modelVersion != model.RevisionID {
		t.Fatalf("seen_value_definitions_v1 = %+v (found %v), want %+v", gotSet, ok, set)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_seen_value_entities_v1 WHERE tenant_id = $1`, tenant); n != 0 {
		t.Fatalf("set without sightings has %d entity rows", n)
	}

	// Backfill over an empty table: ready (usable) with zero profile rows.
	for _, def := range created {
		if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.Rollup.ID, 20*time.Millisecond, now); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	if _, err := RefreshProfiles(ctx, pool, now, 50); err != nil {
		t.Fatal(err)
	}
	defs = readProfileDefinitionsView(t, pool, tenant, "merchant_amount")
	for _, scope := range []string{"entity", "peer_group"} {
		if defs[scope].status != "ready" || defs[scope].lastRefreshedAt == nil || !defs[scope].lastRefreshedAt.Equal(now) {
			t.Fatalf("%s after backfill + refresh: status %s, last_refreshed_at %v", scope, defs[scope].status, defs[scope].lastRefreshedAt)
		}
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1`, tenant); n != 0 {
		t.Fatalf("ready profile over an empty table has %d rows", n)
	}

	// Tenant isolation: nothing of tenant A is visible under tenant B, and the
	// same names in tenant B are independent definitions.
	if got := readProfileDefinitionsView(t, pool, other.TenantID.String(), "merchant_amount"); len(got) != 0 {
		t.Fatalf("tenant B sees tenant A's profile definitions: %+v", got)
	}
	if _, ok := readSeenSetDefinitionView(t, pool, other.TenantID.String(), "merchant_cards"); ok {
		t.Fatal("tenant B sees tenant A's seen-value set")
	}
	otherCreated, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{Name: "merchant_amount", ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 1, MinSamples: 1},
		Entity: ingestion.RollupDefinition{TenantID: other.TenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "amount",
			ValueType: ingestion.RollupValueTypeInt, ModelVersion: other.RevisionID},
		MaxPerTable: 4,
	})
	if err != nil {
		t.Fatalf("tenant B CreateProfile: %v", err)
	}
	otherSet := createSeenSet(t, pool, other, 10, 400)
	otherDefs := readProfileDefinitionsView(t, pool, other.TenantID.String(), "merchant_amount")
	if len(otherDefs) != 1 || otherDefs["entity"].definitionID != otherCreated[0].Rollup.ID || otherDefs["entity"].status != "capturing" ||
		otherDefs["entity"].valueField != "amount" {
		t.Fatalf("tenant B profile definitions = %+v", otherDefs)
	}
	if s, ok := readSeenSetDefinitionView(t, pool, other.TenantID.String(), "merchant_cards"); !ok || s.definitionID != otherSet.ID {
		t.Fatalf("tenant B seen set = %+v (%v)", s, ok)
	}
	if defs := readProfileDefinitionsView(t, pool, tenant, "merchant_amount"); len(defs) != 2 || defs["entity"].status != "ready" {
		t.Fatalf("tenant A definitions changed by tenant B's creation: %+v", defs)
	}

	// Disabling is visible on the definition rows, still with no data rows.
	if _, err := NewProfileRepository(pool).DisableByName(ctx, tenant, "merchant_amount"); err != nil {
		t.Fatal(err)
	}
	if err := NewSeenValueRepository(pool).DisableDefinition(ctx, tenant, set.ID); err != nil {
		t.Fatal(err)
	}
	defs = readProfileDefinitionsView(t, pool, tenant, "merchant_amount")
	if defs["entity"].status != "disabled" || defs["peer_group"].status != "disabled" {
		t.Fatalf("disabled profile status = %s/%s", defs["entity"].status, defs["peer_group"].status)
	}
	if s, _ := readSeenSetDefinitionView(t, pool, tenant, "merchant_cards"); s.status != "disabled" {
		t.Fatalf("disabled set status = %s", s.status)
	}
	if s, _ := readSeenSetDefinitionView(t, pool, other.TenantID.String(), "merchant_cards"); s.status != "active" {
		t.Fatalf("tenant B set status changed to %s", s.status)
	}
}

// TestProfileFullSweepFillsAnchorsOfPreexistingRows: rows written before
// migration 000007 hold NULL anchors. Without dirty marks they are not
// recomputed until the daily full sweep is due; the sweep fills them.
func TestProfileFullSweepFillsAnchorsOfPreexistingRows(t *testing.T) {
	f := buildStatisticalFixture(t)
	ctx := context.Background()
	tenant := f.model.TenantID.String()
	if _, err := f.pool.Exec(ctx, `
		UPDATE core_ingestion.entity_profiles
		SET value_p01 = NULL, value_p05 = NULL, value_p10 = NULL, value_p25 = NULL,
			value_p75 = NULL, value_p90 = NULL, value_min = NULL, value_max = NULL
		WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.pool, `SELECT COUNT(*) FROM core_ingestion.profile_dirty_entities WHERE tenant_id = $1`, tenant); n != 0 {
		t.Fatalf("fixture left %d dirty marks", n)
	}
	withValues := countRows(t, f.pool, `SELECT COUNT(*) FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1 AND value_p50 IS NOT NULL`, tenant)
	if withValues < 4 {
		t.Fatalf("fixture has %d profiles with values", withValues)
	}
	const missing = `SELECT COUNT(*) FROM core_ingestion.entity_profiles_v1
		WHERE tenant_id = $1 AND value_p50 IS NOT NULL
			AND (value_p01 IS NULL OR value_p05 IS NULL OR value_p10 IS NULL OR value_p25 IS NULL
				OR value_p75 IS NULL OR value_p90 IS NULL OR value_min IS NULL OR value_max IS NULL)`

	// One hour later: the sweep is not due, nothing is dirty, rows stay NULL.
	if _, err := RefreshProfiles(ctx, f.pool, f.now.Add(time.Hour), 50); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.pool, missing, tenant); n != withValues {
		t.Fatalf("before the sweep is due: %d rows missing anchors, want %d", n, withValues)
	}
	// ProfileFullSweepInterval after the last sweep: every row is recomputed.
	if _, err := RefreshProfiles(ctx, f.pool, f.now.Add(ProfileFullSweepInterval), 50); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.pool, missing, tenant); n != 0 {
		t.Fatalf("after the full sweep: %d rows still missing anchors", n)
	}
	if n := countRows(t, f.pool, `SELECT COUNT(*) FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1 AND value_p50 IS NULL AND value_min IS NOT NULL`, tenant); n != 0 {
		t.Fatalf("%d rows carry anchors without value statistics", n)
	}
}

func migration000007Path(t *testing.T, direction string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata", "000007_statistical_definition_views."+direction+".sql")
}

// TestStatisticalDefinitionViewsMigrationDownUp: the down migration restores
// the 000006 state (no definition views, 46-column entity_profiles_v1, no
// anchor columns) without losing profile rows; up is re-runnable and leaves
// pre-existing rows with NULL anchors until their next refresh.
func TestStatisticalDefinitionViewsMigrationDownUp(t *testing.T) {
	pool := contractTestDB(t, true)
	ctx := context.Background()
	tenant, defID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `
		WITH rd AS (
			INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status, purpose)
			VALUES ($1, $2, 'transactions', 'merchant_id', 'created_at', 'amount', 'float', 'rev-1', 'ready', 'profile')
			RETURNING tenant_id, id)
		INSERT INTO core_ingestion.profile_definitions (tenant_id, definition_id, name, scope, value_window_days, hourly_window_days, cap_quantile, min_samples)
		SELECT tenant_id, id, 'p', 'entity', 90, 30, 0.999, 30 FROM rd`, tenant, defID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core_ingestion.entity_profiles (tenant_id, definition_id, entity_value, row_count, sample_count, value_p50, value_p01,
			hour_of_week_counts, hourly_window_hours, value_window_start, value_window_end, histogram_relative_error, model_version, computed_at)
		VALUES ($1, $2, 'm1', 3, 3, 10, 1, array_fill(0::bigint, ARRAY[168]), 0, now(), now(), 0.02, 'rev-1', now())`, tenant, defID); err != nil {
		t.Fatal(err)
	}
	exists := func(rel string) bool {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, rel).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	anchorColumns := func() int {
		return countRows(t, pool, `SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = 'core_ingestion' AND table_name = 'entity_profiles'
				AND column_name IN ('value_p01', 'value_p05', 'value_p10', 'value_p25', 'value_p75', 'value_p90', 'value_min', 'value_max')`)
	}
	if len(viewColumns(t, pool, "entity_profiles_v1")) != 54 || anchorColumns() != 8 {
		t.Fatal("fresh database is not at 000007")
	}

	applyContractSQL(t, pool, migration000007Path(t, "down"))
	if exists("core_ingestion.profile_definitions_v1") || exists("core_ingestion.seen_value_definitions_v1") {
		t.Fatal("down left a definition view")
	}
	if cols := viewColumns(t, pool, "entity_profiles_v1"); len(cols) != 46 || cols[45] != "computed_at:timestamp with time zone" {
		t.Fatalf("down: entity_profiles_v1 has %d columns (last %v), want the 46 of 000005", len(cols), cols[len(cols)-1])
	}
	if anchorColumns() != 0 {
		t.Fatal("down left anchor columns on entity_profiles")
	}
	var p50 float64
	if err := pool.QueryRow(ctx, `SELECT value_p50 FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1 AND profile_name = 'p'`, tenant).Scan(&p50); err != nil || p50 != 10 {
		t.Fatalf("down lost the profile row: %v %v", p50, err)
	}

	applyContractSQL(t, pool, migration000007Path(t, "up"))
	applyContractSQL(t, pool, migration000007Path(t, "up")) // re-runnable
	if len(viewColumns(t, pool, "entity_profiles_v1")) != 54 || anchorColumns() != 8 {
		t.Fatal("up did not restore the 000007 columns")
	}
	var p01 *float64
	if err := pool.QueryRow(ctx, `SELECT value_p50, value_p01 FROM core_ingestion.entity_profiles_v1 WHERE tenant_id = $1 AND profile_name = 'p'`, tenant).Scan(&p50, &p01); err != nil {
		t.Fatal(err)
	}
	if p50 != 10 || p01 != nil {
		t.Fatalf("after down/up: p50 %g p01 %v, want 10 and NULL until the next refresh", p50, p01)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT definition_status FROM core_ingestion.profile_definitions_v1 WHERE tenant_id = $1 AND profile_name = 'p'`, tenant).Scan(&status); err != nil || status != "ready" {
		t.Fatalf("profile_definitions_v1 after up: %q %v", status, err)
	}
}

// TestStatisticalDefinitionLookupQueryPlans records the plans of the two
// definition lookups over a representative catalogue (2,000 tenants with 5
// profiles and 5 seen-value sets each) and pins that each is a bounded
// index probe on the base table's unique key, never a scan.
func TestStatisticalDefinitionLookupQueryPlans(t *testing.T) {
	pool := contractTestDB(t, true)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status, purpose)
		SELECT ('00000000-0000-0000-0000-' || lpad(t::text, 12, '0'))::uuid, gen_random_uuid(), 'transactions', 'field_' || p,
			'created_at', 'amount', 'float', 'rev-1', 'ready', 'profile'
		FROM generate_series(1, 2000) t, generate_series(1, 5) p;
		INSERT INTO core_ingestion.profile_definitions (tenant_id, definition_id, name, scope, value_window_days, hourly_window_days, cap_quantile, min_samples)
		SELECT tenant_id, id, 'profile_' || group_field, 'entity', 90, 30, 0.999, 30 FROM core_ingestion.rollup_definitions;
		INSERT INTO core_ingestion.seen_value_definitions (tenant_id, id, name, table_name, entity_field, value_field, cardinality_cap, retention_days, model_version, status, coverage_start_at)
		SELECT ('00000000-0000-0000-0000-' || lpad(t::text, 12, '0'))::uuid, gen_random_uuid(), 'set_' || s, 'transactions',
			'merchant_id', 'card_id', 1000, 400, 'rev-1', 'active', now()
		FROM generate_series(1, 2000) t, generate_series(1, 5) s;
		ANALYZE core_ingestion.rollup_definitions;
		ANALYZE core_ingestion.profile_definitions;
		ANALYZE core_ingestion.seen_value_definitions;`); err != nil {
		t.Fatal(err)
	}
	explain := func(sql string, args ...any) string {
		rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) "+sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, l)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	tenant := "00000000-0000-0000-0000-000000001234"
	for _, tc := range []struct {
		name, sql string
		args      []any
		indexes   []string
	}{
		{"profile by (tenant, name)", `SELECT * FROM core_ingestion.profile_definitions_v1 WHERE tenant_id = $1 AND profile_name = $2`,
			[]any{tenant, "profile_field_3"}, []string{"profile_definitions_tenant_id_name_scope_key", "rollup_definitions_pkey"}},
		{"profile by (tenant, name, scope)", `SELECT * FROM core_ingestion.profile_definitions_v1 WHERE tenant_id = $1 AND profile_name = $2 AND profile_scope = $3`,
			[]any{tenant, "profile_field_3", "entity"}, []string{"profile_definitions_tenant_id_name_scope_key", "rollup_definitions_pkey"}},
		{"unknown profile", `SELECT * FROM core_ingestion.profile_definitions_v1 WHERE tenant_id = $1 AND profile_name = $2`,
			[]any{tenant, "no_such_profile"}, []string{"profile_definitions_tenant_id_name_scope_key"}},
		{"seen set by (tenant, name)", `SELECT * FROM core_ingestion.seen_value_definitions_v1 WHERE tenant_id = $1 AND set_name = $2`,
			[]any{tenant, "set_2"}, []string{"seen_value_definitions_tenant_id_name_key"}},
	} {
		plan := explain(tc.sql, tc.args...)
		t.Logf("%s:\n%s", tc.name, plan)
		if strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "Bitmap Heap Scan") {
			t.Fatalf("%s: expected index probes only", tc.name)
		}
		for _, idx := range tc.indexes {
			if !strings.Contains(plan, "Index Scan using "+idx) && !strings.Contains(plan, "Index Only Scan using "+idx) {
				t.Fatalf("%s: plan does not probe %s", tc.name, idx)
			}
		}
	}
}
