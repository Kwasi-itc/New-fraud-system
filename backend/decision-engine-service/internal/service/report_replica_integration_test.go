package service

import (
	"context"
	"errors"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// The Docker lab owns both endpoints, the synthetic roles and the WAL pause.
// Never pause a server supplied through a general integration-test DSN.
func TestReportingDockerLab(t *testing.T) {
	if os.Getenv("FRAUD_DB_LAB") != "isolated" || os.Getenv("DECISION_ENGINE_TEST_DATABASE_URL") != "postgres://postgres@writer:5432/review?sslmode=disable" {
		t.Skip("requires the isolated database lab")
	}
	writer, dsn := riskIntegrationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	now := time.Now().UTC()
	tenant := uuid.NewString()
	f := newRPFixture(t, writer, tenant, 1)
	f.decision(t, now.Add(-4*time.Hour), "review", map[string]bool{f.rules[0]: true}, nil)
	if _, err := rpRollup(writer, now).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `GRANT USAGE ON SCHEMA core TO report_reader;
GRANT SELECT ON core.reporting_origin, core.scenarios, core.rules, core.scenario_iterations,
core.rule_performance_hourly, core.rule_performance_anomaly_hourly, core.rule_performance_rollup_state,
core.case_decision_facts, core.case_training_states TO report_reader`); err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.New(ctx, "postgres://postgres@reader:5432/review?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	catchUp := func() {
		t.Helper()
		var lsn string
		if err := writer.QueryRow(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&lsn); err != nil {
			t.Fatal(err)
		}
		for {
			var ready bool
			if err := admin.QueryRow(ctx, "SELECT pg_is_in_recovery() AND pg_last_wal_replay_lsn() >= $1::text::pg_lsn", lsn).Scan(&ready); err != nil {
				t.Fatal(err)
			}
			if ready {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	catchUp()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.User("report_reader")
	open := func(host string) *pgxpool.Pool {
		u.Host = host
		pool, err := storepostgres.NewReportingPool(ctx, u.String(), 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	reader := open("reader:5432")
	if _, err := reader.Exec(ctx, "SELECT * FROM core.decisions LIMIT 1"); err == nil {
		t.Fatal("reporting role could read raw decisions")
	}
	svc := rpService(writer, now)
	human := rpReaderContext(tenant, "scenarios:read", "decisions:read")
	want, err := svc.Scenario(human, tenant, f.scenario, 7)
	if err != nil || len(want.Rules) == 0 {
		t.Fatalf("empty writer report %v", err)
	}
	replica := storepostgres.ReportReplica{Writer: writer, Reader: reader}
	var attempted, served int
	var replicaErr error
	svc.Replica = func(ctx context.Context, read func(context.Context, RulePerformanceReader) error) error {
		attempted++
		replicaErr = replica.Read(ctx, func(ctx context.Context, store storepostgres.RulePerformanceStore) error {
			return read(ctx, store)
		})
		if replicaErr == nil {
			served++
		}
		return replicaErr
	}
	if _, err := svc.Scenario(human, uuid.NewString(), f.scenario, 7); err == nil || attempted != 0 {
		t.Fatal("tenant check must precede routing")
	}
	if _, err := svc.Rule(rpReaderContext(tenant, "scenarios:read"), tenant, f.scenario, f.rules[0], 7); err == nil || attempted != 0 {
		t.Fatal("capabilities must precede routing")
	}
	check := func(expected int) {
		t.Helper()
		got, err := svc.Scenario(human, tenant, f.scenario, 7)
		// WAL can advance between catchUp and a request (e.g. catalog
		// changes). A correctly fenced fallback must still match the writer.
		// Only allow retry when we expect a healthy standby to catch up.
		for retry := 0; retry < 5 && served < expected && errors.Is(replicaErr, storepostgres.ErrReplicaBehind); retry++ {
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("incorrect report during catch-up: %v", err)
			}
			catchUp()
			got, err = svc.Scenario(human, tenant, f.scenario, 7)
		}
		if err != nil || !reflect.DeepEqual(got, want) || served != expected {
			t.Fatalf("report mismatch, served %d on reader, replica error %v, request error %v", served, replicaErr, err)
		}
	}
	catchUp()
	check(1)
	catchUp()
	if _, err := svc.Rule(human, tenant, f.scenario, f.rules[0], 7); err != nil || served != 2 {
		t.Fatalf("single rule %v, reader %v", err, replicaErr)
	}
	if _, err := admin.Exec(ctx, "SELECT pg_wal_replay_pause()"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "SELECT pg_wal_replay_resume()")
	for {
		var paused bool
		if err := admin.QueryRow(ctx, "SELECT pg_get_wal_replay_pause_state() = 'paused'").Scan(&paused); err != nil {
			t.Fatal(err)
		}
		if paused {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := writer.Exec(ctx, "UPDATE core.rules SET name = 'changed during lag' WHERE id = $1", f.rules[0]); err != nil {
		t.Fatal(err)
	}
	previous := want
	want, err = rpService(writer, now).Scenario(human, tenant, f.scenario, 7)
	if err != nil || reflect.DeepEqual(previous, want) {
		t.Fatalf("writer change not visible %v", err)
	}
	check(2)
	if !errors.Is(replicaErr, storepostgres.ErrReplicaBehind) {
		t.Fatalf("missing WAL fence %v", replicaErr)
	}
	if _, err := admin.Exec(ctx, "SELECT pg_wal_replay_resume()"); err != nil {
		t.Fatal(err)
	}
	catchUp()
	check(3)
	replica.Reader = open("reader:1")
	check(3)
	replica.Reader = open("writer:5432")
	check(3)
	replica.Reader = reader
	if _, err := writer.Exec(ctx, "REVOKE SELECT ON core.rules FROM report_reader"); err != nil {
		t.Fatal(err)
	}
	catchUp()
	check(3)
	if replicaErr == nil || errors.Is(replicaErr, storepostgres.ErrReplicaBehind) {
		t.Fatal("expected mid-report query failure")
	}
	t.Log("reports verified on standby, paused WAL, recovery, offline, wrong endpoint and partial query failure")
}
