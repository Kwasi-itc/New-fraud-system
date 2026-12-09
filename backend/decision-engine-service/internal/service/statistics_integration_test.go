package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// Integration tests for the statistical read contracts. They require
// DECISION_ENGINE_TEST_DATABASE_URL and run in a freshly created disposable
// database with the data-model, ingestion and decision-engine migrations
// applied in that order (riskIntegrationPool). The decision engine owns no
// writer for these ingestion tables, so fixtures are inserted into
// ingestion's base tables directly; the code under test reads only the _v1
// views.

type statsFixture struct {
	pool *pgxpool.Pool
	ctx  context.Context
}

func (f statsFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		t.Fatalf("fixture %q: %v", strings.Fields(sql)[0:3], err)
	}
}

func (f statsFixture) rollupDefinition(t *testing.T, tenant, id, group, value, valueType, status, purpose, partition string) {
	t.Helper()
	f.exec(t, `INSERT INTO core_ingestion.rollup_definitions
		(tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status, purpose, partition_field)
		VALUES ($1, $2, 'transactions', $3, 'created_at', $4, $5, 'rev-1', $6, $7, $8)`,
		tenant, id, group, value, valueType, status, purpose, partition)
}

func (f statsFixture) profileDefinition(t *testing.T, tenant, defID, name, scope string, entityDefID *string, segment string, minSamples int) {
	t.Helper()
	f.exec(t, `INSERT INTO core_ingestion.profile_definitions
		(tenant_id, definition_id, name, scope, entity_definition_id, segment_field, value_window_days, hourly_window_days, cap_quantile, min_samples)
		VALUES ($1, $2, $3, $4, $5, $6, 90, 30, 0.999, $7)`,
		tenant, defID, name, scope, entityDefID, segment, minSamples)
}

type profileRowFixture struct {
	entity, partition string
	samples           int64
	mean, variance    float64
	p50, p95, p99     float64
	counts            []int64
}

func (f statsFixture) entityProfile(t *testing.T, tenant, defID string, row profileRowFixture) {
	t.Helper()
	counts := row.counts
	if counts == nil {
		counts = make([]int64, 168)
		counts[10] = row.samples
	}
	computed := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	f.exec(t, `INSERT INTO core_ingestion.entity_profiles
		(tenant_id, definition_id, entity_value, partition_value, row_count, sample_count,
		 value_mean, value_variance, value_cap, value_p50, value_p95, value_p99, raw_value_mean, raw_value_variance,
		 hour_of_week_counts, hourly_window_hours, hourly_count_p50, hourly_count_p95, hourly_count_p99,
		 hourly_sum_p50, hourly_sum_p95, hourly_sum_p99, first_activity_at, last_activity_at,
		 value_window_start, value_window_end, histogram_relative_error, model_version, computed_at)
		VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $9, $10, $11, $6, $7, $12, 720, 0, 2, 4, 0, 250, 500,
		 $13, $14, $15, $14, 0.02, 'v1', $14)`,
		tenant, defID, row.entity, row.partition, row.samples, row.mean, row.variance, row.p99*3, row.p50, row.p95, row.p99,
		counts, computed.Add(-60*24*time.Hour), computed, computed.Add(-89*24*time.Hour))
}

// profileAnchors fills the percentile anchors appended to entity_profiles by
// ingestion migration 000007 (NULL until a row is recomputed).
type profileAnchors struct {
	p01, p05, p10, p25, p75, p90, min, max float64
}

func (f statsFixture) setProfileAnchors(t *testing.T, tenant, defID, entity string, a profileAnchors) {
	t.Helper()
	f.exec(t, `UPDATE core_ingestion.entity_profiles
		SET value_p01 = $4, value_p05 = $5, value_p10 = $6, value_p25 = $7, value_p75 = $8, value_p90 = $9, value_min = $10, value_max = $11
		WHERE tenant_id = $1 AND definition_id = $2 AND entity_value = $3 AND partition_value = ''`,
		tenant, defID, entity, a.p01, a.p05, a.p10, a.p25, a.p75, a.p90, a.min, a.max)
}

func (f statsFixture) seenValueDefinition(t *testing.T, tenant, id, name, valueField, status string, coverage time.Time, retentionDays int) {
	t.Helper()
	f.exec(t, `INSERT INTO core_ingestion.seen_value_definitions
		(tenant_id, id, name, table_name, entity_field, value_field, cardinality_cap, retention_days, model_version, status, coverage_start_at)
		VALUES ($1, $2, $3, 'transactions', 'account_id', $4, 1000, $5, 'rev-1', $6, $7)`,
		tenant, id, name, valueField, retentionDays, status, coverage)
}

