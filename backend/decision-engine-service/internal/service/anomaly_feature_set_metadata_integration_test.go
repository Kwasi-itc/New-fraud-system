package service

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

func refOf[T any](v T) *T { return &v }

// TestIntegrationFeatureSetVersionDescription: the description of a later
// version is stored on that version (it was silently dropped before), it is
// not part of the content hash, and a replay with a different description is
// refused instead of being accepted and ignored.
func TestIntegrationFeatureSetVersionDescription(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	ctx := analyst(tenant)
	v1, _, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Description: "first cut", Features: paymentsFeatures()})
	if err != nil || v1.Description != "first cut" {
		t.Fatalf("v1 = %+v %v", v1, err)
	}
	second := paymentsFeatures()[:2]
	v2, created, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Description: "without channel", Features: second})
	if err != nil || !created || v2.Version != 2 || v2.Description != "without channel" {
		t.Fatalf("v2 = %+v created=%v %v", v2, created, err)
	}
	stored, err := env.svc.GetFeatureSetVersion(ctx, tenant, v2.ID)
	if err != nil || stored.Description != "without channel" {
		t.Fatalf("stored v2 description = %q %v", stored.Description, err)
	}
	// The description does not affect the content hash.
	hash, err := anomaly.ContentHash("transactions", v2.Features)
	if err != nil || hash != v2.ContentHash {
		t.Fatalf("content hash %s != %s (%v)", hash, v2.ContentHash, err)
	}
	// Replays: identical or omitted description return the version; a
	// different one is a conflict.
	for _, d := range []string{"without channel", ""} {
		replay, created, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{
			Name: "payments", ObjectType: "transactions", Description: d, Features: second})
		if err != nil || created || replay.ID != v2.ID {
			t.Fatalf("replay %q = %+v %v %v", d, replay, created, err)
		}
	}
	if _, _, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Description: "other text", Features: second}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("replay with a different description = %v", err)
	}
	// The set's description is that of its creation, unchanged by v2.
	set, err := env.svc.GetFeatureSet(ctx, tenant, v1.FeatureSetID)
	if err != nil || set.Description != "first cut" || set.Revision != 1 || set.UpdatedAt != nil {
		t.Fatalf("set = %+v %v", set, err)
	}
	// Versions stay immutable in storage, description included.
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_feature_set_versions SET description='x' WHERE tenant_id=$1 AND id=$2`, tenant, v2.ID); err == nil {
		t.Fatal("version description was updated")
	}
}

// TestIntegrationFeatureSetMetadataUpdate covers the name/description
// update: optimistic concurrency, audit history, name uniqueness, tenant
// isolation, rollback and concurrent writers.
func TestIntegrationFeatureSetMetadataUpdate(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	ctx := analyst(tenant)
	v1, _, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Description: "first cut", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	setID := v1.FeatureSetID
	if _, err := env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{Name: refOf("payments_v")}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("missing expected_revision = %v", err)
	}
	if _, err := env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(1))}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("no field = %v", err)
	}
	if _, err := env.svc.UpdateFeatureSet(humanCtx(tenant, "viewer", CapabilityAnomalyModelsRead), tenant, setID,
		UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(1)), Name: refOf("x_name")}); !isForbidden(err) {
		t.Fatalf("read-only principal = %v", err)
	}
	updated, err := env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(1)),
		Name: refOf("card_payments"), Description: refOf("card payments only"), Reason: "clearer name"})
	if err != nil || updated.Revision != 2 || updated.Name != "card_payments" || updated.Description != "card payments only" ||
		updated.UpdatedBy != "analyst-1" || updated.UpdatedAt == nil {
		t.Fatalf("update = %+v %v", updated, err)
	}
	// Stale revision.
	if _, err := env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(1)), Description: refOf("late")}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("stale revision = %v", err)
	}
	// No-op: no revision, no event.
	same, err := env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(2)), Name: refOf("card_payments")})
	if err != nil || same.Revision != 2 {
		t.Fatalf("no-op update = %+v %v", same, err)
	}
	// Clearing the description.
	cleared, err := env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(2)), Description: refOf("")})
	if err != nil || cleared.Revision != 3 || cleared.Description != "" {
		t.Fatalf("clear = %+v %v", cleared, err)
	}
	events, next, err := env.svc.ListFeatureSetEvents(ctx, tenant, setID, ports.AnomalyPage{Limit: 1})
	if err != nil || len(events) != 1 || events[0].Revision != 3 || next == "" || events[0].PreviousDescription != "card payments only" {
		t.Fatalf("events page 1 = %+v %q %v", events, next, err)
	}
	events, next, err = env.svc.ListFeatureSetEvents(ctx, tenant, setID, ports.AnomalyPage{Limit: 1, After: next})
	if err != nil || len(events) != 1 || events[0].Revision != 2 || events[0].PreviousName != "payments" || events[0].Name != "card_payments" ||
		events[0].Reason != "clearer name" || events[0].ActorID != "analyst-1" {
		t.Fatalf("events page 2 = %+v %q %v", events, next, err)
	}
	if next != "" {
		t.Fatalf("history has two events; next cursor = %q", next)
	}
	// Versions keep their own description and now show the new set name.
	v, err := env.svc.GetFeatureSetVersion(ctx, tenant, v1.ID)
	if err != nil || v.Description != "first cut" || v.FeatureSetName != "card_payments" {
		t.Fatalf("version after rename = %+v %v", v, err)
	}
	// The new name addresses the set when authoring the next version.
	v2, created, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{Name: "card_payments", ObjectType: "transactions",
		Features: paymentsFeatures()[:2]})
	if err != nil || !created || v2.FeatureSetID != setID || v2.Version != 2 {
		t.Fatalf("version under the new name = %+v %v %v", v2, created, err)
	}
	// Name uniqueness within the tenant.
	other, _, err := env.svc.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{Name: "logins", ObjectType: "transactions",
		Features: paymentsFeatures()[:1]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.UpdateFeatureSet(ctx, tenant, other.FeatureSetID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(1)), Name: refOf("card_payments")}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("taken name = %v", err)
	}

	// Tenant isolation: another tenant can neither read nor update the set,
	// and may use the same name for its own set.
	b := uuid.NewString()
	env.seedTenant(t, b)
	if _, err := env.svc.UpdateFeatureSet(analyst(b), b, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(3)), Name: refOf("stolen")}); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant update = %v", err)
	}
	if _, _, err := env.svc.ListFeatureSetEvents(analyst(b), b, setID, ports.AnomalyPage{}); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant history = %v", err)
	}
	if _, err := env.svc.UpdateFeatureSet(analyst(tenant), b, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(3)), Name: refOf("stolen")}); !isForbidden(err) {
		t.Fatalf("token for another tenant = %v", err)
	}
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(b), b, CreateFeatureSetVersionCommand{Name: "card_payments", ObjectType: "transactions",
		Features: paymentsFeatures()}); err != nil {
		t.Fatalf("same name in another tenant = %v", err)
	}

	// Rollback: a failure after the update leaves neither the new metadata
	// nor an event.
	failing := env.svc
	failing.Tx = failingAfterTx{inner: env.tx}
	if _, err := failing.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(3)), Name: refOf("rolled_back")}); err == nil {
		t.Fatal("injected failure was not returned")
	}
	set, err := env.svc.GetFeatureSet(ctx, tenant, setID)
	if err != nil || set.Revision != 3 || set.Name != "card_payments" {
		t.Fatalf("after rollback = %+v %v", set, err)
	}
	var eventCount int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_feature_set_events WHERE tenant_id=$1 AND feature_set_id=$2`, tenant, setID).Scan(&eventCount); err != nil || eventCount != 2 {
		t.Fatalf("events after rollback = %d %v", eventCount, err)
	}

	// Concurrency: of N writers holding the same expected revision exactly
	// one wins; the rest get a conflict.
	const writers = 6
	var wg sync.WaitGroup
	results := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = env.svc.UpdateFeatureSet(ctx, tenant, setID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(3)),
				Description: refOf("writer " + string(rune('a'+i)))})
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, err := range results {
		switch {
		case err == nil:
			wins++
		case !isAnomalyCode(err, "conflict"):
			t.Fatalf("concurrent writer error = %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent winners = %d; want 1", wins)
	}
	// History is append-only.
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_feature_set_events SET reason='x' WHERE tenant_id=$1`, tenant); err == nil {
		t.Fatal("feature set history was updated")
	}
}

// TestIntegrationFeatureSetMetadataMigrationRollback: 000047 down refuses
// while update events or authored version descriptions exist (it would drop
// them) and leaves every object in place; once an operator has removed the
// events it keeps the feature sets and versions and restores the 000039
// guard; up again backfills version 1's description from its set and re-arms
// the guard. Each test runs in its own disposable database.
func TestIntegrationFeatureSetMetadataMigrationRollback(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	v1, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Description: "first cut", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.UpdateFeatureSet(analyst(tenant), tenant, v1.FeatureSetID, UpdateFeatureSetCommand{ExpectedRevision: refOf(int64(1)), Name: refOf("card_payments")}); err != nil {
		t.Fatal(err)
	}
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "migrations", "metadata")
	apply := func(name string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		execOrFatal(t, env.pool, string(raw))
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := env.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refused := func(stage string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "000047_anomaly_feature_set_metadata.down.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.pool.Exec(context.Background(), string(raw)); err == nil || !strings.Contains(err.Error(), "cannot be rolled back") {
			t.Fatalf("000047 down with %s = %v", stage, err)
		}
		if n := count(`SELECT count(*)::int FROM information_schema.columns WHERE table_schema = 'core' AND
			((table_name = 'anomaly_feature_set_versions' AND column_name = 'description') OR (table_name = 'anomaly_feature_sets' AND column_name IN ('revision','updated_at','updated_by')))`); n != 4 {
			t.Fatalf("refused down removed columns: %d left", n)
		}
		if n := count(`SELECT count(*)::int FROM information_schema.tables WHERE table_schema = 'core' AND table_name = 'anomaly_feature_set_events'`); n != 1 {
			t.Fatal("refused down dropped the events table")
		}
	}
	refused("an update event")
	// The operator's explicit decision: purge the audit trail by hand.
	execOrFatal(t, env.pool, `ALTER TABLE core.anomaly_feature_set_events DISABLE TRIGGER guard_anomaly_feature_set_events;
		DELETE FROM core.anomaly_feature_set_events;
		ALTER TABLE core.anomaly_feature_set_events ENABLE TRIGGER guard_anomaly_feature_set_events`)
	apply("000047_anomaly_feature_set_metadata.down.sql")
	if n := count(`SELECT count(*)::int FROM information_schema.columns WHERE table_schema = 'core' AND
		((table_name = 'anomaly_feature_set_versions' AND column_name = 'description') OR (table_name = 'anomaly_feature_sets' AND column_name IN ('revision','updated_at','updated_by')))`); n != 0 {
		t.Fatalf("columns left after down: %d", n)
	}
	if n := count(`SELECT count(*)::int FROM information_schema.tables WHERE table_schema = 'core' AND table_name = 'anomaly_feature_set_events'`); n != 0 {
		t.Fatal("events table left after down")
	}
	if n := count(`SELECT count(*)::int FROM core.anomaly_feature_set_versions WHERE tenant_id = $1`, tenant); n != 1 {
		t.Fatalf("versions after down = %d", n)
	}
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_feature_set_versions SET content_hash = 'x' WHERE tenant_id = $1`, tenant); err == nil {
		t.Fatal("guard missing after down")
	}
	apply("000047_anomaly_feature_set_metadata.up.sql")
	v, err := env.svc.GetFeatureSetVersion(analyst(tenant), tenant, v1.ID)
	if err != nil || v.Description != "first cut" || v.FeatureSetName != "card_payments" {
		t.Fatalf("version after re-apply = %+v, %v", v, err)
	}
	set, err := env.svc.GetFeatureSet(analyst(tenant), tenant, v1.FeatureSetID)
	if err != nil || set.Revision != 1 || set.UpdatedAt != nil {
		t.Fatalf("set after re-apply = %+v, %v", set, err)
	}
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_feature_set_versions SET description = 'x' WHERE tenant_id = $1`, tenant); err == nil {
		t.Fatal("description is mutable after re-apply")
	}
	// An authored description (not version 1's copy of the set's) also
	// refuses the rollback.
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{
		Name: "card_payments", ObjectType: "transactions", Description: "second cut", Features: paymentsFeatures()[:2]}); err != nil {
		t.Fatal(err)
	}
	refused("an authored version description")
}
