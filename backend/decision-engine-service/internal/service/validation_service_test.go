package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

func TestValidateNodeRelatedCountRequiresKnownTableAndField(t *testing.T) {
	t.Parallel()

	model := ports.TenantModel{
		Tables: map[string]ports.TenantModelTable{
			"transactions": {
				Name: "transactions",
				Fields: map[string]ports.TenantModelField{
					"account_id": {Name: "account_id", Type: "string"},
				},
			},
			"accounts": {
				Name: "accounts",
				Fields: map[string]ports.TenantModelField{
					"owner_id": {Name: "owner_id", Type: "string"},
				},
			},
		},
	}

	t.Run("unknown table", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "related_count",
			NamedChildren: map[string]domainast.Node{
				"object_type": {Constant: "profiles"},
				"field":       {Constant: "owner_id"},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeUnknown {
			t.Fatalf("validateNode() valueType = %s, want unknown", valueType)
		}
		if len(errs) != 1 || errs[0] != `table "profiles" not found in tenant model` {
			t.Fatalf("validateNode() errs = %v", errs)
		}
	})

	t.Run("unknown field", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "related_count",
			NamedChildren: map[string]domainast.Node{
				"object_type": {Constant: "accounts"},
				"field":       {Constant: "status"},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeUnknown {
			t.Fatalf("validateNode() valueType = %s, want unknown", valueType)
		}
		if len(errs) != 1 || errs[0] != `field "status" not found on related table "accounts"` {
			t.Fatalf("validateNode() errs = %v", errs)
		}
	})

	t.Run("known table and field", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "related_count",
			NamedChildren: map[string]domainast.Node{
				"object_type": {Constant: "accounts"},
				"field":       {Constant: "owner_id"},
				"equals":      {Constant: "record-1"},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeNumber {
			t.Fatalf("validateNode() valueType = %s, want number", valueType)
		}
		if len(errs) != 0 {
			t.Fatalf("validateNode() errs = %v, want none", errs)
		}
	})
}

func TestValidateNodeRelatedFieldRejectsUnknownPath(t *testing.T) {
	t.Parallel()

	model := ports.TenantModel{
		Tables: map[string]ports.TenantModelTable{
			"transactions": {
				Name: "transactions",
				Fields: map[string]ports.TenantModelField{
					"account_id": {Name: "account_id", Type: "string"},
				},
				LinksToSingle: map[string]ports.TenantModelLink{
					"account": {
						Name:            "account",
						ParentTableName: "accounts",
						ParentFieldName: "object_id",
						ChildTableName:  "transactions",
						ChildFieldName:  "account_id",
					},
				},
			},
			"accounts": {
				Name: "accounts",
				Fields: map[string]ports.TenantModelField{
					"status": {Name: "status", Type: "string"},
				},
			},
		},
	}

	valueType, errs := asteval.ValidateNode(domainast.Node{
		Function: "related_field",
		NamedChildren: map[string]domainast.Node{
			"path":  {Constant: "profile"},
			"field": {Constant: "status"},
		},
	}, model, "transactions")

	if valueType != domainast.ValueTypeUnknown {
		t.Fatalf("validateNode() valueType = %s, want unknown", valueType)
	}
	if len(errs) != 1 || errs[0] != `link "profile" not found on related path` {
		t.Fatalf("validateNode() errs = %v", errs)
	}
}

