package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// setupContent is a tenant_setup suggestion as the worker stores it: two
// proposed definitions, a feature set (one feature reads a proposed profile)
// and a scenario (one rule reads the same profile).
func setupContent() string {
	def := "def-amount"
	dep := `[{"kind":"profile","name":"acct_amount","source":"proposed","item_id":"` + def + `"}]`
	payload := `{\"function\":\"Payload\",\"children\":[{\"constant\":\"amount\"}]}`
	z := `{\"function\":\"z_score\",\"named_children\":{\"value\":` + payload + `,\"profile\":{\"constant\":\"acct_amount\"}}}`
	return `{"kind":"tenant_setup","title":"Tenant setup suggestion","object_type":"transactions","summary":"Fixture",
 "definitions":[
  {"item_id":"def-amount","kind":"profile","name":"acct_amount","table_name":"transactions","entity_field":"account_id","time_field":"created_at","value_field":"amount","partition_field":null,"segment_field":null,"value_window_days":null,"min_samples":null,"cardinality_cap":null,"retention_days":null,"reason":"Amount baseline per account","fraud_pattern":"account takeover"},
  {"item_id":"def-channel","kind":"seen_value_set","name":"acct_channel","table_name":"transactions","entity_field":"account_id","time_field":null,"value_field":"channel","partition_field":null,"segment_field":null,"value_window_days":null,"min_samples":null,"cardinality_cap":null,"retention_days":null,"reason":"New channel per account","fraud_pattern":"account takeover"}],
 "feature_set":{"item_id":"feature_set","name":"setup_payments","object_type":"transactions","description":"Suggested features","reason":"Starter model",
  "features":[
   {"item_id":"feat-amount","name":"amount","kind":"numeric","expression_json":"` + payload + `","categories":[],"impute":0,"missing_indicator":true,"reason":"Raw amount","depends_on":[]},
   {"item_id":"feat-z","name":"amount_z","kind":"numeric","expression_json":"` + z + `","categories":[],"impute":0,"missing_indicator":false,"reason":"Deviation from the account","depends_on":` + dep + `}]},
 "scenario":{"item_id":"scenario","title":"Starter payments scenario","object_type":"transactions","description":"Suggested starter","trigger_formula_json":"{\"constant\":true}",
  "score_review_threshold":20,"score_block_and_review_threshold":50,"score_decline_threshold":80,"threshold_reason":"Provisional","depends_on":[],
  "rules":[
   {"item_id":"rule-large","name":"Large amount","description":"Amount above 1000","formula_json":"{\"function\":\"gt\",\"children\":[` + payload + `,{\"constant\":1000}]}","score_modifier":25,"reason":"Large transfers","fraud_pattern":"cash-out","depends_on":[]},
   {"item_id":"rule-z","name":"Unusual for account","description":"z above 3","formula_json":"{\"function\":\"gt\",\"children\":[` + z + `,{\"constant\":3}]}","score_modifier":30,"reason":"Deviation","fraud_pattern":"account takeover","depends_on":` + dep + `}]}}`
}

func seedSetupProposal(t *testing.T, db *pgxpool.Pool, tenant string) string {
	t.Helper()
	ctx := context.Background()
	run, proposal := uuid.NewString(), uuid.NewString()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status,mode) VALUES($1,$2,now()-interval '7 days',now(),'running','setup')`, []any{tenant, run}},
		{`INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES($1,$2,$3,$4)`, []any{tenant, proposal, run, strings.Repeat("a", 32) + strings.ReplaceAll(proposal, "-", "")}},
		{`INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation,generator_provider,generator_model) VALUES($1,$2,1,$3,'{"valid":true}','replay','fixture-model')`, []any{tenant, proposal, setupContent()}},
	} {
		if _, e := db.Exec(ctx, stmt.sql, stmt.args...); e != nil {
			t.Fatal(e)
		}
	}
	return proposal
}

func setupCtx(tenant string, caps ...string) context.Context {
	m := map[string]bool{}
	for _, c := range caps {
		m[c] = true
	}
	return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalUser, Subject: uuid.NewString(), TenantID: uuid.MustParse(tenant),
		SessionID: uuid.New(), AuthzVersion: 1, Capabilities: m})
}

// norm re-encodes JSON (jsonb replays use a different spacing and key order).
func setupJSON(raw []byte) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func adaptationErrorCode(err error) string {
	var e *a.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func seedSetupTenant(t *testing.T, db *pgxpool.Pool) string {
	tenant := uuid.NewString()
	if _, e := db.Exec(context.Background(), `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Setup',$2,'active',now(),now())`, tenant, "setup_"+strings.ReplaceAll(tenant, "-", "")); e != nil {
		t.Fatal(e)
	}
	return tenant
}

