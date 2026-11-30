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
	_, e = db.Exec(ctx, `CREATE SCHEMA identity;CREATE TABLE identity.fixture_authority(allowed boolean);INSERT INTO identity.fixture_authority VALUES(true);CREATE FUNCTION identity.authorize_capability_v1(text,uuid,uuid,bigint,text,boolean) RETURNS boolean LANGUAGE sql AS 'SELECT allowed FROM identity.fixture_authority'`)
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
	result := `{"schema_version":4,"summary":"Fixture","proposals":[],"observations":[{"observation_id":"obs-one","title":"Repeated 9000 USD transfers","category":"suspicious_pattern","confidence":"medium","analysis":"Saved rule did not match repetition","relevant_entities":[{"entity_type":"customer","id":"customer-a"}],"evidence":[{"evidence_id":"decision:sample","explanation":"Recorded approval","record":{"source_type":"decision","object_type":"transactions","transaction_id":"txn-a","request_body":{"fields":{"amount":9000,"currency":"USD"}},"evaluation":{"outcome":"approve","score":0}}}]}]}`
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
