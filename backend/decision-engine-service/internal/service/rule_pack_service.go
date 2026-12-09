package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/rulepacks"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RulePackNotice is stored with every import and shown on its review page.
const RulePackNotice = "Generated from a starter rule pack, not by AI. The rules are fixed templates bound to the fields you mapped; they were validated against your data model, not tested on your traffic. Nothing is published: you review each item, then apply it as an unpublished scenario draft."

// Capabilities of the rule-pack routes. Importing creates a setup proposal
// that is reviewed with the AI Assist review capabilities, so the importer
// must also be able to read it.
const (
	RulePackReadCapability   = "scenarios:read"
	RulePackImportCapability = "scenarios:write"
)

// RulePackService serves the embedded starter rule packs: catalogue, a
// preview that binds a pack to the tenant's fields and validates it with the
// real validators, and an import that stores the result as a tenant setup
// proposal (source rule_pack, no model run, provider "none"). Review and
// apply are the AI Assist setup commands (AdaptationSetupService); model-call
// settings do not apply because no model is called.
type RulePackService struct {
	Tx        ports.TransactionManager
	Validator ValidationService
	Clock     func() time.Time
}

func (s RulePackService) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// RulePackSummary is one catalogue entry.
type RulePackSummary struct {
	ID          string `json:"id"`
	Version     int    `json:"version"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Generator   string `json:"generator"`
	Rules       int    `json:"rule_count"`
	Roles       int    `json:"role_count"`
	Definitions int    `json:"definition_count"`
	Lists       int    `json:"list_count"`
}

// RulePackRuleView describes one template rule without its formula.
type RulePackRuleView struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Description string                `json:"description"`
	Rationale   string                `json:"rationale"`
	Score       int                   `json:"score"`
	Parameters  []rulepacks.Parameter `json:"parameters"`
	Variants    []RulePackVariantView `json:"variants"`
}

// RulePackVariantView is one way a rule can be built and what it needs.
type RulePackVariantView struct {
	Note        string   `json:"note,omitempty"`
	Roles       []string `json:"roles"`
	Definitions []string `json:"definitions"`
	Lists       []string `json:"lists"`
}

// RulePackDetail is a pack with the tenant's candidate tables.
type RulePackDetail struct {
	RulePackSummary
	Description string                      `json:"description"`
	Roles       []rulepacks.Role            `json:"roles"`
	Parameters  []rulepacks.Parameter       `json:"parameters"`
	Definitions []rulepacks.Definition      `json:"definitions"`
	Lists       []rulepacks.List            `json:"lists"`
	Scenario    RulePackScenarioView        `json:"scenario"`
	RulesDetail []RulePackRuleView          `json:"rules"`
	Limitations []string                    `json:"limitations"`
	Tables      []rulepacks.TableSuggestion `json:"tables"`
}

// RulePackScenarioView is the scenario a pack creates.
type RulePackScenarioView struct {
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Thresholds  rulepacks.Thresholds `json:"thresholds"`
}

// RulePackRuleCheck is the validation outcome of one selected rule.
type RulePackRuleCheck struct {
	RuleID   string   `json:"rule_id"`
	Valid    bool     `json:"valid"`
	Errors   []string `json:"errors"`
	Waiting  []string `json:"waiting"`
	Warnings []string `json:"warnings,omitempty"`
}

// RulePackValidation summarises the validator output for the selection.
// Waiting messages name existing definitions that ingestion has not finished
// building; they do not block an import (apply waits for them).
type RulePackValidation struct {
	Valid         bool                `json:"valid"`
	ModelRevision string              `json:"model_revision"`
	TriggerErrors []string            `json:"trigger_errors"`
	Errors        []string            `json:"errors"`
	Waiting       []string            `json:"waiting"`
	Rules         []RulePackRuleCheck `json:"rules"`
}

// RulePackPreview is a pack bound to the tenant and validated.
type RulePackPreview struct {
	Plan        rulepacks.Plan              `json:"plan"`
	Tables      []rulepacks.TableSuggestion `json:"tables"`
	Validation  RulePackValidation          `json:"validation"`
	Importable  bool                        `json:"importable"`
	Blocking    []string                    `json:"blocking"`
	Generator   string                      `json:"generator"`
	Limitations []string                    `json:"limitations"`
}

// RulePackImportCommand imports a pack version with a selection.
type RulePackImportCommand struct {
	PackVersion int `json:"pack_version"`
	rulepacks.Selection
}

func (s RulePackService) pack(id string) (*rulepacks.Pack, error) {
	p, ok, err := rulepacks.Find(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &a.Error{Status: 404, Code: "not_found", Message: "Rule pack not found."}
	}
	return p, nil
}

func summary(p *rulepacks.Pack) RulePackSummary {
	return RulePackSummary{ID: p.ID, Version: p.Version, Title: p.Title, Summary: p.Summary, Generator: p.Generator(),
		Rules: len(p.Rules), Roles: len(p.Roles), Definitions: len(p.Definitions), Lists: len(p.Lists)}
}

// Catalogue lists the embedded packs.
func (s RulePackService) Catalogue(ctx context.Context, tenant string) ([]RulePackSummary, error) {
	if _, err := setupPrincipal(ctx, tenant, RulePackReadCapability); err != nil {
		return nil, err
	}
	packs, err := rulepacks.Catalogue()
	if err != nil {
		return nil, err
	}
	out := make([]RulePackSummary, 0, len(packs))
	for _, p := range packs {
		out = append(out, summary(p))
	}
	return out, nil
}

func (s RulePackService) model(ctx context.Context, tenant string) (ports.TenantModel, error) {
	if s.Validator.dataModelReader == nil {
		return ports.TenantModel{}, &a.Error{Status: 503, Code: "model_unavailable", Message: "Current model validation is unavailable."}
	}
	model, err := s.Validator.dataModelReader.GetTenantModel(ctx, tenant)
	if err != nil {
		return ports.TenantModel{}, &a.Error{Status: 503, Code: "model_unavailable", Message: "Current model validation is unavailable."}
	}
	return model, nil
}

// Pack returns one pack and the tenant tables ranked for it.
func (s RulePackService) Pack(ctx context.Context, tenant, id string) (RulePackDetail, error) {
	if _, err := setupPrincipal(ctx, tenant, RulePackReadCapability); err != nil {
		return RulePackDetail{}, err
	}
	p, err := s.pack(id)
	if err != nil {
		return RulePackDetail{}, err
	}
	model, err := s.model(ctx, tenant)
	if err != nil {
		return RulePackDetail{}, err
	}
	detail := RulePackDetail{RulePackSummary: summary(p), Description: p.Description, Roles: p.Roles, Parameters: p.Parameters,
		Definitions: p.Definitions, Lists: p.Lists, Limitations: p.Limitations, Tables: p.SuggestTables(model),
		Scenario: RulePackScenarioView{Title: p.Scenario.Title, Description: p.Scenario.Description, Thresholds: p.Scenario.Thresholds}}
	for _, r := range p.Rules {
		view := RulePackRuleView{ID: r.ID, Name: r.Name, Description: r.Description, Rationale: r.Rationale, Score: r.Score, Parameters: r.Parameters}
		for _, v := range r.Variants {
			view.Variants = append(view.Variants, RulePackVariantView{Note: v.Note, Roles: nonNil(v.Roles()), Definitions: nonNil(v.Definitions()), Lists: nonNil(v.Lists())})
		}
		detail.RulesDetail = append(detail.RulesDetail, view)
	}
	if detail.Tables == nil {
		detail.Tables = []rulepacks.TableSuggestion{}
	}
	return detail, nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// Preview binds and validates a selection without writing anything.
func (s RulePackService) Preview(ctx context.Context, tenant, id string, sel rulepacks.Selection) (RulePackPreview, error) {
	if _, err := setupPrincipal(ctx, tenant, RulePackReadCapability); err != nil {
		return RulePackPreview{}, err
	}
	p, err := s.pack(id)
	if err != nil {
		return RulePackPreview{}, err
	}
	return s.preview(ctx, tenant, p, sel)
}

func (s RulePackService) preview(ctx context.Context, tenant string, p *rulepacks.Pack, sel rulepacks.Selection) (RulePackPreview, error) {
	model, err := s.model(ctx, tenant)
	if err != nil {
		return RulePackPreview{}, err
	}
	out := RulePackPreview{Tables: p.SuggestTables(model), Generator: p.Generator(), Limitations: nonNil(p.Limitations), Blocking: []string{}}
	if out.Tables == nil {
		out.Tables = []rulepacks.TableSuggestion{}
	}
	if sel.ObjectType == "" {
		if len(out.Tables) == 0 {
			return out, selectionError([]rulepacks.Problem{{Path: "object_type", Message: "the tenant data model has no active table"}})
		}
		sel.ObjectType = out.Tables[0].Name
	}
	if sel.Roles == nil {
		sel.Roles = p.SuggestRoles(model, sel.ObjectType)
	}
	ov := newRulePackOverlay(s.Validator.statistics)
	plan, err := p.Instantiate(model, sel, ov.resolve(ctx, tenant))
	if plan.Definitions == nil {
		plan.Definitions = []rulepacks.PlannedDefinition{}
	}
	if plan.Lists == nil {
		plan.Lists = []rulepacks.PlannedList{}
	}
	if plan.Rules == nil {
		plan.Rules = []rulepacks.PlannedRule{}
	}
	out.Plan = plan
	var input *rulepacks.InputError
	if errors.As(err, &input) {
		return out, selectionError(input.Problems)
	}
	if err != nil {
		return out, err
	}
	for _, d := range plan.Definitions {
		if d.Source == "proposed" {
			ov.propose(d)
		}
	}
	selected := plan.SelectedRules()
	out.Validation = RulePackValidation{Valid: true, ModelRevision: model.RevisionID, TriggerErrors: []string{}, Errors: []string{}, Waiting: []string{}, Rules: []RulePackRuleCheck{}}
	if len(selected) == 0 {
		out.Blocking = append(out.Blocking, "Select at least one available rule.")
		return out, nil
	}
	candidate := CandidateDefinition{ObjectType: plan.ObjectType, TriggerFormula: plan.Trigger, ScoreReviewThreshold: plan.Thresholds.Review,
		ScoreBlockAndReviewThreshold: plan.Thresholds.BlockAndReview, ScoreDeclineThreshold: plan.Thresholds.Decline}
	for _, r := range selected {
		candidate.Rules = append(candidate.Rules, CandidateRule{Name: r.Name, Formula: r.Formula, ScoreModifier: r.Score})
	}
	// A copy of the validator whose statistical readers see the existing
	// definitions plus the ones this import proposes (as usable), so the
	// rules are checked as they will be once the definitions exist.
	validator := s.Validator
	validator.SetStatisticsReaders(ov, ov)
	result, err := validator.ValidateCandidateAgainst(ctx, tenant, model, candidate)
	if err != nil {
		return out, &a.Error{Status: 503, Code: "model_unavailable", Message: "Current model validation is unavailable."}
	}
	v := &out.Validation
	split := func(messages []string) (errs, waiting []string) {
		errs, waiting = []string{}, []string{}
		for _, m := range messages {
			if notReadyMessage(m) {
				waiting = append(waiting, m)
			} else {
				errs = append(errs, m)
			}
		}
		return errs, waiting
	}
	var waiting []string
	v.Errors = nonNil(result.Errors)
	v.TriggerErrors, waiting = split(result.TriggerErrors)
	v.Waiting = append(v.Waiting, waiting...)
	for i, r := range selected {
		check := RulePackRuleCheck{RuleID: r.ID, Valid: true, Errors: []string{}, Waiting: []string{}}
		if i < len(result.RuleResults) {
			check.Errors, check.Waiting = split(result.RuleResults[i].Errors)
			check.Warnings = result.RuleResults[i].Warnings
		}
		check.Valid = len(check.Errors) == 0
		v.Waiting = append(v.Waiting, check.Waiting...)
		v.Rules = append(v.Rules, check)
		if !check.Valid {
			out.Blocking = append(out.Blocking, fmt.Sprintf("Rule %q does not validate: %s", r.Name, strings.Join(check.Errors, "; ")))
		}
	}
	for _, m := range append(append([]string{}, v.Errors...), v.TriggerErrors...) {
		out.Blocking = append(out.Blocking, "Scenario: "+m)
	}
	v.Valid = len(out.Blocking) == 0
	out.Importable = v.Valid
	return out, nil
}

func selectionError(problems []rulepacks.Problem) error {
	return &a.Error{Status: 422, Code: "rule_pack_selection_invalid", Message: "The selection cannot be bound to this table.", Details: problems}
}

// Import stores a validated selection as a pending tenant setup proposal.
// The Idempotency-Key replays the committed response for an identical
// command; nothing is created in other services until items are applied.
func (s RulePackService) Import(ctx context.Context, tenant, id, key string, cmd RulePackImportCommand) (json.RawMessage, bool, error) {
	if err := validUUIDKey(key); err != nil {
		return nil, false, err
	}
	capabilities := []string{RulePackImportCapability, "adaptation:read"}
	principal, err := setupPrincipal(ctx, tenant, capabilities...)
	if err != nil {
		return nil, false, err
	}
	p, err := s.pack(id)
	if err != nil {
		return nil, false, err
	}
	if cmd.PackVersion != p.Version {
		return nil, false, &a.Error{Status: 409, Code: "rule_pack_version_changed", Message: fmt.Sprintf("This pack is now version %d. Review the preview again before importing.", p.Version)}
	}
	hash := a.HashSetupCommand("rule_pack_import", id, "", cmd)
	var replay json.RawMessage
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, principal, capabilities...); e != nil {
			return e
		}
		saved, ok, e := receipt(ctx, tx, tenant, principal.Subject, key, hash)
		if ok {
			replay = saved
		}
		return e
	})
	if err != nil || replay != nil {
		return replay, false, err
	}
	// Model and definition reads happen outside any transaction.
	preview, err := s.preview(ctx, tenant, p, cmd.Selection)
	if err != nil {
		return nil, false, err
	}
	if !preview.Importable {
		return nil, false, &a.Error{Status: 422, Code: "rule_pack_invalid", Message: "The selection does not validate; fix the listed problems before importing.", Details: preview.Blocking}
	}
	content, validation, err := rulePackContent(p, preview)
	if err != nil {
		return nil, false, err
	}
	proposalID := uuid.NewString()
	sum := sha256.Sum256([]byte("rule_pack\x00" + tenant + "\x00" + principal.Subject + "\x00" + key))
	fingerprint := hex.EncodeToString(sum[:])
	var out json.RawMessage
	created := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, principal, capabilities...); e != nil {
			return e
		}
		saved, ok, e := receipt(ctx, tx, tenant, principal.Subject, key, hash)
		if e != nil || ok {
			out = saved
			return e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint,source,created_at) VALUES($1,$2,NULL,$3,'rule_pack',$4)`,
			tenant, proposalID, fingerprint, s.now()); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation,generator_provider,generator_model) VALUES($1,$2,1,$3,$4,$5,$6)`,
			tenant, proposalID, content, validation, a.GeneratorProviderNone, p.Generator()); e != nil {
			return e
		}
		selected := len(preview.Plan.SelectedRules())
		proposed := 0
		for _, d := range preview.Plan.Definitions {
			if d.Source == "proposed" {
				proposed++
			}
		}
		if out, e = json.Marshal(map[string]any{"proposal_id": proposalID, "revision": 1, "status": "pending", "pack_id": p.ID, "pack_version": p.Version,
			"generator": map[string]string{"provider": a.GeneratorProviderNone, "model": p.Generator()}, "object_type": preview.Plan.ObjectType,
			"rules": selected, "definitions": proposed, "lists": len(preview.Plan.Lists),
			"review_path": "/detection/rule-packs/imports/" + proposalID}); e != nil {
			return e
		}
		created = true
		return saveReceipt(ctx, tx, tenant, proposalID, principal.Subject, key, hash, out)
	})
	return out, created, err
}

type rulePackDefinitionContent struct {
	a.SetupDefinition
	ValueType string `json:"value_type"`
}

type rulePackStoredContent struct {
	a.SetupContent
	Definitions   []rulePackDefinitionContent `json:"definitions"`
	Title         string                      `json:"title"`
	ObjectType    string                      `json:"object_type"`
	Summary       string                      `json:"summary"`
	Limitations   []string                    `json:"limitations"`
	Notice        string                      `json:"notice"`
	ModelRevision string                      `json:"model_revision"`
	Generator     map[string]string           `json:"generator"`
	ScenarioID    *string                     `json:"scenario_id"`
}

// rulePackContent builds the stored setup content and validation of an
// import. Definitions that already exist are dependencies, not items.
func rulePackContent(p *rulepacks.Pack, preview RulePackPreview) (json.RawMessage, json.RawMessage, error) {
	plan := preview.Plan
	defs := map[string]rulepacks.PlannedDefinition{}
	stored := rulePackStoredContent{Title: p.Title, ObjectType: plan.ObjectType, Notice: RulePackNotice,
		Generator: map[string]string{"provider": a.GeneratorProviderNone, "model": p.Generator()}, Definitions: []rulePackDefinitionContent{}}
	stored.ModelRevision = preview.Validation.ModelRevision
	stored.Kind = a.KindTenantSetup
	for _, d := range plan.Definitions {
		defs[d.ID] = d
		if d.Source != "proposed" {
			continue
		}
		stored.Definitions = append(stored.Definitions, rulePackDefinitionContent{ValueType: d.ValueType, SetupDefinition: a.SetupDefinition{
			ItemID: "def_" + d.ID, Kind: d.Kind, Name: d.Name, TableName: d.TableName, EntityField: d.EntityField, TimeField: d.TimeField,
			ValueField: d.ValueField, SegmentField: d.SegmentField, ValueWindowDays: d.ValueWindowDays, MinSamples: d.MinSamples,
			CardinalityCap: d.CardinalityCap, RetentionDays: d.RetentionDays, Reason: d.Description, FraudPattern: p.Title}})
	}
	thresholdReason := "Pack defaults."
	if plan.Thresholds != p.Scenario.Thresholds {
		thresholdReason = "Adjusted at import from the pack defaults."
	}
	scenario := &a.SetupScenario{ItemID: "scenario", Title: p.Scenario.Title, ObjectType: plan.ObjectType, Description: p.Scenario.Description,
		TriggerFormulaJSON: string(plan.Trigger), ScoreReviewThreshold: plan.Thresholds.Review, ScoreBlockAndReviewThreshold: plan.Thresholds.BlockAndReview,
		ScoreDeclineThreshold: plan.Thresholds.Decline, ThresholdReason: thresholdReason, DependsOn: []a.SetupDependency{}}
	if plan.TriggerNote != "" {
		scenario.Description = strings.TrimSpace(scenario.Description + " Trigger: " + plan.TriggerNote)
	}
	pack := &a.SetupRulePack{PackID: p.ID, PackVersion: p.Version, Title: p.Title, ObjectType: plan.ObjectType, Parameters: plan.Parameters,
		Lists: []a.SetupList{}, Unavailable: []a.SetupUnavailableRule{}, NotSelected: []a.SetupUnavailableRule{}}
	for _, r := range plan.Roles {
		pack.Roles = append(pack.Roles, a.SetupRoleBinding{Role: r.ID, Label: r.Label, Field: r.Field})
	}
	for _, l := range plan.Lists {
		pack.Lists = append(pack.Lists, a.SetupList{Name: l.Name, Description: l.Description})
	}
	for _, r := range plan.Rules {
		switch {
		case !r.Available:
			pack.Unavailable = append(pack.Unavailable, a.SetupUnavailableRule{RuleID: r.ID, Name: r.Name, Reason: r.Reason, MissingRoles: r.MissingRole})
			continue
		case !r.Selected:
			pack.NotSelected = append(pack.NotSelected, a.SetupUnavailableRule{RuleID: r.ID, Name: r.Name, Reason: "Not selected at import."})
			continue
		}
		rule := a.SetupRule{ItemID: "rule_" + r.ID, Name: r.Name, Description: r.Description, FormulaJSON: string(r.Formula), ScoreModifier: r.Score,
			Reason: r.Rationale, FraudPattern: r.VariantNote, DependsOn: []a.SetupDependency{}}
		for _, id := range r.Definitions {
			d := defs[id]
			dep := a.SetupDependency{Kind: d.Kind, Name: d.Name, Source: d.Source}
			if d.Source == "proposed" {
				item := "def_" + d.ID
				dep.ItemID = &item
			}
			rule.DependsOn = append(rule.DependsOn, dep)
		}
		for _, id := range r.Lists {
			l, _ := p.List(id)
			rule.Lists = append(rule.Lists, p.ListName(l))
		}
		scenario.Rules = append(scenario.Rules, rule)
	}
	stored.Scenario = scenario
	stored.RulePack = pack
	selected, unavailable := len(scenario.Rules), len(pack.Unavailable)
	stored.Summary = fmt.Sprintf("Starter rule pack %q (version %d) bound to %s: %d rule(s) selected, %d statistical definition(s) to create, %d empty list(s) to create.",
		p.Title, p.Version, plan.ObjectType, selected, len(stored.Definitions), len(pack.Lists))
	stored.Limitations = append([]string{}, p.Limitations...)
	if unavailable > 0 {
		stored.Limitations = append(stored.Limitations, fmt.Sprintf("%d rule(s) of the pack are unavailable because a field could not be mapped; they are listed with the reason and can be imported later.", unavailable))
	}
	if len(pack.Lists) > 0 {
		stored.Limitations = append(stored.Limitations, "Lists are created empty when the scenario draft is created. Rules that read them never match until entries are added.")
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, nil, err
	}
	if _, err = a.ParseSetupContent(raw); err != nil {
		return nil, nil, err
	}
	validation, err := json.Marshal(map[string]any{"valid": true, "source": "rule_pack", "model_revision": preview.Validation.ModelRevision,
		"rules": preview.Validation.Rules, "waiting": preview.Validation.Waiting})
	return raw, validation, err
}

// RulePackImport is one row of the tenant's import history.
type RulePackImport struct {
	ProposalID  string          `json:"proposal_id"`
	Status      string          `json:"status"`
	Title       string          `json:"title"`
	ObjectType  string          `json:"object_type"`
	CreatedAt   time.Time       `json:"created_at"`
	PackID      string          `json:"pack_id"`
	PackVersion int             `json:"pack_version"`
	Generator   string          `json:"generator"`
	ReviewPath  string          `json:"review_path"`
	Counts      json.RawMessage `json:"counts"`
}

// RulePackImportPage is a keyset page of imports, newest first.
type RulePackImportPage struct {
	Items      []RulePackImport `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