func TestSetupRunRequestModeAndKillSwitch(t *testing.T) {
	db := assistTestDB(t)
	tenant := seedSetupTenant(t, db)
	ctx := setupCtx(tenant, "adaptation:read", "adaptation:run", "adaptation:approve", SettingsChangeCapability)
	runs := AdaptationRunService{Tx: store.NewTransactionManager(db)}
	settings := AdaptationSettingsService{Tx: store.NewTransactionManager(db)}
	key := uuid.NewString()
	setup := a.RunRequestCommand{Mode: a.ModeSetup, Description: "  Marketplace payouts to sellers  "}
	if _, err := runs.Request(ctx, tenant, key, setup); adaptationErrorCode(err) != "model_calls_disabled" {
		t.Fatalf("setup request before opt-in: %v", err)
	}
	off, on, zero, one, two := false, true, 0, 1, 2
	if _, err := settings.Put(ctx, tenant, SettingsCommand{ModelCallsEnabled: &on, ExpectedVersion: &zero}); err != nil {
		t.Fatal(err)
	}
	first, err := runs.Request(ctx, tenant, key, setup)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(first), "Marketplace") || !strings.Contains(setupJSON(first), `"mode":"setup"`) {
		t.Fatalf("request echo: %s", first)
	}
	replay, err := runs.Request(ctx, tenant, key, a.RunRequestCommand{Mode: a.ModeSetup, Description: "Marketplace payouts to sellers"})
	if err != nil || setupJSON(replay) != setupJSON(first) {
		t.Fatalf("replay: %s %v", replay, err)
	}
	if _, err = runs.Request(ctx, tenant, key, a.RunRequestCommand{Mode: a.ModeSetup, Description: "other"}); adaptationErrorCode(err) != "idempotency_conflict" {
		t.Fatalf("changed description under one key: %v", err)
	}
	if _, err = runs.Request(ctx, tenant, uuid.NewString(), a.RunRequestCommand{}); adaptationErrorCode(err) != "run_already_requested" {
		t.Fatalf("second active request across modes: %v", err)
	}
	var mode, description string
	if err = db.QueryRow(ctx, `SELECT mode,setup_description FROM core.adaptation_run_requests WHERE tenant_id=$1`, tenant).Scan(&mode, &description); err != nil || mode != "setup" || description != "Marketplace payouts to sellers" {
		t.Fatalf("stored request: %s %q %v", mode, description, err)
	}
	repo := store.NewAdaptationRepository(db)
	page, err := repo.List(ctx, tenant, a.Filter{Kind: "run_requests", Limit: 25, Values: url.Values{"mode": {"setup"}}})
	if err != nil || len(page.Items) != 1 || strings.Contains(string(page.Items[0]), "Marketplace") || !strings.Contains(setupJSON(page.Items[0]), `"has_description":true`) {
		t.Fatalf("request list: %s %v", page.Items, err)
	}
	if _, err = repo.List(ctx, tenant, a.Filter{Kind: "runs", Limit: 25, Values: url.Values{"mode": {"bogus"}}}); err == nil {
		t.Fatal("invalid mode filter accepted")
	}
	if _, err = db.Exec(ctx, `UPDATE core.adaptation_run_requests SET status='failed',finished_at=now() WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	raw, err := settings.Get(ctx, tenant)
	if err != nil || !strings.Contains(setupJSON(raw), `"model_calls_enabled":true`) || !strings.Contains(setupJSON(raw), `"version":1`) {
		t.Fatalf("enabled settings: %s %v", raw, err)
	}
	if raw, err = settings.Put(ctx, tenant, SettingsCommand{ModelCallsEnabled: &off, Reason: "Pending DPA review", ExpectedVersion: &one}); err != nil || !strings.Contains(setupJSON(raw), `"version":2`) {
		t.Fatalf("disable: %s %v", raw, err)
	}
	if _, err = settings.Put(ctx, tenant, SettingsCommand{ModelCallsEnabled: &off, ExpectedVersion: &one}); adaptationErrorCode(err) != "review_conflict" {
		t.Fatalf("stale settings version: %v", err)
	}
	if _, err = runs.Request(ctx, tenant, uuid.NewString(), a.RunRequestCommand{Mode: a.ModeSetup}); adaptationErrorCode(err) != "model_calls_disabled" {
		t.Fatalf("kill switch: %v", err)
	}
	if _, err = settings.Put(ctx, tenant, SettingsCommand{ModelCallsEnabled: &on, ExpectedVersion: &two}); err != nil {
		t.Fatal(err)
	}
	if _, err = runs.Request(ctx, tenant, uuid.NewString(), a.RunRequestCommand{}); err != nil {
		t.Fatalf("re-enabled: %v", err)
	}
	if _, err = settings.Put(setupCtx(tenant, "adaptation:read", "adaptation:approve"), tenant, SettingsCommand{ModelCallsEnabled: &off, ExpectedVersion: &one}); err == nil {
		t.Fatal("settings change without " + SettingsChangeCapability)
	}
	if _, err = settings.Get(setupCtx(uuid.NewString(), "adaptation:read"), tenant); err == nil {
		t.Fatal("foreign tenant read settings")
	}
}

func setupServices(db *pgxpool.Pool) (AdaptationSetupService, store.AdaptationRepository) {
	models := &anomalyModelReader{}
	models.set(paymentsModel("rev-1", true))
	stats := store.NewStatisticsReader(db, 0)
	tx := store.NewTransactionManager(db)
	registry := store.NewAnomalyRegistry(db)
	anomalyService := AnomalyRegistryService{Tx: tx, Store: registry, Queries: registry, Model: models, IDs: uuidGeneratorForTest{}, Clock: wallClock{}}
	anomalyService.SetStatisticsReaders(stats, stats)
	validator := NewValidationService(models, nil, nil, nil)
	validator.SetStatisticsReaders(stats, stats)
	return AdaptationSetupService{Tx: tx, Validator: validator, FeatureSets: anomalyService}, store.NewAdaptationRepository(db)
}

func TestSetupItemReviewAndApply(t *testing.T) {
	db := assistTestDB(t)
	tenant := seedSetupTenant(t, db)
	proposal := seedSetupProposal(t, db, tenant)
	svc, repo := setupServices(db)
	ctx := setupCtx(tenant, "adaptation:read", "adaptation:review", "adaptation:approve", "scenarios:write", CapabilityAnomalyModelsWrite)
	decide := func(item, decision string, expected int) (json.RawMessage, error) {
		return svc.Decide(ctx, tenant, proposal, item, uuid.NewString(), a.SetupDecision{Revision: 1, Decision: decision, ExpectedVersion: expected})
	}
	apply := func(section string) (json.RawMessage, error) {
		raw, _, err := svc.Apply(ctx, tenant, proposal, uuid.NewString(), a.SetupApply{Revision: 1, Section: section})
		return raw, err
	}
	// Stale version, idempotent replay and key reuse.
	if _, err := decide("def-amount", "accept", 1); adaptationErrorCode(err) != "review_conflict" {
		t.Fatalf("stale expected version: %v", err)
	}
	key := uuid.NewString()
	cmd := a.SetupDecision{Revision: 1, Decision: "accept", ExpectedVersion: 0}
	first, err := svc.Decide(ctx, tenant, proposal, "def-amount", key, cmd)
	if err != nil {
		t.Fatal(err)
	}
	again, err := svc.Decide(ctx, tenant, proposal, "def-amount", key, cmd)
	if err != nil || setupJSON(first) != setupJSON(again) {
		t.Fatalf("replay: %s %v", again, err)
	}
	if _, err = svc.Decide(ctx, tenant, proposal, "def-channel", key, cmd); err == nil {
		t.Fatal("idempotency key reused for another item")
	}
	if _, err = decide("missing-item", "accept", 0); adaptationErrorCode(err) != "not_found" {
		t.Fatalf("unknown item: %v", err)
	}
	// Tenant isolation: another tenant's principal cannot see or change items.
	other := seedSetupTenant(t, db)
	if _, err = svc.Decide(setupCtx(other, "adaptation:read", "adaptation:review"), other, proposal, "def-channel", uuid.NewString(), cmd); adaptationErrorCode(err) != "not_found" {
		t.Fatalf("cross tenant decision: %v", err)
	}
	if _, err = repo.Detail(ctx, other, a.Filter{Kind: "proposal", ProposalID: proposal}); err == nil {
		t.Fatal("cross tenant detail")
	}
	for item, decision := range map[string]string{"def-channel": "reject", "feat-amount": "accept", "feat-z": "accept", "scenario": "accept", "rule-large": "accept", "rule-z": "accept"} {
		if _, err = decide(item, decision, 0); err != nil {
			t.Fatalf("%s: %v", item, err)
		}
	}
	// A feature reading a proposed, unapplied profile is blocked.
	if _, err = apply(a.ApplyFeatureSet); adaptationErrorCode(err) != "dependencies_not_applied" {
		t.Fatalf("unapplied dependency: %v", err)
	}
	// Definitions: missing until ingestion has it; mismatch when the name
	// belongs to a different definition; applied when it matches.
	raw, err := apply(a.ApplyDefinitions)
	if err != nil || !strings.Contains(setupJSON(raw), `"outcome":"missing"`) {
		t.Fatalf("missing definition: %s %v", raw, err)
	}
	rollup := uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := db.Exec(context.Background(), sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO core_ingestion.rollup_definitions(tenant_id,id,table_name,group_field,time_field,value_field,value_type,model_version,status,purpose)
		VALUES($1,$2,'transactions','hour','created_at','amount','float','rev-1','ready','profile')`, tenant, rollup)
	exec(`INSERT INTO core_ingestion.profile_definitions(tenant_id,definition_id,name,scope,value_window_days,hourly_window_days,cap_quantile,min_samples)
		VALUES($1,$2,'acct_amount','entity',90,30,0.999,20)`, tenant, rollup)
	if raw, err = apply(a.ApplyDefinitions); err != nil || !strings.Contains(setupJSON(raw), `"outcome":"mismatch"`) {
		t.Fatalf("mismatched definition: %s %v", raw, err)
	}
	exec(`UPDATE core_ingestion.rollup_definitions SET group_field='account_id' WHERE tenant_id=$1 AND id=$2`, tenant, rollup)
	if raw, err = apply(a.ApplyDefinitions); err != nil || !strings.Contains(setupJSON(raw), `"outcome":"applied"`) {
		t.Fatalf("applied definition: %s %v", raw, err)
	}
	if _, err = decide("def-amount", "reject", 2); adaptationErrorCode(err) != "item_applied" {
		t.Fatalf("applied item changed: %v", err)
	}
	if _, err = apply(a.ApplyDefinitions); adaptationErrorCode(err) != "nothing_to_apply" {
		t.Fatalf("nothing to apply: %v", err)
	}
	// Feature set through the real anomaly registry: a disabled version.
	if raw, err = apply(a.ApplyFeatureSet); err != nil {
		t.Fatalf("feature set: %s %v", raw, err)
	}
	var status, reason string
	if err = db.QueryRow(ctx, `SELECT status,status_reason FROM core.anomaly_feature_set_versions WHERE tenant_id=$1`, tenant).Scan(&status, &reason); err != nil || status != "disabled" || reason != SetupFeatureSetStatusReason {
		t.Fatalf("feature set version: %s %q %v", status, reason, err)
	}
	// Scenario: an unpublished draft; the live pointer is never set.
	if raw, err = apply(a.ApplyScenario); err != nil || !strings.Contains(setupJSON(raw), `"status":"draft"`) || !strings.Contains(setupJSON(raw), `"proposal_status":"approved"`) {
		t.Fatalf("scenario: %s %v", raw, err)
	}
	var drafts, live, rules, materialized int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.scenario_iterations WHERE tenant_id=$1 AND status='draft'`, tenant).Scan(&drafts)
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.scenarios WHERE tenant_id=$1 AND live_iteration_id IS NOT NULL`, tenant).Scan(&live)
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.rules WHERE tenant_id=$1`, tenant).Scan(&rules)
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.adaptation_draft_materializations WHERE tenant_id=$1 AND proposal_id=$2`, tenant, proposal).Scan(&materialized)
	if drafts != 1 || live != 0 || rules != 2 || materialized != 1 {
		t.Fatalf("draft effects: drafts=%d live=%d rules=%d materialized=%d", drafts, live, rules, materialized)
	}
	detail, err := repo.Detail(ctx, tenant, a.Filter{Kind: "proposal", ProposalID: proposal})
	if err != nil {
		t.Fatal(err)
	}
	var view struct {
		Status    string            `json:"status"`
		Generator map[string]string `json:"generator"`
		Setup     struct {
			Items []struct {
				ItemID      string         `json:"item_id"`
				Status      string         `json:"status"`
				ActorIDName string         `json:"actor_id_name"`
				Applied     map[string]any `json:"applied"`
			} `json:"items"`
			ScenarioDraft map[string]any `json:"scenario_draft"`
		} `json:"setup"`
	}
	if err = json.Unmarshal(detail, &view); err != nil {
		t.Fatal(err)
	}
	if view.Status != "approved" || view.Generator["provider"] != "replay" || len(view.Setup.Items) != 8 || view.Setup.ScenarioDraft == nil {
		t.Fatalf("detail: %s", detail)
	}
	for _, item := range view.Setup.Items {
		want := "applied"
		if item.ItemID == "def-channel" {
			want = "rejected"
		}
		if item.Status != want {
			t.Fatalf("item %s: %s", item.ItemID, item.Status)
		}
	}
	var events int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM core.adaptation_setup_item_events WHERE tenant_id=$1`, tenant).Scan(&events)
	if events != 14 { // 6 decisions (the feature set container has none) + 8 applies
		t.Fatalf("audit events: %d", events)
	}
	if _, e := db.Exec(ctx, `DELETE FROM core.adaptation_setup_item_events WHERE tenant_id=$1`, tenant); e == nil {
		t.Fatal("setup audit events are mutable")
	}
	// The whole-proposal commands do not apply to setup suggestions.
	review := AdaptationReviewService{Reader: repo, Tx: store.NewTransactionManager(db), Validator: svc.Validator}
	if _, _, err = review.Execute(ctx, tenant, proposal, uuid.NewString(), a.Command{Revision: 1, ExpectedReviewVersion: 1}, true); adaptationErrorCode(err) != "unsupported_proposal_kind" {
		t.Fatalf("approve-draft on setup: %v", err)
	}
}

func TestSetupApplyRequiresCapabilitiesAndRejectsAll(t *testing.T) {
	db := assistTestDB(t)
	tenant := seedSetupTenant(t, db)
	proposal := seedSetupProposal(t, db, tenant)
	svc, _ := setupServices(db)
	reviewer := setupCtx(tenant, "adaptation:read", "adaptation:review")
	if _, _, err := svc.Apply(reviewer, tenant, proposal, uuid.NewString(), a.SetupApply{Revision: 1, Section: a.ApplyScenario}); err == nil {
		t.Fatal("apply without adaptation:approve")
	}
	if _, err := svc.Decide(setupCtx(tenant, "adaptation:read"), tenant, proposal, "scenario", uuid.NewString(), a.SetupDecision{Revision: 1, Decision: "accept"}); err == nil {
		t.Fatal("decision without adaptation:review")
	}
	var last json.RawMessage
	if _, err := svc.Decide(reviewer, tenant, proposal, "feature_set", uuid.NewString(), a.SetupDecision{Revision: 1, Decision: "reject", Reason: "Container"}); adaptationErrorCode(err) != "invalid_request" {
		t.Fatalf("feature set container accepted a direct decision: %v", err)
	}
	for _, item := range []string{"def-amount", "def-channel", "feat-amount", "feat-z", "scenario", "rule-large", "rule-z"} {
		raw, err := svc.Decide(reviewer, tenant, proposal, item, uuid.NewString(), a.SetupDecision{Revision: 1, Decision: "reject", Reason: "Not for us"})
		if err != nil {
			t.Fatal(err)
		}
		last = raw
	}
	if !strings.Contains(setupJSON(last), `"proposal_status":"rejected"`) {
		t.Fatalf("all rejected: %s", last)
	}
	if _, err := svc.Decide(reviewer, tenant, proposal, "scenario", uuid.NewString(), a.SetupDecision{Revision: 1, Decision: "accept", ExpectedVersion: 1}); adaptationErrorCode(err) != "review_conflict" {
		t.Fatalf("closed suggestion accepted a decision: %v", err)
	}
}

func TestSetupMigrationRollbackRefusesPopulatedState(t *testing.T) {
	db := assistTestDB(t)
	ctx := context.Background()
	read := func(direction string) string {
		raw, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", "000055_adaptation_setup_assistant."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	optIn := func(direction string) string {
		raw, err := os.ReadFile(filepath.Join("..", "migrations", "metadata", "000056_adaptation_model_calls_opt_in."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	// 000056 depends on 000055's settings table, so it is rolled back first.
	if _, err := db.Exec(ctx, optIn("down")); err != nil {
		t.Fatalf("000056 down on empty state: %v", err)
	}
	for _, direction := range []string{"down", "up", "down", "up"} {
		if _, err := db.Exec(ctx, read(direction)); err != nil {
			t.Fatalf("%s on empty state: %v", direction, err)
		}
	}
	if _, err := db.Exec(ctx, optIn("up")); err != nil {
		t.Fatalf("000056 up: %v", err)
	}
	tenant := seedSetupTenant(t, db)
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,updated_by) VALUES($1,false,'fixture')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, read("down")); err == nil || !strings.Contains(err.Error(), "Preserve AI Assist setup") {
		t.Fatalf("populated rollback: %v", err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.adaptation_run_requests(tenant_id,id,requested_by,idempotency_key,mode,window_start,window_end) VALUES($1,$2,'x',$3,'setup',date_trunc('hour',now())-interval '1 hour',date_trunc('hour',now()))`, tenant, uuid.NewString(), uuid.NewString()); err == nil {
		t.Fatal("setup request with a review window accepted")
	}
}

