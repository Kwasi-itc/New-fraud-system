package service

import (
	"context"
	"encoding/json"
	"errors"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/google/uuid"
	"sync"
	"testing"
	"time"
)

func TestManualReviewQueueAuthorityIdempotencyAndConcurrency(t *testing.T) {
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant := uuid.New()
	verifier, token := authtest.HumanIdentity(t, tenant, "adaptation:read", "adaptation:run")
	p, err := verifier.Verify(token)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Queue fixture',$2,'active',now(),now())`, tenant, "queue_"+uuid.NewString())
	exec(`INSERT INTO identity.users(id,display_name) VALUES($1,'Requester')`, p.Subject)
	exec(`INSERT INTO identity.memberships(tenant_id,user_id,roles) VALUES($1,$2,ARRAY['tenant_admin'])`, tenant, p.Subject)
	exec(`INSERT INTO identity.sessions(id,digest,tenant_id,user_id,expires_at,idle_until) VALUES($1,$2,$3,$4,now()+interval '1 hour',now()+interval '1 hour')`, p.SessionID, []byte(p.SessionID.String()), tenant, p.Subject)
	ctx = auth.WithPrincipal(ctx, p)
	service := AdaptationRunService{Tx: store.NewTransactionManager(db)}
	listener, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Release()
	if _, err = listener.Exec(ctx, `LISTEN adaptation_review_requests`); err != nil {
		t.Fatal(err)
	}
	// Opt-in: without a settings row no model work is queued.
	if _, err = service.Request(ctx, tenant.String(), uuid.NewString(), a.RunRequestCommand{}); adaptationErrorCode(err) != "model_calls_disabled" {
		t.Fatalf("request without opt-in: %v", err)
	}
	exec(`INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,updated_by) VALUES($1,true,'fixture')`, tenant)
	key := uuid.NewString()
	raw, err := service.Request(ctx, tenant.String(), key, a.RunRequestCommand{})
	if err != nil {
		t.Fatal(err)
	}
	wakeContext, cancel := context.WithTimeout(ctx, 2*time.Second)
	wake, err := listener.Conn().WaitForNotification(wakeContext)
	cancel()
	if err != nil || wake.Channel != "adaptation_review_requests" || wake.Payload != "" {
		t.Fatalf("committed queue wake-up: %v %v", wake, err)
	}
	var request struct {
		ID, Status  string
		RequestedBy string `json:"requested_by"`
	}
	if err = json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	if request.ID == "" || request.Status != "queued" || request.RequestedBy != p.Subject {
		t.Fatalf("bad request: %s", raw)
	}
	again, err := service.Request(ctx, tenant.String(), key, a.RunRequestCommand{})
	if err != nil {
		t.Fatal(err)
	}
	var repeated struct{ ID string }
	json.Unmarshal(again, &repeated)
	if repeated.ID != request.ID {
		t.Fatal("idempotent retry created another request")
	}
	if _, err = service.Request(ctx, uuid.NewString(), uuid.NewString(), a.RunRequestCommand{}); err == nil {
		t.Fatal("foreign tenant request accepted")
	}
	if _, err = service.Request(ctx, tenant.String(), "bad-key", a.RunRequestCommand{}); err == nil {
		t.Fatal("invalid key accepted")
	}
	exec(`UPDATE core.adaptation_run_requests SET status='failed',failure_code='fixture_cleanup',finished_at=now() WHERE tenant_id=$1 AND id=$2`, tenant, request.ID)
	// A terminal request must remain an idempotent replay, not queue another job.
	if _, err = service.Request(ctx, tenant.String(), key, a.RunRequestCommand{}); err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
	start := end.Add(-6 * time.Hour)
	selected := a.RunRequestCommand{WindowStart: &start, WindowEnd: &end}
	if _, err = service.Request(ctx, tenant.String(), key, selected); err == nil {
		t.Fatal("idempotency key accepted a different range")
	}
	rangeKey := uuid.NewString()
	ranged, err := service.Request(ctx, tenant.String(), rangeKey, selected)
	if err != nil {
		t.Fatal(err)
	}
	var saved a.RunRequestCommand
	if err = json.Unmarshal(ranged, &saved); err != nil || !selected.Equal(saved) {
		t.Fatalf("requested range not retained: %s %v", ranged, err)
	}
	if _, err = service.Request(ctx, tenant.String(), rangeKey, selected); err != nil {
		t.Fatal("ranged idempotent replay", err)
	}
	exec(`UPDATE core.adaptation_run_requests SET status='failed',failure_code='fixture_cleanup',finished_at=now() WHERE tenant_id=$1 AND status='queued'`, tenant)
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted, conflicts := 0, 0
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := service.Request(ctx, tenant.String(), uuid.NewString(), a.RunRequestCommand{})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				accepted++
			} else {
				var conflict *a.Error
				if errors.As(err, &conflict) && conflict.Code == "run_already_requested" {
					conflicts++
				} else {
					t.Errorf("unexpected queue failure: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if accepted != 1 || conflicts != 5 {
		t.Fatalf("queue race accepted=%d conflicts=%d", accepted, conflicts)
	}
	exec(`UPDATE identity.memberships SET active=false WHERE tenant_id=$1 AND user_id=$2`, tenant, p.Subject)
	if _, err = service.Request(ctx, tenant.String(), key, a.RunRequestCommand{}); err == nil {
		t.Fatal("revoked authority replay accepted")
	}
}
