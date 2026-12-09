package service

import (
	"context"
	"encoding/json"
	"fmt"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type assistTestModel struct{ ports.DataModelReader }

func (assistTestModel) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return ports.TenantModel{RevisionID: "fixture-v1", Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{}}}}, nil
}
func assistTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ADAPTATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated adaptation test URL not supplied")
	}
	ctx := context.Background()
	admin, e := pgxpool.New(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	name := "assist_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, e = admin.Exec(ctx, "CREATE DATABASE "+name); e != nil {
		t.Fatal(e)
	}
	cfg, e := pgxpool.ParseConfig(dsn)
	if e != nil {
		t.Fatal(e)
	}
	cfg.ConnConfig.Database = name
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close()
	})
	for _, owner := range []string{"data-model-service", "ingestion-service", "decision-engine-service"} {
		paths, e := filepath.Glob(filepath.Join("..", "..", "..", owner, "internal", "migrations", "metadata", "*.up.sql"))
		if e != nil || len(paths) == 0 {
			t.Fatalf("migrations %s: %v", owner, e)
		}
		for _, p := range paths {
			b, e := os.ReadFile(p)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = db.Exec(ctx, string(b)); e != nil {
				t.Fatalf("%s: %v", p, e)
			}
		}
	}
	// Only this disposable fixture substitutes the identity owner's contract.
	_, e = db.Exec(ctx, `CREATE SCHEMA identity;CREATE TABLE identity.users(id uuid PRIMARY KEY,display_name text NOT NULL,active boolean NOT NULL DEFAULT true);CREATE TABLE identity.memberships(tenant_id uuid,user_id uuid,active boolean NOT NULL DEFAULT true,PRIMARY KEY(tenant_id,user_id));CREATE TABLE identity.fixture_authority(allowed boolean);INSERT INTO identity.fixture_authority VALUES(true);CREATE FUNCTION identity.authorize_capability_v1(text,uuid,uuid,bigint,text,boolean) RETURNS boolean LANGUAGE sql AS 'SELECT allowed FROM identity.fixture_authority'`)
	if e != nil {
		t.Fatal(e)
	}
	return db
}
func assistSeed(t *testing.T, db *pgxpool.Pool) (string, string, string, context.Context) {
	t.Helper()
	tenant, run, proposal := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ctx := context.Background()
	_, e := db.Exec(ctx, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Fixture',$2,'active',now(),now());`, tenant, "assist_"+strings.ReplaceAll(tenant, "-", ""))
	if e != nil {
		t.Fatal(e)
	}
	content := `{"kind":"new_scenario","title":"Review repeated transfers","object_type":"transactions","scenario_id":null,"baseline_iteration_id":null,"rationale":"Synthetic evidence","definition":{"trigger_formula_json":"{\"constant\":true}","score_review_threshold":25,"score_block_and_review_threshold":50,"score_decline_threshold":75,"rules":[{"name":"Repeated transfers","description":"Synthetic test","stable_rule_id":"","formula_json":"{\"constant\":true}","score_modifier":25}]}}`
	_, e = db.Exec(ctx, `INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status) VALUES($1,$2,now()-interval '1 hour',now(),'running')`, tenant, run)
	if e != nil {
		t.Fatal(e)
	}
	_, e = db.Exec(ctx, `INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES($1,$2,$3,$4)`, tenant, proposal, run, strings.ReplaceAll(proposal, "-", "")+strings.ReplaceAll(proposal, "-", ""))
	if e != nil {
		t.Fatal(e)
	}
	_, e = db.Exec(ctx, `INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation) VALUES($1,$2,1,$3,'{"valid":true}')`, tenant, proposal, content)
	if e != nil {
		t.Fatal(e)
	}
	result := `{"schema_version":4,"response_schema_version":5,"dropped_items":[{"item_id":"proposal-1","section":"proposal","cause":"invalid","reasons":["local/invalid_expression: definition.rules[0].formula: expected ',' or ')'"],"name":"Dropped fixture"}],"summary":"Fixture","proposals":[],"observations":[{"observation_id":"obs-one","title":"Repeated 9000 USD transfers","category":"suspicious_pattern","confidence":"medium","analysis":"Saved rule did not match repetition","relevant_entities":[{"entity_type":"customer","id":"customer-a"}],"evidence":[{"evidence_id":"decision:sample","explanation":"Recorded approval","record":{"source_type":"decision","object_type":"transactions","transaction_id":"txn-a","request_body":{"fields":{"amount":9000,"currency":"USD"}},"evaluation":{"outcome":"approve","score":0}}}]}]}`
	_, e = db.Exec(ctx, `UPDATE core.adaptation_runs SET status='completed',result=$3 WHERE tenant_id=$1 AND id=$2`, tenant, run, result)
	if e != nil {
		t.Fatal(e)
	}
	p := auth.Principal{Type: auth.PrincipalUser, Subject: uuid.NewString(), TenantID: uuid.MustParse(tenant), SessionID: uuid.New(), AuthzVersion: 1, Capabilities: map[string]bool{"adaptation:read": true, "adaptation:review": true, "adaptation:approve": true, "scenarios:write": true}}
	return tenant, run, proposal, auth.WithPrincipal(ctx, p)
}
func TestAdaptationReadProjectionAndApproval(t *testing.T) {
	db := assistTestDB(t)
	tenant, run, id, ctx := assistSeed(t, db)
	repo := store.NewAdaptationRepository(db)
	for _, f := range []a.Filter{{Kind: "run", RunID: run}, {Kind: "proposal", ProposalID: id}, {Kind: "observation", RunID: run, ObservationID: "obs-one"}, {Kind: "evidence_record", RunID: run, ObservationID: "obs-one", EvidenceID: "decision:sample"}, {Kind: "summary", Values: url.Values{}}} {
		b, e := repo.Detail(ctx, tenant, f)
		if e != nil || !json.Valid(b) {
			t.Fatalf("%s: %s %v", f.Kind, b, e)
		}
		if f.Kind == "run" {
			// The review run view lists the items dropped during validation.
			var detail struct {
				ResponseSchemaVersion int `json:"response_schema_version"`
				Dropped               []struct {
					ItemID string `json:"item_id"`
					Cause  string `json:"cause"`
				} `json:"dropped_items"`
			}
			if err := json.Unmarshal(b, &detail); err != nil || detail.ResponseSchemaVersion != 5 || len(detail.Dropped) != 1 ||
				detail.Dropped[0].ItemID != "proposal-1" || detail.Dropped[0].Cause != "invalid" {
				t.Fatalf("run detail dropped items: %s %v", b, err)
			}
		}
	}
	page, e := repo.List(ctx, tenant, a.Filter{Kind: "observations", Limit: 25, Values: url.Values{"entity_type": {"customer"}, "entity_id": {"customer-a"}}})
	if e != nil || len(page.Items) != 1 || strings.Contains(string(page.Items[0]), "request_body") {
		t.Fatalf("projected list: %s %v", page.Items, e)
	}
	typed, e := repo.List(ctx, tenant, a.Filter{Kind: "observations", Limit: 25, Values: url.Values{"object_type": {"transactions"}}})
	if e != nil || len(typed.Items) != 1 {
		t.Fatalf("object-type projection: %v", e)
	}
	if _, e = repo.Detail(ctx, uuid.NewString(), a.Filter{Kind: "proposal", ProposalID: id}); e == nil {
		t.Fatal("cross tenant detail exposed")
	}
	validator := NewValidationService(assistTestModel{}, nil, nil, nil)
	review := AdaptationReviewService{Reader: repo, Tx: store.NewTransactionManager(db), Validator: validator}
	cmd := a.Command{Revision: 1}
	key := uuid.NewString()
	raw, created, e := review.Execute(ctx, tenant, id, key, cmd, true)
	if e != nil || !created {
		t.Fatalf("approval: %s %v", raw, e)
	}
	var first map[string]any
	_ = json.Unmarshal(raw, &first)
	second, created, e := review.Execute(ctx, tenant, id, key, cmd, true)
	var secondValue map[string]any
	_ = json.Unmarshal(second, &secondValue)
	if e != nil || created || !reflect.DeepEqual(first, secondValue) {
		t.Fatalf("idempotency: %s %v", second, e)
	}
	var live, iterations, feedback int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.scenarios WHERE tenant_id=$1 AND live_iteration_id IS NOT NULL`, tenant).Scan(&live)
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.scenario_iterations WHERE tenant_id=$1 AND status='draft'`, tenant).Scan(&iterations)
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.adaptation_feedback WHERE tenant_id=$1`, tenant).Scan(&feedback)
	if live != 0 || iterations != 1 || feedback != 1 {
		t.Fatalf("effects: live=%d drafts=%d feedback=%d", live, iterations, feedback)
	}
	var reviewScore int
	_ = db.QueryRow(ctx, `SELECT score_review_threshold FROM core.scenario_iterations WHERE tenant_id=$1`, tenant).Scan(&reviewScore)
	if reviewScore != 25 {
		t.Fatal("generic draft threshold leaked")
	}
	detail, e := repo.Detail(ctx, tenant, a.Filter{Kind: "proposal", ProposalID: id})
	if e != nil {
		t.Fatal(e)
	}
	var view struct {
		Draft struct {
			Available  bool   `json:"available"`
			ScenarioID string `json:"scenario_id"`
		} `json:"draft"`
	}
	if e = json.Unmarshal(detail, &view); e != nil || !view.Draft.Available {
		t.Fatalf("created draft availability: %s %v", detail, e)
	}
	if _, e = db.Exec(ctx, `DELETE FROM core.scenarios WHERE tenant_id=$1 AND id=$2`, tenant, view.Draft.ScenarioID); e != nil {
		t.Fatal(e)
	}
	detail, e = repo.Detail(ctx, tenant, a.Filter{Kind: "proposal", ProposalID: id})
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(detail, &view); e != nil || view.Draft.Available {
		t.Fatal("deleted draft was still reported available")
	}
	_, _, e = review.Execute(ctx, tenant, id, key, a.Command{Revision: 1, Action: "reject", ReasonCode: "other", Explanation: "Changed"}, false)
	if e == nil {
		t.Fatal("key reuse accepted")
	}
	_, e = db.Exec(ctx, `UPDATE identity.fixture_authority SET allowed=false`)
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = review.Execute(ctx, tenant, id, key, cmd, true); e == nil {
		t.Fatal("revoked replay accepted")
	}
}
func TestAdaptationConcurrentReviewAndRollback(t *testing.T) {
	db := assistTestDB(t)
	tenant, _, id, ctx := assistSeed(t, db)
	repo := store.NewAdaptationRepository(db)
	review := AdaptationReviewService{Reader: repo, Tx: store.NewTransactionManager(db), Validator: NewValidationService(assistTestModel{}, nil, nil, nil)}
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, e := review.Execute(ctx, tenant, id, uuid.NewString(), a.Command{Revision: 1}, true)
			results <- e
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for e := range results {
		if e == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("concurrent approvals succeeded %d times", success)
	}
	tenant, _, id, ctx = assistSeed(t, db)
	_, e := db.Exec(ctx, `CREATE FUNCTION core.fail_assist_receipt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture write failure';END $$;CREATE TRIGGER fail_assist_receipt BEFORE INSERT ON core.adaptation_command_receipts FOR EACH ROW EXECUTE FUNCTION core.fail_assist_receipt()`)
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = review.Execute(ctx, tenant, id, uuid.NewString(), a.Command{Revision: 1}, true); e == nil {
		t.Fatal("injected write failure ignored")
	}
	var count int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.scenarios WHERE tenant_id=$1`, tenant).Scan(&count)
	if count != 0 {
		t.Fatal("orphan scenario after rollback")
	}
	var status string
	_ = db.QueryRow(ctx, `SELECT status FROM core.adaptation_proposals WHERE tenant_id=$1 AND id=$2`, tenant, id).Scan(&status)
	if status != "pending" {
		t.Fatal("review committed without draft receipt")
	}
}
func TestAdaptationPaginationAndPlans(t *testing.T) {
	db := assistTestDB(t)
	tenant, _, _, ctx := assistSeed(t, db)
	_, e := db.Exec(ctx, `INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status,created_at) SELECT $1,md5(n::text)::uuid,now()-interval '1 hour',now(),'collected',now()-n*interval '1 hour' FROM generate_series(1,10000)n`, tenant)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(ctx, "ANALYZE core.adaptation_runs"); e != nil {
		t.Fatal(e)
	}
	repo := store.NewAdaptationRepository(db)
	f, _ := a.ParseFilter(tenant, "runs", url.Values{"limit": {"25"}})
	first, e := repo.List(ctx, tenant, f)
	if e != nil || len(first.Items) != 25 || !first.Pagination.HasMore {
		t.Fatalf("first page: %v", e)
	}
	next, e := a.ParseFilter(tenant, "runs", url.Values{"limit": {"25"}, "cursor": {first.Pagination.NextCursor}})
	if e != nil {
		t.Fatal(e)
	}
	second, e := repo.List(ctx, tenant, next)
	if e != nil || len(second.Items) != 25 || string(first.Items[0]) == string(second.Items[0]) {
		t.Fatalf("second page: %v", e)
	}
	rows, e := db.Query(ctx, `EXPLAIN (ANALYZE,BUFFERS) SELECT id FROM core.adaptation_runs WHERE tenant_id=$1 ORDER BY created_at DESC,id DESC LIMIT 25`, tenant)
	if e != nil {
		t.Fatal(e)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		fmt.Fprintln(&plan, line)
	}
	t.Log("10,000-run page query:\n" + plan.String())
	if !strings.Contains(plan.String(), "Index") {
		t.Fatal("run page did not use an index")
	}
	// Thirty days at the maximum 20 hourly findings: list costs stay indexed.
	var sampleRun string
	if e = db.QueryRow(ctx, `SELECT id::text FROM core.adaptation_runs WHERE tenant_id=$1 ORDER BY created_at DESC LIMIT 1`, tenant).Scan(&sampleRun); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(ctx, `INSERT INTO core.adaptation_observations(tenant_id,run_id,observation_id,created_at,category,confidence,title,content)
      SELECT $1,$2,'finding-'||n,now()-n*interval '3 minute',CASE WHEN n%3=0 THEN 'suspicious_pattern' ELSE 'coverage_gap' END,'medium','Synthetic finding',jsonb_build_object('analysis','Synthetic summary') FROM generate_series(1,14400)n`, tenant, sampleRun); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(ctx, "ANALYZE core.adaptation_observations"); e != nil {
		t.Fatal(e)
	}
	plans, e := db.Query(ctx, `EXPLAIN (ANALYZE,BUFFERS) SELECT observation_id FROM core.adaptation_observations WHERE tenant_id=$1 AND category='suspicious_pattern' AND created_at>=now()-interval '7 days' ORDER BY created_at DESC,run_id DESC,observation_id DESC LIMIT 25`, tenant)
	if e != nil {
		t.Fatal(e)
	}
	var observationPlan strings.Builder
	for plans.Next() {
		var line string
		if e = plans.Scan(&line); e != nil {
			t.Fatal(e)
		}
		fmt.Fprintln(&observationPlan, line)
	}
	plans.Close()
	t.Log("14,400-finding filtered page query:\n" + observationPlan.String())
	if !strings.Contains(observationPlan.String(), "Index") {
		t.Fatal("finding list did not use an index")
	}

}

func TestAdaptationRevisionPreservesMetadataAndRejectsStaleBaseline(t *testing.T) {
	db := assistTestDB(t)
	tenant, run, original, ctx := assistSeed(t, db)
	repo := store.NewAdaptationRepository(db)
	review := AdaptationReviewService{Reader: repo, Tx: store.NewTransactionManager(db), Validator: NewValidationService(assistTestModel{}, nil, nil, nil)}
	raw, _, err := review.Execute(ctx, tenant, original, uuid.NewString(), a.Command{Revision: 1}, true)
	if err != nil {
		t.Fatal(err)
	}
	var approved struct {
		Draft struct {
			Scenario  string `json:"scenario_id"`
			Iteration string `json:"iteration_id"`
		} `json:"draft"`
	}
	if err = json.Unmarshal(raw, &approved); err != nil {
		t.Fatal(err)
	}
	scenarioID, baseline := approved.Draft.Scenario, approved.Draft.Iteration
	if _, err = db.Exec(ctx, `UPDATE core.scenarios SET live_iteration_id=$2 WHERE tenant_id=$1 AND id=$3`, tenant, baseline, scenarioID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `UPDATE core.scenario_iterations SET status='committed',schedule='0 * * * *' WHERE tenant_id=$1 AND id=$2`, tenant, baseline); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `UPDATE core.rules SET rule_group='Transfers' WHERE tenant_id=$1 AND iteration_id=$2`, tenant, baseline); err != nil {
		t.Fatal(err)
	}
	var stable string
	_ = db.QueryRow(ctx, `SELECT stable_rule_id FROM core.rules WHERE tenant_id=$1 AND iteration_id=$2`, tenant, baseline).Scan(&stable)
	var content json.RawMessage
	_ = db.QueryRow(ctx, `SELECT content FROM core.adaptation_proposal_revisions WHERE tenant_id=$1 AND proposal_id=$2`, tenant, original).Scan(&content)
	var value map[string]any
	if err = json.Unmarshal(content, &value); err != nil {
		t.Fatal(err)
	}
	value["kind"] = "revise_scenario"
	value["scenario_id"] = scenarioID
	value["baseline_iteration_id"] = baseline
	definition := value["definition"].(map[string]any)
	rule := definition["rules"].([]any)[0].(map[string]any)
	rule["stable_rule_id"] = stable
	rule["score_modifier"] = 35
	encoded, _ := json.Marshal(value)
	seedRevision := func() string {
		id := uuid.NewString()
		_, e := db.Exec(ctx, `INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES($1,$2,$3,$4)`, tenant, id, run, strings.ReplaceAll(id, "-", "")+strings.ReplaceAll(id, "-", ""))
		if e != nil {
			t.Fatal(e)
		}
		_, e = db.Exec(ctx, `INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation) VALUES($1,$2,1,$3,'{"valid":true}')`, tenant, id, encoded)
		if e != nil {
			t.Fatal(e)
		}
		return id
	}
	revised := seedRevision()
	raw, _, err = review.Execute(ctx, tenant, revised, uuid.NewString(), a.Command{Revision: 1}, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &approved)
	var group, schedule, identity string
	var score int
	if err = db.QueryRow(ctx, `SELECT r.rule_group,r.stable_rule_id,r.score_modifier,i.schedule FROM core.rules r JOIN core.scenario_iterations i ON i.tenant_id=r.tenant_id AND i.id=r.iteration_id WHERE r.tenant_id=$1 AND r.iteration_id=$2`, tenant, approved.Draft.Iteration).Scan(&group, &identity, &score, &schedule); err != nil {
		t.Fatal(err)
	}
	if group != "Transfers" || schedule != "0 * * * *" || identity != stable || score != 35 {
		t.Fatalf("metadata changed: %s %s %s %d", group, schedule, identity, score)
	}
	stale := seedRevision()
	if _, err = db.Exec(ctx, `UPDATE core.scenarios SET live_iteration_id=NULL WHERE tenant_id=$1 AND id=$2`, tenant, scenarioID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = review.Execute(ctx, tenant, stale, uuid.NewString(), a.Command{Revision: 1}, true); err == nil {
		t.Fatal("stale baseline approved")
	}
	if _, err = db.Exec(ctx, `UPDATE core.scenarios SET live_iteration_id=$2 WHERE tenant_id=$1 AND id=$3`, tenant, baseline, scenarioID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `INSERT INTO core.workflow_rules(id,tenant_id,scenario_id,name,created_at,updated_at) VALUES($1,$2,$3,'Side effect',now(),now())`, uuid.NewString(), tenant, scenarioID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = review.Execute(ctx, tenant, stale, uuid.NewString(), a.Command{Revision: 1}, true); err == nil {
		t.Fatal("unsupported side configuration ignored")
	}
}

func TestAdaptationEvidenceNavigationUsesExactTenantIteration(t *testing.T) {
	db := assistTestDB(t)
	tenant, run, proposal, ctx := assistSeed(t, db)
	repo := store.NewAdaptationRepository(db)
	review := AdaptationReviewService{Reader: repo, Tx: store.NewTransactionManager(db), Validator: NewValidationService(assistTestModel{}, nil, nil, nil)}
	raw, _, err := review.Execute(ctx, tenant, proposal, uuid.NewString(), a.Command{Revision: 1}, true)
	if err != nil {
		t.Fatal(err)
	}
	var approved struct {
		Draft struct {
			Scenario  string `json:"scenario_id"`
			Iteration string `json:"iteration_id"`
		} `json:"draft"`
	}
	if err := json.Unmarshal(raw, &approved); err != nil {
		t.Fatal(err)
	}
	var rule string
	if err := db.QueryRow(ctx, `SELECT id::text FROM core.rules WHERE tenant_id=$1 AND iteration_id=$2`, tenant, approved.Draft.Iteration).Scan(&rule); err != nil {
		t.Fatal(err)
	}
	foreignTenant, foreignRun, foreignProposal, foreignContext := assistSeed(t, db)
	foreignRaw, _, err := review.Execute(foreignContext, foreignTenant, foreignProposal, uuid.NewString(), a.Command{Revision: 1}, true)
	if err != nil {
		t.Fatal(err)
	}
	var foreignApproved struct {
		Draft struct {
			Iteration string `json:"iteration_id"`
		} `json:"draft"`
	}
	if err := json.Unmarshal(foreignRaw, &foreignApproved); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id     string
		record map[string]any
	}{
		{"scenario:fixture", map[string]any{"source_type": "scenario", "details": map[string]any{"id": approved.Draft.Scenario, "name": "Captured scenario", "live_iteration_id": approved.Draft.Iteration}}},
		{"rule:fixture", map[string]any{"source_type": "rule", "details": map[string]any{"id": rule, "name": "Captured rule", "iteration_id": approved.Draft.Iteration}}},
		{"historical_rule:fixture", map[string]any{"source_type": "historical_rule", "details": map[string]any{"id": rule, "iteration_id": approved.Draft.Iteration}}},
		{"rule:foreign", map[string]any{"source_type": "rule", "details": map[string]any{"id": rule, "iteration_id": foreignApproved.Draft.Iteration}}},
		{"rule:legacy", map[string]any{"source_type": "rule", "details": map[string]any{"id": "legacy", "iteration_id": "not-a-uuid"}}},
	} {
		encoded, err := json.Marshal(row.record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observation_evidence(tenant_id,run_id,observation_id,evidence_id,explanation,record) VALUES($1,$2,'obs-one',$3,'Captured evidence',$4)`, tenant, run, row.id, encoded); err != nil {
			t.Fatal(err)
		}
	}
	list, err := repo.Detail(ctx, tenant, a.Filter{Kind: "evidence", RunID: run, ObservationID: "obs-one"})
	if err != nil {
		t.Fatal(err)
	}
	var evidence []struct {
		ID     string            `json:"evidence_id"`
		Source map[string]string `json:"source"`
		Record any               `json:"record"`
	}
	if err := json.Unmarshal(list, &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 6 {
		t.Fatalf("evidence count: %d", len(evidence))
	}
	for _, item := range evidence {
		if item.Record != nil {
			t.Fatal("evidence list loaded source payloads")
		}
		if item.ID == "rule:fixture" || item.ID == "historical_rule:fixture" {
			if item.Source["scenario_id"] != approved.Draft.Scenario || item.Source["iteration_id"] != approved.Draft.Iteration || item.Source["rule_id"] != rule {
				t.Fatalf("wrong captured rule target: %+v", item.Source)
			}
		}
		if item.ID == "scenario:fixture" && item.Source["scenario_id"] != approved.Draft.Scenario {
			t.Fatalf("wrong scenario target: %+v", item.Source)
		}
		if item.ID == "rule:foreign" && item.Source["scenario_id"] != "" {
			t.Fatal("foreign tenant iteration relationship exposed")
		}
	}
	detail, err := repo.Detail(ctx, tenant, a.Filter{Kind: "evidence_record", RunID: run, ObservationID: "obs-one", EvidenceID: "rule:fixture"})
	if err != nil {
		t.Fatal(err)
	}
	var item struct {
		Source map[string]string `json:"source"`
	}
	if err := json.Unmarshal(detail, &item); err != nil {
		t.Fatal(err)
	}
	if item.Source["scenario_id"] != approved.Draft.Scenario || item.Source["rule_id"] != rule {
		t.Fatalf("detail target mismatch: %s", detail)
	}
	if _, err := repo.Detail(ctx, foreignTenant, a.Filter{Kind: "evidence", RunID: run, ObservationID: "obs-one"}); err == nil {
		t.Fatal("cross-tenant evidence exposed")
	}
	if _, err := repo.Detail(ctx, tenant, a.Filter{Kind: "evidence_record", RunID: foreignRun, ObservationID: "obs-one", EvidenceID: "decision:sample"}); err == nil {
		t.Fatal("cross-tenant snapshot exposed")
	}
}

