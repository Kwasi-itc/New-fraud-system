package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/worker"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// trainingReceiver is a decision-engine stand-in that authenticates requests
// with the real platform-auth route policy the receiver must register:
// service principal, training-exclusions:case-events, body tenant binding.
type trainingReceiver struct {
	t        *testing.T
	server   *httptest.Server
	signer   *auth.Signer
	mu       sync.Mutex
	received []worker.TrainingStatePayload
	rejected int // requests refused by authentication/authorization middleware
	respond  func(worker.TrainingStatePayload) int
	block    chan struct{}
}

func newTrainingReceiver(t *testing.T) *trainingReceiver {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := &trainingReceiver{t: t, signer: authtest.ServiceSigner(t, "case-manager-worker"), respond: func(worker.TrainingStatePayload) int { return http.StatusNoContent }}
	verifier := authtest.ServiceVerifier(t, r.signer, worker.TrainingStateAudience)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Next()
		if s := c.Writer.Status(); s == http.StatusUnauthorized || s == http.StatusForbidden || s == http.StatusBadRequest {
			r.mu.Lock()
			r.rejected++
			r.mu.Unlock()
		}
	})
	router := auth.NewRouter(engine, verifier)
	router.POST(worker.TrainingStatePath, auth.Policy{Capability: worker.TrainingStateCapability, PrincipalType: auth.PrincipalService, BodyTenant: true}, func(c *gin.Context) {
		p := auth.PrincipalFromContext(c)
		var body worker.TrainingStatePayload
		if err := c.ShouldBindJSON(&body); err != nil {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		if p.Subject != "case-manager-worker" || p.TenantID != body.TenantID || c.GetHeader("Idempotency-Key") != body.EventID.String() {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		r.mu.Lock()
		block := r.block
		r.mu.Unlock()
		if block != nil {
			select {
			case <-block:
			case <-c.Request.Context().Done():
				return
			}
		}
		r.mu.Lock()
		r.received = append(r.received, body)
		respond := r.respond
		r.mu.Unlock()
		c.Status(respond(body))
	})
	if err := router.ValidateCoverage(); err != nil {
		t.Fatal(err)
	}
	r.server = httptest.NewServer(engine)
	t.Cleanup(r.server.Close)
	return r
}

func (r *trainingReceiver) set(f func(worker.TrainingStatePayload) int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.respond = f
}

func (r *trainingReceiver) take() []worker.TrainingStatePayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.received
	r.received = nil
	return out
}

func (r *trainingReceiver) deliverer(db *pgxpool.Pool, logger *slog.Logger) *worker.TrainingStateDeliverer {
	return &worker.TrainingStateDeliverer{Store: store.TrainingStateStore{DB: db}, BaseURL: r.server.URL, Signer: r.signer, Timeout: 5 * time.Second, Batch: 10, Limit: 100, Logger: logger}
}