// ListImports pages the tenant's rule-pack imports through the partial index
// on (tenant_id, created_at DESC, id DESC) WHERE source = 'rule_pack'.
func (s RulePackService) ListImports(ctx context.Context, tenant, cursor string, limit int) (RulePackImportPage, error) {
	principal, err := setupPrincipal(ctx, tenant, "adaptation:read")
	if err != nil {
		return RulePackImportPage{}, err
	}
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	var after *time.Time
	var afterID string
	if cursor != "" {
		raw, e := base64.RawURLEncoding.DecodeString(cursor)
		at, id, found := strings.Cut(string(raw), "|")
		parsed, pe := time.Parse(time.RFC3339Nano, at)
		if e != nil || !found || pe != nil || uuid.Validate(id) != nil {
			return RulePackImportPage{}, a.Invalid("Invalid cursor.")
		}
		after, afterID = &parsed, id
	}
	page := RulePackImportPage{Items: []RulePackImport{}}
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, principal, "adaptation:read"); e != nil {
			return e
		}
		args := []any{tenant, limit + 1}
		filter := ""
		if after != nil {
			filter = " AND (x.created_at,x.id) < ($3,$4::uuid)"
			args = append(args, *after, afterID)
		}
		rows, e := tx.Query(ctx, `SELECT x.id::text,x.status,x.title,x.object_type,x.created_at,coalesce(r.content->'rule_pack'->>'pack_id',''),
			coalesce((r.content->'rule_pack'->>'pack_version')::int,0),coalesce(r.generator_model,''),
			jsonb_build_object('rules',coalesce(jsonb_array_length(r.content->'scenario'->'rules'),0),'definitions',coalesce(jsonb_array_length(r.content->'definitions'),0),
			 'lists',coalesce(jsonb_array_length(r.content->'rule_pack'->'lists'),0),'unavailable',coalesce(jsonb_array_length(r.content->'rule_pack'->'unavailable_rules'),0))
			FROM (SELECT tenant_id,id,status,title,object_type,created_at FROM core.adaptation_proposals x
			 WHERE x.tenant_id=$1 AND x.source='rule_pack'`+filter+` ORDER BY x.created_at DESC,x.id DESC LIMIT $2) x
			JOIN LATERAL (SELECT content,generator_model FROM core.adaptation_proposal_revisions WHERE tenant_id=x.tenant_id AND proposal_id=x.id AND revision=1) r ON true
			ORDER BY x.created_at DESC,x.id DESC`, args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var item RulePackImport
			if e = rows.Scan(&item.ProposalID, &item.Status, &item.Title, &item.ObjectType, &item.CreatedAt, &item.PackID, &item.PackVersion, &item.Generator, &item.Counts); e != nil {
				return e
			}
			item.ReviewPath = "/detection/rule-packs/imports/" + item.ProposalID
			page.Items = append(page.Items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return RulePackImportPage{}, err
	}
	if len(page.Items) > limit {
		last := page.Items[limit-1]
		page.Items = page.Items[:limit]
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(last.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + last.ProposalID))
	}
	return page, nil
}

