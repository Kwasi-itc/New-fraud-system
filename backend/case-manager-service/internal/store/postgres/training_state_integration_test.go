package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const trainingInvestigator = "2f2e747e-27db-57e8-b365-d06520fe4a76"

type trainingRow struct {
	ID         uuid.UUID
	Tenant     uuid.UUID
	Case       uuid.UUID
	Decision   uuid.UUID
	Seq        int64
	Event      string
	CaseStatus *string
	Outcome    *string
	Status     string
	Attempts   int
}

func trainingRows(t *testing.T, db *pgxpool.Pool, where string, args ...any) []trainingRow {
	t.Helper()
	query := `SELECT id,tenant_id,case_id,decision_id,sequence,event,case_status,outcome,status,attempts FROM case_manager.training_state_events`
	if where != "" {
		query += " WHERE " + where
	}
	rows, err := db.Query(context.Background(), query+" ORDER BY sequence", args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []trainingRow
	for rows.Next() {
		var r trainingRow
		if err := rows.Scan(&r.ID, &r.Tenant, &r.Case, &r.Decision, &r.Seq, &r.Event, &r.CaseStatus, &r.Outcome, &r.Status, &r.Attempts); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func decisionRows(t *testing.T, db *pgxpool.Pool, decision uuid.UUID) []trainingRow {
	t.Helper()
	return trainingRows(t, db, "decision_id=$1", decision)
}

func str(v *string) string {
	if v == nil {
		return "<nil>"
	}
	return *v
}

func expectEvents(t *testing.T, got []trainingRow, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events: got %d %+v want %v", len(got), got, want)
	}
	for i, r := range got {
		desc := r.Event + "/" + str(r.CaseStatus) + "/" + str(r.Outcome)
		if desc != want[i] {
			t.Fatalf("event %d: got %s want %s (%+v)", i, desc, want[i], got)
		}
		if i > 0 && got[i-1].Seq >= r.Seq {
			t.Fatalf("sequence not increasing: %+v", got)
		}
	}
}

func TestTrainingStateEmittedForEveryLinkAndLifecyclePath(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, inbox, fixtureCase := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)

	// Manual creation with decisions: one linked event per decision, in the
	// same transaction as its decision_added audit event.
	d1, d2 := seedDecision(t, db, tenant), seedDecision(t, db, tenant)
	manual, err := s.CreateCase(ctx, service.CreateCaseInput{TenantID: tenant, InboxID: inbox.ID, Name: "Manual", DecisionIDs: []uuid.UUID{d1, d2}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []uuid.UUID{d1, d2} {
		rows := decisionRows(t, db, d)
		expectEvents(t, rows, "linked/open/<nil>")
		if rows[0].Case != manual.ID || rows[0].Tenant != tenant || rows[0].Status != "pending" {
			t.Fatalf("linked identity: %+v", rows[0])
		}
	}

	// Manual linking to an existing case.
	d3 := seedDecision(t, db, tenant)
	if _, err := s.AddDecision(ctx, service.AddDecisionInput{TenantID: tenant, CaseID: fixtureCase.ID, DecisionID: d3}, nil); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, decisionRows(t, db, d3), "linked/open/<nil>")
	// An authorized replay of the same link has no effects.
	if _, err := s.AddDecision(ctx, service.AddDecisionInput{TenantID: tenant, CaseID: fixtureCase.ID, DecisionID: d3}, nil); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, decisionRows(t, db, d3), "linked/open/<nil>")

	// Workflow intake: create_case, add_to_case and add_to_case_if_possible.
	intake := serviceContext(tenant)
	var workflowCases []uuid.UUID
	for _, action := range []string{"create_case", "add_to_case", "add_to_case_if_possible"} {
		d := seedDecision(t, db, tenant)
		item, err := s.HandleWorkflowAction(intake, service.WorkflowActionInput{WorkflowExecutionID: uuid.New(), TenantID: tenant, DecisionID: d, ActionType: action, ActionConfig: service.WorkflowActionConfig{InboxID: inbox.ID, Name: "Alert"}})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		rows := decisionRows(t, db, d)
		expectEvents(t, rows, "linked/open/<nil>")
		if rows[0].Case != item.ID {
			t.Fatalf("%s linked to %s, case %s", action, rows[0].Case, item.ID)
		}
		workflowCases = append(workflowCases, item.ID)
	}

	// Transfer: unlinked from the source and linked to the destination, in
	// order, in one transaction.
	if err := s.TransferDecision(ctx, service.TransferDecisionInput{TenantID: tenant, FromCaseID: fixtureCase.ID, ToCaseID: manual.ID, DecisionID: d3, OperationID: uuid.New(), Reason: "Same customer"}); err != nil {
		t.Fatal(err)
	}
	rows := decisionRows(t, db, d3)
	expectEvents(t, rows, "linked/open/<nil>", "unlinked/<nil>/<nil>", "linked/open/<nil>")
	if rows[1].Case != fixtureCase.ID || rows[2].Case != manual.ID {
		t.Fatalf("transfer cases: %+v", rows)
	}

	// Non-lifecycle mutations emit nothing.
	before := len(trainingRows(t, db, ""))
	name := "Renamed"
	if _, err := s.UpdateCase(ctx, service.UpdateCaseInput{TenantID: tenant, CaseID: manual.ID, Name: &name}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateComment(ctx, tenant, manual.ID, "note", nil); err != nil {
		t.Fatal(err)
	}
	if got := len(trainingRows(t, db, "")); got != before {
		t.Fatalf("non-lifecycle mutation emitted %d events", got-before)
	}

	// Close-with-findings: one closed event per linked decision with the outcome.
	if _, err := s.CloseCase(ctx, tenant, manual.ID, casepkg.OutcomeFalsePositive, "Customer confirmed the activity"); err != nil {
		t.Fatal(err)
	}
	closed := trainingRows(t, db, "case_id=$1 AND event='closed'", manual.ID)
	if len(closed) != 3 { // d1, d2 and transferred d3
		t.Fatalf("closed fan-out: %+v", closed)
	}
	for _, r := range closed {
		if str(r.CaseStatus) != "closed" || str(r.Outcome) != "false_positive" {
			t.Fatalf("closed snapshot: %+v", r)
		}
	}
	// Reopen through PATCH status.
	status := casepkg.StatusInvestigating
	if _, err := s.UpdateCase(ctx, service.UpdateCaseInput{TenantID: tenant, CaseID: manual.ID, Status: &status}, nil); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, decisionRows(t, db, d1), "linked/open/<nil>", "closed/closed/false_positive", "reopened/open/<nil>")

	// Bulk close and bulk reopen use the same lifecycle trigger.
	results, err := s.Bulk(ctx, tenant, service.BulkInput{OperationID: uuid.New(), CaseIDs: []uuid.UUID{manual.ID, workflowCases[0]}, Action: "close", Outcome: casepkg.OutcomeConfirmedRisk, Comment: "Fraud confirmed"})
	if err != nil || !results[0].Success || !results[1].Success {
		t.Fatalf("bulk close: %+v %v", results, err)
	}
	results, err = s.Bulk(ctx, tenant, service.BulkInput{OperationID: uuid.New(), CaseIDs: []uuid.UUID{manual.ID}, Action: "reopen"})
	if err != nil || !results[0].Success {
		t.Fatalf("bulk reopen: %+v %v", results, err)
	}
	expectEvents(t, decisionRows(t, db, d2), "linked/open/<nil>", "closed/closed/false_positive", "reopened/open/<nil>", "closed/closed/confirmed_risk", "reopened/open/<nil>")
	// Every training event belongs to the fixture tenant.
	if n := len(trainingRows(t, db, "tenant_id<>$1", tenant)); n != 0 {
		t.Fatalf("%d events with a foreign tenant", n)
	}
}

type rollbackEnv struct {
	db       *pgxpool.Pool
	s        service.CaseService
	ctx      context.Context
	tenant   uuid.UUID
	inbox    casepkg.Inbox
	open     casepkg.Case
	closed   casepkg.Case
	decision uuid.UUID // unlinked decision available to link
	moved    uuid.UUID // decision linked to the closed case
}

func TestTrainingStateRollsBackWithItsMutation(t *testing.T) {
	mutations := []struct {
		name string
		run  func(e rollbackEnv) error
	}{
		{"manual_link", func(e rollbackEnv) error {
			_, err := e.s.AddDecision(e.ctx, service.AddDecisionInput{TenantID: e.tenant, CaseID: e.open.ID, DecisionID: e.decision}, nil)
			return err
		}},
		{"manual_create", func(e rollbackEnv) error {
			_, err := e.s.CreateCase(e.ctx, service.CreateCaseInput{TenantID: e.tenant, InboxID: e.inbox.ID, Name: "Rollback", DecisionIDs: []uuid.UUID{e.decision}}, nil)
			return err
		}},
		{"workflow_intake", func(e rollbackEnv) error {
			_, err := e.s.HandleWorkflowAction(serviceContext(e.tenant), service.WorkflowActionInput{WorkflowExecutionID: uuid.New(), TenantID: e.tenant, DecisionID: e.decision, ActionType: "create_case", ActionConfig: service.WorkflowActionConfig{InboxID: e.inbox.ID, Name: "Alert"}})
			return err
		}},
		{"close", func(e rollbackEnv) error {
			_, err := e.s.CloseCase(e.ctx, e.tenant, e.open.ID, casepkg.OutcomeValuableAlert, "Findings")
			return err
		}},
		{"reopen", func(e rollbackEnv) error {
			status := casepkg.StatusInvestigating
			_, err := e.s.UpdateCase(e.ctx, service.UpdateCaseInput{TenantID: e.tenant, CaseID: e.closed.ID, Status: &status}, nil)
			return err
		}},
		{"transfer", func(e rollbackEnv) error {
			return e.s.TransferDecision(e.ctx, service.TransferDecisionInput{TenantID: e.tenant, FromCaseID: e.closed.ID, ToCaseID: e.open.ID, DecisionID: e.moved, OperationID: uuid.New(), Reason: "Move"})
		}},
	}
	for _, failTable := range []string{"case_events", "training_state_events"} {
		for _, m := range mutations {
			t.Run(failTable+"/"+m.name, func(t *testing.T) {
				db := testDatabase(t, true)
				s, tenant, inbox, open := fixture(t, db)
				ctx := userContext(t, db, tenant, trainingInvestigator)
				if _, err := s.AddDecision(ctx, service.AddDecisionInput{TenantID: tenant, CaseID: open.ID, DecisionID: seedDecision(t, db, tenant)}, nil); err != nil {
					t.Fatal(err)
				}
				moved := seedDecision(t, db, tenant)
				closed, err := s.CreateCase(ctx, service.CreateCaseInput{TenantID: tenant, InboxID: inbox.ID, Name: "Closed", DecisionIDs: []uuid.UUID{moved}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.CloseCase(ctx, tenant, closed.ID, casepkg.OutcomeConfirmedRisk, "Confirmed"); err != nil {
					t.Fatal(err)
				}
				env := rollbackEnv{db: db, s: s, ctx: ctx, tenant: tenant, inbox: inbox, open: open, closed: closed, decision: seedDecision(t, db, tenant), moved: moved}
				before := map[string]int{}
				tables := []string{"cases", "case_events", "case_decisions", "outbox_events", "training_state_events"}
				for _, table := range tables {
					before[table] = count(t, db, table)
				}
				caseState := func() string {
					var v string
					if err := db.QueryRow(ctx, `SELECT string_agg(c.id::text||c.status||c.outcome||coalesce(d.decisions,''), ',' ORDER BY c.id) FROM case_manager.cases c
 LEFT JOIN LATERAL (SELECT string_agg(decision_id::text, ',' ORDER BY decision_id) decisions FROM case_manager.case_decisions WHERE case_id=c.id) d ON true`).Scan(&v); err != nil {
						t.Fatal(err)
					}
					return v
				}
				state := caseState()
				failInserts(t, db, failTable)
				if err := m.run(env); err == nil {
					t.Fatal("expected injected failure")
				}
				for _, table := range tables {
					if got := count(t, db, table); got != before[table] {
						t.Fatalf("%s: got %d want %d", table, got, before[table])
					}
				}
				if caseState() != state {
					t.Fatal("case or link state changed by a failed command")
				}
				// With the failure removed the same command commits both records.
				if _, err := db.Exec(ctx, `DROP TRIGGER fail_test_write ON case_manager.`+failTable); err != nil {
					t.Fatal(err)
				}
				if err := m.run(env); err != nil {
					t.Fatal(err)
				}
				if count(t, db, "training_state_events") <= before["training_state_events"] || count(t, db, "case_events") <= before["case_events"] {
					t.Fatal("committed mutation lacks audit or training event")
				}
			})
		}
	}
}

func TestTrainingStateTenantIsolation(t *testing.T) {
	db := testDatabase(t, true)
	s, tenantA, inboxA, caseA := fixture(t, db)
	tenantB := uuid.New()
	seedTenant(t, db, tenantB)
	inboxB, err := s.CreateInbox(adminContext(t, db, tenantB), service.CreateInboxInput{TenantID: tenantB, Name: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutInboxUser(adminContext(t, db, tenantB), tenantB, inboxB.ID, trainingInvestigator, true); err != nil {
		t.Fatal(err)
	}
	ctxA, ctxB := userContext(t, db, tenantA, trainingInvestigator), userContext(t, db, tenantB, trainingInvestigator)
	dA, dB := seedDecision(t, db, tenantA), seedDecision(t, db, tenantB)
	if _, err := s.AddDecision(ctxA, service.AddDecisionInput{TenantID: tenantA, CaseID: caseA.ID, DecisionID: dA}, nil); err != nil {
		t.Fatal(err)
	}
	caseB, err := s.CreateCase(ctxB, service.CreateCaseInput{TenantID: tenantB, InboxID: inboxB.ID, Name: "B", DecisionIDs: []uuid.UUID{dB}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Tenant B cannot link to tenant A's case, even through raw SQL.
	if _, err := db.Exec(context.Background(), `INSERT INTO case_manager.case_decisions(id,tenant_id,case_id,decision_id,created_at) VALUES($1,$2,$3,$4,now())`, uuid.New(), tenantB, caseA.ID, uuid.New()); err == nil {
		t.Fatal("cross-tenant link accepted")
	}
	if _, err := s.CloseCase(ctxB, tenantB, caseB.ID, casepkg.OutcomeFalsePositive, "B findings"); err != nil {
		t.Fatal(err)
	}
	for _, r := range trainingRows(t, db, "") {
		want := tenantA
		if r.Case == caseB.ID {
			want = tenantB
		}
		if r.Tenant != want {
			t.Fatalf("event tenant: %+v", r)
		}
	}
	if len(trainingRows(t, db, "tenant_id=$1 AND case_id=$2", tenantA, caseB.ID)) != 0 {
		t.Fatal("tenant B case visible under tenant A")
	}
	ts := store.TrainingStateStore{DB: db}
	ctx := context.Background()
	listA, err := ts.List(ctx, tenantA, "pending")
	if err != nil || len(listA) != 1 {
		t.Fatalf("tenant A list: %d %v", len(listA), err)
	}
	eventsB := trainingRows(t, db, "tenant_id=$1", tenantB)
	if _, err := db.Exec(ctx, `UPDATE case_manager.training_state_events SET status='failed' WHERE tenant_id=$1`, tenantB); err != nil {
		t.Fatal(err)
	}
	if err := ts.Replay(ctx, tenantA, eventsB[0].ID); !errors.Is(err, casepkg.ErrConflict) {
		t.Fatal("cross-tenant replay", err)
	}
	if n, err := ts.ReplayFailed(ctx, tenantA, 100); err != nil || n != 0 {
		t.Fatalf("tenant A replay touched tenant B: %d %v", n, err)
	}
	if n, err := ts.ReplayFailed(ctx, tenantB, 100); err != nil || n != len(eventsB) {
		t.Fatalf("tenant B replay: %d %v", n, err)
	}
	_ = inboxA
}

func TestTrainingStateSequenceUnderConcurrentLinkAndClose(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, _, item := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)
	for round, outcome := range []casepkg.Outcome{casepkg.OutcomeFalsePositive, casepkg.OutcomeConfirmedRisk, casepkg.OutcomeValuableAlert} {
		decisions := make([]uuid.UUID, 16)
		for i := range decisions {
			decisions[i] = seedDecision(t, db, tenant)
		}
		// Hold the case row so every command queues on it, then release: links
		// queued before the close commit first, links queued after it are
		// rejected, and all of them race for the lock together.
		gate, err := db.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gate.Exec(context.Background(), `SELECT 1 FROM case_manager.cases WHERE id=$1 FOR UPDATE`, item.ID); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, len(decisions)+1)
		link := func(d uuid.UUID) {
			defer wg.Done()
			_, err := s.AddDecision(ctx, service.AddDecisionInput{TenantID: tenant, CaseID: item.ID, DecisionID: d}, nil)
			if err != nil && !errors.Is(err, casepkg.ErrValidation) { // linking after close is rejected
				errs <- err
			}
		}
		split := 4 + round*4
		for _, d := range decisions[:split] {
			wg.Add(1)
			go link(d)
		}
		time.Sleep(50 * time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.CloseCase(ctx, tenant, item.ID, outcome, fmt.Sprintf("round %d", round)); err != nil {
				errs <- err
			}
		}()
		time.Sleep(50 * time.Millisecond)
		for _, d := range decisions[split:] {
			wg.Add(1)
			go link(d)
		}
		time.Sleep(50 * time.Millisecond)
		if err := gate.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		// Applying every event in sequence order (as the receiver does) must
		// reproduce the committed state of every decision.
		final, err := s.GetCase(ctx, tenant, item.ID)
		if err != nil || final.Status != casepkg.StatusClosed {
			t.Fatalf("final case: %+v %v", final.Status, err)
		}
		linked := map[uuid.UUID]bool{}
		for _, l := range final.Decisions {
			linked[l.DecisionID] = true
		}
		applied := map[uuid.UUID]trainingRow{}
		last := int64(0)
		for _, r := range trainingRows(t, db, "tenant_id=$1", tenant) {
			if r.Seq <= last {
				t.Fatal("duplicate or unordered sequence")
			}
			last = r.Seq
			applied[r.Decision] = r
		}
		for d := range linked {
			r, ok := applied[d]
			if !ok || str(r.CaseStatus) != "closed" || str(r.Outcome) != string(outcome) || r.Case != item.ID {
				t.Fatalf("round %d decision %s: latest %+v, case closed with %s", round, d, r, outcome)
			}
		}
		accepted := 0
		for _, d := range decisions {
			if linked[d] {
				accepted++
			}
		}
		t.Logf("round %d: %d of %d contending links committed before the close; the rest were rejected after it", round, accepted, len(decisions))
		for _, d := range decisions {
			if !linked[d] && len(decisionRows(t, db, d)) != 0 {
				t.Fatalf("rejected link emitted events: %s", d)
			}
		}
		// Reopen for the next round; every linked decision now ends open.
		status := casepkg.StatusInvestigating
		if _, err := s.UpdateCase(ctx, service.UpdateCaseInput{TenantID: tenant, CaseID: item.ID, Status: &status}, nil); err != nil {
			t.Fatal(err)
		}
		for d := range linked {
			rows := decisionRows(t, db, d)
			if rows[len(rows)-1].Event != "reopened" {
				t.Fatalf("reopen not latest: %+v", rows)
			}
		}
	}
}

func TestTrainingStateFanOutForLargeCase(t *testing.T) {
	db := testDatabase(t, true)
	s, tenant, _, item := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)
	const links = 2000
	// Raw seed keeps fixture time small; each insert still fires the link trigger.
	if _, err := db.Exec(ctx, `INSERT INTO case_manager.case_decisions(id,tenant_id,case_id,decision_id,object_type,object_id,created_at)
SELECT gen_random_uuid(),$1,$2,gen_random_uuid(),'customer','c'||g,now() FROM generate_series(1,$3) g`, tenant, item.ID, links); err != nil {
		t.Fatal(err)
	}
	if n := len(trainingRows(t, db, "case_id=$1 AND event='linked'", item.ID)); n != links {
		t.Fatalf("linked events: %d", n)
	}
	started := time.Now()
	if _, err := s.CloseCase(ctx, tenant, item.ID, casepkg.OutcomeConfirmedRisk, "Bulk findings"); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if n := len(trainingRows(t, db, "case_id=$1 AND event='closed' AND outcome='confirmed_risk'", item.ID)); n != links {
		t.Fatalf("closed events: %d", n)
	}
	var plan string
	if err := db.QueryRow(ctx, `EXPLAIN (COSTS OFF) SELECT d.decision_id FROM case_manager.case_decisions d WHERE d.tenant_id=$1 AND d.case_id=$2`, tenant, item.ID).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	t.Logf("closed case with %d links (one set-based trigger INSERT) in %s; fan-out read plan: %s", links, elapsed, plan)
}

func TestTrainingStateBackfillAndMigrationRoundTrip(t *testing.T) {
	db := testDatabase(t, true)
	// Simulate links that predate the triggers.
	applyMigration(t, db, "000016_training_state_events.down.sql")
	s, tenant, inbox, open := fixture(t, db)
	ctx := userContext(t, db, tenant, trainingInvestigator)
	dOpen, dClosed := seedDecision(t, db, tenant), seedDecision(t, db, tenant)
	if _, err := s.AddDecision(ctx, service.AddDecisionInput{TenantID: tenant, CaseID: open.ID, DecisionID: dOpen}, nil); err != nil {
		t.Fatal(err)
	}
	closed, err := s.CreateCase(ctx, service.CreateCaseInput{TenantID: tenant, InboxID: inbox.ID, Name: "Closed", DecisionIDs: []uuid.UUID{dClosed}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseCase(ctx, tenant, closed.ID, casepkg.OutcomeValuableAlert, "Useful"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "training_state_events"); n != 0 {
		t.Fatalf("down migration still emits: %d", n)
	}
	applyMigration(t, db, "000016_training_state_events.up.sql")
	ts := store.TrainingStateStore{DB: db}
	cursor, total := uuid.Nil, 0
	for {
		next, written, err := ts.Backfill(context.Background(), tenant, cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		total += written
		if next == nil {
			break
		}
		cursor = *next
	}
	if total != 2 {
		t.Fatalf("backfilled %d", total)
	}
	expectEvents(t, decisionRows(t, db, dOpen), "linked/open/<nil>")
	expectEvents(t, decisionRows(t, db, dClosed), "closed/closed/valuable_alert")
	if _, written, err := ts.Backfill(context.Background(), tenant, uuid.Nil, 500); err != nil || written != 0 {
		t.Fatalf("backfill not idempotent: %d %v", written, err)
	}
	// Down retains undelivered events; up resumes the retained sequence.
	applyMigration(t, db, "000016_training_state_events.down.sql")
	if count(t, db, "training_state_events") != 2 {
		t.Fatal("down migration discarded events")
	}
	applyMigration(t, db, "000016_training_state_events.up.sql")
	status := casepkg.StatusInvestigating
	if _, err := s.UpdateCase(ctx, service.UpdateCaseInput{TenantID: tenant, CaseID: closed.ID, Status: &status}, nil); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, decisionRows(t, db, dClosed), "closed/closed/valuable_alert", "reopened/open/<nil>")
}

// Representative backlog: 100k delivered rows, 2k ready rows and 1k rows
// blocked behind failed heads. The claim must use the partial ready index and
// the per-decision index rather than scanning delivered history.
func TestTrainingStateClaimQueryPlanOnLargeBacklog(t *testing.T) {
	db := testDatabase(t, true)
	ctx := context.Background()
	tenant := uuid.New()
	if _, err := db.Exec(ctx, `INSERT INTO case_manager.training_state_events(id,tenant_id,case_id,decision_id,sequence,event,case_status,outcome,occurred_at,status,delivered_at)
SELECT gen_random_uuid(),$1,gen_random_uuid(),gen_random_uuid(),nextval('case_manager.training_state_event_seq'),'linked','open',NULL,now(),'delivered',now() FROM generate_series(1,100000)`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO case_manager.training_state_events(id,tenant_id,case_id,decision_id,sequence,event,case_status,outcome,occurred_at)
SELECT gen_random_uuid(),$1,gen_random_uuid(),gen_random_uuid(),nextval('case_manager.training_state_event_seq'),'linked','open',NULL,now() FROM generate_series(1,2000)`, tenant); err != nil {
		t.Fatal(err)
	}
	// Failed heads with a blocked successor each.
	if _, err := db.Exec(ctx, `WITH heads AS (
 INSERT INTO case_manager.training_state_events(id,tenant_id,case_id,decision_id,sequence,event,case_status,outcome,occurred_at,status,attempts)
 SELECT gen_random_uuid(),$1,gen_random_uuid(),gen_random_uuid(),nextval('case_manager.training_state_event_seq'),'linked','open',NULL,now(),'failed',12 FROM generate_series(1,1000)
 RETURNING tenant_id,case_id,decision_id)
INSERT INTO case_manager.training_state_events(id,tenant_id,case_id,decision_id,sequence,event,case_status,outcome,occurred_at)
SELECT gen_random_uuid(),tenant_id,case_id,decision_id,nextval('case_manager.training_state_event_seq'),'closed','closed','confirmed_risk',now() FROM heads`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `ANALYZE case_manager.training_state_events`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY ON) WITH candidate AS (
 SELECT e.id FROM case_manager.training_state_events e
 WHERE e.status IN ('pending','delivering') AND e.next_attempt_at<=now()
 AND (e.lease_until IS NULL OR e.lease_until<=now())
 AND NOT EXISTS (SELECT 1 FROM case_manager.training_state_events p
  WHERE p.tenant_id=e.tenant_id AND p.decision_id=e.decision_id AND p.sequence<e.sequence AND p.status<>'delivered')
 ORDER BY e.next_attempt_at,e.sequence LIMIT 20 FOR UPDATE OF e SKIP LOCKED)
UPDATE case_manager.training_state_events e SET status='delivering',lease_token=gen_random_uuid(),lease_until=now()+interval '1 minute',attempts=e.attempts+1
FROM candidate c WHERE e.id=c.id`)
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan += line + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("claim plan:\n%s", plan)
	for _, index := range []string{"training_state_events_ready_idx", "training_state_events_decision_idx"} {
		if !strings.Contains(plan, index) {
			t.Fatalf("claim does not use %s", index)
		}
	}
	// Roll back the EXPLAIN ANALYZE update, then claim through the store:
	// successors blocked behind failed heads are never claimed.
	_ = tx.Rollback(ctx)
	claimed, err := store.TrainingStateStore{DB: db}.Claim(ctx, 100, time.Minute)
	if err != nil || len(claimed) != 100 {
		t.Fatalf("claim: %d %v", len(claimed), err)
	}
	for _, e := range claimed {
		if e.Event != "linked" {
			t.Fatalf("claimed an event blocked behind a failed head: %+v", e)
		}
	}
}
