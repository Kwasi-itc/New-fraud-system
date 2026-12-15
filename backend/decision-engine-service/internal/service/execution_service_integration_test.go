package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratepostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/lib/pq"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/execution"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

func TestIntegrationConcurrentExecutionCreatesReturnCommittedWinner(t *testing.T) {
	databaseURL := executionIntegrationDatabaseURL(t)
	pool := executionIntegrationPool(t, context.Background(), databaseURL)
	resetExecutionIntegrationDatabase(t, context.Background(), pool, databaseURL)
	pool.Close()
	pool = executionIntegrationPool(t, context.Background(), databaseURL)
	defer pool.Close()
	tenantID := uuid.NewString()
	t.Run("async idempotency key", func(t *testing.T) {
		assertConcurrentExecutionCreate(t, pool, func(ctx context.Context, tx pgx.Tx, id string) (string, error) {
			item, err := storepostgres.NewAsyncDecisionExecutionRepository(tx).Create(ctx, execution.AsyncDecisionExecution{
				ID: id, TenantID: tenantID, ObjectType: "transactions", Status: execution.StatusQueued,
				IdempotencyKey: "shared-async-request", MaxAttempts: 3, RequestBody: []byte(`{}`), CreatedAt: time.Now().UTC(),
			})
			return item.ID, err
		})
	})

	scenarioID, iterationID := uuid.NewString(), uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.scenarios (id, tenant_id, name, trigger_object_type, created_at, updated_at)
		VALUES ($1, $2, 'Execution fixture', 'transactions', now(), now())`, scenarioID, tenantID)
	execOrFatal(t, pool, `INSERT INTO core.scenario_iterations (id, scenario_id, tenant_id, version, status, created_at)
		VALUES ($1, $2, $3, 1, 'committed', now())`, iterationID, scenarioID, tenantID)
	for _, tc := range []struct {
		name   string
		key    string
		source execution.Source
	}{
		{name: "scheduled idempotency key", key: "shared-scheduled-request", source: execution.SourceManual},
		{name: "recurring schedule slot", source: execution.SourceRecurring},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheduledFor := time.Now().UTC().Truncate(time.Second)
			assertConcurrentExecutionCreate(t, pool, func(ctx context.Context, tx pgx.Tx, id string) (string, error) {
				item, err := storepostgres.NewScheduledExecutionRepository(tx).Create(ctx, execution.ScheduledExecution{
					ID: id, TenantID: tenantID, ScenarioID: scenarioID, ScenarioIterationID: iterationID,
					Source: tc.source, Status: execution.StatusPending, IdempotencyKey: tc.key, MaxAttempts: 3,
					ScheduledFor: scheduledFor, RequestBody: []byte(`{}`), CreatedAt: time.Now().UTC(),
				})
				return item.ID, err
			})
		})
	}
}

func assertConcurrentExecutionCreate(t *testing.T, pool *pgxpool.Pool, create func(context.Context, pgx.Tx, string) (string, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	winner, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer winner.Rollback(context.Background())
	winnerID := uuid.NewString()
	if id, err := create(ctx, winner, winnerID); err != nil || id != winnerID {
		t.Fatalf("initial execution = %s, %v; want %s", id, err, winnerID)
	}

	type result struct {
		id  string
		err error
	}
	replayed := make(chan result, 1)
	go func() {
		competitor, err := pool.Begin(ctx)
		if err != nil {
			replayed <- result{err: err}
			return
		}
		defer competitor.Rollback(context.Background())
		id, err := create(ctx, competitor, uuid.NewString())
		if err == nil {
			err = competitor.Commit(ctx)
		}
		replayed <- result{id: id, err: err}
	}()

	// Commit only once the other INSERT is already waiting on this transaction.
	winnerPID := int32(winner.Conn().PgConn().PID())
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, winnerPID).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case early := <-replayed:
			t.Fatalf("competing insert returned before the winner committed: %+v", early)
		case <-ctx.Done():
			t.Fatal("competing insert did not wait on the idempotency conflict")
		case <-ticker.C:
		}
	}
	if err := winner.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-replayed:
		if got.err != nil || got.id != winnerID {
			t.Fatalf("replayed execution = %s, %v; want %s", got.id, got.err, winnerID)
		}
	case <-ctx.Done():
		t.Fatal("competing insert did not return after the winner committed")
	}
}

func TestIntegrationClientAsyncExecutionOwnership(t *testing.T) {
	databaseURL := executionIntegrationDatabaseURL(t)
	ctx := context.Background()
	pool := executionIntegrationPool(t, ctx, databaseURL)
	resetExecutionIntegrationDatabase(t, ctx, pool, databaseURL)
	pool.Close()
	pool = executionIntegrationPool(t, ctx, databaseURL)
	defer pool.Close()

	repo := storepostgres.NewAsyncDecisionExecutionRepository(pool)
	svc := NewExecutionService(
		storepostgres.NewTransactionManager(pool), &executionSequenceIDGenerator{next: executionIntegrationUUIDSequence(20)},
		realClock{}, nil, nil, nil, nil, repo, nil, DecisionService{},
		ExecutionRetryPolicy{AsyncMaxAttempts: 3}, AsyncExecutionBehavior{}, nil, nil, nil, nil,
	)
	tenant := uuid.New()
	client := uuid.New()
	clientCtx := platformauth.WithPrincipal(ctx, platformauth.Principal{Type: platformauth.PrincipalClient, Subject: client.String(), TenantID: tenant})
	otherCtx := platformauth.WithPrincipal(ctx, platformauth.Principal{Type: platformauth.PrincipalClient, Subject: uuid.NewString(), TenantID: tenant})
	wrongTenantCtx := platformauth.WithPrincipal(ctx, platformauth.Principal{Type: platformauth.PrincipalClient, Subject: client.String(), TenantID: uuid.New()})
	req := AsyncDecisionExecutionRequest{ObjectType: "transactions", IdempotencyKey: "client-key"}
	created, err := svc.CreateAsyncDecisionExecution(clientCtx, tenant.String(), req)
	if err != nil {
		t.Fatal(err)
	}
	if created.Execution.ClientOwnerID != client.String() {
		t.Fatalf("owner = %q, want %s", created.Execution.ClientOwnerID, client)
	}
	if _, err := svc.CreateAsyncDecisionExecution(otherCtx, tenant.String(), req); err == nil {
		t.Fatal("another client reused an owned idempotency key")
	}
	reused, err := svc.CreateAsyncDecisionExecution(clientCtx, tenant.String(), req)
	if err != nil || reused.Execution.ID != created.Execution.ID {
		t.Fatalf("same client idempotent reuse: %+v, %v", reused, err)
	}
	human, err := svc.CreateAsyncDecisionExecution(ctx, tenant.String(), AsyncDecisionExecutionRequest{ObjectType: "transactions"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkCompleted(ctx, created.Execution.ID, []byte(`{"triggered":true}`), time.Now().UTC(), ""); err != nil {
		t.Fatal(err)
	}
	result, err := svc.GetClientAsyncDecisionExecution(clientCtx, tenant.String(), created.Execution.ID)
	if err != nil || result.Status != execution.StatusCompleted || string(result.ResultBody) != `{"triggered": true}` {
		t.Fatalf("owner result: %+v, %v", result, err)
	}
	for name, tc := range map[string]struct {
		ctx context.Context
		id  string
	}{
		"other client":          {otherCtx, created.Execution.ID},
		"other tenant":          {wrongTenantCtx, created.Execution.ID},
		"human-owned execution": {clientCtx, human.Execution.ID},
		"human principal":       {ctx, created.Execution.ID},
		"invalid id":            {clientCtx, "invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.GetClientAsyncDecisionExecution(tc.ctx, tenant.String(), tc.id)
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("error = %v, want not found", err)
			}
		})
	}
}

func TestIntegrationAsyncExecutionCreateReturnsCompletedInlineWhenRowCompletesWithinWaitWindow(t *testing.T) {
	databaseURL := executionIntegrationDatabaseURL(t)
	ctx := context.Background()
	pool := executionIntegrationPool(t, ctx, databaseURL)
	resetExecutionIntegrationDatabase(t, ctx, pool, databaseURL)
	pool.Close()
	pool = executionIntegrationPool(t, ctx, databaseURL)
	defer pool.Close()

	repo := storepostgres.NewAsyncDecisionExecutionRepository(pool)
	svc := NewExecutionService(
		storepostgres.NewTransactionManager(pool),
		&executionSequenceIDGenerator{next: executionIntegrationUUIDSequence(20)},
		realClock{},
		nil,
		nil,
		nil,
		nil,
		repo,
		nil,
		DecisionService{},
		ExecutionRetryPolicy{AsyncMaxAttempts: 3, AsyncBaseBackoff: 30 * time.Second},
		AsyncExecutionBehavior{
			DefaultWaitWindow: 200 * time.Millisecond,
			MaxWaitWindow:     200 * time.Millisecond,
			WaitPollInterval:  5 * time.Millisecond,
		},
		nil,
		nil,
		nil,
		nil,
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			items, err := repo.ListByTenant(ctx, "11111111-1111-1111-1111-111111111111")
			if err == nil && len(items) > 0 {
				_ = repo.MarkCompleted(ctx, items[0].ID, []byte(`{"triggered":true}`), time.Now().UTC(), "")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	out, err := svc.CreateAsyncDecisionExecution(ctx, "11111111-1111-1111-1111-111111111111", AsyncDecisionExecutionRequest{
		ObjectType:    "transactions",
		WaitTimeoutMS: 200,
		Items: []DecisionEvaluationRequest{{
			ObjectID:   "txn-1",
			ObjectType: "transactions",
			Fields:     map[string]any{"amount": 1250},
		}},
	})
	if err != nil {
		t.Fatalf("CreateAsyncDecisionExecution() error = %v", err)
	}
	<-done

	if !out.CompletedInline {
		t.Fatalf("CompletedInline = false, want true")
	}
	if out.Execution.Status != execution.StatusCompleted {
		t.Fatalf("status = %s, want %s", out.Execution.Status, execution.StatusCompleted)
	}
	var inlineResult map[string]any
	if err := json.Unmarshal(out.Execution.ResultBody, &inlineResult); err != nil {
		t.Fatalf("unmarshal inline result body: %v", err)
	}
	if inlineResult["triggered"] != true {
		t.Fatalf("result body = %s, want triggered=true", string(out.Execution.ResultBody))
	}
}

func TestIntegrationAsyncExecutionCreateTimesOutThenCompletesLater(t *testing.T) {
	databaseURL := executionIntegrationDatabaseURL(t)
	ctx := context.Background()
	pool := executionIntegrationPool(t, ctx, databaseURL)
	resetExecutionIntegrationDatabase(t, ctx, pool, databaseURL)
	pool.Close()
	pool = executionIntegrationPool(t, ctx, databaseURL)
	defer pool.Close()

	repo := storepostgres.NewAsyncDecisionExecutionRepository(pool)
	svc := NewExecutionService(
		storepostgres.NewTransactionManager(pool),
		&executionSequenceIDGenerator{next: executionIntegrationUUIDSequence(20)},
		realClock{},
		nil,
		nil,
		nil,
		nil,
		repo,
		nil,
		DecisionService{},
		ExecutionRetryPolicy{AsyncMaxAttempts: 3, AsyncBaseBackoff: 30 * time.Second},
		AsyncExecutionBehavior{
			DefaultWaitWindow: 10 * time.Millisecond,
			MaxWaitWindow:     10 * time.Millisecond,
			WaitPollInterval:  time.Millisecond,
		},
		nil,
		nil,
		nil,
		nil,
	)

	completeDone := make(chan struct{})
	go func() {
		defer close(completeDone)
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			items, err := repo.ListByTenant(ctx, "22222222-2222-2222-2222-222222222222")
			if err == nil && len(items) > 0 {
				time.Sleep(40 * time.Millisecond)
				_ = repo.MarkCompleted(ctx, items[0].ID, []byte(`{"triggered":false}`), time.Now().UTC(), "")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	out, err := svc.CreateAsyncDecisionExecution(ctx, "22222222-2222-2222-2222-222222222222", AsyncDecisionExecutionRequest{
		ObjectType:    "transactions",
		WaitTimeoutMS: 10,
		Items: []DecisionEvaluationRequest{{
			ObjectID:   "txn-2",
			ObjectType: "transactions",
			Fields:     map[string]any{"amount": 50},
		}},
	})
	if err != nil {
		t.Fatalf("CreateAsyncDecisionExecution() error = %v", err)
	}
	if out.CompletedInline {
		t.Fatalf("CompletedInline = true, want false")
	}
	if out.Execution.Status != execution.StatusQueued {
		t.Fatalf("status = %s, want %s before later completion", out.Execution.Status, execution.StatusQueued)
	}

	<-completeDone

	var refreshed execution.AsyncDecisionExecution
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		refreshed, err = repo.GetByID(ctx, "22222222-2222-2222-2222-222222222222", out.Execution.ID)
		if err != nil {
			t.Fatalf("GetByID() error = %v", err)
		}
		if refreshed.Status == execution.StatusCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if refreshed.Status != execution.StatusCompleted {
		t.Fatalf("refreshed status = %s, want %s", refreshed.Status, execution.StatusCompleted)
	}
	var laterResult map[string]any
	if err := json.Unmarshal(refreshed.ResultBody, &laterResult); err != nil {
		t.Fatalf("unmarshal later result body: %v", err)
	}
	if laterResult["triggered"] != false {
		t.Fatalf("result body = %s, want triggered=false", string(refreshed.ResultBody))
	}
}

func TestIntegrationAsyncExecutionCallbackFailureThenSuccessUpdatesDeliveryState(t *testing.T) {
	databaseURL := executionIntegrationDatabaseURL(t)
	ctx := context.Background()
	pool := executionIntegrationPool(t, ctx, databaseURL)
	resetExecutionIntegrationDatabase(t, ctx, pool, databaseURL)
	pool.Close()
	pool = executionIntegrationPool(t, ctx, databaseURL)
	defer pool.Close()

	repo := storepostgres.NewAsyncDecisionExecutionRepository(pool)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	now := time.Date(2026, 7, 17, 10, 30, 0, 0, time.UTC)
	record, err := repo.Create(ctx, execution.AsyncDecisionExecution{
		ID:             "33333333-3333-3333-3333-333333333333",
		TenantID:       "44444444-4444-4444-4444-444444444444",
		ObjectType:     "transactions",
		Status:         execution.StatusCompleted,
		MaxAttempts:    3,
		RequestBody:    []byte(`{"items":[]}`),
		ResultBody:     []byte(`{"triggered":true}`),
		CallbackURL:    server.URL,
		CallbackStatus: "pending",
		CreatedAt:      now,
		CompletedAt:    &now,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	svc := NewExecutionService(
		storepostgres.NewTransactionManager(pool),
		&executionSequenceIDGenerator{next: executionIntegrationUUIDSequence(10)},
		fixedClock{now: now},
		nil,
		nil,
		nil,
		nil,
		repo,
		nil,
		DecisionService{},
		ExecutionRetryPolicy{AsyncMaxAttempts: 3, AsyncBaseBackoff: 30 * time.Second},
		AsyncExecutionBehavior{
			CallbackTimeout:       time.Second,
			CallbackHTTPClient:    server.Client(),
			CallbackSigningSecret: "test-secret",
		},
		nil,
		nil,
		nil,
		nil,
	)

	if err := svc.DeliverAsyncExecutionCallback(ctx, record.TenantID, record.ID); err != nil {
		t.Fatalf("first DeliverAsyncExecutionCallback() error = %v", err)
	}
	failedState, err := repo.GetByID(ctx, record.TenantID, record.ID)
	if err != nil {
		t.Fatalf("GetByID() after failed callback error = %v", err)
	}
	if failedState.CallbackStatus != "failed" {
		t.Fatalf("callback status after first attempt = %q, want failed", failedState.CallbackStatus)
	}
	if failedState.CallbackAttemptCount != 1 {
		t.Fatalf("callback attempt count after first attempt = %d, want 1", failedState.CallbackAttemptCount)
	}
	if failedState.CallbackSentAt != nil {
		t.Fatalf("callback sent at after failed attempt = %v, want nil", failedState.CallbackSentAt)
	}

	if err := svc.DeliverAsyncExecutionCallback(ctx, record.TenantID, record.ID); err != nil {
		t.Fatalf("second DeliverAsyncExecutionCallback() error = %v", err)
	}
	sentState, err := repo.GetByID(ctx, record.TenantID, record.ID)
	if err != nil {
		t.Fatalf("GetByID() after successful callback error = %v", err)
	}
	if sentState.CallbackStatus != "sent" {
		t.Fatalf("callback status after second attempt = %q, want sent", sentState.CallbackStatus)
	}
	if sentState.CallbackAttemptCount != 2 {
		t.Fatalf("callback attempt count after second attempt = %d, want 2", sentState.CallbackAttemptCount)
	}
	if sentState.CallbackSentAt == nil {
		t.Fatal("callback sent at after successful attempt = nil, want timestamp")
	}
}

type executionSequenceIDGenerator struct {
	next []uuid.UUID
}

func (g *executionSequenceIDGenerator) New() uuid.UUID {
	if len(g.next) == 0 {
		panic("executionSequenceIDGenerator exhausted")
	}
	value := g.next[0]
	g.next = g.next[1:]
	return value
}

func executionIntegrationUUIDSequence(count int) []uuid.UUID {
	values := make([]uuid.UUID, count)
	for i := 0; i < count; i++ {
		values[i] = uuid.MustParse(fmt.Sprintf("88000000-0000-0000-0000-%012d", i+1))
	}
	return values
}

func executionIntegrationDatabaseURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("DECISION_ENGINE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set DECISION_ENGINE_TEST_DATABASE_URL with CREATE DATABASE permission; each test uses a disposable database")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	name := "decision_test_" + uuid.New().String()
	// Generated identifiers are quoted; only this freshly created database is dropped.
	if _, err := admin.Exec(context.Background(), `CREATE DATABASE "`+name+`"`); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		if _, err := admin.Exec(context.Background(), `DROP DATABASE "`+name+`" WITH (FORCE)`); err != nil {
			t.Errorf("drop disposable test database: %v", err)
		}
	})
	// ConnString returns the original input, even after ConnConfig.Database changes.
	// Rewrite the actual DSN so destructive setup only reaches the new database.
	parsedURL, err := neturl.Parse(url)
	if err == nil && (parsedURL.Scheme == "postgres" || parsedURL.Scheme == "postgresql") {
		parsedURL.Path = "/" + name
		parsedURL.RawPath = ""
		query := parsedURL.Query()
		query.Del("dbname")
		parsedURL.RawQuery = query.Encode()
		return parsedURL.String()
	}
	return url + " dbname='" + name + "'"
}

func executionIntegrationPool(t *testing.T, ctx context.Context, databaseURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := storepostgres.NewPool(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect integration pool: %v", err)
	}
	return pool
}

func resetExecutionIntegrationDatabase(t *testing.T, ctx context.Context, pool *pgxpool.Pool, databaseURL string) {
	t.Helper()
	var name string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil || len(name) < len("decision_test_") || name[:len("decision_test_")] != "decision_test_" {
		t.Fatal("reset requires a freshly created disposable decision database")
	}
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS core CASCADE`); err != nil {
		t.Fatalf("drop core schema: %v", err)
	}
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS public.schema_migrations_decision_engine`); err != nil {
		t.Fatalf("drop schema_migrations_decision_engine: %v", err)
	}
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS core_ingestion CASCADE; DROP TABLE IF EXISTS public.schema_migrations_execution_data_model; DROP TABLE IF EXISTS public.schema_migrations_execution_ingestion`); err != nil {
		t.Fatal(err)
	}
	runExecutionMetadataMigrations(t, databaseURL)
}

