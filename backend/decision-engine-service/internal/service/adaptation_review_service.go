package service

import (
	"context"
	"encoding/json"
	"errors"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"net/url"
	"strings"
	"time"
)

type AdaptationReviewService struct {
	Reader    a.Reader
	Tx        ports.TransactionManager
	Validator ValidationService
	Cache     DecisionMetadataCacheInvalidator
}
type adaptationProposal struct {
	Kind       string  `json:"kind"`
	Title      string  `json:"title"`
	Rationale  string  `json:"rationale"`
	ObjectType string  `json:"object_type"`
	ScenarioID *string `json:"scenario_id"`
	Baseline   *string `json:"baseline_iteration_id"`
	Definition struct {
		Trigger string `json:"trigger_formula_json"`
		Review  int    `json:"score_review_threshold"`
		Block   int    `json:"score_block_and_review_threshold"`
		Decline int    `json:"score_decline_threshold"`
		Rules   []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			StableID    string `json:"stable_rule_id"`
			Formula     string `json:"formula_json"`
			Score       int    `json:"score_modifier"`
		} `json:"rules"`
	} `json:"definition"`
}

func (p adaptationProposal) candidate() (CandidateDefinition, error) {
	d := p.Definition
	c := CandidateDefinition{ObjectType: p.ObjectType, TriggerFormula: json.RawMessage(d.Trigger), ScoreReviewThreshold: d.Review, ScoreBlockAndReviewThreshold: d.Block, ScoreDeclineThreshold: d.Decline}
	if (p.Kind != "new_scenario" && p.Kind != "revise_scenario") || strings.TrimSpace(p.Title) == "" || !json.Valid(c.TriggerFormula) || len(d.Rules) < 1 || len(d.Rules) > 100 {
		return c, a.Invalid("Stored proposal is incomplete.")
	}
	if p.Kind == "revise_scenario" && (p.ScenarioID == nil || p.Baseline == nil) {
		return c, a.Invalid("Stored baseline is missing.")
	}
	if p.Kind == "new_scenario" && (p.ScenarioID != nil || p.Baseline != nil) {
		return c, a.Invalid("New scenario cannot carry a baseline.")
	}
	for _, r := range d.Rules {
		if len(r.Formula) > 32768 || !json.Valid([]byte(r.Formula)) {
			return c, a.Invalid("Invalid stored formula.")
		}
		c.Rules = append(c.Rules, CandidateRule{Name: r.Name, Formula: json.RawMessage(r.Formula), ScoreModifier: r.Score})
	}
	return c, nil
}