func TestValidateNodeAggregationFunctions(t *testing.T) {
	t.Parallel()

	model := ports.TenantModel{
		Tables: map[string]ports.TenantModelTable{
			"transactions": {
				Name: "transactions",
				Fields: map[string]ports.TenantModelField{
					"owner_id":   {Name: "owner_id", Type: "string"},
					"amount":     {Name: "amount", Type: "number"},
					"status":     {Name: "status", Type: "string"},
					"created_at": {Name: "created_at", Type: "timestamp"},
				},
			},
		},
	}

	t.Run("related records validates known fields", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "related_records",
			NamedChildren: map[string]domainast.Node{
				"object_type":     {Constant: "transactions"},
				"match_field":     {Constant: "owner_id"},
				"equals":          {Constant: "record-1"},
				"timestamp_field": {Constant: "created_at"},
				"within_hours":    {Constant: float64(24)},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeList {
			t.Fatalf("validateNode() valueType = %s, want list", valueType)
		}
		if len(errs) != 0 {
			t.Fatalf("validateNode() errs = %v, want none", errs)
		}
	})

	t.Run("related records rejects non timestamp field", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "related_records",
			NamedChildren: map[string]domainast.Node{
				"object_type":     {Constant: "transactions"},
				"timestamp_field": {Constant: "status"},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeUnknown {
			t.Fatalf("validateNode() valueType = %s, want unknown", valueType)
		}
		if len(errs) != 1 || errs[0] != `field "status" on related table "transactions" must be timestamp-compatible` {
			t.Fatalf("validateNode() errs = %v", errs)
		}
	})

	t.Run("group count returns object type", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "group_count",
			NamedChildren: map[string]domainast.Node{
				"items": {
					Function: "related_records",
					NamedChildren: map[string]domainast.Node{
						"object_type": {Constant: "transactions"},
					},
				},
				"field": {Constant: "status"},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeObject {
			t.Fatalf("validateNode() valueType = %s, want object", valueType)
		}
		if len(errs) != 0 {
			t.Fatalf("validateNode() errs = %v, want none", errs)
		}
	})

	t.Run("object get validates object input", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "object_get",
			NamedChildren: map[string]domainast.Node{
				"object": {
					Function: "group_sum",
					NamedChildren: map[string]domainast.Node{
						"items": {
							Function: "related_records",
							NamedChildren: map[string]domainast.Node{
								"object_type": {Constant: "transactions"},
							},
						},
						"group_field": {Constant: "status"},
						"value_field": {Constant: "amount"},
					},
				},
				"key": {Constant: "review"},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeUnknown {
			t.Fatalf("validateNode() valueType = %s, want unknown", valueType)
		}
		if len(errs) != 0 {
			t.Fatalf("validateNode() errs = %v, want none", errs)
		}
	})

	t.Run("marble aggregator validates and returns number", func(t *testing.T) {
		t.Parallel()

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "Aggregator",
			NamedChildren: map[string]domainast.Node{
				"tableName":  {Constant: "transactions"},
				"fieldName":  {Constant: "amount"},
				"aggregator": {Constant: "SUM"},
				"filters": {
					Function: "List",
					Children: []domainast.Node{
						{
							Function: "Filter",
							NamedChildren: map[string]domainast.Node{
								"tableName": {Constant: "transactions"},
								"fieldName": {Constant: "status"},
								"operator":  {Constant: "="},
								"value":     {Constant: "review"},
							},
						},
					},
				},
			},
		}, model, "transactions")

		if valueType != domainast.ValueTypeNumber {
			t.Fatalf("validateNode() valueType = %s, want number", valueType)
		}
		if len(errs) != 0 {
			t.Fatalf("validateNode() errs = %v, want none", errs)
		}
	})

	t.Run("marble database access validates path", func(t *testing.T) {
		t.Parallel()

		modelWithLink := ports.TenantModel{
			Tables: map[string]ports.TenantModelTable{
				"transactions": {
					Name: "transactions",
					Fields: map[string]ports.TenantModelField{
						"account_id": {Name: "account_id", Type: "string"},
					},
					LinksToSingle: map[string]ports.TenantModelLink{
						"account": {
							Name:            "account",
							ParentTableName: "accounts",
							ParentFieldName: "object_id",
							ChildTableName:  "transactions",
							ChildFieldName:  "account_id",
						},
					},
				},
				"accounts": {
					Name: "accounts",
					Fields: map[string]ports.TenantModelField{
						"status": {Name: "status", Type: "string"},
					},
				},
			},
		}

		valueType, errs := asteval.ValidateNode(domainast.Node{
			Function: "DatabaseAccess",
			NamedChildren: map[string]domainast.Node{
				"tableName": {Constant: "transactions"},
				"fieldName": {Constant: "status"},
				"path":      {Constant: []any{"account"}},
			},
		}, modelWithLink, "transactions")

		if valueType != domainast.ValueTypeString {
			t.Fatalf("validateNode() valueType = %s, want string", valueType)
		}
		if len(errs) != 0 {
			t.Fatalf("validateNode() errs = %v, want none", errs)
		}
	})
}