// rulePackOverlay serves the validator's definition reads: definitions this
// import proposes (as usable) first, then the tenant's real definitions.
type rulePackOverlay struct {
	profiles   ports.ProfileReader
	seenValues ports.SeenValueReader
	proposedP  map[string]ports.ProfileDefinition
	proposedS  map[string]ports.SeenValueSet
}

func newRulePackOverlay(base statisticalReferenceChecker) *rulePackOverlay {
	return &rulePackOverlay{profiles: base.profiles, seenValues: base.seenValues, proposedP: map[string]ports.ProfileDefinition{}, proposedS: map[string]ports.SeenValueSet{}}
}

func (o *rulePackOverlay) propose(d rulepacks.PlannedDefinition) {
	switch d.Kind {
	case rulepacks.KindProfile:
		def := ports.ProfileDefinition{ProfileName: d.Name, Scope: ports.ProfileScopeEntity, Status: ports.ProfileDefinitionStatusReady, TableName: d.TableName,
			EntityField: d.EntityField, ValueField: d.ValueField, ValueType: d.ValueType}
		if d.TimeField != nil {
			def.TimeField = *d.TimeField
		}
		if d.SegmentField != nil {
			def.SegmentField = *d.SegmentField
		}
		o.proposedP[d.Name] = def
	default:
		o.proposedS[d.Name] = ports.SeenValueSet{SetName: d.Name, Status: ports.SeenValueSetStatusActive, TableName: d.TableName, EntityField: d.EntityField, ValueField: d.ValueField}
	}
}

