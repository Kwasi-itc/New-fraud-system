package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
)

// TestWorkflowAuthoringNullSemantics: a newly authored tree is stored
// three-valued; a tree stored before null semantics existed is read as
// two-valued, an unchanged echo writes nothing, an update that omits the
// field keeps two-valued, and an explicit upgrade is stored.
func TestWorkflowAuthoringNullSemantics(t *testing.T) {
	db := workflowTestDB(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, scenario, user, sid := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Workflow','workflow_null','active',now(),now())`, tenant)
	exec(`INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payments','transaction',now(),now())`, scenario, tenant)
	exec(`INSERT INTO identity.users(id,display_name) VALUES($1,'Admin')`, user)
	exec(`INSERT INTO identity.memberships(tenant_id,user_id,roles) VALUES($1,$2,ARRAY['platform_admin'])`, tenant, user)
	exec(`INSERT INTO identity.sessions(id,digest,tenant_id,user_id,expires_at,idle_until) VALUES($1,'\x01',$2,$3,now()+interval '1 hour',now()+interval '1 hour')`, sid, tenant, user)
	actor := workflow.AuthoringActor{UserID: user, SessionID: sid, Version: 1}
	repo := WorkflowAuthoringRepository{DB: db}
	storedSemantics := func(ruleID string) string {
		t.Helper()
		var params []byte
		if err := db.QueryRow(ctx, `SELECT params FROM core.workflow_conditions WHERE tenant_id=$1 AND rule_id=$2`, tenant, ruleID).Scan(&params); err != nil {
			t.Fatal(err)
		}
		var tree workflow.ConditionTree
		if err := json.Unmarshal(params, &tree); err != nil {
			t.Fatal(err)
		}
		return tree.NullSemantics
	}
	condition := func() *workflow.ConditionTree {
		return &workflow.ConditionTree{Kind: "payload", Field: "channel", Operator: "neq", Value: json.RawMessage(`"web"`)}
	}

	created, err := repo.Save(ctx, tenant, scenario, actor, workflow.CaseRule{ID: uuid.NewString(), Name: "New exception", Enabled: true,
		ActionType: workflow.ActionTypeDoNothing, Condition: condition()}, "")
	if err != nil || created.Condition.NullSemantics != workflow.NullSemanticsThreeValued || storedSemantics(created.ID) != workflow.NullSemanticsThreeValued {
		t.Fatalf("created %+v %v", created.Condition, err)
	}

	// A rule stored before null semantics existed (no field in params).
	legacyID, now := uuid.NewString(), time.Now().UTC().Truncate(time.Microsecond)
	exec(`INSERT INTO core.workflow_rules(id,tenant_id,scenario_id,name,priority,fallthrough,created_at,updated_at) VALUES($1,$2,$3,'Legacy exception',5,false,$4,$4)`, legacyID, tenant, scenario, now)
	exec(`INSERT INTO core.workflow_conditions(id,tenant_id,rule_id,function,params,created_at,updated_at) VALUES($1,$2,$3,'condition_tree','{"kind":"payload","field":"channel","operator":"neq","value":"web"}',$4,$4)`, uuid.NewString(), tenant, legacyID, now)
	exec(`INSERT INTO core.workflow_actions(id,tenant_id,rule_id,action_type,action_config,created_at,updated_at) VALUES($1,$2,$3,'do_nothing','{"authoring_version":2,"inbox_id":"","name":"","title_mode":"","tag_ids":[]}',$4,$4)`, uuid.NewString(), tenant, legacyID, now)
	page, err := repo.List(ctx, tenant, scenario, actor)
	if err != nil {
		t.Fatal(err)
	}
	var legacy workflow.CaseRule
	for _, r := range page.Rules {
		if r.ID == legacyID {
			legacy = r
		}
	}
	if legacy.Condition == nil || legacy.Condition.NullSemantics != workflow.NullSemanticsTwoValued {
		t.Fatalf("legacy rule read as %+v (other_rules %d)", legacy.Condition, page.OtherRules)
	}
	// Echoing it back unchanged is an idempotent replay: no write, no audit.
	var events int
	echo, err := repo.Save(ctx, tenant, scenario, actor, legacy, "")
	if err != nil || !echo.UpdatedAt.Equal(*legacy.UpdatedAt) || storedSemantics(legacyID) != "" {
		t.Fatalf("echo wrote: %v %v %q", echo.UpdatedAt, err, storedSemantics(legacyID))
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM core.workflow_authoring_events WHERE rule_id=$1`, legacyID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("echo audited: %d %v", events, err)
	}
	// An older client edits the name and sends the tree without the field:
	// the rule keeps two-valued semantics.
	edit := legacy
	edit.Name = "Legacy exception (renamed)"
	edit.Condition = condition()
	renamed, err := repo.Save(ctx, tenant, scenario, actor, edit, "")
	if err != nil || renamed.Condition.NullSemantics != workflow.NullSemanticsTwoValued || storedSemantics(legacyID) != workflow.NullSemanticsTwoValued {
		t.Fatalf("rename changed semantics: %+v %v", renamed.Condition, err)
	}
	// An explicit upgrade is stored and evaluated three-valued.
	upgrade := renamed
	tree := condition().WithNullSemantics(workflow.NullSemanticsThreeValued)
	upgrade.Condition = &tree
	upgraded, err := repo.Save(ctx, tenant, scenario, actor, upgrade, "")
	if err != nil || storedSemantics(legacyID) != workflow.NullSemanticsThreeValued || upgraded.Condition.Matches("approve", map[string]any{"channel": nil}) {
		t.Fatalf("upgrade: %+v %v", upgraded.Condition, err)
	}
	if !renamed.Condition.Matches("approve", map[string]any{"channel": nil}) {
		t.Fatal("two-valued neq on a null field no longer matches")
	}
}
