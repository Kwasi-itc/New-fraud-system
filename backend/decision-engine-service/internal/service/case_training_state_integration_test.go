package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// All tests in this file require DECISION_ENGINE_TEST_DATABASE_URL and run in
// a freshly created disposable database (riskIntegrationPool).

type caseClock struct{ at time.Time }

func (c caseClock) Now() time.Time { return c.at }

func caseWorkerContext(tenant string) context.Context {
	return auth.WithTestPrincipal(context.Background(), auth.Principal{
		Type: auth.PrincipalService, Subject: "case-manager-worker", TenantID: uuid.MustParse(tenant),
		Capabilities: map[string]bool{CapabilityTrainingExclusionsCaseEvents: true},
	})
}

func newCaseTrainingService(pool *pgxpool.Pool) CaseTrainingStateService {
	return CaseTrainingStateService{Store: storepostgres.CaseTrainingStateRepository{DB: pool}, IDs: uuidGeneratorForTest{}, Clock: caseClock{time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}}
}

func strPtr(v string) *string { return &v }

// caseEvent builds a contract-valid event. status "" means unlinked (null).
func caseEvent(tenant, decision, caseID string, seq int64, event, status, outcome string) training.CaseTrainingEvent {
	e := training.CaseTrainingEvent{SchemaVersion: 1, EventID: uuid.NewString(), TenantID: tenant, CaseID: caseID, DecisionID: decision,
		Sequence: seq, Event: event, OccurredAt: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
	if status != "" {
		e.CaseStatus = strPtr(status)
	}
	if outcome != "" {
		e.Outcome = strPtr(outcome)
	}
	return e
}

type openCaseRow struct {
	id     string
	seq    *int64
	active bool
	caseID string
}

// openCaseRows reads the decision's open_case exclusions through the v1 view
// (and the case id from the table), oldest first.
func openCaseRows(t *testing.T, pool *pgxpool.Pool, tenant, decision string) []openCaseRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT v.exclusion_id::text, v.change_seq, v.active, e.case_id::text
FROM core.training_exclusions_v1 v JOIN core.training_exclusions e ON e.tenant_id = v.tenant_id AND e.id = v.exclusion_id
WHERE v.tenant_id = $1 AND v.decision_id = $2 AND v.source = 'open_case' ORDER BY v.excluded_at, e.source_ref`, tenant, decision)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []openCaseRow
	for rows.Next() {
		var r openCaseRow
		if err := rows.Scan(&r.id, &r.seq, &r.active, &r.caseID); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sequenceAll(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := NewTrainingExclusionSequenceService(storepostgres.NewTrainingExclusionSequencer(pool), 1000, 10).SequencePending(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// feedConsumer is the documented core.training_exclusions_v1 consumer: rows
// are level-triggered state keyed by exclusion_id.
type feedConsumer struct {
	cursor  int64
	applied map[string]bool
}

func (c *feedConsumer) poll(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	feed, err := readFeed(context.Background(), pool, c.cursor, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range feed {
		switch {
		case row.active && !c.applied[row.id]:
			c.applied[row.id] = true
		case !row.active && c.applied[row.id]:
			delete(c.applied, row.id)
		}
		c.cursor = row.seq
	}
}

func applyCase(t *testing.T, svc CaseTrainingStateService, e training.CaseTrainingEvent) training.CaseTrainingResult {
	t.Helper()
	result, err := svc.Apply(caseWorkerContext(e.TenantID), e, e.EventID)
	if err != nil {
		t.Fatalf("apply %s seq %d: %v", e.Event, e.Sequence, err)
	}
	return result
}

func TestIntegrationCaseTrainingStateLifecycle(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	tenant := uuid.NewString()
	decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-life")
	svc := newCaseTrainingService(pool)
	caseID := uuid.NewString()
	consumer := &feedConsumer{applied: map[string]bool{}}

	// Each step: event, then the real sequencer, then the consumer; check the
	// view's active flags, that change_seq is republished only on a state
	// change, and the consumer's exclusion of the record.
	step := func(e training.CaseTrainingEvent, wantChange string, wantActive []bool, excluded bool) []openCaseRow {
		t.Helper()
		before := map[string]openCaseRow{}
		for _, r := range openCaseRows(t, pool, tenant, decision) {
			before[r.id] = r
		}
		result := applyCase(t, svc, e)
		if !result.Applied || !result.DecisionFound || result.Change != wantChange {
			t.Fatalf("%s seq %d result = %+v, want change %s", e.Event, e.Sequence, result, wantChange)
		}
		sequenceAll(t, pool)
		consumer.poll(t, pool)
		rows := openCaseRows(t, pool, tenant, decision)
		if len(rows) != len(wantActive) {
			t.Fatalf("%s seq %d: %d rows, want %d", e.Event, e.Sequence, len(rows), len(wantActive))
		}
		for i, r := range rows {
			if r.active != wantActive[i] || r.seq == nil {
				t.Fatalf("%s seq %d row %d = %+v, want active %v and sequenced", e.Event, e.Sequence, i, r, wantActive[i])
			}
			old, existed := before[r.id]
			changed := r.id == result.ExclusionID && wantChange != training.CaseChangeUnchanged
			switch {
			case !existed:
			case changed && *r.seq <= *old.seq:
				t.Fatalf("%s: changed row %s not republished (%d -> %d)", e.Event, r.id, *old.seq, *r.seq)
			case !changed && *r.seq != *old.seq:
				t.Fatalf("%s: unchanged row %s republished (%d -> %d)", e.Event, r.id, *old.seq, *r.seq)
			}
		}
		if got := len(consumer.applied) > 0; got != excluded {
			t.Fatalf("%s seq %d: consumer excludes record = %v, want %v", e.Event, e.Sequence, got, excluded)
		}
		return rows
	}

	rows := step(caseEvent(tenant, decision, caseID, 10, "linked", "open", ""), training.CaseChangeInserted, []bool{true}, true)
	first := rows[0].id
	rows = step(caseEvent(tenant, decision, caseID, 25, "closed", "closed", "false_positive"), training.CaseChangeReversed, []bool{false}, false)
	if rows[0].id != first {
		t.Fatal("reversal did not reverse the activation row")
	}
	rows = step(caseEvent(tenant, decision, caseID, 31, "reopened", "open", ""), training.CaseChangeInserted, []bool{false, true}, true)
	second := rows[1].id
	if second == first {
		t.Fatal("reactivation reused the reversed row")
	}
	step(caseEvent(tenant, decision, caseID, 40, "closed", "closed", "confirmed_risk"), training.CaseChangeUnchanged, []bool{false, true}, true)
	rows = step(caseEvent(tenant, decision, caseID, 52, "unlinked", "", ""), training.CaseChangeReversed, []bool{false, false}, false)

	// Each row went active -> reversed once; reversals carry system audit.
	var reversedBy, note, op string
	if err := pool.QueryRow(context.Background(), `SELECT reversed_by, reversal_note, reversal_operation_id::text FROM core.training_exclusions WHERE tenant_id=$1 AND id=$2`, tenant, second).
		Scan(&reversedBy, &note, &op); err != nil || reversedBy != "case-manager-worker" || !strings.Contains(note, "unlinked") || op == "" {
		t.Fatalf("reversal audit = %q %q %q %v", reversedBy, note, op, err)
	}
	// The trigger record is the decision's (object type and id, tenant-qualified).
	var objectType, objectID, reason string
	if err := pool.QueryRow(context.Background(), `SELECT object_type, object_id, reason_code FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND exclusion_id=$2`, tenant, first).
		Scan(&objectType, &objectID, &reason); err != nil || objectType != "transactions" || objectID != "txn-life" || reason != training.ReasonCaseInvestigation {
		t.Fatalf("trigger record = %s %s %s %v", objectType, objectID, reason, err)
	}
	// A full replay of the feed from zero ends in the same state (no exclusion).
	replay := &feedConsumer{applied: map[string]bool{}}
	replay.poll(t, pool)
	if len(replay.applied) != 0 {
		t.Fatalf("replayed consumer still excludes: %v", replay.applied)
	}
	_ = rows
}

func TestIntegrationCaseTrainingStateStaleDuplicateAndValuableAlert(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	tenant := uuid.NewString()
	decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-stale")
	svc := newCaseTrainingService(pool)
	caseID := uuid.NewString()

	linked := caseEvent(tenant, decision, caseID, 100, "linked", "open", "")
	if r := applyCase(t, svc, linked); !r.Applied || r.Change != training.CaseChangeInserted {
		t.Fatalf("first = %+v", r)
	}
	if r := applyCase(t, svc, linked); r.Applied {
		t.Fatalf("duplicate applied: %+v", r)
	}
	older := caseEvent(tenant, decision, caseID, 99, "closed", "closed", "false_positive")
	if r := applyCase(t, svc, older); r.Applied {
		t.Fatalf("stale applied: %+v", r)
	}
	if rows := openCaseRows(t, pool, tenant, decision); len(rows) != 1 || !rows[0].active {
		t.Fatalf("stale event changed exclusions: %+v", rows)
	}
	var last int64
	var lastEvent string
	if err := pool.QueryRow(context.Background(), `SELECT last_sequence, last_event_id::text FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2`, tenant, decision).Scan(&last, &lastEvent); err != nil || last != 100 || lastEvent != linked.EventID {
		t.Fatalf("state = %d %s %v", last, lastEvent, err)
	}
	// valuable_alert, unset and unknown outcomes keep the exclusion.
	for i, outcome := range []string{"valuable_alert", "unset", "some_future_outcome"} {
		r := applyCase(t, svc, caseEvent(tenant, decision, caseID, int64(200+i), "closed", "closed", outcome))
		if !r.Applied || r.Effect != training.CaseEffectActive || r.Change != training.CaseChangeUnchanged {
			t.Fatalf("%s = %+v", outcome, r)
		}
	}
	if rows := openCaseRows(t, pool, tenant, decision); len(rows) != 1 || !rows[0].active {
		t.Fatalf("keep outcomes changed exclusions: %+v", rows)
	}
}

func TestIntegrationCaseTrainingStateTransfer(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	tenant := uuid.NewString()
	svc := newCaseTrainingService(pool)
	caseA, caseB := uuid.NewString(), uuid.NewString()

	t.Run("in order", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-transfer-1")
		applyCase(t, svc, caseEvent(tenant, decision, caseA, 10, "linked", "open", ""))
		if r := applyCase(t, svc, caseEvent(tenant, decision, caseA, 20, "unlinked", "", "")); r.Change != training.CaseChangeReversed {
			t.Fatalf("unlinked = %+v", r)
		}
		if r := applyCase(t, svc, caseEvent(tenant, decision, caseB, 21, "linked", "open", "")); r.Change != training.CaseChangeInserted {
			t.Fatalf("linked = %+v", r)
		}
		rows := openCaseRows(t, pool, tenant, decision)
		if len(rows) != 2 || rows[0].active || rows[0].caseID != caseA || !rows[1].active || rows[1].caseID != caseB {
			t.Fatalf("rows = %+v", rows)
		}
	})
	t.Run("linked arrives before unlinked", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-transfer-2")
		applyCase(t, svc, caseEvent(tenant, decision, caseA, 10, "linked", "open", ""))
		if r := applyCase(t, svc, caseEvent(tenant, decision, caseB, 21, "linked", "open", "")); !r.Applied || r.Change != training.CaseChangeUnchanged {
			t.Fatalf("linked = %+v", r)
		}
		if r := applyCase(t, svc, caseEvent(tenant, decision, caseA, 20, "unlinked", "", "")); r.Applied {
			t.Fatalf("late unlinked applied: %+v", r)
		}
		rows := openCaseRows(t, pool, tenant, decision)
		if len(rows) != 1 || !rows[0].active {
			t.Fatalf("rows = %+v", rows)
		}
		var current string
		if err := pool.QueryRow(context.Background(), `SELECT case_id::text FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2`, tenant, decision).Scan(&current); err != nil || current != caseB {
			t.Fatalf("state case = %s %v", current, err)
		}
	})
}

func TestIntegrationCaseTrainingStateConcurrency(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	tenant := uuid.NewString()
	svc := newCaseTrainingService(pool)

	t.Run("different decisions", func(t *testing.T) {
		const n = 24
		decisions := make([]string, n)
		for i := range decisions {
			decisions[i], _ = seedExclusionDecision(t, pool, tenant, "review", "txn-par-"+uuid.NewString())
		}
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for _, d := range decisions {
			wg.Add(1)
			go func(d string) {
				defer wg.Done()
				e := caseEvent(tenant, d, uuid.NewString(), 7, "linked", "open", "")
				r, err := svc.Apply(caseWorkerContext(tenant), e, "")
				if err == nil && (!r.Applied || r.Change != training.CaseChangeInserted) {
					err = errors.New("not applied")
				}
				errs <- err
			}(d)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		var active int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND source='open_case' AND active AND decision_id = ANY($2::uuid[])`, tenant, decisions).Scan(&active); err != nil || active != n {
			t.Fatalf("active = %d, %v", active, err)
		}
	})
	t.Run("duplicates of one event", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-dup")
		e := caseEvent(tenant, decision, uuid.NewString(), 3, "linked", "open", "")
		const n = 12
		var wg sync.WaitGroup
		results := make(chan training.CaseTrainingResult, n)
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := svc.Apply(caseWorkerContext(tenant), e, e.EventID)
				results <- r
				errs <- err
			}()
		}
		wg.Wait()
		close(results)
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		applied := 0
		for r := range results {
			if r.Applied {
				applied++
			}
		}
		if rows := openCaseRows(t, pool, tenant, decision); applied != 1 || len(rows) != 1 {
			t.Fatalf("applied %d times, rows %+v", applied, rows)
		}
	})
	t.Run("out-of-order sequences for one decision", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-order")
		caseID := uuid.NewString()
		events := []training.CaseTrainingEvent{
			caseEvent(tenant, decision, caseID, 1, "linked", "open", ""),
			caseEvent(tenant, decision, caseID, 2, "closed", "closed", "false_positive"),
			caseEvent(tenant, decision, caseID, 3, "reopened", "open", ""),
			caseEvent(tenant, decision, caseID, 4, "closed", "closed", "false_positive"),
			caseEvent(tenant, decision, caseID, 5, "reopened", "open", ""),
			caseEvent(tenant, decision, caseID, 6, "closed", "closed", "confirmed_risk"),
		}
		var wg sync.WaitGroup
		errs := make(chan error, len(events))
		for i := len(events) - 1; i >= 0; i-- {
			wg.Add(1)
			go func(e training.CaseTrainingEvent) {
				defer wg.Done()
				_, err := svc.Apply(caseWorkerContext(tenant), e, "")
				errs <- err
			}(events[i])
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		var last int64
		if err := pool.QueryRow(context.Background(), `SELECT last_sequence FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2`, tenant, decision).Scan(&last); err != nil || last != 6 {
			t.Fatalf("last_sequence = %d, %v", last, err)
		}
		active := 0
		for _, r := range openCaseRows(t, pool, tenant, decision) {
			if r.active {
				active++
			}
		}
		if active != 1 {
			t.Fatalf("newest event (confirmed_risk) requires exactly one active row, got %d", active)
		}
	})
}

