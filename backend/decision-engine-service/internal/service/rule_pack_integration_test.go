package service

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/rulepacks"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func rulePackServices(t *testing.T, db *pgxpool.Pool, p *rulepacks.Pack) (RulePackService, AdaptationSetupService, map[string]string) {
	t.Helper()
	model, roles := rulePackReferenceModel(p, false)
	// A nanosecond cache: production caches definition reads (including "not
	// found") for 10 s, so a scenario apply right after creating definitions
	// may be refused as not ready until then; the test does not wait.
	stats := store.NewStatisticsReader(db, time.Nanosecond)
	validator := NewValidationService(rulePackModelReader{model}, nil, nil, nil)
	validator.SetStatisticsReaders(stats, stats)
	tx := store.NewTransactionManager(db)
	return RulePackService{Tx: tx, Validator: validator}, AdaptationSetupService{Tx: tx, Validator: validator}, roles
}

func rulePackImportCommand(p *rulepacks.Pack, roles map[string]string) RulePackImportCommand {
	var rules []rulepacks.RuleChoice
	for _, r := range p.Rules {
		rules = append(rules, rulepacks.RuleChoice{ID: r.ID})
	}
	return RulePackImportCommand{PackVersion: p.Version, Selection: rulepacks.Selection{ObjectType: rulePackTable, Roles: roles, Rules: rules}}
}

var rulePackCaps = []string{"scenarios:read", "scenarios:write", "adaptation:read", "adaptation:review", "adaptation:approve", "lists:write"}