func (o *rulePackOverlay) ProfileDefinition(ctx context.Context, tenant, name, scope string) (ports.ProfileDefinition, bool, error) {
	if def, ok := o.proposedP[name]; ok && scope == ports.ProfileScopeEntity {
		return def, true, nil
	}
	if o.profiles == nil {
		return ports.ProfileDefinition{}, false, nil
	}
	return o.profiles.ProfileDefinition(ctx, tenant, name, scope)
}

func (o *rulePackOverlay) EntityProfile(context.Context, string, ports.ProfileDefinition, string, string) (ports.EntityProfile, bool, error) {
	return ports.EntityProfile{}, false, errors.New("rule pack validation does not read profile rows")
}

func (o *rulePackOverlay) SeenValueSet(ctx context.Context, tenant, name string) (ports.SeenValueSet, bool, error) {
	if set, ok := o.proposedS[name]; ok {
		return set, true, nil
	}
	if o.seenValues == nil {
		return ports.SeenValueSet{}, false, nil
	}
	return o.seenValues.SeenValueSet(ctx, tenant, name)
}

func (o *rulePackOverlay) SeenValueObservation(context.Context, string, ports.SeenValueSet, string, string, string) (ports.SeenValueObservation, error) {
	return ports.SeenValueObservation{}, errors.New("rule pack validation does not read seen-value rows")
}