// Execute validates remote model data before acquiring mutation locks. All authoring
// and review writes then share the existing owner transaction, including authority.
func (s AdaptationReviewService) Execute(ctx context.Context, tenant, id, key string, cmd a.Command, approve bool) (json.RawMessage, bool, error) {
	if err := cmd.Validate(approve); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(cmd.Explanation) == "" && !approve {
		return nil, false, a.Invalid("Explanation cannot be blank.")
	}
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenant || !p.Can("adaptation:read") {
		return nil, false, auth.Forbidden()
	}
	capability := "adaptation:review"
	if approve {
		capability = "adaptation:approve"
	}
	if !p.Can(capability) || (approve && !p.Can("scenarios:write")) {
		return nil, false, auth.Forbidden()
	}
	if parsed, e := uuid.Parse(key); e != nil || parsed == uuid.Nil {
		return nil, false, a.Invalid("Idempotency-Key must be a nonzero UUID.")
	}
	hash := a.HashCommand(id, cmd, approve)
	// A committed command can be replayed after its baseline/model changes. Still
	// recheck current authority; never rerun authoring or remote validation.
	if receipt, e := s.Reader.Detail(ctx, tenant, a.Filter{Kind: "receipt", Values: url.Values{"actor": {p.Subject}, "key": {key}}}); e == nil {
		var saved struct {
			Hash     string          `json:"request_hash"`
			Response json.RawMessage `json:"response"`
		}
		if e = json.Unmarshal(receipt, &saved); e != nil {
			return nil, false, e
		}
		if saved.Hash != hash {
			return nil, false, a.Conflict("Idempotency key was already used for another command.")
		}
		e = s.Tx.Run(ctx, func(store ports.MutationStore) error {
			for _, cap := range []string{"adaptation:read", capability} {
				if err := auth.CheckCapability(ctx, store.RawTx(), p, cap, true); err != nil {
					return err
				}
			}
			if approve {
				return auth.CheckCapability(ctx, store.RawTx(), p, "scenarios:write", true)
			}
			return nil
		})
		return saved.Response, false, e
	} else {
		var missing *a.Error
		if !errors.As(e, &missing) || missing.Status != 404 {
			return nil, false, e
		}
	}
	raw, err := s.Reader.Detail(ctx, tenant, a.Filter{Kind: "proposal", ProposalID: id})
	if err != nil {
		return nil, false, err
	}
	var saved struct {
		Revision   int             `json:"revision"`
		Content    json.RawMessage `json:"content"`
		Validation struct {
			Valid bool `json:"valid"`
		} `json:"validation"`
	}
	if err = json.Unmarshal(raw, &saved); err != nil {
		return nil, false, err
	}
	var proposal adaptationProposal
	if err = json.Unmarshal(saved.Content, &proposal); err != nil {
		return nil, false, err
	}
	if proposal.Kind == a.KindTenantSetup && (approve || cmd.Action == "request_revision") {
		// Setup suggestions are reviewed item by item and applied by section.
		return nil, false, &a.Error{Status: 409, Code: "unsupported_proposal_kind", Message: "Setup suggestions are accepted, rejected and applied item by item; use the setup review controls."}
	}
	var validation IterationValidationResult
	if approve {
		if saved.Revision != cmd.Revision {
			return nil, false, a.Conflict("Proposal revision changed.")
		}
		if !saved.Validation.Valid {
			return nil, false, &a.Error{Status: 422, Code: "invalid_candidate", Message: "Saved proposal did not pass validation."}
		}
		candidate, e := proposal.candidate()
		if e != nil {
			return nil, false, e
		}
		validation, e = s.Validator.ValidateCandidate(ctx, tenant, candidate)
		if e != nil {
			return nil, false, &a.Error{Status: 503, Code: "model_unavailable", Message: "Current model validation is unavailable."}
		}
		if !validation.Valid {
			return nil, false, &a.Error{Status: 422, Code: "invalid_candidate", Message: "Proposal no longer validates against the current model."}
		}
	}
	var out json.RawMessage
	created := false
	var scenarioID, iterationID string
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		for _, cap := range []string{"adaptation:read", capability} {
			if e := auth.CheckCapability(ctx, tx, p, cap, true); e != nil {
				return e
			}
		}
		if approve {
			if e := auth.CheckCapability(ctx, tx, p, "scenarios:write", true); e != nil {
				return e
			}
		}
		// Serialize the operation ID separately from resource locks so conflicting key
		// reuse across proposals cannot commit two effects before receipt uniqueness.
		if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, tenant+":"+p.Subject+":"+key); e != nil {
			return e
		}
		var oldHash string
		e := tx.QueryRow(ctx, `SELECT request_hash,response FROM core.adaptation_command_receipts WHERE tenant_id=$1 AND actor_id=$2 AND operation_id=$3`, tenant, p.Subject, key).Scan(&oldHash, &out)
		if e == nil {
			if oldHash != hash {
				return a.Conflict("Idempotency key was already used for another command.")
			}
			return nil
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if approve && proposal.ScenarioID != nil {
			var live *string
			if e = tx.QueryRow(ctx, `SELECT live_iteration_id::text FROM core.scenarios WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenant, *proposal.ScenarioID).Scan(&live); e != nil {
				return a.Conflict("Scenario baseline is unavailable.")
			}
			if live == nil || *live != *proposal.Baseline {
				return a.Conflict("The live scenario changed. Request a fresh proposal.")
			}
		}
		var status string
		var version, revision int
		e = tx.QueryRow(ctx, `SELECT status,review_version,(SELECT max(revision) FROM core.adaptation_proposal_revisions r WHERE r.tenant_id=p.tenant_id AND r.proposal_id=p.id) FROM core.adaptation_proposals p WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenant, id).Scan(&status, &version, &revision)
		if errors.Is(e, pgx.ErrNoRows) {
			return a.NotFound()
		}
		if e != nil {
			return e
		}
		if status != "pending" || version != cmd.ExpectedReviewVersion || revision != cmd.Revision {
			return a.Conflict("Proposal was already reviewed or revised. Refresh to see the current state.")
		}
		now := time.Now().UTC()
		result := map[string]any{"proposal_id": id, "revision": cmd.Revision, "review_version": version + 1}
		action := cmd.Action
		status = "rejected"
		if action == "request_revision" {
			status = "revision_requested"
		}
		if approve {
			action = "approve"
			status = "approved"
			d := proposal.Definition
			spec := scenarioDraftSpec{ScenarioID: proposal.ScenarioID, Baseline: proposal.Baseline, Title: proposal.Title, Description: proposal.Rationale,
				ObjectType: proposal.ObjectType, Trigger: json.RawMessage(d.Trigger), Review: d.Review, Block: d.Block, Decline: d.Decline}
			for _, r := range d.Rules {
				spec.Rules = append(spec.Rules, scenarioDraftRule{Name: r.Name, Description: r.Description, StableID: r.StableID, Formula: json.RawMessage(r.Formula), Score: r.Score})
			}
			scenarioID, iterationID, e = writeScenarioDraft(ctx, store, tenant, spec, now)
			if e != nil {
				return e
			}
			validationJSON, _ := json.Marshal(validation)
			if _, e = tx.Exec(ctx, `INSERT INTO core.adaptation_draft_materializations(tenant_id,proposal_id,revision,scenario_id,iteration_id,actor_id,model_revision,validation) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, tenant, id, cmd.Revision, scenarioID, iterationID, p.Subject, validation.ModelRevision, validationJSON); e != nil {
				return e
			}
			result["draft"] = map[string]any{"scenario_id": scenarioID, "iteration_id": iterationID, "status": "draft", "editor_path": "/detection/" + scenarioID + "/edit?iterationId=" + iterationID}
			created = true
		}
		feedbackID := uuid.NewString()
		if _, e = tx.Exec(ctx, `INSERT INTO core.adaptation_feedback(tenant_id,id,proposal_id,revision,actor_id,action,reason_code,explanation) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, tenant, feedbackID, id, cmd.Revision, p.Subject, action, cmd.ReasonCode, cmd.Explanation); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `UPDATE core.adaptation_proposals SET status=$3,review_version=review_version+1 WHERE tenant_id=$1 AND id=$2`, tenant, id, status); e != nil {
			return e
		}
		result["feedback_id"] = feedbackID
		result["status"] = status
		out, e = json.Marshal(result)
		if e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `INSERT INTO core.adaptation_command_receipts(tenant_id,proposal_id,actor_id,operation_id,request_hash,response) VALUES($1,$2,$3,$4,$5,$6)`, tenant, id, p.Subject, key, hash, out)
		return e
	})
	if err == nil && created && s.Cache != nil {
		s.Cache.InvalidateIteration(ctx, tenant, scenarioID, iterationID)
		s.Cache.InvalidateRules(ctx, tenant, scenarioID, iterationID)
	}
	return out, created, err
}