func runExecutionMetadataMigrations(t *testing.T, databaseURL string) {
	t.Helper()

	_, fileName, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current file path")
	}
	rootDir := filepath.Clean(filepath.Join(filepath.Dir(fileName), "..", ".."))
	// Decision migrations reference data-model and ingestion-owned objects in the
	// same database. Apply their real owner prerequisites in order, with separate
	// migration trackers, before exercising the decision owner migration runner.
	for _, owner := range []struct{ name, table string }{
		{"data-model-service", "schema_migrations_execution_data_model"},
		{"ingestion-service", "schema_migrations_execution_ingestion"},
		{"decision-engine-service", "schema_migrations_decision_engine"},
	} {
		func() {
			migrationsPath := "file://" + filepath.ToSlash(filepath.Join(filepath.Dir(rootDir), owner.name, "internal", "migrations", "metadata"))

			db, err := sql.Open("postgres", databaseURL)
			if err != nil {
				t.Fatalf("open migration database connection: %v", err)
			}
			defer db.Close()

			driver, err := migratepostgres.WithInstance(db, &migratepostgres.Config{
				MigrationsTable: owner.table,
			})
			if err != nil {
				t.Fatalf("create postgres migration driver: %v", err)
			}

			m, err := migrate.NewWithDatabaseInstance(migrationsPath, "postgres", driver)
			if err != nil {
				t.Fatalf("create migrate client: %v", err)
			}
			defer func() {
				_, _ = m.Close()
			}()

			if err := m.Up(); err != nil && err != migrate.ErrNoChange {
				t.Fatalf("migrate up: %v", err)
			}
		}()
	}
}
