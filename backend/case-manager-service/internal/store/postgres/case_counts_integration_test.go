package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
	"github.com/google/uuid"
)

// Open-case counts (GET /v1/tenants/{tenantId}/case-counts): inbox
// membership, administrators, tenant isolation, closed cases, the cap, and
// the access path. Set CASE_COUNTS_PLAN_OUT to write the plan file.
func TestOpenCaseCountsHonourInboxAccessAndCap(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, inbox, initial := fixture(t, db)
	counts := service.CaseCountService{Counts: store.NewCaseCountRepository(db)}
	const member = "2f2e747e-27db-57e8-b365-d06520fe4a76"
	ctx := context.Background()
	addCase := func(tenant, box uuid.UUID, status string, assignee *string) {
		t.Helper()
		if _, err := db.Exec(ctx, `INSERT INTO case_manager.cases(id,tenant_id,inbox_id,name,status,outcome,type,assigned_to,created_at,updated_at)
			VALUES($1,$2,$3,'Count fixture',$4,'unset','decision',$5,now(),now())`, uuid.New(), tenant, box, status, assignee); err != nil {
			t.Fatal(err)
		}
	}
	assignee := member
	// The fixture's initial case is open and unassigned in the member's inbox.
	if initial.Status == "closed" {
		t.Fatalf("fixture case is %s", initial.Status)
	}
	addCase(tenant, inbox.ID, "investigating", &assignee)
	addCase(tenant, inbox.ID, "pending", nil)
	addCase(tenant, inbox.ID, "closed", nil)
	hidden, err := s.CreateInbox(adminContext(t, db, tenant), service.CreateInboxInput{TenantID: tenant, Name: "Private counts"})
	if err != nil {
		t.Fatal(err)
	}
	addCase(tenant, hidden.ID, "pending", nil)
	_, other, otherInbox, _ := fixture(t, db)
	addCase(other, otherInbox.ID, "pending", nil)

	got, err := counts.OpenCaseCounts(userContext(t, db, tenant, member), tenant)
	if err != nil {
		t.Fatal(err)
	}
	if got != (casepkg.OpenCaseCounts{Open: 3, Unassigned: 2, Cap: casepkg.OpenCaseCountCap}) {
		t.Fatalf("member counts = %+v", got)
	}
	got, err = counts.OpenCaseCounts(adminContext(t, db, tenant), tenant)
	if err != nil || got.Open != 4 || got.Unassigned != 3 || got.Capped {
		t.Fatalf("administrator counts = %+v, %v", got, err)
	}
	// A user who is a member of no inbox counts nothing.
	got, err = counts.OpenCaseCounts(userContext(t, db, tenant, "ce046d26-69de-593f-893d-c9810a448c58"), tenant)
	if err != nil || got.Open != 0 || got.Unassigned != 0 {
		t.Fatalf("non-member counts = %+v, %v", got, err)
	}
	for name, c := range map[string]context.Context{
		"other tenant's user": userContext(t, db, other, member),
		"service principal":   serviceContext(tenant),
		"anonymous":           context.Background(),
	} {
		if _, err := counts.OpenCaseCounts(c, tenant); !errors.Is(err, casepkg.ErrForbidden) {
			t.Errorf("%s: err = %v, want forbidden", name, err)
		}
	}

	// Cap: 10,050 more open cases in the member's inbox.
	if _, err := db.Exec(ctx, `INSERT INTO case_manager.cases(id,tenant_id,inbox_id,name,status,outcome,type,created_at,updated_at)
		SELECT gen_random_uuid(),$1,$2,'Bulk','pending','unset','decision',now(),now() FROM generate_series(1,10050)`, tenant, inbox.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `VACUUM (ANALYZE) case_manager.cases, case_manager.inboxes, case_manager.inbox_users`); err != nil {
		t.Fatal(err)
	}
	got, err = counts.OpenCaseCounts(userContext(t, db, tenant, member), tenant)
	if err != nil || got.Open != casepkg.OpenCaseCountCap || got.Unassigned != casepkg.OpenCaseCountCap || !got.Capped {
		t.Fatalf("capped counts = %+v, %v", got, err)
	}

	var plan []string
	rows, err := db.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+store.OpenCaseCountsSQL, tenant, member, casepkg.OpenCaseCountCap+1)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	rows.Close()
	text := strings.Join(plan, "\n")
	if !strings.Contains(text, "cases_open_assignee_idx") || strings.Contains(text, "Seq Scan on cases ") {
		t.Errorf("open-case count does not read cases_open_assignee_idx:\n%s", text)
	}
	if out := os.Getenv("CASE_COUNTS_PLAN_OUT"); out != "" {
		var version string
		_ = db.QueryRow(ctx, `SELECT version()`).Scan(&version)
		report := fmt.Sprintf("# Open-case counts (GET /v1/tenants/{tenantId}/case-counts) query plan\n#\n"+
			"# Captured by TestOpenCaseCountsHonourInboxAccessAndCap (internal/store/postgres/case_counts_integration_test.go)\n"+
			"# on %s, disposable database, VACUUM ANALYZEd.\n"+
			"# Fixture: one tenant with 10,054 open cases in the member's inbox (over the cap of %d), one closed case, one open case\n"+
			"# in an inbox the user is not a member of; a second tenant. A non-administrator's count: each count stops after cap+1\n"+
			"# entries of the partial index cases_open_assignee_idx (status <> 'closed').\n"+
			"# Reproduce with:\n#   CASE_MANAGER_TEST_DATABASE_URL=... CASE_COUNTS_PLAN_OUT=$PWD/documentation/case-counts-query-plan.txt \\\n"+
			"#     go test -count=1 -run TestOpenCaseCountsHonourInboxAccessAndCap ./internal/store/postgres/\n\n%s\n", version, casepkg.OpenCaseCountCap, text)
		if err := os.WriteFile(out, []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