type scenarioDraftRule struct {
	Name, Description, StableID string
	Formula                     json.RawMessage
	Score                       int
}

// scenarioDraftSpec describes an unpublished draft iteration. A nil ScenarioID
// creates a new scenario; otherwise Baseline names the live iteration whose
// rule identities and supported configuration are preserved.
type scenarioDraftSpec struct {
	ScenarioID, Baseline           *string
	Title, Description, ObjectType string
	Trigger                        json.RawMessage
	Review, Block, Decline         int
	Rules                          []scenarioDraftRule
}

// writeScenarioDraft creates the owner scenario (when new), one draft
// iteration and its rules inside the caller's transaction. It never publishes
// or moves a live pointer. Shared by approve-draft and tenant setup apply.
func writeScenarioDraft(ctx context.Context, store ports.MutationStore, tenant string, spec scenarioDraftSpec, now time.Time) (string, string, error) {
	tx := store.RawTx()
	scenarioID := uuid.NewString()
	iterationID := uuid.NewString()
	var source scenario.Iteration
	oldRules := map[string]scenario.Rule{}
	var e error
	if spec.ScenarioID != nil {
		scenarioID = *spec.ScenarioID
		// These configurations are not represented by the proposal contract. Block
		// conversion instead of dropping or accidentally changing their side effects.
		var side bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core.workflow_rules WHERE tenant_id=$1 AND scenario_id=$2) OR EXISTS(SELECT 1 FROM core.workflows WHERE tenant_id=$1 AND scenario_id=$2) OR EXISTS(SELECT 1 FROM core.screening_configs WHERE tenant_id=$1 AND scenario_id=$2) OR EXISTS(SELECT 1 FROM core.scoring_configs WHERE tenant_id=$1 AND scenario_id=$2)`, tenant, scenarioID).Scan(&side)
		if e != nil {
			return "", "", e
		}
		if side {
			return "", "", &a.Error{Status: 409, Code: "unsupported_configuration", Message: "This scenario has workflow, screening or scoring configuration requiring manual conversion."}
		}
		source, e = store.Iterations().GetByID(ctx, tenant, scenarioID, *spec.Baseline)
		if e != nil {
			return "", "", e
		}
		rules, e := store.Rules().ListByIteration(ctx, tenant, scenarioID, *spec.Baseline)
		if e != nil {
			return "", "", e
		}
		for _, r := range rules {
			k := r.StableRuleID
			if k == "" {
				k = r.ID
			}
			oldRules[k] = r
		}
	} else {
		item := scenario.Scenario{ID: scenarioID, TenantID: tenant, Name: spec.Title, Description: spec.Description, TriggerObjectType: spec.ObjectType, CreatedAt: now, UpdatedAt: now}
		if e = item.Validate(); e != nil {
			return "", "", e
		}
		if _, e = store.Scenarios().Create(ctx, item); e != nil {
			return "", "", e
		}
	}
	v, e := store.Iterations().NextVersion(ctx, tenant, scenarioID)
	if e != nil {
		return "", "", e
	}
	// Proposal drafts, like every new draft, use the current semantics.
	semantics := scenario.EvaluationSemanticsLatest
	review, block, decline := spec.Review, spec.Block, spec.Decline
	item := scenario.Iteration{ID: iterationID, ScenarioID: scenarioID, TenantID: tenant, Version: v, Status: scenario.IterationStatusDraft, TriggerFormula: spec.Trigger, ScoreReviewThreshold: &review, ScoreBlockAndReviewThreshold: &block, ScoreDeclineThreshold: &decline, Schedule: source.Schedule, EvaluationSemantics: semantics, CreatedAt: now}
	if e = item.Validate(); e != nil {
		return "", "", e
	}
	if _, e = store.Iterations().Create(ctx, item); e != nil {
		return "", "", e
	}
	seen := map[string]bool{}
	for index, r := range spec.Rules {
		old, exists := oldRules[r.StableID]
		stable := r.StableID
		if stable == "" {
			stable = uuid.NewString()
		}
		if seen[stable] {
			return "", "", a.Invalid("Repeated stable rule identity.")
		}
		seen[stable] = true
		rule := scenario.Rule{ID: uuid.NewString(), IterationID: iterationID, TenantID: tenant, DisplayOrder: index, Name: r.Name, Description: r.Description, Formula: r.Formula, ScoreModifier: r.Score, StableRuleID: stable, CreatedAt: now, UpdatedAt: now}
		if exists {
			rule.RuleGroup = old.RuleGroup
			rule.SnoozeGroupID = old.SnoozeGroupID
		}
		if e = rule.Validate(); e != nil {
			return "", "", e
		}
		if _, e = store.Rules().Create(ctx, rule); e != nil {
			return "", "", e
		}
	}
	for k := range oldRules {
		if !seen[k] {
			return "", "", a.Invalid("Revision must preserve existing rule identities.")
		}
	}
	return scenarioID, iterationID, nil
}