func TestValidateAggregatorPolicyRejectsDisabledAggregate(t *testing.T) {
	t.Parallel()

	node := domainast.Node{
		Function: ">",
		Children: []domainast.Node{
			{
				Function: "Aggregator",
				NamedChildren: map[string]domainast.Node{
					"tableName":  {Constant: "transactions"},
					"fieldName":  {Constant: "amount"},
					"aggregator": {Constant: "SUM"},
				},
			},
			{Constant: 100},
		},
	}
	if errs := asteval.ValidateAggregatorPolicy(node, "enabled", []string{"count"}); len(errs) == 0 {
		t.Fatal("expected policy error for SUM when only count is enabled")
	}
	if errs := asteval.ValidateAggregatorPolicy(node, "enabled", []string{"count", "sum"}); len(errs) != 0 {
		t.Fatalf("unexpected policy errors = %v", errs)
	}
}

type validationScenarioRepoStub struct {
	ports.ScenarioRepository
	scenario scenario.Scenario
	err      error
}

func (s validationScenarioRepoStub) GetByID(_ context.Context, tenantID, scenarioID string) (scenario.Scenario, error) {
	if s.err != nil {
		return scenario.Scenario{}, s.err
	}
	if s.scenario.TenantID != tenantID || s.scenario.ID != scenarioID {
		return scenario.Scenario{}, errors.New("scenario not found")
	}
	return s.scenario, nil
}

type validationDataModelStub struct {
	model ports.TenantModel
}

func (d validationDataModelStub) CreateIndexJob(context.Context, string, string, string, []string, string) (ports.ManagedIndexJob, error) {
	return ports.ManagedIndexJob{}, errors.New("unexpected index mutation during validation")
}

func (d validationDataModelStub) ListIndexJobs(context.Context, string) ([]ports.ManagedIndexJob, error) {
	return nil, errors.New("unexpected index lookup during validation")
}

func (d validationDataModelStub) RetryIndexJob(context.Context, string, string) error {
	return errors.New("unexpected index mutation during validation")
}

func (d validationDataModelStub) GetTenantModel(_ context.Context, _ string) (ports.TenantModel, error) {
	return d.model, nil
}

func TestValidationServiceValidateFormula(t *testing.T) {
	t.Parallel()

	svc := NewValidationService(
		validationDataModelStub{
			model: ports.TenantModel{
				RevisionID: "rev-1",
				Tables: map[string]ports.TenantModelTable{
					"transactions": {
						Name: "transactions",
						Fields: map[string]ports.TenantModelField{
							"amount": {Name: "amount", Type: "number"},
						},
					},
				},
			},
		},
		validationScenarioRepoStub{
			scenario: scenario.Scenario{
				ID:                "scn-1",
				TenantID:          "tenant-1",
				TriggerObjectType: "transactions",
			},
		},
		nil,
		nil,
	)

	t.Run("valid boolean formula", func(t *testing.T) {
		t.Parallel()
		res, err := svc.ValidateFormula(context.Background(), "tenant-1", "scn-1", json.RawMessage(`{
			"function": ">",
			"children": [
				{"function": "field_ref", "named_children": {"field": {"constant": "amount"}}},
				{"constant": 5000}
			]
		}`))
		if err != nil {
			t.Fatalf("ValidateFormula() unexpected error: %v", err)
		}
		if !res.Valid || len(res.Errors) != 0 {
			t.Fatalf("ValidateFormula() = %+v, want valid", res)
		}
	})

	t.Run("non-boolean formula fails", func(t *testing.T) {
		t.Parallel()
		res, err := svc.ValidateFormula(context.Background(), "tenant-1", "scn-1", json.RawMessage(`{
			"function": "field_ref",
			"named_children": {"field": {"constant": "amount"}}
		}`))
		if err != nil {
			t.Fatalf("ValidateFormula() unexpected error: %v", err)
		}
		if res.Valid || len(res.Errors) == 0 {
			t.Fatalf("ValidateFormula() = %+v, want invalid", res)
		}
	})

	t.Run("cross-tenant scenario rejected", func(t *testing.T) {
		t.Parallel()
		_, err := svc.ValidateFormula(context.Background(), "other-tenant", "scn-1", json.RawMessage(`{"constant": true}`))
		if err == nil {
			t.Fatal("expected error for cross-tenant scenario lookup")
		}
	})
}
