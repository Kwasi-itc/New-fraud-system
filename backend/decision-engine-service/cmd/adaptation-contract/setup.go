package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// Tenant-setup extension of the contract. A request carrying
// statistical_definitions or feature_sets is a setup request: rule candidates
// and feature sets are validated with the real statistical reference checker
// against an in-memory view of the tenant's definitions in which existing
// definitions keep their real status and proposed ones are hypothetically
// usable ("ready" profiles, "active" sets). Nothing is created or read from
// the database here; the worker reads the existing definitions through
// ingestion's documented v1 views and passes them in.

const (
	maxDefinitions = 200
	maxFeatureSets = 2
)

// statisticalDefinition is one existing or proposed profile or seen-value set.
type statisticalDefinition struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	TableName      string `json:"table_name"`
	EntityField    string `json:"entity_field"`
	ValueField     string `json:"value_field"`
	ValueType      string `json:"value_type"`
	PartitionField string `json:"partition_field"`
	SegmentField   string `json:"segment_field"`
}

type statisticalDefinitions struct {
	Existing []statisticalDefinition `json:"existing"`
	Proposed []statisticalDefinition `json:"proposed"`
}

type featureSetRequest struct {
	Name       string            `json:"name"`
	ObjectType string            `json:"object_type"`
	Features   []anomaly.Feature `json:"features"`
}

// reference is one statistical reference found in a formula, resolved
// against the overlay: source existing | proposed | missing.
type reference struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Source string `json:"source"`
	Status string `json:"status"`
}

type featureResult struct {
	Name       string      `json:"name"`
	References []reference `json:"references"`
}

type featureSetValidation struct {
	Name     string           `json:"name"`
	Valid    bool             `json:"valid"`
	Details  []anomaly.Detail `json:"details"`
	Features []featureResult  `json:"features"`
}

type definitionKey struct{ kind, name string }

// overlay implements ports.ProfileReader and ports.SeenValueReader over the
// supplied definitions. Only definition reads are served: the contract never
// evaluates formulas, so row reads are an error.
type overlay struct {
	existing map[definitionKey]statisticalDefinition
	proposed map[definitionKey]statisticalDefinition
}

func newOverlay(defs *statisticalDefinitions) (overlay, error) {
	o := overlay{existing: map[definitionKey]statisticalDefinition{}, proposed: map[definitionKey]statisticalDefinition{}}
	if defs == nil {
		return o, nil
	}
	if len(defs.Existing)+len(defs.Proposed) > maxDefinitions {
		return o, fmt.Errorf("at most %d statistical definitions allowed", maxDefinitions)
	}
	add := func(target map[definitionKey]statisticalDefinition, d statisticalDefinition) error {
		if d.Kind != asteval.StatisticalReferenceProfile && d.Kind != asteval.StatisticalReferenceSeenValueSet {
			return fmt.Errorf("definition kind must be profile or seen_value_set")
		}
		if strings.TrimSpace(d.Name) == "" || len(d.Name) > 256 {
			return errors.New("definition name required")
		}
		target[definitionKey{d.Kind, d.Name}] = d
		return nil
	}
	for _, d := range defs.Existing {
		if err := add(o.existing, d); err != nil {
			return o, err
		}
	}
	for _, d := range defs.Proposed {
		if d.Kind == asteval.StatisticalReferenceProfile {
			d.Status = ports.ProfileDefinitionStatusReady
		} else {
			d.Status = ports.SeenValueSetStatusActive
		}
		if err := add(o.proposed, d); err != nil {
			return o, err
		}
	}
	return o, nil
}

// lookup prefers the existing definition: a proposal cannot shadow a real one
// (ingestion rejects the name anyway).
func (o overlay) lookup(kind, name string) (statisticalDefinition, string, bool) {
	if d, ok := o.existing[definitionKey{kind, name}]; ok {
		return d, "existing", true
	}
	if d, ok := o.proposed[definitionKey{kind, name}]; ok {
		return d, "proposed", true
	}
	return statisticalDefinition{}, "missing", false
}

func (o overlay) ProfileDefinition(_ context.Context, _ string, name, scope string) (ports.ProfileDefinition, bool, error) {
	if scope != ports.ProfileScopeEntity {
		return ports.ProfileDefinition{}, false, nil
	}
	d, _, ok := o.lookup(asteval.StatisticalReferenceProfile, name)
	if !ok {
		return ports.ProfileDefinition{}, false, nil
	}
	return ports.ProfileDefinition{ProfileName: d.Name, Scope: scope, Status: d.Status, TableName: d.TableName,
		EntityField: d.EntityField, ValueField: d.ValueField, ValueType: d.ValueType,
		PartitionField: d.PartitionField, SegmentField: d.SegmentField}, true, nil
}

func (o overlay) EntityProfile(context.Context, string, ports.ProfileDefinition, string, string) (ports.EntityProfile, bool, error) {
	return ports.EntityProfile{}, false, errors.New("the adaptation contract does not read profile rows")
}

func (o overlay) SeenValueSet(_ context.Context, _ string, name string) (ports.SeenValueSet, bool, error) {
	d, _, ok := o.lookup(asteval.StatisticalReferenceSeenValueSet, name)
	if !ok {
		return ports.SeenValueSet{}, false, nil
	}
	return ports.SeenValueSet{SetName: d.Name, Status: d.Status, TableName: d.TableName, EntityField: d.EntityField, ValueField: d.ValueField}, true, nil
}

func (o overlay) SeenValueObservation(context.Context, string, ports.SeenValueSet, string, string, string) (ports.SeenValueObservation, error) {
	return ports.SeenValueObservation{}, errors.New("the adaptation contract does not read seen-value rows")
}

// references lists the distinct statistical references of the formulas,
// resolved against the overlay.
func (o overlay) references(model ports.TenantModel, objectType string, formulas ...json.RawMessage) []reference {
	out := []reference{}
	seen := map[definitionKey]bool{}
	for _, raw := range formulas {
		var node domainast.Node
		if len(raw) == 0 || json.Unmarshal(raw, &node) != nil {
			continue
		}
		for _, ref := range asteval.CollectStatisticalReferences(node, model, objectType) {
			key := definitionKey{ref.Kind, ref.Name}
			if seen[key] {
				continue
			}
			seen[key] = true
			d, source, _ := o.lookup(ref.Kind, ref.Name)
			out = append(out, reference{Kind: ref.Kind, Name: ref.Name, Source: source, Status: d.Status})
		}
	}
	return out
}

func (o overlay) validateFeatureSet(ctx context.Context, tenant string, model ports.TenantModel, set featureSetRequest, validate func(context.Context, string, ports.TenantModel, string, []anomaly.Feature, ports.ProfileReader, ports.SeenValueReader) ([]anomaly.Detail, error)) (featureSetValidation, error) {
	out := featureSetValidation{Name: set.Name, Details: []anomaly.Detail{}, Features: []featureResult{}}
	if !asteval.ValidAnomalyAliasName(set.Name) {
		out.Details = append(out.Details, anomaly.Detail{Code: anomaly.DetailCodeInvalidName, Message: "feature set name must match " + asteval.AnomalyAliasPattern()})
	}
	details, err := validate(ctx, tenant, model, set.ObjectType, set.Features, o, o)
	if err != nil {
		return out, err
	}
	out.Details = append(out.Details, details...)
	out.Valid = len(out.Details) == 0
	for _, f := range set.Features {
		raw, err := json.Marshal(f.Expression)
		if err != nil {
			return out, err
		}
		out.Features = append(out.Features, featureResult{Name: f.Name, References: o.references(model, set.ObjectType, raw)})
	}
	return out, nil
}