func (f statsFixture) seenValue(t *testing.T, tenant, defID, entity, value string, first, last time.Time, previous *time.Time) {
	t.Helper()
	f.exec(t, `INSERT INTO core_ingestion.entity_seen_values
		(tenant_id, definition_id, entity_value, seen_value, first_seen_at, last_seen_at, previous_last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, tenant, defID, entity, value, first, last, previous)
}

func (f statsFixture) seenEntity(t *testing.T, tenant, defID, entity string, count int, overflowed bool) {
	t.Helper()
	var overflowedAt *time.Time
	if overflowed {
		now := time.Now().UTC()
		overflowedAt = &now
	}
	f.exec(t, `INSERT INTO core_ingestion.entity_seen_value_entities
		(tenant_id, definition_id, entity_value, value_count, cardinality_cap, overflowed_at, updated_at)
		VALUES ($1, $2, $3, $4, 1000, $5, now())`, tenant, defID, entity, count, overflowedAt)
}

func statisticsIntegrationModel() *ports.TenantModel {
	return &ports.TenantModel{RevisionID: "rev-1", Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
		"merchant_id": {Name: "merchant_id", Type: "string"},
		"segment":     {Name: "segment", Type: "string"},
		"account_id":  {Name: "account_id", Type: "int"},
		"device_id":   {Name: "device_id", Type: "string"},
		"ip_address":  {Name: "ip_address", Type: "ip_address"},
		"amount":      {Name: "amount", Type: "float"},
		"created_at":  {Name: "created_at", Type: "timestamp"},
	}}}}
}

func statisticsRuntime(tenant string, reader *storepostgres.StatisticsReader, fields map[string]any, ingestedAt time.Time) asteval.Runtime {
	return asteval.Runtime{
		TenantID: tenant, ObjectType: "transactions", Model: statisticsIntegrationModel(), Fields: fields, Now: time.Now().UTC(),
		ProfileReader: reader, SeenValueReader: reader, StatisticsCache: asteval.NewStatisticsCache(),
		TriggerIngestedAt: ingestedAt, TriggerIngestedAtSource: asteval.TriggerIngestedAtSourceStoredRecord,
	}
}

func statNode(function string, named map[string]domainast.Node) domainast.Node {
	return domainast.Node{Function: function, NamedChildren: named}
}

func payloadField(field string) domainast.Node {
	return domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: field}}}
}

// TestIntegrationStatisticalViewContract pins every view column the decision
// engine reads, with its type. A rename, removal or retype in ingestion's
// views fails here before it can fail a decision.
func TestIntegrationStatisticalViewContract(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	want := map[string]map[string]string{
		"entity_profiles_v1": {
			"tenant_id": "uuid", "profile_name": "text", "profile_scope": "text", "definition_id": "uuid",
			"entity_definition_id": "uuid", "definition_status": "text", "definition_model_version": "text",
			"table_name": "text", "entity_field": "text", "time_field": "text", "value_field": "text", "value_type": "text",
			"partition_field": "text", "segment_field": "text", "value_window_days": "integer", "hourly_window_days": "integer",
			"cap_quantile": "double precision", "min_samples": "integer", "entity_value": "text", "partition_value": "text",
			"row_count": "bigint", "sample_count": "bigint", "sufficient_history": "boolean",
			"value_mean": "double precision", "value_variance": "double precision", "value_cap": "double precision",
			"value_p50": "double precision", "value_p95": "double precision", "value_p99": "double precision",
			"raw_value_mean": "double precision", "raw_value_variance": "double precision",
			"hour_of_week_counts": "ARRAY", "hourly_window_hours": "integer",
			"hourly_count_p50": "double precision", "hourly_count_p95": "double precision", "hourly_count_p99": "double precision",
			"hourly_sum_p50": "double precision", "hourly_sum_p95": "double precision", "hourly_sum_p99": "double precision",
			"first_activity_at": "timestamp with time zone", "last_activity_at": "timestamp with time zone",
			"value_window_start": "timestamp with time zone", "value_window_end": "timestamp with time zone",
			"histogram_relative_error": "double precision", "profile_model_version": "text", "computed_at": "timestamp with time zone",
		},
		"entity_seen_values_v1": {
			"tenant_id": "uuid", "set_name": "text", "definition_id": "uuid", "definition_status": "text", "table_name": "text",
			"entity_field": "text", "value_field": "text", "coverage_start_at": "timestamp with time zone", "retention_days": "integer",
			"entity_value": "text", "seen_value": "text", "first_seen_at": "timestamp with time zone",
			"last_seen_at": "timestamp with time zone", "previous_last_seen_at": "timestamp with time zone",
			"last_seen_throttle_seconds": "integer",
		},
		"entity_seen_value_entities_v1": {
			"tenant_id": "uuid", "set_name": "text", "definition_id": "uuid", "definition_status": "text",
			"coverage_start_at": "timestamp with time zone", "retention_days": "integer", "entity_value": "text", "overflowed": "boolean",
		},
		// Ingestion migration 000008; 000011 appends the marker provenance
		// (sighted_at_approximate, sighted_not_before) and training_excluded.
		"entity_seen_value_records_v1": {
			"tenant_id": "uuid", "set_name": "text", "definition_id": "uuid", "definition_status": "text",
			"object_id": "text", "entity_value": "text", "seen_value": "text", "sighted_at": "timestamp with time zone",
			"sighted_at_approximate": "boolean", "sighted_not_before": "timestamp with time zone", "training_excluded": "boolean",
		},
		// Ingestion migration 000007; 000011 appends the marker backfill state.
		"seen_value_definitions_v1": {
			"tenant_id": "uuid", "set_name": "text", "definition_id": "uuid", "definition_status": "text", "table_name": "text",
			"entity_field": "text", "value_field": "text", "cardinality_cap": "integer", "coverage_start_at": "timestamp with time zone",
			"retention_days": "integer", "model_version": "text", "marker_backfill_state": "text",
		},
	}
	for view, columns := range want {
		rows, err := pool.Query(ctx, `SELECT column_name, data_type FROM information_schema.columns WHERE table_schema = 'core_ingestion' AND table_name = $1`, view)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				t.Fatal(err)
			}
			got[name] = typ
		}
		rows.Close()
		if len(got) == 0 {
			t.Fatalf("view core_ingestion.%s does not exist", view)
		}
		for column, typ := range columns {
			if got[column] != typ {
				t.Errorf("core_ingestion.%s.%s: type %q, want %q", view, column, got[column], typ)
			}
		}
	}
	var elementType string
	if err := pool.QueryRow(ctx, `SELECT element_type.data_type FROM information_schema.columns c
		JOIN information_schema.element_types element_type
		  ON element_type.object_schema = c.table_schema AND element_type.object_name = c.table_name
		 AND element_type.collection_type_identifier = c.dtd_identifier AND element_type.object_type = 'TABLE'
		WHERE c.table_schema = 'core_ingestion' AND c.table_name = 'entity_profiles_v1' AND c.column_name = 'hour_of_week_counts'`).Scan(&elementType); err != nil {
		t.Fatal(err)
	}
	if elementType != "bigint" {
		t.Fatalf("hour_of_week_counts element type %q, want bigint", elementType)
	}
}

func TestIntegrationStatisticalFunctionsTenantIsolationAndFallback(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, other := uuid.NewString(), uuid.NewString()
	entityDef, peerDef, otherDef := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.rollupDefinition(t, tenant, entityDef, "merchant_id", "amount", "float", "ready", "profile", "")
	f.rollupDefinition(t, tenant, peerDef, "segment", "amount", "float", "ready", "profile", "")
	f.profileDefinition(t, tenant, entityDef, "merchant_amount", "entity", nil, "segment", 30)
	f.profileDefinition(t, tenant, peerDef, "merchant_amount", "peer_group", &entityDef, "segment", 30)
	f.entityProfile(t, tenant, entityDef, profileRowFixture{entity: "m-1", samples: 80, mean: 100, variance: 400, p50: 90, p95: 180, p99: 300})
	f.entityProfile(t, tenant, entityDef, profileRowFixture{entity: "m-new", samples: 3, mean: 10, variance: 1, p50: 10, p95: 11, p99: 12})
	f.entityProfile(t, tenant, peerDef, profileRowFixture{entity: "retail", samples: 5000, mean: 50, variance: 2500, p50: 40, p95: 400, p99: 2000})
	// Same profile name and entity in another tenant, with different numbers.
	f.rollupDefinition(t, other, otherDef, "merchant_id", "amount", "float", "ready", "profile", "")
	f.profileDefinition(t, other, otherDef, "merchant_amount", "entity", nil, "", 30)
	f.entityProfile(t, other, otherDef, profileRowFixture{entity: "m-1", samples: 80, mean: 9999, variance: 1, p50: 9999, p95: 9999, p99: 9999})

	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	fields := map[string]any{"merchant_id": "m-1", "segment": "retail", "amount": 140.0, "created_at": time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)}
	p99 := statNode("profile_stat", map[string]domainast.Node{"profile": {Constant: "merchant_amount"}, "stat": {Constant: "p99"}})
	z := statNode("z_score", map[string]domainast.Node{"value": payloadField("amount"), "profile": {Constant: "merchant_amount"}})

	got, err := asteval.EvaluateNode(ctx, p99, statisticsRuntime(tenant, reader, fields, time.Time{}))
	if err != nil || got != 300.0 {
		t.Fatalf("tenant p99 = %v, %v", got, err)
	}
	got, err = asteval.EvaluateNode(ctx, z, statisticsRuntime(tenant, reader, fields, time.Time{}))
	if err != nil || got != 2.0 {
		t.Fatalf("tenant z = %v, %v", got, err)
	}
	got, err = asteval.EvaluateNode(ctx, p99, statisticsRuntime(other, reader, fields, time.Time{}))
	if err != nil || got != 9999.0 {
		t.Fatalf("other tenant p99 = %v, %v (tenant isolation)", got, err)
	}
	// A third tenant sees nothing.
	got, err = asteval.EvaluateNode(ctx, p99, statisticsRuntime(uuid.NewString(), reader, fields, time.Time{}))
	if err != nil || got != nil {
		t.Fatalf("unrelated tenant p99 = %v, %v; want null", got, err)
	}
	// Insufficient history falls back to the peer group of the trigger's segment.
	newFields := map[string]any{"merchant_id": "m-new", "segment": "retail", "amount": 140.0}
	got, err = asteval.EvaluateNode(ctx, p99, statisticsRuntime(tenant, reader, newFields, time.Time{}))
	if err != nil || got != 2000.0 {
		t.Fatalf("peer fallback p99 = %v, %v", got, err)
	}
	// The other tenant has no peer group: insufficient history is null, never a number.
	f.entityProfile(t, other, otherDef, profileRowFixture{entity: "m-new", samples: 3, mean: 10, variance: 1, p50: 10, p95: 11, p99: 12})
	got, err = asteval.EvaluateNode(ctx, p99, statisticsRuntime(other, reader, newFields, time.Time{}))
	if err != nil || got != nil {
		t.Fatalf("insufficient without peer = %v, %v; want null", got, err)
	}
	// Disabling the definition takes effect on the row read even while the
	// definition probe is cached.
	cached := storepostgres.NewStatisticsReader(pool, time.Hour)
	if got, err := asteval.EvaluateNode(ctx, p99, statisticsRuntime(tenant, cached, fields, time.Time{})); err != nil || got != 300.0 {
		t.Fatalf("warm cache = %v, %v", got, err)
	}
	f.exec(t, `UPDATE core_ingestion.rollup_definitions SET status = 'disabled' WHERE tenant_id = $1 AND id = $2`, tenant, entityDef)
	if got, err := asteval.EvaluateNode(ctx, p99, statisticsRuntime(tenant, cached, fields, time.Time{})); err != nil || got != nil {
		t.Fatalf("disabled definition = %v, %v; want null", got, err)
	}

	// Validation and publication reference check against the real views.
	checker := statisticalReferenceChecker{profiles: reader, seenValues: reader}
	model := *statisticsIntegrationModel()
	errs, err := checker.check(ctx, other, model, "transactions", []byte(profileStatFormula("merchant_amount", "p99")))
	if err != nil || len(errs) != 0 {
		t.Fatalf("usable profile rejected: %v %v", errs, err)
	}
	errs, err = checker.check(ctx, tenant, model, "transactions", []byte(profileStatFormula("merchant_amount", "p99")))
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "not ready") {
		t.Fatalf("disabled profile: %v %v", errs, err)
	}
	errs, err = checker.check(ctx, uuid.NewString(), model, "transactions", []byte(profileStatFormula("merchant_amount", "p99")))
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "not defined for this tenant") {
		t.Fatalf("other tenant's profile accepted: %v %v", errs, err)
	}
}

// TestIntegrationStatisticalDefinitionsWithoutRows covers the definition
// views: a usable profile or set that has no data rows yet can be referenced
// by a rule and answers "no history" at decision time, while a profile that
// is still being built, or disabled, is rejected.
func TestIntegrationStatisticalDefinitionsWithoutRows(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant := uuid.NewString()
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	readyDef, capturingDef, backfillingDef, disabledDef := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.rollupDefinition(t, tenant, readyDef, "merchant_id", "amount", "float", "ready", "profile", "")
	f.rollupDefinition(t, tenant, capturingDef, "merchant_id", "fee", "float", "capturing", "profile", "")
	f.rollupDefinition(t, tenant, backfillingDef, "merchant_id", "tax", "float", "backfilling", "profile", "")
	f.rollupDefinition(t, tenant, disabledDef, "merchant_id", "tip", "float", "disabled", "profile", "")
	f.profileDefinition(t, tenant, readyDef, "fresh_profile", "entity", nil, "", 30)
	f.profileDefinition(t, tenant, capturingDef, "capturing_profile", "entity", nil, "", 30)
	f.profileDefinition(t, tenant, backfillingDef, "backfilling_profile", "entity", nil, "", 30)
	f.profileDefinition(t, tenant, disabledDef, "disabled_profile", "entity", nil, "", 30)
	setID, disabledSetID := uuid.NewString(), uuid.NewString()
	f.seenValueDefinition(t, tenant, setID, "fresh_set", "device_id", "active", te.Add(-60*24*time.Hour), 400)
	f.seenValueDefinition(t, tenant, disabledSetID, "disabled_set", "device_id", "disabled", te.Add(-60*24*time.Hour), 400)

	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	def, found, err := reader.ProfileDefinition(ctx, tenant, "fresh_profile", ports.ProfileScopeEntity)
	if err != nil || !found || def.DefinitionID != readyDef || def.Status != "ready" || def.EntityField != "merchant_id" || def.MinSamples != 30 || def.LastRefreshedAt != nil {
		t.Fatalf("definition without rows: %+v found=%v err=%v", def, found, err)
	}
	set, found, err := reader.SeenValueSet(ctx, tenant, "fresh_set")
	if err != nil || !found || set.DefinitionID != setID || set.CardinalityCap != 1000 || set.ModelVersion != "rev-1" || set.RetentionDays != 400 {
		t.Fatalf("set without rows: %+v found=%v err=%v", set, found, err)
	}
	if _, found, err := reader.ProfileDefinition(ctx, tenant, "fresh_profile", ports.ProfileScopePeerGroup); err != nil || found {
		t.Fatalf("undefined peer scope: found=%v err=%v", found, err)
	}

	checker := statisticalReferenceChecker{profiles: reader, seenValues: reader}
	model := *statisticsIntegrationModel()
	for _, tc := range []struct {
		formula, want string
	}{
		{profileStatFormula("fresh_profile", "p99"), ""},
		{novelFormula("fresh_set", "device_id"), ""},
		{profileStatFormula("capturing_profile", "p99"), `is not ready yet (definition status "capturing")`},
		{profileStatFormula("backfilling_profile", "p99"), `is not ready yet (definition status "backfilling")`},
		{profileStatFormula("disabled_profile", "p99"), `is not ready (definition status "disabled")`},
		{novelFormula("disabled_set", "device_id"), `is not active (status "disabled")`},
		{profileStatFormula("no_such_profile", "p99"), "not defined for this tenant"},
		{novelFormula("no_such_set", "device_id"), "not defined for this tenant"},
	} {
		errs, err := checker.check(ctx, tenant, model, "transactions", []byte(tc.formula))
		if err != nil {
			t.Fatal(err)
		}
		if tc.want == "" && len(errs) != 0 || tc.want != "" && (len(errs) != 1 || !strings.Contains(errs[0], tc.want)) {
			t.Fatalf("%s: errors %v, want %q", tc.formula, errs, tc.want)
		}
	}

	// Decision time: a defined profile with no row is "no history" (null,
	// rule skipped), distinct from an undefined profile.
	fields := map[string]any{"merchant_id": "m-1", "account_id": int64(42), "device_id": "dev-1", "amount": 10.0}
	for _, tc := range []struct{ profile, reason string }{
		{"fresh_profile", "no_profile_row"},
		{"no_such_profile", "profile_not_found"},
		{"capturing_profile", "definition_not_ready"},
	} {
		node := statNode("profile_stat", map[string]domainast.Node{"profile": {Constant: tc.profile}, "stat": {Constant: "p99"}})
		rt := statisticsRuntime(tenant, reader, fields, te)
		got, err := asteval.EvaluateNode(ctx, node, rt)
		if err != nil || got != nil {
			t.Fatalf("%s: %v, %v; want null", tc.profile, got, err)
		}
		raw := []byte(`{"function":"gt","children":[{"function":"profile_stat","named_children":{"profile":{"constant":"` + tc.profile + `"},"stat":{"constant":"p99"}}},{"constant":1}]}`)
		rt.StatisticsCache = asteval.NewStatisticsCache()
		_, evidence, err := asteval.EvaluateFormulaWithEvidence(ctx, raw, rt)
		if evidence == nil || len(evidence.Children) == 0 || evidence.Children[0].Details["null_reason"] != tc.reason {
			t.Fatalf("%s: evidence %#v, %v; want null_reason %s", tc.profile, evidence, err, tc.reason)
		}
	}
	// An active set with nothing recorded and complete coverage: the value
	// has not been seen, so it is novel.
	novel := statNode("is_novel", map[string]domainast.Node{"set": {Constant: "fresh_set"}, "value": payloadField("device_id"), "lookback": {Constant: "P30D"}})
	if got, err := asteval.EvaluateNode(ctx, novel, statisticsRuntime(tenant, reader, fields, te)); err != nil || got != true {
		t.Fatalf("empty active set: is_novel = %v, %v; want true", got, err)
	}
}

// TestIntegrationPercentileAnchorsFromView reads the anchors appended by
// ingestion migration 000007 through the reader and checks profile_stat and
// percentile_rank on a recomputed row and on a row whose new anchors are
// still NULL.
func TestIntegrationPercentileAnchorsFromView(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, defID := uuid.NewString(), uuid.NewString()
	f.rollupDefinition(t, tenant, defID, "merchant_id", "amount", "float", "ready", "profile", "")
	f.profileDefinition(t, tenant, defID, "merchant_amount", "entity", nil, "", 30)
	// value_cap = 3*p99 = 900 at cap_quantile 0.999.
	f.entityProfile(t, tenant, defID, profileRowFixture{entity: "m-new", samples: 80, mean: 100, variance: 400, p50: 90, p95: 180, p99: 300})
	f.entityProfile(t, tenant, defID, profileRowFixture{entity: "m-old", samples: 80, mean: 100, variance: 400, p50: 90, p95: 180, p99: 300})
	f.setProfileAnchors(t, tenant, defID, "m-new", profileAnchors{p01: 5, p05: 10, p10: 20, p25: 50, p75: 120, p90: 160, min: 2, max: 2500})

	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	def, found, err := reader.ProfileDefinition(ctx, tenant, "merchant_amount", ports.ProfileScopeEntity)
	if err != nil || !found {
		t.Fatalf("definition: %v %v", found, err)
	}
	row, found, err := reader.EntityProfile(ctx, tenant, def, "m-new", "")
	if err != nil || !found || row.ValueP01 == nil || *row.ValueP01 != 5 || *row.ValueP25 != 50 || *row.ValueP90 != 160 || *row.ValueMin != 2 || *row.ValueMax != 2500 {
		t.Fatalf("recomputed row anchors: %+v %v %v", row, found, err)
	}
	old, found, err := reader.EntityProfile(ctx, tenant, def, "m-old", "")
	if err != nil || !found || old.ValueP01 != nil || old.ValueP05 != nil || old.ValueP10 != nil || old.ValueP25 != nil ||
		old.ValueP75 != nil || old.ValueP90 != nil || old.ValueMin != nil || old.ValueMax != nil {
		t.Fatalf("un-refreshed row must read NULL anchors as nil: %+v %v %v", old, found, err)
	}

	eval := func(entity string, node domainast.Node) any {
		t.Helper()
		got, err := asteval.EvaluateNode(ctx, node, statisticsRuntime(tenant, reader, map[string]any{"merchant_id": entity, "amount": node.NamedChildren["value"].Constant}, time.Time{}))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	stat := func(name string) domainast.Node {
		return statNode("profile_stat", map[string]domainast.Node{"profile": {Constant: "merchant_amount"}, "stat": {Constant: name}})
	}
	rank := func(v float64) domainast.Node {
		return statNode("percentile_rank", map[string]domainast.Node{"profile": {Constant: "merchant_amount"}, "value": {Constant: v}})
	}
	if got := eval("m-new", stat("max")); got != 2500.0 {
		t.Fatalf("max = %v", got)
	}
	if got := eval("m-old", stat("p25")); got != nil {
		t.Fatalf("un-refreshed p25 = %v, want null", got)
	}
	for _, tc := range []struct {
		entity string
		value  float64
		want   any
	}{
		{"m-new", 1, 0.0},      // below min
		{"m-new", 35, 17.5},    // halfway p10=20 .. p25=50
		{"m-new", 140, 82.5},   // halfway p75=120 .. p90=160
		{"m-new", 1700, 99.95}, // halfway cap=900 (99.9) .. max=2500 (100)
		{"m-new", 9999, 100.0}, // above max
		{"m-old", 35, nil},     // below p50 without lower anchors: unchanged null
		{"m-old", 135, 72.5},   // unchanged interpolation p50..p95
		{"m-old", 9999, 99.9},  // unchanged lower bound above cap
	} {
		got := eval(tc.entity, rank(tc.value))
		if want, ok := tc.want.(float64); ok {
			g, isFloat := got.(float64)
			if !isFloat || g < want-1e-9 || g > want+1e-9 {
				t.Fatalf("%s percentile_rank(%v) = %v, want %v", tc.entity, tc.value, got, want)
			}
		} else if got != nil {
			t.Fatalf("%s percentile_rank(%v) = %v, want null", tc.entity, tc.value, got)
		}
	}
}

func TestIntegrationIsNovelAgainstSeenValueViews(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, other := uuid.NewString(), uuid.NewString()
	day := 24 * time.Hour
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	setID, otherSetID, ipSetID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.seenValueDefinition(t, tenant, setID, "account_devices", "device_id", "active", te.Add(-200*day), 400)
	f.seenValueDefinition(t, tenant, ipSetID, "account_ips", "ip_address", "active", te.Add(-200*day), 400)
	f.seenValueDefinition(t, other, otherSetID, "account_devices", "device_id", "active", te.Add(-200*day), 400)

	// Account 42: dev-old seen 5 days ago; dev-self first seen by the trigger itself;
	// dev-ancient seen only 90 days ago; dev-throttle straddles the lookback start.
	f.seenEntity(t, tenant, setID, "42", 4, false)
	f.seenValue(t, tenant, setID, "42", "dev-old", te.Add(-5*day), te.Add(-5*day), nil)
	f.seenValue(t, tenant, setID, "42", "dev-self", te, te, nil)
	f.seenValue(t, tenant, setID, "42", "dev-ancient", te.Add(-90*day), te.Add(-90*day), nil)
	f.seenValue(t, tenant, setID, "42", "dev-throttle", te.Add(-50*day), te.Add(-30*day-time.Hour), nil)
	// Account 7 overflowed its cap.
	f.seenEntity(t, tenant, setID, "7", 1000, true)
	f.seenValue(t, tenant, setID, "7", "dev-old", te.Add(-5*day), te.Add(-5*day), nil)
	// The other tenant saw dev-new for account 42.
	f.seenEntity(t, other, otherSetID, "42", 1, false)
	f.seenValue(t, other, otherSetID, "42", "dev-new", te.Add(-day), te.Add(-day), nil)
	// IP set, stored as text(inet).
	f.seenEntity(t, tenant, ipSetID, "42", 1, false)
	f.seenValue(t, tenant, ipSetID, "42", "203.0.113.7/32", te.Add(-2*day), te.Add(-2*day), nil)

	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	novel := func(set, field string) domainast.Node {
		return statNode("is_novel", map[string]domainast.Node{"set": {Constant: set}, "value": payloadField(field), "lookback": {Constant: "P30D"}})
	}
	cases := []struct {
		tenant, account, device string
		want                    any
	}{
		{tenant, "42", "dev-old", false},
		{tenant, "42", "dev-self", true}, // self-exclusion
		{tenant, "42", "dev-ancient", true},
		{tenant, "42", "dev-throttle", nil},
		{tenant, "42", "dev-new", true}, // the other tenant's sighting is invisible
		{tenant, "7", "dev-old", nil},   // overflowed
		{tenant, "99", "dev-any", true}, // entity never seen: no rows, coverage complete
		{other, "42", "dev-new", false},
		{other, "42", "dev-old", true},
	}
	for _, tc := range cases {
		fields := map[string]any{"account_id": mustInt64(tc.account), "device_id": tc.device}
		got, err := asteval.EvaluateNode(ctx, novel("account_devices", "device_id"), statisticsRuntime(tc.tenant, reader, fields, te))
		if err != nil || got != tc.want {
			t.Fatalf("tenant %s account %s device %s: is_novel = %v, %v; want %v", tc.tenant[:8], tc.account, tc.device, got, err, tc.want)
		}
	}
	ipFields := map[string]any{"account_id": int64(42), "ip_address": "203.0.113.7"}
	if got, err := asteval.EvaluateNode(ctx, novel("account_ips", "ip_address"), statisticsRuntime(tenant, reader, ipFields, te)); err != nil || got != false {
		t.Fatalf("ip seen 2 days ago: is_novel = %v, %v", got, err)
	}
	// Inline payload (no ingestion time, no record marker): anchored at the
	// decision time, every recorded sighting is earlier.
	inline := statisticsRuntime(tenant, reader, map[string]any{"account_id": int64(42), "device_id": "dev-old"}, time.Time{})
	inline.Now = te
	if got, err := asteval.EvaluateNode(ctx, novel("account_devices", "device_id"), inline); err != nil || got != false {
		t.Fatalf("inline payload: %v, %v", got, err)
	}
	// Disabled set: null.
	f.exec(t, `UPDATE core_ingestion.seen_value_definitions SET status = 'disabled' WHERE tenant_id = $1 AND id = $2`, other, otherSetID)
	if got, err := asteval.EvaluateNode(ctx, novel("account_devices", "device_id"), statisticsRuntime(other, reader, map[string]any{"account_id": int64(42), "device_id": "dev-new"}, te)); err != nil || got != nil {
		t.Fatalf("disabled set: %v, %v", got, err)
	}
	checker := statisticalReferenceChecker{profiles: reader, seenValues: reader}
	errs, err := checker.check(ctx, other, *statisticsIntegrationModel(), "transactions", []byte(novelFormula("account_devices", "device_id")))
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "not active") {
		t.Fatalf("disabled set reference: %v %v", errs, err)
	}
	errs, err = checker.check(ctx, tenant, *statisticsIntegrationModel(), "transactions", []byte(novelFormula("account_devices", "device_id")))
	if err != nil || len(errs) != 0 {
		t.Fatalf("active set reference: %v %v", errs, err)
	}
}

func (f statsFixture) marker(t *testing.T, tenant, defID, objectID, entity, value string, sightedAt time.Time, approximate bool, notBefore *time.Time) {
	t.Helper()
	f.exec(t, `INSERT INTO core_ingestion.entity_seen_value_records
		(tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at, sighted_at_approximate, sighted_not_before)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, tenant, defID, objectID, entity, value, sightedAt, approximate, notBefore)
}