func deliverNow(t *testing.T, d *worker.TrainingStateDeliverer) {
	t.Helper()
	if err := d.Deliver(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func describe(p []worker.TrainingStatePayload, decisions map[uuid.UUID]string) []string {
	out := make([]string, 0, len(p))
	for _, e := range p {
		out = append(out, decisions[e.DecisionID]+":"+e.Event)
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestTrainingStateDeliveryRetryTerminalFailureAndReplay(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, inbox, _ := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)
	d1, d2 := seedDecision(t, db, tenant), seedDecision(t, db, tenant)
	names := map[uuid.UUID]string{d1: "d1", d2: "d2"}
	item, err := s.CreateCase(ctx, service.CreateCaseInput{TenantID: tenant, InboxID: inbox.ID, Name: "Delivery", DecisionIDs: []uuid.UUID{d1, d2}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseCase(ctx, tenant, item.ID, casepkg.OutcomeFalsePositive, "Legitimate"); err != nil {
		t.Fatal(err)
	}
	receiver := newTrainingReceiver(t)
	d := receiver.deliverer(db, nil)
	d1Linked := decisionRows(t, db, d1)[0]

	// Retry: d1's first event fails once. d2 proceeds; d1's later close event
	// must wait for its predecessor (per-decision ordering under retries).
	receiver.set(func(p worker.TrainingStatePayload) int {
		if p.EventID == d1Linked.ID {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	deliverNow(t, d)
	got := describe(receiver.take(), names)
	if !sameStrings(got, []string{"d1:linked", "d2:linked", "d2:closed"}) && !sameStrings(got, []string{"d2:linked", "d1:linked", "d2:closed"}) {
		t.Fatalf("first run order: %v", got)
	}
	var attempts, lastStatus int
	var status string
	var future bool
	if err := db.QueryRow(context.Background(), `SELECT status,attempts,last_http_status,next_attempt_at>now() FROM case_manager.training_state_events WHERE id=$1`, d1Linked.ID).Scan(&status, &attempts, &lastStatus, &future); err != nil || status != "pending" || attempts != 1 || lastStatus != 500 || !future {
		t.Fatalf("retry state: %s %d %d %v %v", status, attempts, lastStatus, future, err)
	}
	deliverNow(t, d) // backoff not elapsed: nothing is sent
	if got := receiver.take(); len(got) != 0 {
		t.Fatalf("delivered during backoff: %v", describe(got, names))
	}
	if _, err := db.Exec(context.Background(), `UPDATE case_manager.training_state_events SET next_attempt_at=now() WHERE id=$1`, d1Linked.ID); err != nil {
		t.Fatal(err)
	}
	receiver.set(func(worker.TrainingStatePayload) int { return http.StatusOK })
	deliverNow(t, d)
	if got := describe(receiver.take(), names); !sameStrings(got, []string{"d1:linked", "d1:closed"}) {
		t.Fatalf("retried order: %v", got)
	}

	// Terminal failure: d1's reopen event is rejected until its attempts are
	// exhausted; it becomes failed and blocks d1's next event until replayed.
	status2 := casepkg.StatusInvestigating
	if _, err := s.UpdateCase(ctx, service.UpdateCaseInput{TenantID: tenant, CaseID: item.ID, Status: &status2}, nil); err != nil {
		t.Fatal(err)
	}
	d1Reopened := decisionRows(t, db, d1)[2]
	if _, err := db.Exec(context.Background(), `UPDATE case_manager.training_state_events SET attempts=$2 WHERE id=$1`, d1Reopened.ID, store.TrainingStateMaxAttempts-1); err != nil {
		t.Fatal(err)
	}
	receiver.set(func(p worker.TrainingStatePayload) int {
		if p.EventID == d1Reopened.ID {
			return http.StatusUnprocessableEntity
		}
		return http.StatusAccepted
	})
	var logs bytes.Buffer
	d.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	deliverNow(t, d)
	receiver.take()
	if _, err := s.CloseCase(ctx, tenant, item.ID, casepkg.OutcomeConfirmedRisk, "Fraud after all"); err != nil {
		t.Fatal(err)
	}
	deliverNow(t, d)
	if got := describe(receiver.take(), names); !sameStrings(got, []string{"d2:closed"}) {
		t.Fatalf("failed head did not block d1: %v", got)
	}
	ts := store.TrainingStateStore{DB: db}
	failed, err := ts.List(context.Background(), tenant, "failed")
	if err != nil || len(failed) != 1 || !strings.Contains(string(failed[0]), d1Reopened.ID.String()) || !strings.Contains(string(failed[0]), `"last_http_status": 422`) {
		t.Fatalf("failed listing: %s %v", failed, err)
	}
	if !strings.Contains(logs.String(), `"delivery_state":"failed"`) || strings.Contains(logs.String(), "Fraud after all") {
		t.Fatalf("terminal failure log missing or leaked findings: %s", logs.String())
	}
	if err := ts.Replay(context.Background(), uuid.New(), d1Reopened.ID); !errors.Is(err, casepkg.ErrConflict) {
		t.Fatal("replay accepted for wrong tenant", err)
	}
	if err := ts.Replay(context.Background(), tenant, d1Reopened.ID); err != nil {
		t.Fatal(err)
	}
	receiver.set(func(worker.TrainingStatePayload) int { return http.StatusOK })
	deliverNow(t, d)
	delivered := receiver.take()
	if got := describe(delivered, names); !sameStrings(got, []string{"d1:reopened", "d1:closed"}) {
		t.Fatalf("replayed order: %v", got)
	}
	if delivered[0].EventID != d1Reopened.ID || delivered[1].Outcome == nil || *delivered[1].Outcome != "confirmed_risk" || delivered[0].Sequence >= delivered[1].Sequence {
		t.Fatalf("replay identity/ordering: %+v", delivered)
	}
	// Replaying a delivered event resends the same identity (receiver dedupes).
	if err := ts.Replay(context.Background(), tenant, d1Reopened.ID); err != nil {
		t.Fatal(err)
	}
	deliverNow(t, d)
	if again := receiver.take(); len(again) != 1 || again[0].EventID != d1Reopened.ID || again[0].Sequence != delivered[0].Sequence {
		t.Fatalf("delivered replay: %+v", again)
	}
	if n := len(trainingRows(t, db, "status<>'delivered'")); n != 0 {
		t.Fatalf("%d events undelivered", n)
	}
	if receiver.rejected != 0 {
		t.Fatalf("receiver rejected %d signed requests", receiver.rejected)
	}
}

func TestTrainingStateDeliverySignedBodyTenantAndUnavailableReceiver(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, inbox, _ := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)
	decisions := []uuid.UUID{seedDecision(t, db, tenant), seedDecision(t, db, tenant), seedDecision(t, db, tenant)}
	if _, err := s.CreateCase(ctx, service.CreateCaseInput{TenantID: tenant, InboxID: inbox.ID, Name: "Unavailable", DecisionIDs: decisions}, nil); err != nil {
		t.Fatal(err)
	}
	receiver := newTrainingReceiver(t)
	receiver.set(func(worker.TrainingStatePayload) int { return http.StatusServiceUnavailable })
	deliverNow(t, receiver.deliverer(db, nil))
	if got := receiver.take(); len(got) != 1 {
		t.Fatalf("unavailable receiver should stop the run after one attempt, got %d", len(got))
	}
	rows := trainingRows(t, db, "tenant_id=$1", tenant)
	used := 0
	for _, r := range rows {
		if r.Status != "pending" {
			t.Fatalf("event not pending: %+v", r)
		}
		used += r.Attempts
	}
	if used != 1 {
		t.Fatalf("released events consumed attempts: %+v", rows)
	}
	// The real platform-auth policy rejects a token whose tenant differs from
	// the body tenant, and a token without the capability.
	body, _ := json.Marshal(worker.NewTrainingStatePayload(store.TrainingStateEvent{ID: rows[0].ID, TenantID: tenant, CaseID: rows[0].Case, DecisionID: rows[0].Decision, Sequence: rows[0].Seq, Event: "linked"}))
	for _, tc := range []struct {
		tenant uuid.UUID
		caps   []string
	}{{uuid.New(), []string{worker.TrainingStateCapability}}, {tenant, []string{"records:read"}}} {
		req, _ := http.NewRequest(http.MethodPost, receiver.server.URL+worker.TrainingStatePath, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if err := auth.AuthorizeServiceRequest(req, tc.tenant, worker.TrainingStateAudience, tc.caps, receiver.signer); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("mismatched token accepted: %d", resp.StatusCode)
		}
	}
	if receiver.take() != nil {
		t.Fatal("rejected requests reached the handler")
	}
}

func TestTrainingStateNoLossWhenWorkerStopsMidClaim(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, inbox, _ := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)
	var decisions []uuid.UUID
	for i := 0; i < 5; i++ {
		decisions = append(decisions, seedDecision(t, db, tenant))
	}
	item, err := s.CreateCase(ctx, service.CreateCaseInput{TenantID: tenant, InboxID: inbox.ID, Name: "Restart", DecisionIDs: decisions}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseCase(ctx, tenant, item.ID, casepkg.OutcomeFalsePositive, "Restart findings"); err != nil {
		t.Fatal(err)
	}
	receiver := newTrainingReceiver(t)
	ts := store.TrainingStateStore{DB: db}

	// Worker A claims and dies before sending anything.
	crashed, err := ts.Claim(context.Background(), 10, time.Minute)
	if err != nil || len(crashed) != 5 {
		t.Fatalf("claim: %d %v", len(crashed), err)
	}
	b := receiver.deliverer(db, nil)
	deliverNow(t, b)
	if got := receiver.take(); len(got) != 0 {
		t.Fatal("active lease was stolen")
	}
	if _, err := db.Exec(context.Background(), `UPDATE case_manager.training_state_events SET lease_until=now()-interval '1 second' WHERE status='delivering'`); err != nil {
		t.Fatal(err)
	}

	// Worker B is stopped while its first request is in flight.
	block := make(chan struct{})
	receiver.mu.Lock()
	receiver.block = block
	receiver.mu.Unlock()
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Deliver(runCtx) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled run reported success")
	}
	receiver.mu.Lock()
	receiver.block = nil
	receiver.mu.Unlock()
	close(block)
	// Cancellation released every claimed event, including the in-flight one,
	// returning B's attempts (only A's crashed claim attempt remains counted).
	for _, r := range trainingRows(t, db, "tenant_id=$1", tenant) {
		if r.Status != "pending" || r.Attempts > 1 {
			t.Fatalf("unexpected state after cancellation: %+v", r)
		}
	}
	// A's late acknowledgement is fenced by its stale lease token.
	if err := ts.Delivered(context.Background(), crashed[0], 200); !errors.Is(err, store.ErrTrainingStateLeaseLost) {
		t.Fatal("stale acknowledgement accepted", err)
	}
	if _, err := db.Exec(context.Background(), `UPDATE case_manager.training_state_events SET lease_until=now()-interval '1 second',next_attempt_at=now() WHERE status<>'delivered'`); err != nil {
		t.Fatal(err)
	}
	deliverNow(t, b)
	seen := map[uuid.UUID]bool{}
	for _, p := range receiver.take() {
		seen[p.EventID] = true
	}
	for _, r := range trainingRows(t, db, "tenant_id=$1", tenant) {
		if r.Status != "delivered" {
			t.Fatalf("event lost after restart: %+v", r)
		}
		if !seen[r.ID] {
			t.Fatalf("event marked delivered without reaching the receiver after restart: %+v", r)
		}
	}
}

func TestTrainingStateDisabledLaneKeepsEventsPending(t *testing.T) {
	db := testDatabase(t, true)
	applyMigration(t, db, "000008_evidence_uploads.up.sql")
	applyMigration(t, db, "000006_worker_delivery.up.sql")
	s, tenant, _, item := fixture(t, db)
	if _, err := s.AddDecision(userContext(t, db, tenant, trainingInvestigator), service.AddDecisionInput{TenantID: tenant, CaseID: item.ID, DecisionID: seedDecision(t, db, tenant)}, nil); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	d := &worker.TrainingStateDeliverer{Store: store.TrainingStateStore{DB: db}, Timeout: time.Second, Batch: 10, Limit: 10,
		Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	w := &worker.Worker{Store: store.Maintenance{DB: db}, Limit: 10, Logger: d.Logger, TrainingState: d}
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := d.Deliver(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, r := range trainingRows(t, db, "") {
		if r.Status != "pending" || r.Attempts != 0 {
			t.Fatalf("disabled lane touched event: %+v", r)
		}
	}
	if !strings.Contains(logs.String(), "training_state.disabled") {
		t.Fatalf("missing disabled log line: %s", logs.String())
	}
	// River registers no training-state job when disabled, and starts cleanly.
	if _, err := worker.NewClient(db, w, time.Second); err != nil {
		t.Fatal(err)
	}
	w.TrainingState = &worker.TrainingStateDeliverer{BaseURL: "http://decision-engine:8082", Timeout: time.Second, Batch: 10, Limit: 10}
	if _, err := worker.NewClient(db, w, time.Second); err == nil {
		t.Fatal("enabled lane without a signer accepted")
	}
}