func TestAdaptationConfidenceOrderingAndPagination(t *testing.T) {
	db := assistTestDB(t)
	tenant, run, _, ctx := assistSeed(t, db)
	foreign, _, _, _ := assistSeed(t, db)
	secondRun := uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status) VALUES($1,$2,now()-interval '1 hour',now(),'collected')`, tenant, secondRun); err != nil {
		t.Fatal(err)
	}
	// The newest records have lower confidence. High confidence must still win,
	// and equal rank/time rows must survive boundaries between two-row pages.

	for _, item := range []struct{ id, confidence, run string }{
		{"high-b", "high", run}, {"high-a", "high", run}, {"high-c", "high", secondRun},
		{"medium-b", "medium", run}, {"medium-a", "medium", run},
		{"low-b", "low", run}, {"low-a", "low", secondRun}, {"unknown", "legacy", run},
	} {
		if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observations(tenant_id,run_id,observation_id,created_at,category,confidence,title,content) VALUES($1,$2,$3,'2026-12-01T12:00:00Z'::timestamptz + CASE $4 WHEN 'high' THEN interval '0 hour' WHEN 'medium' THEN interval '1 hour' ELSE interval '2 hour' END,'coverage_gap',$4,$3,'{}')`, tenant, item.run, item.id, item.confidence); err != nil {
			t.Fatal(err)
		}
	}
	repo := store.NewAdaptationRepository(db)
	values := url.Values{"limit": {"2"}, "order": {"confidence_desc"}}
	type observationRow struct {
		ID         string `json:"observation_id"`
		Run        string `json:"run_id"`
		Confidence string `json:"confidence"`
	}
	var collected []observationRow
	for pageNumber := 0; pageNumber < 10; pageNumber++ {
		filter, err := a.ParseFilter(tenant, "observations", values)
		if err != nil {
			t.Fatal(err)
		}
		page, err := repo.List(ctx, tenant, filter)
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range page.Items {
			var row observationRow
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			collected = append(collected, row)
		}
		if !page.Pagination.HasMore {
			break
		}
		values.Set("cursor", page.Pagination.NextCursor)
	}
	if len(collected) != 9 {
		t.Fatalf("pagination lost or duplicated rows: %+v", collected)
	}
	seen := map[string]bool{}
	previous := 4
	for _, row := range collected {
		rank := a.ConfidenceRank(row.Confidence)
		if rank > previous || seen[row.ID] {
			t.Fatalf("incorrect confidence pagination: %+v", collected)
		}
		previous = rank
		seen[row.ID] = true
	}
	// Confirm descending stable ordering among rows with identical timestamps.
	positions := map[string]int{}
	for index, row := range collected {
		positions[row.ID] = index
	}
	if positions["high-b"] > positions["high-a"] || positions["medium-b"] > positions["medium-a"] {
		t.Fatal("tie ordering is not deterministic")
	}
	values.Del("cursor")
	values.Set("run_id", run)
	values.Set("limit", "100")
	filter, err := a.ParseFilter(tenant, "observations", values)
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := repo.List(ctx, tenant, filter)
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped.Items) != 7 {
		t.Fatalf("run filter: %d", len(scoped.Items))
	}
	for _, raw := range scoped.Items {
		var row observationRow
		_ = json.Unmarshal(raw, &row)
		if row.Run != run {
			t.Fatal("another run leaked")
		}
	}
	foreignFilter, err := a.ParseFilter(foreign, "observations", url.Values{"order": {"confidence_desc"}, "limit": {"100"}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := repo.List(ctx, foreign, foreignFilter)
	if err != nil || len(other.Items) != 1 {
		t.Fatalf("tenant isolation: %v %d", err, len(other.Items))
	}
	// Verify the ordering indexes against a thirty-day, 14,400-finding history.
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status) SELECT $1,md5('confidence-history-'||n)::uuid,now()-interval '1 hour',now(),'collected' FROM generate_series(0,719)n`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observations(tenant_id,run_id,observation_id,created_at,category,confidence,title,content) SELECT $1,CASE WHEN n<=20 THEN $2::uuid ELSE md5('confidence-history-'||((n-1)/20))::uuid END,'bulk-'||n,now()-n*interval '3 minutes','coverage_gap',CASE n%3 WHEN 0 THEN 'high' WHEN 1 THEN 'medium' ELSE 'low' END,'Synthetic finding','{}' FROM generate_series(1,14400)n`, tenant, run); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(ctx, `ANALYZE core.adaptation_observations`); err != nil {
		t.Fatal(err)
	}
	for _, query := range []struct{ name, where, index string }{
		{"tenant", "tenant_id=$1", "adaptation_observations_confidence_page_idx"},
		{"run", "tenant_id=$1 AND run_id=$2", "adaptation_observations_confidence_run_idx"},
	} {
		args := []any{tenant}
		if query.name == "run" {
			args = append(args, run)
		}
		rows, err := db.Query(ctx, `EXPLAIN (ANALYZE,BUFFERS) SELECT observation_id FROM core.adaptation_observations WHERE `+query.where+` ORDER BY (CASE confidence WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) DESC,created_at DESC,run_id DESC,observation_id DESC LIMIT 25`, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&plan, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		t.Log(query.name + " confidence page:\n" + plan.String())
		if !strings.Contains(plan.String(), query.index) || strings.Contains(plan.String(), "Sort") {
			t.Fatalf("ordering did not use its index: %s", plan.String())
		}
	}
	// Each concurrent-index migration can be rolled back and reapplied alone.
	for _, number := range []string{"000032_adaptation_confidence_run", "000031_adaptation_confidence_page"} {
		for _, direction := range []string{"down", "up"} {
			raw, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", number+"."+direction+".sql"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, string(raw)); err != nil {
				t.Fatalf("%s %s: %v", number, direction, err)
			}
		}
	}
}