func TestIntegrationCaseTrainingStateUnknownDecisionTenantIsolationAndRollback(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	svc := newCaseTrainingService(pool)

	t.Run("unknown decision is recorded, not excluded", func(t *testing.T) {
		missing := uuid.NewString()
		r := applyCase(t, svc, caseEvent(tenant, missing, uuid.NewString(), 5, "linked", "open", ""))
		if !r.Applied || r.DecisionFound || r.Change != training.CaseChangeUnchanged || r.ExclusionID != "" {
			t.Fatalf("result = %+v", r)
		}
		var found bool
		var effect string
		if err := pool.QueryRow(ctx, `SELECT decision_found, exclusion_effect FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2`, tenant, missing).Scan(&found, &effect); err != nil || found || effect != "active" {
			t.Fatalf("state = %v %s %v", found, effect, err)
		}
		if rows := openCaseRows(t, pool, tenant, missing); len(rows) != 0 {
			t.Fatalf("rows = %+v", rows)
		}
		// Later events still advance the state and stay 2xx.
		if r := applyCase(t, svc, caseEvent(tenant, missing, uuid.NewString(), 6, "closed", "closed", "false_positive")); !r.Applied || r.DecisionFound {
			t.Fatalf("later = %+v", r)
		}
	})
	t.Run("decision of another tenant is not touched", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-iso")
		r := applyCase(t, svc, caseEvent(other, decision, uuid.NewString(), 5, "linked", "open", ""))
		if r.DecisionFound {
			t.Fatal("decision resolved across tenants")
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions WHERE decision_id=$1`, decision).Scan(&n); err != nil || n != 0 {
			t.Fatalf("cross-tenant exclusion rows = %d %v", n, err)
		}
		// The service also refuses a principal of another tenant or type.
		e := caseEvent(tenant, decision, uuid.NewString(), 9, "linked", "open", "")
		for name, ctx := range map[string]context.Context{
			"other tenant": caseWorkerContext(other),
			"human": auth.WithTestPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalUser, Subject: uuid.NewString(), TenantID: uuid.MustParse(tenant),
				Capabilities: map[string]bool{CapabilityTrainingExclusionsCaseEvents: true}}),
			"no capability": auth.WithTestPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalService, Subject: "case-manager-worker", TenantID: uuid.MustParse(tenant)}),
		} {
			if _, err := svc.Apply(ctx, e, ""); !isForbidden(err) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("failed exclusion write rolls back the state", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-rollback")
		execOrFatal(t, pool, `CREATE FUNCTION core.fail_open_case() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.source = 'open_case' THEN RAISE EXCEPTION 'injected failure'; END IF; RETURN NEW; END $$`)
		execOrFatal(t, pool, `CREATE TRIGGER fail_open_case BEFORE INSERT ON core.training_exclusions FOR EACH ROW EXECUTE FUNCTION core.fail_open_case()`)
		e := caseEvent(tenant, decision, uuid.NewString(), 5, "linked", "open", "")
		if _, err := svc.Apply(caseWorkerContext(tenant), e, ""); err == nil || errors.Is(err, ErrCaseTrainingStateUnavailable) {
			t.Fatalf("injected failure = %v (want a non-transient error)", err)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2`, tenant, decision).Scan(&n); err != nil || n != 0 {
			t.Fatalf("state advanced without its exclusion: %d %v", n, err)
		}
		execOrFatal(t, pool, `DROP TRIGGER fail_open_case ON core.training_exclusions`)
		if r := applyCase(t, svc, e); !r.Applied || r.Change != training.CaseChangeInserted {
			t.Fatalf("redelivery after rollback = %+v", r)
		}
	})
	t.Run("lock contention is reported as temporarily unavailable", func(t *testing.T) {
		decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-locked")
		applyCase(t, svc, caseEvent(tenant, decision, uuid.NewString(), 1, "linked", "open", ""))
		holder, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Rollback(ctx)
		if _, err := holder.Exec(ctx, `SELECT 1 FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2 FOR UPDATE`, tenant, decision); err != nil {
			t.Fatal(err)
		}
		_, err = svc.Apply(caseWorkerContext(tenant), caseEvent(tenant, decision, uuid.NewString(), 2, "reopened", "open", ""), "")
		if !errors.Is(err, ErrCaseTrainingStateUnavailable) {
			t.Fatalf("contended apply = %v", err)
		}
	})
}