// excludeRecord gives a record an active training exclusion cover in
// ingestion (what its consumer writes for a decision-engine exclusion).
func (f statsFixture) excludeRecord(t *testing.T, tenant, objectID string) {
	t.Helper()
	exclusion := uuid.NewString()
	f.exec(t, `INSERT INTO core_ingestion.training_exclusion_state (tenant_id, exclusion_id, scope, object_type, object_id, state, applied_change_seq, last_change_seq)
		VALUES ($1, $2, 'record', 'transactions', $3, 'applied', 1, 1)`, tenant, exclusion, objectID)
	f.exec(t, `INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id) VALUES ($1, 'transactions', $2, $3)`, tenant, objectID, exclusion)
}

// TestIntegrationIsNovelApproximateMarkersAndExclusionEvidence runs the
// approximate-marker rule and the exclusion-aware evidence against
// ingestion's real views (migrations 000011 and 000012).
func TestIntegrationIsNovelApproximateMarkersAndExclusionEvidence(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, other := uuid.NewString(), uuid.NewString()
	day := 24 * time.Hour
	sighted := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	created := sighted.Add(-2 * day)
	setID, otherSetID := uuid.NewString(), uuid.NewString()
	f.seenValueDefinition(t, tenant, setID, "account_devices", "device_id", "active", sighted.Add(-200*day), 400)
	f.seenValueDefinition(t, other, otherSetID, "account_devices", "device_id", "active", sighted.Add(-200*day), 400)
	f.seenEntity(t, tenant, setID, "42", 3, false)
	// dev-old: first used by another record 5 days before the evaluated
	// record was created; dev-own: only the evaluated record's own era.
	f.seenValue(t, tenant, setID, "42", "dev-old", sighted.Add(-5*day), sighted.Add(-day), nil)
	f.seenValue(t, tenant, setID, "42", "dev-own", created, created, nil)
	f.seenValue(t, tenant, setID, "42", "dev-nobound", sighted.Add(-5*day), sighted.Add(-5*day), nil)
	// Approximate markers of the evaluated records (pairs set before 000008).
	f.marker(t, tenant, setID, "tx-approx-old", "42", "dev-old", sighted, true, &created)
	f.marker(t, tenant, setID, "tx-approx-own", "42", "dev-own", sighted, true, &created)
	f.marker(t, tenant, setID, "tx-approx-nobound", "42", "dev-nobound", sighted, true, nil)
	// Other records that used dev-old: one excluded from training, one not.
	f.marker(t, tenant, setID, "tx-fraud", "42", "dev-old", sighted.Add(-5*day), false, nil)
	f.excludeRecord(t, tenant, "tx-fraud")
	// The other tenant's identical object ids and pair are invisible.
	f.seenEntity(t, other, otherSetID, "42", 1, false)
	f.marker(t, other, otherSetID, "tx-clean", "42", "dev-old", sighted.Add(-4*day), false, nil)

	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	node := statNode("is_novel", map[string]domainast.Node{"set": {Constant: "account_devices"}, "value": payloadField("device_id"), "lookback": {Constant: "P30D"}})
	evaluate := func(tenantID, objectID, device string) (any, map[string]any) {
		t.Helper()
		rt := statisticsRuntime(tenantID, reader, map[string]any{"account_id": int64(42), "device_id": device}, sighted)
		rt.ObjectID = objectID
		got, err := asteval.EvaluateNode(ctx, node, rt)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(domainast.Node{Function: "eq", Children: []domainast.Node{node, {Constant: true}}})
		if err != nil {
			t.Fatal(err)
		}
		rt.StatisticsCache = asteval.NewStatisticsCache()
		_, evidence, err := asteval.EvaluateFormulaWithEvidence(ctx, raw, rt)
		if err != nil || evidence == nil || len(evidence.Children) == 0 {
			t.Fatalf("evidence %#v, %v", evidence, err)
		}
		return got, evidence.Children[0].Details
	}

	got, details := evaluate(tenant, "tx-approx-old", "dev-old")
	if got != false || details["trigger_time_source"] != asteval.TriggerTimeSourceRecordMarkerApproximate || details["record_marker_approximate"] != true {
		t.Fatalf("approximate, seen before creation: %v %#v", got, details)
	}
	// Only the excluded record's marker proves the earlier use.
	if details["seen_only_by_excluded_records"] != "unknown" {
		t.Fatalf("excluded-only evidence: %#v", details)
	}
	probe := details["exclusion_probe"].(map[string]any)
	if probe["examined"] != 1 || probe["excluded"] != 1 {
		t.Fatalf("probe %#v", probe)
	}
	got, details = evaluate(tenant, "tx-approx-own", "dev-own")
	if got != nil || details["null_reason"] != "approximate_marker_undetermined" {
		t.Fatalf("approximate, own sighting only: %v %#v", got, details)
	}
	got, details = evaluate(tenant, "tx-approx-nobound", "dev-nobound")
	if got != nil || details["null_reason"] != "approximate_marker_unbounded" {
		t.Fatalf("approximate without lower bound: %v %#v", got, details)
	}

	// A non-excluded record's earlier use makes the evidence false.
	f.marker(t, tenant, setID, "tx-clean", "42", "dev-old", sighted.Add(-3*day), false, nil)
	got, details = evaluate(tenant, "tx-approx-old", "dev-old")
	if got != false || details["seen_only_by_excluded_records"] != false {
		t.Fatalf("non-excluded earlier use: %v %#v", got, details)
	}
	// An approximate candidate whose bound starts before the window is not
	// proof (its true sighting may precede the window).
	f.exec(t, `UPDATE core_ingestion.entity_seen_value_records SET sighted_at_approximate = true, sighted_not_before = $3
		WHERE tenant_id = $1 AND object_id = $2`, tenant, "tx-clean", sighted.Add(-40*day))
	if _, details = evaluate(tenant, "tx-approx-old", "dev-old"); details["seen_only_by_excluded_records"] != "unknown" {
		t.Fatalf("approximate candidate straddling the window counted: %#v", details)
	}
	// The evaluated record's own marker never counts, and exact markers keep
	// the exact rule.
	f.exec(t, `UPDATE core_ingestion.entity_seen_value_records SET sighted_at_approximate = false, sighted_not_before = NULL WHERE tenant_id = $1 AND object_id = $2`, tenant, "tx-approx-old")
	got, details = evaluate(tenant, "tx-approx-old", "dev-old")
	if got != false || details["trigger_time_source"] != asteval.TriggerTimeSourceRecordMarker {
		t.Fatalf("exact marker: %v %#v", got, details)
	}
	if details["marker_backfill_state"] != "not_needed" {
		t.Fatalf("marker backfill state evidence: %#v", details["marker_backfill_state"])
	}
}

