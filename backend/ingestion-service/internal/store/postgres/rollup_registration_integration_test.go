package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/google/uuid"
)

func TestRollupRegistrationIsIdempotentAtCap(t *testing.T) {
	pool, cache, model := setupRollupIntegrationDB(t)
	r := NewRollupRepository(pool)
	ctx := context.Background()
	in := ingestion.RollupDefinition{TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions", GroupField: "merchant_id", TimeField: "created_at", ValueField: "object_id", ValueType: ingestion.RollupValueTypeLookupCount, ModelVersion: model.RevisionID}
	got, changed, err := r.RegisterAggregateDefinition(ctx, in, 1, false)
	if err != nil || !changed || got.Status != ingestion.RollupStatusCapturing {
		t.Fatalf("create: %+v %v %v", got, changed, err)
	}
	defs, err := r.ListDefinitionsNeedingBackfill(ctx)
	if err != nil {
		t.Fatal(err)
	}
	queued := false
	for _, d := range defs {
		queued = queued || d.ID == got.ID
	}
	if !queued {
		t.Fatal("new rollup was not eligible for periodic backfill")
	}
	if _, err := ContinueRollupBackfill(ctx, pool, cache, model, in.TenantID, got.ID, RollupBackfillOptions{CacheBarrierWait: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	ready, err := r.GetDefinition(ctx, in.TenantID, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ready.Status != ingestion.RollupStatusReady || ready.BackfillSnapshot == nil {
		t.Fatalf("backfill did not produce a ready definition: %+v", ready)
	}
	in.ID = uuid.NewString()
	// Idempotent reads must not wait behind a worker holding the definition row.
	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lockTx.Rollback(ctx) })
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM core_ingestion.rollup_definitions WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, in.TenantID, ready.ID); err != nil {
		t.Fatal(err)
	}
	retryCtx, cancel := context.WithTimeout(ctx, time.Second)
	again, changed, err := r.RegisterAggregateDefinition(retryCtx, in, 1, false)
	cancel()
	if unlockErr := lockTx.Rollback(ctx); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if err != nil || changed || again.ID != ready.ID || again.Status != ready.Status || !again.UpdatedAt.Equal(ready.UpdatedAt) || again.BackfillSnapshot == nil || *again.BackfillSnapshot != *ready.BackfillSnapshot {
		t.Fatalf("repeat at cap changed ready definition: %+v %v %v", again, changed, err)
	}
	lookup := in
	in.ValueField, in.ValueType = "amount", ingestion.RollupValueTypeInt
	if _, _, err := r.RegisterAggregateDefinition(ctx, in, 1, false); !errors.Is(err, ErrRollupTableCapExceeded) {
		t.Fatalf("new at cap: %v", err)
	}
	in.TenantID = uuid.NewString()
	if _, changed, err := r.RegisterAggregateDefinition(ctx, in, 1, false); err != nil || !changed {
		t.Fatalf("cap leaked across tenants: %v %v", changed, err)
	}
	if err := r.UpdateDefinitionStatus(ctx, lookup.TenantID, ready.ID, ingestion.RollupStatusDisabled, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.RegisterAggregateDefinition(ctx, lookup, 1, false); !errors.Is(err, ErrRollupDefinitionDisabled) {
		t.Fatalf("automatic registration re-enabled an operator-disabled definition: %v", err)
	}
	reactivated, changed, err := r.RegisterAggregateDefinition(ctx, lookup, 1, true)
	if err != nil || !changed || reactivated.ID != ready.ID || reactivated.Status != ingestion.RollupStatusCapturing {
		t.Fatalf("explicit operator reactivation: %+v, %v, %v", reactivated, changed, err)
	}
}

func TestConcurrentRollupRegistrationsShareTableCap(t *testing.T) {
	pool, _, model := setupRollupIntegrationDB(t)
	r := NewRollupRepository(pool)
	ctx := context.Background()
	out := make(chan error, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, v := range []string{"amount", "float_amount"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			in := ingestion.RollupDefinition{TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions", GroupField: "merchant_id", TimeField: "created_at", ValueField: v, ValueType: ingestion.RollupValueTypeInt, ModelVersion: model.RevisionID}
			_, _, err := r.RegisterAggregateDefinition(ctx, in, 1, false)
			out <- err
		}()
	}
	close(start)
	wg.Wait()
	close(out)
	var registered, capped int
	for err := range out {
		switch {
		case err == nil:
			registered++
		case errors.Is(err, ErrRollupTableCapExceeded):
			capped++
		default:
			t.Fatal(err)
		}
	}
	if registered != 1 || capped != 1 {
		t.Fatalf("registrations = %d, cap rejections = %d", registered, capped)
	}
}