// maxNameAttempts bounds the definition-name search: the pack name, then
// name_2 … name_9.
const maxNameAttempts = 9

// resolve reuses an existing definition of the same name and structure, and
// otherwise proposes the first free name. A disabled definition or one with
// another structure keeps its name; the next suffix is tried.
func (o *rulePackOverlay) resolve(ctx context.Context, tenant string) rulepacks.Resolver {
	return func(d rulepacks.PlannedDefinition) (rulepacks.Resolution, error) {
		for i := 1; i <= maxNameAttempts; i++ {
			name := d.BaseName
			if i > 1 {
				name = d.BaseName + "_" + strconv.Itoa(i)
			}
			if len(name) > 63 {
				break
			}
			found, same, status, err := o.existing(ctx, tenant, d, name)
			if err != nil {
				return rulepacks.Resolution{}, err
			}
			if !found {
				return rulepacks.Resolution{Name: name, Source: "proposed"}, nil
			}
			if same && status != "disabled" {
				return rulepacks.Resolution{Name: name, Source: "existing", Status: status}, nil
			}
		}
		return rulepacks.Resolution{}, &a.Error{Status: 409, Code: "rule_pack_name_conflict",
			Message: fmt.Sprintf("Definition names %s to %s_%d are all used by other definitions.", d.BaseName, d.BaseName, maxNameAttempts)}
	}
}