func mustInt64(text string) int64 {
	var n int64
	if _, err := fmt.Sscan(text, &n); err != nil {
		panic(err)
	}
	return n
}

// TestIntegrationTriggerTimePrecisionMatchesStoredSightings checks the
// microsecond truncation of an event's ingested_at against PostgreSQL: a
// sighting written with the same nanosecond Go time (as ingestion writes it)
// must compare equal, so the trigger's own sighting is excluded.
func TestIntegrationTriggerTimePrecisionMatchesStoredSightings(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant, setID := uuid.NewString(), uuid.NewString()
	ingestNow := time.Date(2026, 12, 3, 12, 0, 0, 123456789, time.UTC)
	f.seenValueDefinition(t, tenant, setID, "account_devices", "device_id", "active", ingestNow.Add(-200*24*time.Hour), 400)
	f.seenEntity(t, tenant, setID, "42", 1, false)
	f.seenValue(t, tenant, setID, "42", "dev-1", ingestNow, ingestNow, nil)

	var stored time.Time
	if err := pool.QueryRow(ctx, `SELECT first_seen_at FROM core_ingestion.entity_seen_values_v1 WHERE tenant_id = $1 AND seen_value = 'dev-1'`, tenant).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	te, source := triggerIngestionTime(nil, false, &ingestNow)
	if !stored.Equal(te) || source != asteval.TriggerIngestedAtSourceIngestionEvent {
		t.Fatalf("stored %s, trigger time %s: truncation must match PostgreSQL storage", stored.Format(time.RFC3339Nano), te.Format(time.RFC3339Nano))
	}
	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	rt := statisticsRuntime(tenant, reader, map[string]any{"account_id": int64(42), "device_id": "dev-1"}, te)
	node := statNode("is_novel", map[string]domainast.Node{"set": {Constant: "account_devices"}, "value": payloadField("device_id"), "lookback": {Constant: "P30D"}})
	if got, err := asteval.EvaluateNode(ctx, node, rt); err != nil || got != true {
		t.Fatalf("own sighting must be excluded: is_novel = %v, %v", got, err)
	}
	// Without truncation the trigger would see its own sighting as earlier.
	rt.TriggerIngestedAt = ingestNow
	rt.StatisticsCache = asteval.NewStatisticsCache()
	if got, _ := asteval.EvaluateNode(ctx, node, rt); got != false {
		t.Fatalf("untruncated time should (wrongly) see the sighting; got %v", got)
	}
}