func TestRulePackImportReviewAndApply(t *testing.T) {
	db := assistTestDB(t)
	tenant := seedSetupTenant(t, db)
	p, _, err := rulepacks.Find("payouts-disbursements")
	if err != nil || p == nil {
		t.Fatalf("pack: %v", err)
	}
	packs, setup, roles := rulePackServices(t, db, p)
	ctx := setupCtx(tenant, rulePackCaps...)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := db.Exec(context.Background(), sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	// AI Assist model calls are off for this tenant (no settings row): the
	// import makes no model call, so it is not gated.
	var settings int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM core.adaptation_tenant_settings WHERE tenant_id=$1`, tenant).Scan(&settings); err != nil || settings != 0 {
		t.Fatalf("settings: %d %v", settings, err)
	}
	cmd := rulePackImportCommand(p, roles)
	key := uuid.NewString()
	first, created, err := packs.Import(ctx, tenant, p.ID, key, cmd)
	if err != nil || !created {
		t.Fatalf("import: %v", err)
	}
	var result struct {
		ProposalID string            `json:"proposal_id"`
		Generator  map[string]string `json:"generator"`
		Rules      int               `json:"rules"`
	}
	if err = json.Unmarshal(first, &result); err != nil || result.Rules != len(p.Rules) || result.Generator["provider"] != "none" || result.Generator["model"] != p.Generator() {
		t.Fatalf("import result: %s %v", first, err)
	}
	proposal := result.ProposalID
	// Idempotency: same key and body replays; another body under the key is refused.
	again, created, err := packs.Import(ctx, tenant, p.ID, key, cmd)
	if err != nil || created || setupJSON(again) != setupJSON(first) {
		t.Fatalf("replay: %s %v %v", again, created, err)
	}
	changed := cmd
	changed.Rules = changed.Rules[:1]
	if _, _, err = packs.Import(ctx, tenant, p.ID, key, changed); adaptationErrorCode(err) != "review_conflict" {
		t.Fatalf("key reuse: %v", err)
	}
	stale := cmd
	stale.PackVersion = p.Version + 1
	if _, _, err = packs.Import(ctx, tenant, p.ID, uuid.NewString(), stale); adaptationErrorCode(err) != "rule_pack_version_changed" {
		t.Fatalf("stale version: %v", err)
	}
	var source, provider, model string
	var runNull bool
	if err = db.QueryRow(ctx, `SELECT x.source,x.run_id IS NULL,r.generator_provider,r.generator_model FROM core.adaptation_proposals x
		JOIN core.adaptation_proposal_revisions r ON r.tenant_id=x.tenant_id AND r.proposal_id=x.id WHERE x.tenant_id=$1 AND x.id=$2`, tenant, proposal).
		Scan(&source, &runNull, &provider, &model); err != nil || source != "rule_pack" || !runNull || provider != "none" || model != p.Generator() {
		t.Fatalf("stored proposal: %s %v %s %s %v", source, runNull, provider, model, err)
	}
	// Imports stay out of AI Assist lists and counts but are readable in detail.
	repo := store.NewAdaptationRepository(db)
	page, err := repo.List(ctx, tenant, a.Filter{Kind: "proposals", Limit: 25, Values: url.Values{}})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("AI Assist proposal list: %s %v", page.Items, err)
	}
	summaryRaw, err := repo.Detail(ctx, tenant, a.Filter{Kind: "summary", Values: url.Values{}})
	if err != nil || !strings.Contains(setupJSON(summaryRaw), `"pending_proposals":0`) {
		t.Fatalf("summary: %s %v", summaryRaw, err)
	}
	detail, err := repo.Detail(ctx, tenant, a.Filter{Kind: "proposal", ProposalID: proposal})
	if err != nil || !strings.Contains(setupJSON(detail), `"source":"rule_pack"`) || !strings.Contains(string(detail), RulePackNotice[:40]) {
		t.Fatalf("detail: %v", err)
	}
	imports, err := packs.ListImports(ctx, tenant, "", 10)
	if err != nil || len(imports.Items) != 1 || imports.Items[0].PackID != p.ID || imports.Items[0].Generator != p.Generator() {
		t.Fatalf("imports: %+v %v", imports, err)
	}
	// Tenant isolation.
	other := seedSetupTenant(t, db)
	otherCtx := setupCtx(other, rulePackCaps...)
	if list, e := packs.ListImports(otherCtx, other, "", 10); e != nil || len(list.Items) != 0 {
		t.Fatalf("other tenant imports: %+v %v", list, e)
	}
	if _, e := setup.Decide(otherCtx, other, proposal, "scenario", uuid.NewString(), a.SetupDecision{Revision: 1, Decision: "accept"}); adaptationErrorCode(e) != "not_found" {
		t.Fatalf("cross-tenant decision: %v", e)
	}
	if _, _, e := packs.Import(otherCtx, tenant, p.ID, uuid.NewString(), cmd); e == nil {
		t.Fatal("principal of another tenant imported")
	}
	if _, _, e := packs.Import(setupCtx(tenant, "scenarios:write"), tenant, p.ID, uuid.NewString(), cmd); e == nil {
		t.Fatal("import without adaptation:read")
	}
	// Review: accept every item.
	raw, err := repo.Detail(ctx, tenant, a.Filter{Kind: "proposal", ProposalID: proposal})
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(raw, &stored)
	content, err := a.ParseSetupContent(stored.Content)
	if err != nil {
		t.Fatal(err)
	}
	if len(content.Definitions) != 2 || len(content.RulePack.Lists) != 2 {
		t.Fatalf("content: %d definitions, %d lists", len(content.Definitions), len(content.RulePack.Lists))
	}
	for _, item := range content.Items() {
		if _, e := setup.Decide(ctx, tenant, proposal, item.ItemID, uuid.NewString(), a.SetupDecision{Revision: 1, Decision: "accept"}); e != nil {
			t.Fatalf("accept %s: %v", item.ItemID, e)
		}
	}
	apply := func(c context.Context, section string) (json.RawMessage, error) {
		out, _, e := setup.Apply(c, tenant, proposal, uuid.NewString(), a.SetupApply{Revision: 1, Section: section})
		return out, e
	}
	if _, err = apply(ctx, a.ApplyScenario); adaptationErrorCode(err) != "dependencies_not_applied" {
		t.Fatalf("scenario before definitions: %v", err)
	}
	if raw, err = apply(ctx, a.ApplyDefinitions); err != nil || !strings.Contains(setupJSON(raw), `"outcome":"missing"`) {
		t.Fatalf("definitions before ingestion: %s %v", raw, err)
	}
	// The reviewer creates the definitions through ingestion (simulated
	// here by ingestion's own tables); recording then finds them.
	var profile, set a.SetupDefinition
	for _, d := range content.Definitions {
		if d.Kind == "profile" {
			profile = d
		} else {
			set = d
		}
	}
	rollup := uuid.NewString()
	exec(`INSERT INTO core_ingestion.rollup_definitions(tenant_id,id,table_name,group_field,time_field,value_field,value_type,model_version,status,purpose)
		VALUES($1,$2,$3,$4,$5,$6,'float','rev-1','ready','profile')`, tenant, rollup, rulePackTable, profile.EntityField, *profile.TimeField, profile.ValueField)
	exec(`INSERT INTO core_ingestion.profile_definitions(tenant_id,definition_id,name,scope,value_window_days,hourly_window_days,cap_quantile,min_samples)
		VALUES($1,$2,$3,'entity',30,30,0.999,30)`, tenant, rollup, profile.Name)
	exec(`INSERT INTO core_ingestion.seen_value_definitions (tenant_id,id,name,table_name,entity_field,value_field,cardinality_cap,retention_days,model_version,status,coverage_start_at)
		VALUES($1,$2,$3,$4,$5,$6,5000,400,'rev-1','active',now())`, tenant, uuid.NewString(), set.Name, rulePackTable, set.EntityField, set.ValueField)
	if raw, err = apply(ctx, a.ApplyDefinitions); err != nil || strings.Count(setupJSON(raw), `"outcome":"applied"`) != 2 {
		t.Fatalf("definitions: %s %v", raw, err)
	}
	// Lists need lists:write; one list already exists (another case).
	noLists := setupCtx(tenant, "scenarios:read", "scenarios:write", "adaptation:read", "adaptation:review", "adaptation:approve")
	if _, err = apply(noLists, a.ApplyScenario); err == nil || adaptationErrorCode(err) != "authorization_denied" {
		t.Fatalf("scenario without lists:write: %v", err)
	}
	existing := content.RulePack.Lists[0].Name
	exec(`INSERT INTO core.custom_lists(id,tenant_id,name,description,kind,created_at,updated_at) VALUES($1,$2,$3,'kept','generic_text',now(),now())`, uuid.NewString(), tenant, strings.ToUpper(existing))
	key = uuid.NewString()
	raw, created, err = setup.Apply(ctx, tenant, proposal, key, a.SetupApply{Revision: 1, Section: a.ApplyScenario})
	if err != nil || !created {
		t.Fatalf("scenario: %s %v", raw, err)
	}
	body := setupJSON(raw)
	if !strings.Contains(body, `"proposal_status":"approved"`) || strings.Count(body, `"outcome":"created"`) != 1 || strings.Count(body, `"outcome":"existing"`) != 1 {
		t.Fatalf("scenario result: %s", body)
	}
	replay, created, err := setup.Apply(ctx, tenant, proposal, key, a.SetupApply{Revision: 1, Section: a.ApplyScenario})
	if err != nil || created || setupJSON(replay) != body {
		t.Fatalf("apply replay: %s %v", replay, err)
	}
	var lists, entries, drafts, kept int
	if err = db.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE description='kept'),
		(SELECT count(*) FROM core.custom_list_entries e WHERE e.tenant_id=$1),
		(SELECT count(*) FROM core.scenario_iterations i WHERE i.tenant_id=$1 AND i.status::text='draft')
		FROM core.custom_lists WHERE tenant_id=$1`, tenant).Scan(&lists, &kept, &entries, &drafts); err != nil || lists != 2 || kept != 1 || entries != 0 || drafts != 1 {
		t.Fatalf("lists=%d kept=%d entries=%d drafts=%d %v", lists, kept, entries, drafts, err)
	}
	var published int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM core.scenarios WHERE tenant_id=$1 AND live_iteration_id IS NOT NULL`, tenant).Scan(&published); err != nil || published != 0 {
		t.Fatalf("nothing may be published: %d %v", published, err)
	}
}

func TestRulePackImportRecordsUnavailableRules(t *testing.T) {
	db := assistTestDB(t)
	tenant := seedSetupTenant(t, db)
	p, _, _ := rulepacks.Find("payouts-disbursements")
	packs, _, roles := rulePackServices(t, db, p)
	ctx := setupCtx(tenant, rulePackCaps...)
	roles["batch"], roles["funding_account"], roles["balance_before"] = "", "", ""
	raw, _, err := packs.Import(ctx, tenant, p.ID, uuid.NewString(), rulePackImportCommand(p, roles))
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		ProposalID string `json:"proposal_id"`
	}
	_ = json.Unmarshal(raw, &result)
	var content json.RawMessage
	if err = db.QueryRow(ctx, `SELECT content FROM core.adaptation_proposal_revisions WHERE tenant_id=$1 AND proposal_id=$2`, tenant, result.ProposalID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	parsed, err := a.ParseSetupContent(content)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := map[string]a.SetupUnavailableRule{}
	for _, r := range parsed.RulePack.Unavailable {
		unavailable[r.RuleID] = r
	}
	for _, id := range []string{"batch_exceeds_balance", "account_drains_shared_funding"} {
		if r, ok := unavailable[id]; !ok || r.Reason == "" || len(r.MissingRoles) == 0 {
			t.Fatalf("%s should be recorded unavailable with a reason: %+v", id, parsed.RulePack.Unavailable)
		}
	}
	for _, r := range parsed.Scenario.Rules {
		if _, bad := unavailable[strings.TrimPrefix(r.ItemID, "rule_")]; bad {
			t.Fatalf("unavailable rule stored as an item: %s", r.ItemID)
		}
	}
	// Nothing selectable: the import is refused rather than storing an empty scenario.
	none := rulePackImportCommand(p, map[string]string{"event_time": roles["event_time"]})
	none.Rules = nil
	if _, _, err = packs.Import(ctx, tenant, p.ID, uuid.NewString(), none); adaptationErrorCode(err) != "rule_pack_invalid" {
		t.Fatalf("import without available rules: %v", err)
	}
}

func TestRulePackMigrationRollbackRefusesImports(t *testing.T) {
	db := assistTestDB(t)
	ctx := context.Background()
	matches, err := filepath.Glob(filepath.Join("..", "migrations", "metadata", "*_rule_pack_imports.*.sql"))
	if err != nil || len(matches) != 2 {
		t.Fatalf("rule pack migration files: %v %v", matches, err)
	}
	read := func(direction string) string {
		for _, m := range matches {
			if strings.HasSuffix(m, "."+direction+".sql") {
				raw, e := os.ReadFile(m)
				if e != nil {
					t.Fatal(e)
				}
				return string(raw)
			}
		}
		t.Fatalf("no %s migration", direction)
		return ""
	}
	for _, direction := range []string{"down", "up", "down", "up"} {
		if _, err = db.Exec(ctx, read(direction)); err != nil {
			t.Fatalf("%s on empty state: %v", direction, err)
		}
	}
	tenant := seedSetupTenant(t, db)
	if _, err = db.Exec(ctx, `INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES($1,$2,NULL,$3)`, tenant, uuid.NewString(), strings.Repeat("b", 64)); err == nil {
		t.Fatal("a model proposal without a run was accepted")
	}
	p, _, _ := rulepacks.Find("collections-amount-anomalies")
	packs, _, roles := rulePackServices(t, db, p)
	if _, _, err = packs.Import(setupCtx(tenant, rulePackCaps...), tenant, p.ID, uuid.NewString(), rulePackImportCommand(p, roles)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, read("down")); err == nil || !strings.Contains(err.Error(), "Preserve rule-pack import proposals") {
		t.Fatalf("populated rollback: %v", err)
	}
}