func (o *rulePackOverlay) existing(ctx context.Context, tenant string, d rulepacks.PlannedDefinition, name string) (found, same bool, status string, err error) {
	if d.Kind == rulepacks.KindProfile {
		if o.profiles == nil {
			return false, false, "", nil
		}
		def, ok, e := o.profiles.ProfileDefinition(ctx, tenant, name, ports.ProfileScopeEntity)
		if e != nil || !ok {
			return false, false, "", e
		}
		same = def.TableName == d.TableName && def.EntityField == d.EntityField && def.ValueField == d.ValueField &&
			a.SameOptional(d.TimeField, def.TimeField) && a.SameOptional(d.SegmentField, def.SegmentField) && def.PartitionField == ""
		return true, same, def.Status, nil
	}
	if o.seenValues == nil {
		return false, false, "", nil
	}
	set, ok, e := o.seenValues.SeenValueSet(ctx, tenant, name)
	if e != nil || !ok {
		return false, false, "", e
	}
	return true, set.TableName == d.TableName && set.EntityField == d.EntityField && set.ValueField == d.ValueField, set.Status, nil
}

// ensureRulePackLists creates the empty tenant custom lists that the applied
// rules of a rule-pack import read. An existing list of the same name (case
// insensitive, the table's unique key) is kept as it is.
func ensureRulePackLists(ctx context.Context, tx pgx.Tx, tenant string, content a.SetupContent, names []string, now time.Time) ([]map[string]any, error) {
	out := []map[string]any{}
	for _, name := range names {
		list, _ := content.List(name)
		description := strings.TrimSpace(list.Description + " Created empty by a starter rule pack import; add entries before relying on the rules that read it.")
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO core.custom_lists(id,tenant_id,name,description,kind,created_at,updated_at) VALUES($1,$2,$3,$4,'generic_text',$5,$5)
			ON CONFLICT (tenant_id,(lower(name))) DO NOTHING RETURNING id::text`, uuid.NewString(), tenant, name, description, now).Scan(&id)
		outcome := "created"
		if errors.Is(err, pgx.ErrNoRows) {
			outcome = "existing"
			err = tx.QueryRow(ctx, `SELECT id::text FROM core.custom_lists WHERE tenant_id=$1 AND lower(name)=lower($2)`, tenant, name).Scan(&id)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"name": name, "list_id": id, "outcome": outcome})
	}
	return out, nil
}