// TestIntegrationKeyTextMatchesPostgresCasts compares StatisticKeyText with
// the `column::text` renderings ingestion stores.
func TestIntegrationKeyTextMatchesPostgresCasts(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	for _, tc := range []struct {
		value     any
		fieldType string
		sql       string
		arg       any
	}{
		{"203.0.113.7", "ip_address", `SELECT $1::inet::text`, "203.0.113.7"},
		{"2001:DB8:0:0:0:0:0:1", "ip_address", `SELECT $1::inet::text`, "2001:DB8:0:0:0:0:0:1"},
		{"2001:db8:0:1:0:0:0:1", "ip_address", `SELECT $1::inet::text`, "2001:db8:0:1:0:0:0:1"},
		{"::ffff:10.0.0.1", "ip_address", `SELECT $1::inet::text`, "::ffff:10.0.0.1"},
		{"::1", "ip_address", `SELECT $1::inet::text`, "::1"},
		{int64(-12), "int", `SELECT $1::integer::text`, int64(-12)},
		{true, "bool", `SELECT $1::boolean::text`, true},
		{"Grüße ", "string", `SELECT $1::text`, "Grüße "},
	} {
		var want string
		if err := pool.QueryRow(ctx, tc.sql, tc.arg).Scan(&want); err != nil {
			t.Fatal(err)
		}
		got, present, supported := asteval.StatisticKeyText(tc.value, tc.fieldType)
		if !present || !supported || got != want {
			t.Fatalf("StatisticKeyText(%v, %s) = %q, PostgreSQL renders %q", tc.value, tc.fieldType, got, want)
		}
	}
}