func TestAdaptationDisplayNamesAreCapturedAndTenantScoped(t *testing.T) {
	db := assistTestDB(t)
	tenant, run, proposal, ctx := assistSeed(t, db)
	foreign, _, _, _ := assistSeed(t, db)
	reviewer, outsider := uuid.NewString(), uuid.NewString()
	for _, row := range []struct{ id, name, tenant string }{{reviewer, "Ama Mensah", tenant}, {outsider, "Private foreign reviewer", foreign}} {
		if _, err := db.Exec(ctx, `INSERT INTO identity.users(id,display_name) VALUES($1,$2); `, row.id, row.name); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO identity.memberships(tenant_id,user_id) VALUES($1,$2)`, row.tenant, row.id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_feedback(tenant_id,id,proposal_id,revision,actor_id,action,reason_code,explanation) VALUES($1,$2,$3,1,$4,'reject','scope','Fixture')`, tenant, uuid.NewString(), proposal, row.id); err != nil {
			t.Fatal(err)
		}
	}
	repo := store.NewAdaptationRepository(db)
	feedback, err := repo.List(ctx, tenant, a.Filter{Kind: "feedback", ProposalID: proposal, Limit: 25, Values: url.Values{}})
	if err != nil {
		t.Fatal(err)
	}
	encodedFeedback, _ := json.Marshal(feedback.Items)
	rendered := string(encodedFeedback)
	if !strings.Contains(rendered, "Ama Mensah") || strings.Contains(rendered, "Private foreign reviewer") {
		t.Fatalf("tenant actor projection: %s", rendered)
	}
	entity := uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observations(tenant_id,run_id,observation_id,created_at,category,confidence,title,content)
 VALUES($1,$2,'named-customer',now(),'coverage_gap','high','Review customer activity',jsonb_build_object('relevant_entities',jsonb_build_array(
 jsonb_build_object('entity_type','customer','id',$3::text,'source_field','fields.customer_id','evidence_ids',jsonb_build_array('decision:caption')),
 jsonb_build_object('entity_type','customer','id','different-customer','source_field','fields.customer_id','evidence_ids',jsonb_build_array('decision:caption')))))`, tenant, run, entity); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observation_evidence(tenant_id,run_id,observation_id,evidence_id,explanation,record)
 VALUES($1,$2,'named-customer','decision:caption','Captured customer',jsonb_build_object('source_type','decision','transaction_id','payment-one','request_body',jsonb_build_object('fields',jsonb_build_object('customer_id',$3::text,'customer_name','Abena Owusu','amount',9000,'currency','GHS'))))`, tenant, run, entity); err != nil {
		t.Fatal(err)
	}
	raw, err := repo.Detail(ctx, tenant, a.Filter{Kind: "observation", RunID: run, ObservationID: "named-customer"})
	if err != nil {
		t.Fatal(err)
	}
	var observation struct {
		Relevant []struct {
			ID   string `json:"id"`
			Name string `json:"display_name"`
		} `json:"relevant_entities"`
	}
	if err = json.Unmarshal(raw, &observation); err != nil {
		t.Fatal(err)
	}
	if observation.Relevant[0].Name != "Abena Owusu" || observation.Relevant[1].Name != "" {
		t.Fatalf("unverified caption: %s", raw)
	}
	evidence, err := repo.Detail(ctx, tenant, a.Filter{Kind: "evidence", RunID: run, ObservationID: "named-customer"})
	if err != nil || !strings.Contains(string(evidence), `"amount": 9000`) || strings.Contains(string(evidence), "request_body") {
		t.Fatalf("bounded display metadata: %s %v", evidence, err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observation_entities VALUES($1,$2,'named-customer','customer',$3)`, tenant, run, entity); err != nil {
		t.Fatal(err)
	}
	choices, err := repo.Detail(ctx, tenant, a.Filter{Kind: "reference_options", Values: url.Values{"kind": {"entity"}, "run_id": {run}}})
	if err != nil || !strings.Contains(string(choices), "Abena Owusu") {
		t.Fatalf("captured option caption: %s %v", choices, err)
	}
	if _, err = repo.Detail(ctx, foreign, a.Filter{Kind: "observation", RunID: run, ObservationID: "named-customer"}); err == nil {
		t.Fatal("cross-tenant observation was exposed")
	}
}

func TestAdaptationReferenceOptionsArePagedAndScoped(t *testing.T) {
	db := assistTestDB(t)
	tenant, run, _, ctx := assistSeed(t, db)
	foreign, _, _, _ := assistSeed(t, db)
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_observation_entities(tenant_id,run_id,observation_id,entity_type,entity_id)
 SELECT $1,$2,'obs-one','customer','customer-'||lpad(n::text,5,'0') FROM generate_series(1,10000)n`, tenant, run); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "ANALYZE core.adaptation_observation_entities"); err != nil {
		t.Fatal(err)
	}
	planRows, err := db.Query(ctx, `EXPLAIN (ANALYZE,BUFFERS) SELECT DISTINCT entity_type,entity_id FROM core.adaptation_observation_entities WHERE tenant_id=$1 AND (entity_type,entity_id)>('','') ORDER BY entity_type,entity_id LIMIT 26`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	plan := ""
	for planRows.Next() {
		var line string
		if err = planRows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan += line + "\n"
	}
	err = planRows.Err()
	planRows.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "adaptation_entities_lookup_idx") {
		t.Fatalf("unindexed option page: %s", plan)
	}
	t.Logf("10,000-entity option page:\n%s", plan)
	repo := store.NewAdaptationRepository(db)
	f := a.Filter{Kind: "reference_options", Values: url.Values{"kind": {"entity"}, "run_id": {run}}}
	raw, err := repo.Detail(ctx, tenant, f)
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Options   []struct{ ID, Label, Type string }
		More      bool   `json:"has_more"`
		After     string `json:"after_id"`
		AfterType string `json:"after_type"`
	}
	if err = json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Options) != 25 || !page.More || !strings.Contains(page.Options[0].Label, "Repeated 9000") {
		t.Fatalf("option page: %s", raw)
	}
	first := page.Options[0].ID
	f.Values.Set("after_id", page.After)
	f.Values.Set("after_type", page.AfterType)
	raw, err = repo.Detail(ctx, tenant, f)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Options) != 25 || page.Options[0].ID == first {
		t.Fatalf("repeated option page: %s", raw)
	}
	raw, err = repo.Detail(ctx, foreign, f)
	if err != nil || strings.Contains(string(raw), "customer-") {
		t.Fatalf("foreign options: %s %v", raw, err)
	}
	f.Values.Set("kind", "scenario")
	f.Values.Del("after_id")
	f.Values.Del("after_type")
	if _, err = repo.Detail(ctx, tenant, f); err != nil {
		t.Fatal(err)
	}
}