func TestIntegrationOpenCaseExclusionGuardsAndMigration(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-guard")
	svc := newCaseTrainingService(pool)
	caseID := uuid.NewString()
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 1, "linked", "open", ""))
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 2, "closed", "closed", "false_positive"))
	rows := openCaseRows(t, pool, tenant, decision)
	if len(rows) != 1 || rows[0].active {
		t.Fatalf("rows = %+v", rows)
	}
	reversed := rows[0].id
	// A reversal is final for open-case rows too; reactivation is a new row.
	if _, err := pool.Exec(ctx, `UPDATE core.training_exclusions SET reversed_at=NULL, reversed_by=NULL, reversal_note=NULL, reversal_operation_id=NULL WHERE tenant_id=$1 AND id=$2`, tenant, reversed); err == nil {
		t.Fatal("open-case reversal undone in place")
	}
	// Analysts cannot reverse open-case rows.
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 3, "reopened", "open", ""))
	active := openCaseRows(t, pool, tenant, decision)[1].id
	if _, err := storepostgres.NewTrainingExclusionRepository(pool).Reverse(ctx, tenant, active, "analyst", "no", uuid.NewString(), time.Now()); err == nil {
		t.Fatal("analyst reversed an open-case exclusion")
	}
	if training.Reversible(training.SourceOpenCase) {
		t.Fatal("open_case reported as analyst-reversible")
	}
	// Two active rows for one decision are impossible.
	if _, err := pool.Exec(ctx, `INSERT INTO core.training_exclusions(tenant_id,id,scope,object_type,object_id,source,source_ref,reason_code,decision_id,case_id,excluded_at) VALUES($1,gen_random_uuid(),'record','transactions','txn-guard','open_case','manual-dup','case_investigation',$2,$3,now())`, tenant, decision, caseID); err == nil {
		t.Fatal("second active open-case row accepted")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO core.training_exclusions(tenant_id,id,scope,object_type,object_id,source,source_ref,reason_code,excluded_at) VALUES($1,gen_random_uuid(),'record','transactions','x','open_case','no-case','case_investigation',now())`, tenant); err == nil {
		t.Fatal("open-case row without decision and case accepted")
	}
	// The v1 source enum gained open_case (additive).
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='training_exclusions_source_check'`).Scan(&def); err != nil || !strings.Contains(def, "open_case") || !strings.Contains(def, "account_period") {
		t.Fatalf("source check = %s %v", def, err)
	}
	// Rolling back 000038 is refused while open-case rows exist.
	down, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", "000038_open_case_training_exclusion.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "open_case") {
		t.Fatalf("down migration with open-case rows = %v", err)
	}
	_, _ = conn.Exec(ctx, `ROLLBACK`)
}