// TestIntegrationRollupReaderSelectsOnlyUnpartitionedAggregateDefinitions
// covers the purpose/partition filter of the direct_db rollup definition
// cache (ingestion migration 000005).
func TestIntegrationRollupReaderSelectsOnlyUnpartitionedAggregateDefinitions(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant := uuid.NewString()
	profileDef, partitionedDef, aggregateDef := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// Created first so that an unfiltered, created_at-ordered match would pick them.
	f.rollupDefinition(t, tenant, profileDef, "merchant_id", "amount", "float", "ready", "profile", "")
	f.rollupDefinition(t, tenant, partitionedDef, "merchant_id", "amount", "float", "ready", "aggregate", "product")
	f.exec(t, `UPDATE core_ingestion.rollup_definitions SET created_at = now() - interval '1 hour' WHERE tenant_id = $1 AND id IN ($2, $3)`, tenant, profileDef, partitionedDef)
	f.rollupDefinition(t, tenant, aggregateDef, "merchant_id", "amount", "float", "ready", "aggregate", "")

	defs, err := storepostgres.NewDirectDBRollupCache(pool, time.Millisecond).GetReadyForTable(ctx, tenant, "transactions")
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || defs[0].ID != aggregateDef {
		ids := make([]string, len(defs))
		for i, d := range defs {
			ids[i] = d.ID
		}
		t.Fatalf("ready definitions = %v, want only the unpartitioned aggregate %s", ids, aggregateDef)
	}
}

