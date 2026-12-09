package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

type WorkflowAuthoringRepository struct{ DB *pgxpool.Pool }

func authorizeWorkflow(ctx context.Context, q queryable, t string, a workflow.AuthoringActor, write bool) error {
	capability := auth.RequiredCapability(ctx)
	if capability == "" {
		capability = "workflows:read"
		if write {
			capability = "workflows:write"
		}
	}
	if p, ok := auth.FromContext(ctx); ok {
		if p.TenantID.String() != t || p.Subject != a.UserID || !p.IsHuman() || !p.Can(capability) {
			return workflow.ErrAuthoringDenied
		}
		if !write {
			return nil
		}
		// Re-check current authority for the capability this operation needs
		// (the route's declared capability, else workflows:write), not the
		// adapter's cases:read default for callers without a route.
		if err := auth.CheckCapability(ctx, q, p, capability, true); err != nil {
			return err
		}
		if p.Admin && capability != "cases:access-all" {
			return auth.CheckCapability(ctx, q, p, "cases:access-all", true)
		}
		return nil
	}
	var allowed bool
	err := q.QueryRow(ctx, `SELECT identity.authorize_capability_v1($1,$2,$3,$4,$5,$6)`, a.UserID, t, a.SessionID, a.Version, capability, write).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return workflow.ErrAuthoringDenied
	}
	return nil
}

