package httpapi

import (
	"context"
	"os"
	"testing"

	identity "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestInvestigatorDeclineRecordsTrainingExclusionInReviewTransaction drives
// the decision owner's review callback inside a real transaction on a
// disposable shared-schema database (all owner migrations applied).
func TestInvestigatorDeclineRecordsTrainingExclusionInReviewTransaction(t *testing.T) {
	for _, key := range []string{"ADAPTATION_TEST_DATABASE_URL", "DECISION_TEST_DATABASE_URL"} {
		if dsn := os.Getenv(key); dsn != "" && os.Getenv("AUTH_PREFLIGHT_TEST_DATABASE_URL") == "" {
			t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
		}
	}
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant := uuid.New()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, stmt, args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	exec(`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Review exclusions','review_exclusions','active',now(),now())`, tenant)
	seed := func(outcome, objectID string) string {
		scenario, iteration, decision := uuid.NewString(), uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,$3,'transactions',now(),now())`, scenario, tenant, "Review "+scenario)
		exec(`INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iteration, scenario, tenant)
		exec(`INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at) VALUES($1,$2,$3,$4,$5,'transactions',$6,now())`, decision, tenant, scenario, iteration, objectID, outcome)
		return decision
	}
	count := func(decision string) int {
		var n int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions WHERE tenant_id=$1 AND source='investigator_review' AND decision_id=$2`, tenant, decision).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	p := identity.Principal{Type: identity.PrincipalUser, Subject: "investigator-1", TenantID: tenant, SessionID: uuid.New(), AuthzVersion: 1}
	run := func(pool *pgxpool.Pool, decision string, cmd *identity.Command, commit bool) identity.State {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		state, err := investigatorDecisionApply(p, tenant, decision)(ctx, tx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return state
	}

	declined := seed("block_and_review", "txn-declined")
	if state := run(db, declined, nil, true); !state.Eligible || count(declined) != 0 {
		t.Fatalf("read-only state wrote an exclusion or is ineligible: %#v", state)
	}
	op := uuid.New()
	decline := &identity.Command{OperationID: op, ResourceID: declined, ExpectedVersion: "0", Action: "decline", Findings: "confirmed fraud"}
	// Rollback: the exclusion is written only if the review transaction commits.
	run(db, declined, decline, false)
	if count(declined) != 0 {
		t.Fatal("exclusion survived review rollback")
	}
	if state := run(db, declined, decline, true); state.Status != "decline" || count(declined) != 1 {
		t.Fatalf("decline state %#v, exclusions %d", state, count(declined))
	}
	run(db, declined, decline, true) // replay of the same operation
	if count(declined) != 1 {
		t.Fatalf("replay wrote another exclusion: %d", count(declined))
	}
	var objectID, actor, reason string
	if err := db.QueryRow(ctx, `SELECT object_id, actor_id, reason_code FROM core.training_exclusions WHERE tenant_id=$1 AND source_ref=$2`, tenant, op.String()).Scan(&objectID, &actor, &reason); err != nil {
		t.Fatal(err)
	}
	if objectID != "txn-declined" || actor != "investigator-1" || reason != "investigator_decline" {
		t.Fatalf("review exclusion = %s %s %s", objectID, actor, reason)
	}

	approved := seed("review", "txn-approved")
	run(db, approved, &identity.Command{OperationID: uuid.New(), ResourceID: approved, ExpectedVersion: "0", Action: "approve", Findings: "legitimate"}, true)
	if count(approved) != 0 {
		t.Fatal("an approving review wrote an exclusion")
	}
}