// TestIntegrationStatisticalQueryPlans records EXPLAIN (ANALYZE, BUFFERS) for
// the decision-time reads over a populated disposable database and asserts
// that each is answered by index lookups: primary keys for the row reads and
// the unique (tenant_id, name[, scope]) indexes for the definition lookups.
// Plans are logged with -v; documentation/statistical-query-plans.txt quotes
// a captured run.
func TestIntegrationStatisticalQueryPlans(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	f := statsFixture{pool: pool, ctx: ctx}
	tenant := uuid.NewString()
	const tenants, entitiesPerTenant, valuesPerEntity = 20, 2000, 25
	// Definition-only tenants so that the definition tables are large enough
	// for the planner to choose between a scan and an index (the shape of
	// ingestion's TestStatisticalDefinitionLookupQueryPlans).
	const definitionTenants, definitionsPerTenant = 2000, 5

	// Bulk fixtures: tenants x one profile definition x entities; one
	// seen-value set per tenant with entities x values.
	f.exec(t, `
		WITH t AS (SELECT CASE WHEN n = 1 THEN $1::uuid ELSE gen_random_uuid() END AS tenant_id, n FROM generate_series(1, $2::int) n),
		d AS (SELECT tenant_id, gen_random_uuid() AS def_id, gen_random_uuid() AS set_id FROM t),
		rd AS (INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status, purpose)
			SELECT tenant_id, def_id, 'transactions', 'merchant_id', 'created_at', 'amount', 'float', 'rev-1', 'ready', 'profile' FROM d RETURNING tenant_id),
		pd AS (INSERT INTO core_ingestion.profile_definitions (tenant_id, definition_id, name, scope, value_window_days, hourly_window_days, cap_quantile, min_samples)
			SELECT tenant_id, def_id, 'merchant_amount', 'entity', 90, 30, 0.999, 30 FROM d RETURNING tenant_id),
		sd AS (INSERT INTO core_ingestion.seen_value_definitions (tenant_id, id, name, table_name, entity_field, value_field, cardinality_cap, retention_days, model_version, status, coverage_start_at)
			SELECT tenant_id, set_id, 'account_devices', 'transactions', 'account_id', 'device_id', 1000, 400, 'rev-1', 'active', now() - interval '200 days' FROM d RETURNING tenant_id)
		SELECT 1`, tenant, tenants)
	f.exec(t, `
		WITH t AS (SELECT gen_random_uuid() AS tenant_id FROM generate_series(1, $1::int)),
		d AS (SELECT tenant_id, k, gen_random_uuid() AS def_id, gen_random_uuid() AS set_id FROM t CROSS JOIN generate_series(1, $2::int) k),
		rd AS (INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field, value_type, model_version, status, purpose)
			SELECT tenant_id, def_id, 'transactions', 'merchant_id', 'created_at', 'amount_' || k, 'float', 'rev-1', 'ready', 'profile' FROM d RETURNING tenant_id),
		pd AS (INSERT INTO core_ingestion.profile_definitions (tenant_id, definition_id, name, scope, value_window_days, hourly_window_days, cap_quantile, min_samples)
			SELECT tenant_id, def_id, 'profile_' || k, 'entity', 90, 30, 0.999, 30 FROM d RETURNING tenant_id),
		sd AS (INSERT INTO core_ingestion.seen_value_definitions (tenant_id, id, name, table_name, entity_field, value_field, cardinality_cap, retention_days, model_version, status, coverage_start_at)
			SELECT tenant_id, set_id, 'set_' || k, 'transactions', 'account_id', 'device_' || k, 1000, 400, 'rev-1', 'active', now() - interval '200 days' FROM d RETURNING tenant_id)
		SELECT 1`, definitionTenants, definitionsPerTenant)
	f.exec(t, `
		INSERT INTO core_ingestion.entity_profiles (tenant_id, definition_id, entity_value, partition_value, row_count, sample_count,
			value_mean, value_variance, value_p50, value_p95, value_p99, hour_of_week_counts, hourly_window_hours,
			value_window_start, value_window_end, histogram_relative_error, model_version, computed_at,
			value_p01, value_p05, value_p10, value_p25, value_p75, value_p90, value_min, value_max)
		SELECT pd.tenant_id, pd.definition_id, 'm-' || e, '', 100, 100, 1, 1, 1, 1, 1, array_fill(0::bigint, ARRAY[168]), 720,
			now() - interval '89 days', now(), 0.02, 'v1', now(), 1, 1, 1, 1, 1, 1, 1, 1
		FROM core_ingestion.profile_definitions pd CROSS JOIN generate_series(1, $1::int) e
		WHERE pd.name = 'merchant_amount'`, entitiesPerTenant)
	f.exec(t, `
		INSERT INTO core_ingestion.entity_seen_value_entities (tenant_id, definition_id, entity_value, value_count, cardinality_cap, updated_at)
		SELECT sd.tenant_id, sd.id, e::text, $2, 1000, now()
		FROM core_ingestion.seen_value_definitions sd CROSS JOIN generate_series(1, $1::int) e
		WHERE sd.name = 'account_devices'`, entitiesPerTenant, valuesPerEntity)
	f.exec(t, `
		INSERT INTO core_ingestion.entity_seen_values (tenant_id, definition_id, entity_value, seen_value, first_seen_at, last_seen_at)
		SELECT sd.tenant_id, sd.id, e::text, 'dev-' || v, now() - interval '10 days', now() - interval '1 day'
		FROM core_ingestion.seen_value_definitions sd CROSS JOIN generate_series(1, $1::int) e CROSS JOIN generate_series(1, $2::int) v
		WHERE sd.name = 'account_devices'`, entitiesPerTenant, valuesPerEntity)
	// One record marker per (entity, value) pair: a record per sighting.
	f.exec(t, `
		INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
		SELECT sd.tenant_id, sd.id, 'tx-' || e || '-' || v, e::text, 'dev-' || v, now() - interval '1 day'
		FROM core_ingestion.seen_value_definitions sd CROSS JOIN generate_series(1, $1::int) e CROSS JOIN generate_series(1, $2::int) v
		WHERE sd.name = 'account_devices'`, entitiesPerTenant, valuesPerEntity)
	f.exec(t, `ANALYZE core_ingestion.rollup_definitions, core_ingestion.profile_definitions, core_ingestion.entity_profiles,
		core_ingestion.seen_value_definitions, core_ingestion.entity_seen_values, core_ingestion.entity_seen_value_entities,
		core_ingestion.entity_seen_value_records`)

	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	def, found, err := reader.ProfileDefinition(ctx, tenant, "merchant_amount", ports.ProfileScopeEntity)
	if err != nil || !found {
		t.Fatalf("profile definition: %v %v", found, err)
	}
	set, found, err := reader.SeenValueSet(ctx, tenant, "account_devices")
	if err != nil || !found {
		t.Fatalf("seen-value set: %v %v", found, err)
	}
	var profileRows, seenRows, markerRows, profileDefs, setDefs int64
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.entity_profiles`).Scan(&profileRows)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.entity_seen_values`).Scan(&seenRows)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.entity_seen_value_records`).Scan(&markerRows)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.profile_definitions`).Scan(&profileDefs)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.seen_value_definitions`).Scan(&setDefs)
	t.Logf("fixture: %d entity_profiles rows, %d entity_seen_values rows, %d entity_seen_value_records rows across %d tenants; %d profile definitions, %d seen-value set definitions across %d tenants",
		profileRows, seenRows, markerRows, tenants, profileDefs, setDefs, tenants+definitionTenants)

	explain := func(label, sql string, args ...any) string {
		t.Helper()
		rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+sql, args...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		plan := strings.Join(lines, "\n")
		t.Logf("%s plan:\n%s", label, plan)
		for _, relation := range []string{"entity_profiles", "entity_seen_values", "entity_seen_value_entities", "entity_seen_value_records",
			"profile_definitions", "rollup_definitions", "seen_value_definitions"} {
			if strings.Contains(plan, "Seq Scan on "+relation+" ") {
				t.Errorf("%s scans %s sequentially", label, relation)
			}
		}
		return plan
	}
	plan := explain("entity profile row", storepostgres.EntityProfileSQLForTests, tenant, "merchant_amount", "entity", def.DefinitionID, "m-1500", "")
	if !strings.Contains(plan, "entity_profiles_pkey") {
		t.Errorf("entity profile read does not use the entity_profiles primary key")
	}
	plan = explain("seen-value observation", storepostgres.SeenValueObservationSQLForTests, tenant, "account_devices", set.DefinitionID, "1500", "dev-7", "tx-1500-7")
	if !strings.Contains(plan, "entity_seen_values_pkey") || !strings.Contains(plan, "entity_seen_value_entities_pkey") || !strings.Contains(plan, "entity_seen_value_records_pkey") {
		t.Errorf("seen-value read does not use all three primary keys")
	}
	// The inline path before ingestion: no marker for the object.
	plan = explain("seen-value observation (record not ingested)", storepostgres.SeenValueObservationSQLForTests, tenant, "account_devices", set.DefinitionID, "1500", "dev-new", "tx-not-ingested")
	if !strings.Contains(plan, "entity_seen_value_records_pkey") {
		t.Errorf("marker miss does not use the primary key")
	}
	// The definition lookups read only the definition views. A miss (unknown
	// name or tenant) must be the same single index probe as a hit.
	for _, lookup := range []struct {
		label, sql string
		indexes    []string
		args       []any
	}{
		{"profile definition lookup (hit)", storepostgres.ProfileDefinitionSQLForTests, []string{"profile_definitions_tenant_id_name_scope_key", "rollup_definitions_pkey"}, []any{tenant, "merchant_amount", "entity"}},
		{"profile definition lookup (unknown name)", storepostgres.ProfileDefinitionSQLForTests, []string{"profile_definitions_tenant_id_name_scope_key"}, []any{tenant, "no_such_profile", "entity"}},
		{"profile definition lookup (unknown tenant)", storepostgres.ProfileDefinitionSQLForTests, []string{"profile_definitions_tenant_id_name_scope_key"}, []any{uuid.NewString(), "merchant_amount", "entity"}},
		{"seen-value set lookup (hit)", storepostgres.SeenValueSetSQLForTests, []string{"seen_value_definitions_tenant_id_name_key"}, []any{tenant, "account_devices"}},
		{"seen-value set lookup (unknown name)", storepostgres.SeenValueSetSQLForTests, []string{"seen_value_definitions_tenant_id_name_key"}, []any{tenant, "no_such_set"}},
		{"seen-value set lookup (unknown tenant)", storepostgres.SeenValueSetSQLForTests, []string{"seen_value_definitions_tenant_id_name_key"}, []any{uuid.NewString(), "account_devices"}},
	} {
		plan := explain(lookup.label, lookup.sql, lookup.args...)
		for _, index := range lookup.indexes {
			if !strings.Contains(plan, index) {
				t.Errorf("%s does not probe %s", lookup.label, index)
			}
		}
		if strings.Contains(plan, "entity_profiles") || strings.Contains(plan, "entity_seen_value") {
			t.Errorf("%s reads a row table", lookup.label)
		}
	}
	measureExclusionProbe(t, ctx, pool, f, tenant, set, explain)
	if def.Scope != ports.ProfileScopeEntity || def.MinSamples != 30 || def.TableName != "transactions" || set.ValueField != "device_id" {
		t.Fatalf("definition metadata: %+v %+v", def, set)
	}
	if _, found, err := reader.SeenValueSet(ctx, tenant, "no_such_set"); err != nil || found {
		t.Fatalf("unknown set: %v %v", found, err)
	}
}

// measureExclusionProbe pins the plan of is_novel's exclusion-aware probe
// and measures its latency against the 5 ms p99 statistical-read budget. It
// adds a hot pair (20,000 sightings by other records in the window, the
// newest 5,000 of them excluded from training) to the bulk fixture, plus
// covers for a deterministic 5% of ordinary markers (never the measured
// ordinary pair's), so the probe's worst case (every
// examined marker excluded, LIMIT reached) and its common case (the first
// examined marker is not excluded) are both measured.
func measureExclusionProbe(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f statsFixture, tenant string, set ports.SeenValueSet, explain func(string, string, ...any) string) {
	t.Helper()
	const hotSightings, hotExcluded = 20000, 5000
	f.exec(t, `
		INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
		SELECT $1, $2, 'hot-' || n, '7', 'dev-hot', now() - make_interval(secs => n * 60)
		FROM generate_series(1, $3::int) n`, tenant, set.DefinitionID, hotSightings)
	f.exec(t, `
		WITH x AS (SELECT gen_random_uuid() AS exclusion_id, object_id FROM (
			SELECT 'hot-' || n AS object_id FROM generate_series(1, $2::int) n
			UNION ALL
			SELECT object_id FROM core_ingestion.entity_seen_value_records WHERE tenant_id = $1 AND object_id LIKE 'tx-%' AND object_id <> 'tx-1500-7' AND abs(hashtext(object_id)) % 20 = 0) o),
		s AS (INSERT INTO core_ingestion.training_exclusion_state (tenant_id, exclusion_id, scope, object_type, object_id, state, applied_change_seq, last_change_seq)
			SELECT $1, exclusion_id, 'record', 'transactions', object_id, 'applied', 1, 1 FROM x RETURNING 1)
		INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1, 'transactions', object_id, exclusion_id FROM x`, tenant, hotExcluded)
	f.exec(t, `ANALYZE core_ingestion.entity_seen_value_records, core_ingestion.training_excluded_records, core_ingestion.training_exclusion_state`)

	now := time.Now().UTC()
	from, to := now.Add(-30*24*time.Hour), now
	limit := asteval.SeenValueSightingProbeLimit
	cases := []struct {
		label, entity, value string
		wantFound            bool
		wantExamined         int
	}{
		{"exclusion probe (hot pair, newest markers excluded)", "7", "dev-hot", false, limit},
		{"exclusion probe (ordinary pair)", "1500", "dev-7", true, 1},
	}
	reader := storepostgres.NewStatisticsReader(pool, time.Millisecond)
	for _, tc := range cases {
		plan := explain(tc.label, storepostgres.SeenValueSightingSQLForTests, tenant, set.SetName, set.DefinitionID, tc.entity, tc.value, "tx-self", from, to, limit)
		if !strings.Contains(plan, "entity_seen_value_records_pair_idx") {
			t.Errorf("%s does not range-scan entity_seen_value_records_pair_idx", tc.label)
		}
		if !strings.Contains(plan, "training_excluded_records_pkey") {
			t.Errorf("%s does not probe the covers by primary key", tc.label)
		}
		if strings.Contains(plan, "Seq Scan on training_excluded_records") || strings.Contains(plan, "Sort") {
			t.Errorf("%s scans covers or sorts", tc.label)
		}
		probe, err := reader.SeenValueNonExcludedSighting(ctx, tenant, set, tc.entity, tc.value, "tx-self", from, to, limit)
		if err != nil || probe.NonExcludedFound != tc.wantFound || probe.Examined > limit || (tc.wantExamined == limit && probe.Examined != limit) {
			t.Fatalf("%s: %+v %v", tc.label, probe, err)
		}
		const runs = 400
		durations := make([]time.Duration, 0, runs)
		for i := 0; i < runs; i++ {
			start := time.Now()
			if _, err := reader.SeenValueNonExcludedSighting(ctx, tenant, set, tc.entity, tc.value, "tx-self", from, to, limit); err != nil {
				t.Fatal(err)
			}
			durations = append(durations, time.Since(start))
		}
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		p50, p99 := durations[runs/2], durations[runs*99/100]
		t.Logf("%s: examined %d, excluded %d; p50 %s, p99 %s over %d runs (pool round trip included)", tc.label, probe.Examined, probe.Excluded, p50, p99, runs)
		if p99 > 5*time.Millisecond {
			t.Errorf("%s p99 %s exceeds the 5 ms budget", tc.label, p99)
		}
	}
}