// Delete retains rule/action identities referenced by queued and past executions.
// The original updated_at is retained on the tombstone for idempotent retries.
func (r WorkflowAuthoringRepository) Delete(ctx context.Context, t, sc string, a workflow.AuthoringActor, id string, expected time.Time) error {
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if err = authorizeWorkflow(ctx, tx, t, a, true); err != nil {
		return err
	}
	var scenario string
	if err = tx.QueryRow(ctx, `SELECT id FROM core.scenarios WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, t, sc).Scan(&scenario); err != nil {
		return err
	}
	var v workflow.StructuredRule
	var deleted *time.Time
	err = tx.QueryRow(ctx, `SELECT id,tenant_id,scenario_id,name,priority,fallthrough,created_at,updated_at,deleted_at FROM core.workflow_rules WHERE tenant_id=$1 AND scenario_id=$2 AND id=$3 FOR UPDATE`, t, sc, id).Scan(&v.Rule.ID, &v.Rule.TenantID, &v.Rule.ScenarioID, &v.Rule.Name, &v.Rule.Priority, &v.Rule.Fallthrough, &v.Rule.CreatedAt, &v.Rule.UpdatedAt, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		// The scenario row exists (locked above); the rule does not.
		return workflow.ErrAuthoringRuleNotFound
	}
	if err != nil {
		return err
	}
	v.Conditions, err = NewWorkflowConditionRepository(tx).ListByRule(ctx, t, id)
	if err != nil {
		return err
	}
	v.Actions, err = NewWorkflowActionRepository(tx).ListByRule(ctx, t, id)
	if err != nil {
		return err
	}
	old, ok := decodeCaseRule(v)
	if !ok {
		return unsupportedRuleConflict(id)
	}
	// Rules without an inbox (do_nothing, set_risk_signal) need only the
	// workflow capability re-checked above.
	if old.HasCaseDestination() {
		if err = workflowInbox(ctx, tx, t, old.InboxID, a, true, false); err != nil {
			return err
		}
	}
	if !expected.Equal(v.Rule.UpdatedAt) {
		return staleRuleConflict(id, v.Rule.UpdatedAt)
	}
	if deleted != nil {
		return tx.Commit(ctx)
	}
	var legacy bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core.workflows WHERE tenant_id=$1 AND scenario_id=$2 AND active)`, t, sc).Scan(&legacy); err != nil {
		return err
	}
	if legacy {
		return legacyWorkflowsConflict(sc)
	}
	now := time.Now().UTC()
	if _, err = tx.Exec(ctx, `UPDATE core.workflow_rules SET deleted_at=$4 WHERE tenant_id=$1 AND scenario_id=$2 AND id=$3`, t, sc, id, now); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE core.workflow_conditions SET function='never',updated_at=$3 WHERE tenant_id=$1 AND rule_id=$2`, t, id, now); err != nil {
		return err
	}
	snapshot, err := json.Marshal(map[string]any{"operation": "delete", "rule": old})
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO core.workflow_authoring_events(id,tenant_id,scenario_id,rule_id,actor_id,snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, uuid.NewString(), t, sc, id, a.UserID, snapshot, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func workflowInbox(ctx context.Context, q queryable, t, inbox string, a workflow.AuthoringActor, lock, requireActive bool) error {
	suffix := ""
	if lock {
		suffix = " FOR SHARE"
	}
	var id string
	if err := q.QueryRow(ctx, `SELECT id FROM case_manager.inboxes WHERE tenant_id=$1 AND id=$2 AND (NOT $3 OR status='active')`+suffix, t, inbox, requireActive).Scan(&id); err != nil {
		return workflow.ErrAuthoringDenied
	}
	admin, err := workflowAdministrator(ctx, q, t, a)
	if err != nil {
		return err
	}
	if admin {
		return nil
	}
	if err := q.QueryRow(ctx, `SELECT user_id FROM case_manager.inbox_users WHERE tenant_id=$1 AND inbox_id=$2 AND user_id=$3`+suffix, t, inbox, a.UserID).Scan(&id); err != nil {
		return workflow.ErrAuthoringDenied
	}
	return nil
}

// decodeCaseRule maps a structured rule to the authoring contract. It accepts
// exactly one condition and either one case action (create_case,
// add_to_case_if_possible or do_nothing, written by this API) plus optional
// set_risk_signal actions, or only set_risk_signal actions (written by this
// API or by the v1 workflow-rules API). Anything else is not representable
// and is reported as other_rules, never rewritten.
func decodeCaseRule(v workflow.StructuredRule) (workflow.CaseRule, bool) {
	var out workflow.CaseRule
	if len(v.Conditions) != 1 {
		return out, false
	}
	var caseAction *workflow.Action
	signals := []workflow.AuthoringRiskSignal{}
	for i := range v.Actions {
		a := v.Actions[i]
		switch a.ActionType {
		case workflow.ActionTypeSetRiskSignal:
			cfg, err := workflow.ParseRiskSignalActionConfig(a.ActionConfig)
			if err != nil {
				return out, false
			}
			signals = append(signals, workflow.AuthoringRiskSignal{ID: a.ID, RiskSignalActionConfig: cfg})
		case workflow.ActionTypeCreateCase, workflow.ActionTypeAddToCaseIfPossible, workflow.ActionTypeDoNothing:
			if caseAction != nil {
				return out, false
			}
			caseAction = &a
		default:
			return out, false
		}
	}
	c := v.Conditions[0]
	if caseAction != nil {
		// Case rules always stop evaluation when they match.
		if v.Rule.Fallthrough {
			return out, false
		}
		var cfg struct {
			Version   int      `json:"authoring_version"`
			Inbox     string   `json:"inbox_id"`
			Name      string   `json:"name"`
			TitleMode string   `json:"title_mode"`
			Tags      []string `json:"tag_ids"`
		}
		if json.Unmarshal(caseAction.ActionConfig, &cfg) != nil || (cfg.Version != 1 && cfg.Version != 2) {
			return out, false
		}
		if cfg.Version == 1 {
			if c.Function != workflow.ConditionNever && c.Function != workflow.ConditionOutcomeIn {
				return out, false
			}
			if json.Unmarshal(c.Params, &out.Outcomes) != nil {
				return out, false
			}
		} else {
			out.Outcomes = []string{}
			if c.Function != workflow.ConditionNever && c.Function != workflow.ConditionTreeMatch {
				return out, false
			}
			if json.Unmarshal(c.Params, &out.Condition) != nil || out.Condition == nil {
				return out, false
			}
		}
		out.ActionType = caseAction.ActionType
		out.InboxID = cfg.Inbox
		out.Title = cfg.Name
		out.TitleMode = cfg.TitleMode
		out.TagIDs = cfg.Tags
	} else {
		if len(signals) == 0 {
			return out, false
		}
		// Risk-signal rules carry no authoring config; the condition form is
		// read from the function, or from the params shape when disabled.
		out.ActionType = workflow.ActionTypeSetRiskSignal
		params := bytes.TrimSpace(c.Params)
		switch {
		case c.Function == workflow.ConditionOutcomeIn || (c.Function == workflow.ConditionNever && len(params) > 0 && params[0] == '['):
			if json.Unmarshal(params, &out.Outcomes) != nil {
				return out, false
			}
		case c.Function == workflow.ConditionTreeMatch || (c.Function == workflow.ConditionNever && len(params) > 0 && params[0] == '{'):
			out.Outcomes = []string{}
			if json.Unmarshal(params, &out.Condition) != nil || out.Condition == nil {
				return out, false
			}
		default:
			return out, false
		}
	}
	if out.Condition != nil && out.Condition.NullSemantics == "" {
		// Trees stored before null semantics existed are two-valued; say so
		// explicitly, so a client echoing the rule back changes nothing.
		tree := out.Condition.WithNullSemantics(workflow.NullSemanticsTwoValued)
		out.Condition = &tree
	}
	out.ID = v.Rule.ID
	out.Name = v.Rule.Name
	out.Enabled = c.Function != workflow.ConditionNever
	if out.TagIDs == nil {
		out.TagIDs = []string{}
	}
	if out.Outcomes == nil {
		out.Outcomes = []string{}
	}
	continues := v.Rule.Fallthrough
	out.RiskSignals = &signals
	out.ContinueEvaluation = &continues
	updated := v.Rule.UpdatedAt
	out.UpdatedAt = &updated
	return out, out.Validate() == nil
}

// loadStructuredRule reads one active rule with its conditions and actions in
// one statement, ordered as ListStructured orders them.
func loadStructuredRule(ctx context.Context, q queryable, t, sc, id string) (workflow.StructuredRule, error) {
	var v workflow.StructuredRule
	var c, a []byte
	err := q.QueryRow(ctx, `SELECT r.id,r.tenant_id,r.scenario_id,r.name,r.priority,r.fallthrough,r.created_at,r.updated_at,
 coalesce((SELECT jsonb_agg(jsonb_build_object('ID',c.id,'TenantID',c.tenant_id,'RuleID',c.rule_id,'Function',c.function,'Params',c.params) ORDER BY c.created_at,c.id) FROM core.workflow_conditions c WHERE c.tenant_id=r.tenant_id AND c.rule_id=r.id),'[]'),
 coalesce((SELECT jsonb_agg(jsonb_build_object('ID',a.id,'TenantID',a.tenant_id,'RuleID',a.rule_id,'ActionType',a.action_type,'ActionConfig',a.action_config) ORDER BY a.created_at,a.id) FROM core.workflow_actions a WHERE a.tenant_id=r.tenant_id AND a.rule_id=r.id),'[]')
 FROM core.workflow_rules r WHERE r.tenant_id=$1 AND r.scenario_id=$2 AND r.id=$3 AND r.deleted_at IS NULL`, t, sc, id).
		Scan(&v.Rule.ID, &v.Rule.TenantID, &v.Rule.ScenarioID, &v.Rule.Name, &v.Rule.Priority, &v.Rule.Fallthrough, &v.Rule.CreatedAt, &v.Rule.UpdatedAt, &c, &a)
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal(c, &v.Conditions); err != nil {
		return v, err
	}
	return v, json.Unmarshal(a, &v.Actions)
}

// ScenarioTrigger returns the scenario's trigger object type for validating
// risk-signal subjects before the write transaction. The caller must hold
// workflow write authority; Save re-checks the value under the scenario lock.
func (r WorkflowAuthoringRepository) ScenarioTrigger(ctx context.Context, t, sc string, a workflow.AuthoringActor) (string, error) {
	if err := authorizeWorkflow(ctx, r.DB, t, a, false); err != nil {
		return "", err
	}
	var trigger string
	err := r.DB.QueryRow(ctx, `SELECT trigger_object_type FROM core.scenarios WHERE tenant_id=$1 AND id=$2`, t, sc).Scan(&trigger)
	return trigger, err
}

func (r WorkflowAuthoringRepository) List(ctx context.Context, t, sc string, a workflow.AuthoringActor) (workflow.AuthoringPage, error) {
	out := workflow.AuthoringPage{Rules: []workflow.CaseRule{}}
	if err := authorizeWorkflow(ctx, r.DB, t, a, false); err != nil {
		return out, err
	}
	if err := r.DB.QueryRow(ctx, `SELECT name,EXISTS(SELECT 1 FROM core.workflows w WHERE w.tenant_id=$1 AND w.scenario_id=$2 AND w.active) FROM core.scenarios WHERE tenant_id=$1 AND id=$2`, t, sc).Scan(&out.ScenarioName, &out.LegacyWorkflows); err != nil {
		return out, err
	}
	values, err := NewWorkflowRuleRepository(r.DB).ListStructured(ctx, t, sc)
	if err != nil {
		return out, err
	}
	// Fetch all authorized inbox IDs once, rather than an authorization query per rule.
	inboxIDs := []string{}
	for _, v := range values {
		if item, ok := decodeCaseRule(v); ok && item.HasCaseDestination() {
			inboxIDs = append(inboxIDs, item.InboxID)
		}
	}
	admin, err := workflowAdministrator(ctx, r.DB, t, a)
	if err != nil {
		return out, err
	}
	rows, err := r.DB.Query(ctx, `SELECT i.id FROM case_manager.inboxes i WHERE i.tenant_id=$1 AND i.id=ANY($3::uuid[]) AND ($4 OR EXISTS(SELECT 1 FROM case_manager.inbox_users u WHERE u.tenant_id=i.tenant_id AND u.inbox_id=i.id AND u.user_id=$2))`, t, a.UserID, inboxIDs, admin)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	visible := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return out, err
		}
		visible[id] = true
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	for _, v := range values {
		item, ok := decodeCaseRule(v)
		if !ok {
			out.OtherRules++
			continue
		}
		// Rules without an inbox are visible with workflows:read; case rules
		// only to members of their destination inbox (or case administrators).
		if !item.HasCaseDestination() || visible[item.InboxID] {
			out.Rules = append(out.Rules, item)
		}
	}
	return out, nil
}

// Save creates or updates one authored rule in one transaction: current
// authority, the scenario row lock (serializing authoring per scenario only),
// destination inbox and tag checks, the version check, every row change and
// the audit event commit or roll back together. expectedTrigger, when not
// empty, is the scenario trigger object type the caller validated the rule's
// risk-signal subjects against; a different value under the lock is a
// conflict.
func (r WorkflowAuthoringRepository) Save(ctx context.Context, t, sc string, a workflow.AuthoringActor, in workflow.CaseRule, expectedTrigger string) (workflow.CaseRule, error) {
	empty := workflow.CaseRule{}
	if err := in.Validate(); err != nil {
		return empty, err
	}
	if in.Condition != nil {
		in.Outcomes = []string{}
	}
	if in.TagIDs == nil {
		in.TagIDs = []string{}
	}
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback(context.Background())
	if err = authorizeWorkflow(ctx, tx, t, a, true); err != nil {
		return empty, err
	}
	// Serialize authoring for this scenario only, not decision evaluation or intake.
	var trigger string
	if err = tx.QueryRow(ctx, `SELECT trigger_object_type FROM core.scenarios WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, t, sc).Scan(&trigger); err != nil {
		return empty, err
	}
	if expectedTrigger != "" && trigger != expectedTrigger {
		return empty, workflow.NewAuthoringConflict(workflow.ConflictTriggerChanged,
			"The scenario's trigger object changed while the rule was being saved. Refresh and review the risk-signal subjects.",
			map[string]any{"expected_trigger_object_type": expectedTrigger, "current_trigger_object_type": trigger})
	}
	if in.HasCaseDestination() {
		if err = workflowInbox(ctx, tx, t, in.InboxID, a, true, in.Enabled); err != nil {
			return empty, err
		}
	}
	var tags int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT id FROM case_manager.tags WHERE tenant_id=$1 AND id=ANY($2::uuid[]) AND (NOT $3 OR deleted_at IS NULL) ORDER BY id FOR SHARE) t`, t, in.TagIDs, in.Enabled).Scan(&tags); err != nil {
		return empty, err
	}
	if tags != len(in.TagIDs) {
		return empty, workflow.ErrAuthoringDenied
	}
	var legacy bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core.workflows WHERE tenant_id=$1 AND scenario_id=$2 AND active)`, t, sc).Scan(&legacy); err != nil {
		return empty, err
	}
	if legacy {
		return empty, legacyWorkflowsConflict(sc)
	}
	values, err := NewWorkflowRuleRepository(tx).ListStructured(ctx, t, sc)
	if err != nil {
		return empty, err
	}
	var current *workflow.StructuredRule
	first, last := 0, 0
	for i := range values {
		if values[i].Rule.ID == in.ID {
			current = &values[i]
		}
		if i == 0 || values[i].Rule.Priority < first {
			first = values[i].Rule.Priority
		}
		if i == 0 || values[i].Rule.Priority > last {
			last = values[i].Rule.Priority
		}
	}
	if current == nil && in.UpdatedAt != nil {
		return empty, workflow.NewAuthoringConflict(workflow.ConflictRuleNotFound,
			"The rule no longer exists in this scenario; it may have been deleted. Refresh before saving.",
			map[string]any{"rule_id": in.ID})
	}
	if current == nil && len(values) >= workflow.MaxAuthoringRulesPerScenario {
		return empty, workflow.NewAuthoringConflict(workflow.ConflictRuleLimitReached,
			fmt.Sprintf("The scenario already has the maximum of %d workflow rules.", workflow.MaxAuthoringRulesPerScenario),
			map[string]any{"limit": workflow.MaxAuthoringRulesPerScenario})
	}
	if current == nil {
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core.workflow_rules WHERE id=$1)`, in.ID).Scan(&exists); err != nil {
			return empty, err
		}
		if exists {
			return empty, workflow.NewAuthoringConflict(workflow.ConflictRuleIDInUse,
				"The rule id is already used. Generate a new id for a new rule.",
				map[string]any{"rule_id": in.ID})
		}
	}
	var resolved workflow.CaseRule
	keptSignals := map[string]workflow.Action{}
	var caseAction *workflow.Action
	if current != nil {
		old, ok := decodeCaseRule(*current)
		if !ok {
			return empty, unsupportedRuleConflict(in.ID)
		}
		if old.HasCaseDestination() {
			if err = workflowInbox(ctx, tx, t, old.InboxID, a, true, false); err != nil {
				return empty, err
			}
		}
		// A risk-signal rule may sit anywhere in the evaluation order and may
		// continue evaluation; turning it into a case rule (or back) would
		// silently change which later rules run. Such a change is a new rule.
		if (old.ActionType == workflow.ActionTypeSetRiskSignal) != (in.ActionType == workflow.ActionTypeSetRiskSignal) {
			return empty, fmt.Errorf("%w: a rule cannot change between a case rule and a set_risk_signal rule; create a new rule instead", workflow.ErrAuthoringInvalid)
		}
		resolved = in.WithDefaults(&old)
		if err = resolved.Validate(); err != nil {
			return empty, fmt.Errorf("%w: %v", workflow.ErrAuthoringInvalid, err)
		}
		if workflow.SameAuthoredRule(old, resolved) {
			return old, tx.Commit(ctx)
		}
		if in.UpdatedAt == nil || !in.UpdatedAt.Equal(*old.UpdatedAt) {
			return empty, staleRuleConflict(in.ID, *old.UpdatedAt)
		}
		for i := range current.Actions {
			action := current.Actions[i]
			if action.ActionType == workflow.ActionTypeSetRiskSignal {
				keptSignals[action.ID] = action
			} else {
				caseAction = &action
			}
		}
	} else {
		resolved = in.WithDefaults(nil)
		if err = resolved.Validate(); err != nil {
			return empty, fmt.Errorf("%w: %v", workflow.ErrAuthoringInvalid, err)
		}
	}
	// New signal ids are client-generated and must be globally unused, like
	// rule ids; an id from another rule must never be taken over.
	newSignalIDs := []string{}
	for _, signal := range resolved.Signals() {
		if _, ok := keptSignals[signal.ID]; !ok {
			newSignalIDs = append(newSignalIDs, signal.ID)
		}
	}
	if len(newSignalIDs) > 0 {
		// At most MaxAuthoringRiskSignals primary-key probes.
		var taken []string
		if err = tx.QueryRow(ctx, `SELECT coalesce(array_agg(id::text ORDER BY id), '{}') FROM core.workflow_actions WHERE id=ANY($1::uuid[])`, newSignalIDs).Scan(&taken); err != nil {
			return empty, err
		}
		if len(taken) > 0 {
			return empty, workflow.NewAuthoringConflict(workflow.ConflictRiskSignalIDInUse,
				"A risk-signal id is already used. Generate a new id for each new risk signal.",
				map[string]any{"risk_signal_ids": taken})
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if current != nil && !now.After(current.Rule.UpdatedAt) {
		now = current.Rule.UpdatedAt.Add(time.Microsecond)
	}
	params, _ := json.Marshal(resolved.Outcomes)
	version := 1
	if resolved.Condition != nil {
		version = 2
		params, _ = json.Marshal(resolved.Condition)
	}
	function := workflow.ConditionNever
	if resolved.Enabled {
		function = workflow.ConditionOutcomeIn
		if resolved.Condition != nil {
			function = workflow.ConditionTreeMatch
		}
	}
	rules, conditions, actions := NewWorkflowRuleRepository(tx), NewWorkflowConditionRepository(tx), NewWorkflowActionRepository(tx)
	if current == nil {
		// New rules are appended to the evaluation order, except risk-signal
		// rules that continue evaluation: they go first, so a matching case
		// rule earlier in the order cannot stop them. Existing rules are never
		// reordered.
		priority := last + 1
		if resolved.Continues() {
			priority = first - 1
		}
		if len(values) == 0 {
			priority = 0
		}
		rule := workflow.Rule{ID: resolved.ID, TenantID: t, ScenarioID: sc, Name: resolved.Name, Priority: priority, Fallthrough: resolved.Continues(), CreatedAt: now, UpdatedAt: now}
		if _, err = rules.Create(ctx, rule); err != nil {
			return empty, err
		}
		if _, err = conditions.Create(ctx, workflow.Condition{ID: uuid.NewString(), TenantID: t, RuleID: resolved.ID, Function: function, Params: params, CreatedAt: now, UpdatedAt: now}); err != nil {
			return empty, err
		}
	} else {
		rule := current.Rule
		rule.Name = resolved.Name
		rule.Fallthrough = resolved.Continues()
		rule.UpdatedAt = now
		if _, err = rules.Update(ctx, rule); err != nil {
			return empty, err
		}
		c := current.Conditions[0]
		c.Function = function
		c.Params = params
		c.UpdatedAt = now
		if _, err = conditions.Update(ctx, c); err != nil {
			return empty, err
		}
	}
	if resolved.ActionType != workflow.ActionTypeSetRiskSignal {
		cfg, _ := json.Marshal(map[string]any{"authoring_version": version, "inbox_id": resolved.InboxID, "name": resolved.Title, "title_mode": resolved.TitleMode, "tag_ids": resolved.TagIDs})
		if caseAction == nil {
			// The case action keeps the oldest created_at, so it is listed first.
			if _, err = actions.Create(ctx, workflow.Action{ID: uuid.NewString(), TenantID: t, RuleID: resolved.ID, ActionType: resolved.ActionType, ActionConfig: cfg, CreatedAt: now, UpdatedAt: now}); err != nil {
				return empty, err
			}
		} else {
			// Stable identity: queued and past executions reference this action.
			caseAction.ActionType = resolved.ActionType
			caseAction.ActionConfig = cfg
			caseAction.UpdatedAt = now
			if _, err = actions.Update(ctx, *caseAction); err != nil {
				return empty, err
			}
		}
	}
	keep := map[string]bool{}
	for i, signal := range resolved.Signals() {
		cfg, err := signal.ActionConfig()
		if err != nil {
			return empty, fmt.Errorf("%w: %v", workflow.ErrAuthoringInvalid, err)
		}
		if action, ok := keptSignals[signal.ID]; ok {
			keep[signal.ID] = true
			action.ActionConfig = cfg
			action.UpdatedAt = now
			if _, err = actions.Update(ctx, action); err != nil {
				return empty, err
			}
			continue
		}
		// Distinct creation times keep new signals in request order.
		created := now.Add(time.Duration(i+1) * time.Microsecond)
		if _, err = actions.Create(ctx, workflow.Action{ID: signal.ID, TenantID: t, RuleID: resolved.ID, ActionType: workflow.ActionTypeSetRiskSignal, ActionConfig: cfg, CreatedAt: created, UpdatedAt: now}); err != nil {
			return empty, err
		}
	}
	removed := []string{}
	for id := range keptSignals {
		if !keep[id] {
			removed = append(removed, id)
		}
	}
	if len(removed) > 0 {
		// set_risk_signal actions are never dispatched, so no workflow
		// execution references them. Signals already written keep the action
		// id as provenance; the audit event below keeps the removed config.
		if _, err = tx.Exec(ctx, `DELETE FROM core.workflow_actions WHERE tenant_id=$1 AND rule_id=$2 AND action_type='set_risk_signal' AND id=ANY($3::uuid[])`, t, resolved.ID, removed); err != nil {
			return empty, err
		}
	}
	stored, err := loadStructuredRule(ctx, tx, t, sc, resolved.ID)
	if err != nil {
		return empty, err
	}
	out, ok := decodeCaseRule(stored)
	if !ok {
		return empty, fmt.Errorf("authored workflow rule %s cannot be read back", resolved.ID)
	}
	snapshot, err := json.Marshal(out)
	if err != nil {
		return empty, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO core.workflow_authoring_events(id,tenant_id,scenario_id,rule_id,actor_id,snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, uuid.NewString(), t, sc, resolved.ID, a.UserID, snapshot, now); err != nil {
		return empty, err
	}
	if err = tx.Commit(ctx); err != nil {
		return empty, err
	}
	return out, nil
}

func staleRuleConflict(ruleID string, current time.Time) error {
	return workflow.NewAuthoringConflict(workflow.ConflictRuleVersionStale,
		"The rule was changed by someone else. Refresh before saving.",
		map[string]any{"rule_id": ruleID, "current_updated_at": current.UTC().Format(time.RFC3339Nano)})
}

func unsupportedRuleConflict(ruleID string) error {
	return workflow.NewAuthoringConflict(workflow.ConflictRuleUnsupported,
		"The stored rule uses configuration this editor cannot change. It is kept and still evaluated.",
		map[string]any{"rule_id": ruleID})
}

func legacyWorkflowsConflict(scenarioID string) error {
	return workflow.NewAuthoringConflict(workflow.ConflictLegacyWorkflows,
		"The scenario has active legacy workflows. Deactivate them before editing workflow rules.",
		map[string]any{"scenario_id": scenarioID})
}

// Ordinary HTTP reads trust the already verified capability snapshot. Trusted
// direct callers without a request principal resolve authority through identity.
func workflowAdministrator(ctx context.Context, q queryable, t string, a workflow.AuthoringActor) (bool, error) {
	if p, ok := auth.FromContext(ctx); ok {
		return p.IsHuman() && p.TenantID.String() == t && p.Subject == a.UserID && p.Can("cases:access-all"), nil
	}
	var allowed bool
	err := q.QueryRow(ctx, `SELECT identity.authorize_capability_v1($1,$2,$3,$4,'cases:access-all',false)`, a.UserID, t, a.SessionID, a.Version).Scan(&allowed)
	return allowed, err
}