func TestFeatureSetVersionCanStartDisabled(t *testing.T) {
	db := assistTestDB(t)
	tenant := seedSetupTenant(t, db)
	svc, _ := setupServices(db)
	creator := svc.FeatureSets
	ctx := setupCtx(tenant, CapabilityAnomalyModelsWrite)
	features := paymentsFeatures()[:2]
	if _, _, err := creator.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{Name: "fs_a", ObjectType: "transactions", Features: features, StatusReason: "no"}); err == nil {
		t.Fatal("status_reason accepted with an active status")
	}
	// Disabled versions are not evaluated, so they do not use the budget of
	// active versions per object type.
	for i := 0; i < 6; i++ {
		name := "fs_" + string(rune('a'+i))
		v, created, err := creator.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{Name: name, ObjectType: "transactions", Features: features,
			Status: "disabled", StatusReason: SetupFeatureSetStatusReason})
		if err != nil || !created || v.Status != "disabled" || v.StatusReason != SetupFeatureSetStatusReason {
			t.Fatalf("%s: %+v %v", name, v, err)
		}
	}
	// Identical content returns the existing version (idempotent apply).
	v, created, err := creator.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{Name: "fs_a", ObjectType: "transactions", Features: features,
		Status: "disabled", StatusReason: SetupFeatureSetStatusReason})
	if err != nil || created || v.Version != 1 {
		t.Fatalf("replay: %+v %v", v, err)
	}
	var active int
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_feature_set_versions WHERE tenant_id=$1 AND status IN ('collecting','serving')`, tenant).Scan(&active)
	if active != 0 {
		t.Fatalf("disabled versions became active: %d", active)
	}
}