// ingestionExclusionFeedSQL is the feed statement of ingestion's consumer,
// copied verbatim from TrainingExclusionConsumer.readFeed
// (ingestion-service/internal/store/postgres/training_exclusion_consumer.go).
// The consumer selects no source column, filters on nothing but change_seq,
// and switches only on scope ('record' vs 'entity_period') and active.
const ingestionExclusionFeedSQL = `
		SELECT tenant_id, exclusion_id, change_seq, scope, object_type, object_id,
			entity_field, entity_value, time_field, period_start, period_end, active
		FROM core.training_exclusions_v1
		WHERE change_seq > $1
		ORDER BY change_seq
		LIMIT $2`

// ingestionExclusionStateInsertSQL is ingestion's insertExclusionStateTx
// statement (same file), used here only against the disposable database to
// show that open_case rows satisfy the CHECK constraints of ingestion's
// own state table (scope IN ('record','entity_period'), (scope = 'record') =
// (object_id IS NOT NULL)).
const ingestionExclusionStateInsertSQL = `
		INSERT INTO core_ingestion.training_exclusion_state (
			tenant_id, exclusion_id, scope, object_type, object_id, entity_field, entity_value, time_field,
			period_start, period_end, state, invalid_reason, expansion_mode, applied_change_seq, last_change_seq
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, ''), NULLIF($13, ''), $14, $14)`

// TestIntegrationOpenCaseRowsSatisfyIngestionConsumerContract feeds open_case
// exclusions (decision-engine migration 000038) produced by the real
// case-training-state service through ingestion's exact feed statement and
// column types, applies ingestion's decision table (keyed by exclusion_id,
// switching on scope and active only) and writes ingestion's state rows in the
// disposable database.
func TestIntegrationOpenCaseRowsSatisfyIngestionConsumerContract(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	decision, _ := seedExclusionDecision(t, pool, tenant, "review", "txn-open-case")
	svc := newCaseTrainingService(pool)
	caseID := uuid.NewString()
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 10, "linked", "open", ""))
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 20, "closed", "closed", "false_positive"))
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 30, "reopened", "open", ""))
	sequenceAll(t, pool)

	type change struct {
		tenantID, exclusionID                       uuid.UUID
		changeSeq                                   int64
		scope, objectType                           string
		objectID, entityField, entityValue, timeFld *string
		periodStart, periodEnd                      *time.Time
		active                                      bool
	}
	read := func(cursor int64) []change {
		t.Helper()
		rows, err := pool.Query(ctx, ingestionExclusionFeedSQL, cursor, 1000)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []change
		for rows.Next() {
			var ch change
			if err := rows.Scan(&ch.tenantID, &ch.exclusionID, &ch.changeSeq, &ch.scope, &ch.objectType, &ch.objectID,
				&ch.entityField, &ch.entityValue, &ch.timeFld, &ch.periodStart, &ch.periodEnd, &ch.active); err != nil {
				t.Fatal(err)
			}
			if ch.tenantID.String() == tenant {
				out = append(out, ch)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Ingestion's processChange decision table, per exclusion_id.
	state := map[uuid.UUID]string{}
	var cursor int64
	var applied, reversed int
	consume := func() {
		t.Helper()
		for _, ch := range read(cursor) {
			if ch.scope != "record" || ch.objectID == nil || *ch.objectID != "txn-open-case" || ch.objectType != "transactions" ||
				ch.entityField != nil || ch.entityValue != nil || ch.timeFld != nil || ch.periodStart != nil || ch.periodEnd != nil {
				t.Fatalf("open_case feed row does not have the record shape ingestion applies: %+v", ch)
			}
			st, found := state[ch.exclusionID]
			switch {
			case ch.active && !found:
				if _, err := pool.Exec(ctx, ingestionExclusionStateInsertSQL, ch.tenantID, ch.exclusionID, ch.scope, ch.objectType, ch.objectID,
					ch.entityField, ch.entityValue, ch.timeFld, ch.periodStart, ch.periodEnd, "applied", "", "", ch.changeSeq); err != nil {
					t.Fatalf("ingestion state table rejects open_case row: %v", err)
				}
				state[ch.exclusionID] = "applied"
				applied++
			case !ch.active && found && st == "applied":
				if _, err := pool.Exec(ctx, `UPDATE core_ingestion.training_exclusion_state SET state = 'reversed', last_change_seq = GREATEST(last_change_seq, $3), updated_at = NOW()
					WHERE tenant_id = $1 AND exclusion_id = $2`, ch.tenantID, ch.exclusionID, ch.changeSeq); err != nil {
					t.Fatal(err)
				}
				state[ch.exclusionID] = "reversed"
				reversed++
			}
			cursor = ch.changeSeq
		}
	}
	consume()
	// Linked then closed as false positive before the first poll: the first
	// row arrives already reversed (a no-op, "reversed before it was ever
	// applied"); the reopening is a new active row and is applied.
	if applied != 1 || reversed != 0 || len(state) != 1 {
		t.Fatalf("after first poll: applied=%d reversed=%d state=%v", applied, reversed, state)
	}
	applyCase(t, svc, caseEvent(tenant, decision, caseID, 40, "unlinked", "", ""))
	sequenceAll(t, pool)
	consume()
	if applied != 1 || reversed != 1 {
		t.Fatalf("after unlink: applied=%d reversed=%d state=%v", applied, reversed, state)
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.training_exclusion_state WHERE tenant_id = $1 AND state = 'applied'`, tenant).Scan(&active); err != nil || active != 0 {
		t.Fatalf("ingestion state still applied: %d %v", active, err)
	}
	// The source column is present in the view but is not part of what the
	// consumer reads; open_case is accepted by the decision-engine CHECK.
	var sources []string
	rows, err := pool.Query(ctx, `SELECT DISTINCT source FROM core.training_exclusions_v1 WHERE tenant_id = $1`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, s)
	}
	rows.Close()
	if strings.Join(sources, ",") != "open_case" {
		t.Fatalf("sources = %v", sources)
	}
}
