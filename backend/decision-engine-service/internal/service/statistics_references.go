package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// statisticalReferenceChecker rejects formulas that name a profile or
// seen-value set the tenant cannot use, so that misconfiguration is reported
// at validation and publication instead of first appearing as skipped rules
// in production (STATISTICAL_INTELLIGENCE_PLAN.md §3.5).
//
// Definitions are resolved through the same ingestion definition views as
// decision time (core_ingestion.profile_definitions_v1 and
// seen_value_definitions_v1), which list a definition as soon as it exists.
// A defined profile or set with no data rows yet is therefore accepted when
// it is usable; at decision time it answers null ("no history") until
// ingestion has computed rows. Usable means a profile definition_status of
// "ready" and a set status of "active", the only states ingestion allows
// rules to use. A profile that is still being built ("capturing" or
// "backfilling") is rejected like a disabled one, because every decision
// would skip the rule; it can be referenced once ingestion marks it ready.
//
// The same checker resolves the aliases named by anomaly_score: the alias
// must exist for the tenant and score the trigger object type. Whether the
// alias currently has an active model is not checked (models are promoted
// and retired independently of publication; a rule on an alias without a
// model is skipped with null_reason no_active_model).
type statisticalReferenceChecker struct {
	profiles   ports.ProfileReader
	seenValues ports.SeenValueReader
	aliases    ports.AnomalyAliasReader
}

func (c statisticalReferenceChecker) configured() bool {
	return c.profiles != nil && c.seenValues != nil
}

// check returns one validation message per unusable reference across the
// formulas. Infrastructure errors are returned as errors.
func (c statisticalReferenceChecker) check(ctx context.Context, tenantID string, model ports.TenantModel, triggerTable string, formulas ...json.RawMessage) ([]string, error) {
	var refs []asteval.StatisticalReference
	seen := map[string]bool{}
	var aliases []string
	seenAlias := map[string]bool{}
	for _, raw := range formulas {
		if len(raw) == 0 {
			continue
		}
		var node domainast.Node
		if err := json.Unmarshal(raw, &node); err != nil {
			// Malformed formulas are reported by structural validation.
			continue
		}
		for _, alias := range asteval.CollectAnomalyAliases(node) {
			if !seenAlias[alias] {
				seenAlias[alias] = true
				aliases = append(aliases, alias)
			}
		}
		for _, ref := range asteval.CollectStatisticalReferences(node, model, triggerTable) {
			key := ref.Function + "\x00" + ref.Kind + "\x00" + ref.Name + "\x00" + ref.Stat + "\x00" + string(ref.ValueType)
			if !seen[key] {
				seen[key] = true
				refs = append(refs, ref)
			}
		}
	}
	aliasErrs, err := c.checkAnomalyAliases(ctx, tenantID, triggerTable, aliases)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return aliasErrs, nil
	}
	if !c.configured() {
		return []string{"statistical rule functions are not available: the profile and seen-value readers are not configured"}, nil
	}
	table, ok := model.Tables[triggerTable]
	if !ok {
		return []string{fmt.Sprintf("trigger object type %q not found in tenant model", triggerTable)}, nil
	}
	keyFieldError := func(function, kind, name, role, field string) string {
		f, ok := table.Fields[field]
		switch {
		case !ok || f.Archived:
			return fmt.Sprintf("%s: %s %q is keyed by field %q (%s), which is not an active field of trigger object type %q", function, kind, name, field, role, triggerTable)
		case !asteval.StatisticKeyTypeSupported(f.Type):
			return fmt.Sprintf("%s: %s %q is keyed by field %q of type %s; only string, int, bool and ip_address keys are supported", function, kind, name, field, f.Type)
		}
		return ""
	}

	var errs []string
	for _, ref := range refs {
		switch ref.Kind {
		case asteval.StatisticalReferenceProfile:
			def, found, err := c.profiles.ProfileDefinition(ctx, tenantID, ref.Name, ports.ProfileScopeEntity)
			if err != nil {
				return nil, err
			}
			if !found {
				errs = append(errs, fmt.Sprintf("%s references profile %q, which is not defined for this tenant", ref.Function, ref.Name))
				continue
			}
			if def.Status != ports.ProfileDefinitionStatusReady {
				errs = append(errs, profileNotReadyMessage(ref.Function, ref.Name, def.Status))
				continue
			}
			if msg := keyFieldError(ref.Function, "profile", ref.Name, "entity", def.EntityField); msg != "" {
				errs = append(errs, msg)
			}
			if def.PartitionField != "" {
				if msg := keyFieldError(ref.Function, "profile", ref.Name, "partition", def.PartitionField); msg != "" {
					errs = append(errs, msg)
				}
			}
			needsValues := ref.Function == asteval.FunctionZScore || ref.Function == asteval.FunctionPercentileRank ||
				(ref.Stat != "" && asteval.ProfileStatNeedsValues(ref.Stat))
			if needsValues && def.ValueType == "lookup_count" {
				errs = append(errs, fmt.Sprintf("%s: profile %q counts rows without a numeric value, so value statistics are never available", ref.Function, ref.Name))
			}
		case asteval.StatisticalReferenceSeenValueSet:
			set, found, err := c.seenValues.SeenValueSet(ctx, tenantID, ref.Name)
			if err != nil {
				return nil, err
			}
			if !found {
				errs = append(errs, fmt.Sprintf("%s references seen-value set %q, which is not defined for this tenant", ref.Function, ref.Name))
				continue
			}
			if set.Status != ports.SeenValueSetStatusActive {
				errs = append(errs, fmt.Sprintf("%s references seen-value set %q, which is not active (status %q)", ref.Function, ref.Name, set.Status))
				continue
			}
			if msg := keyFieldError(ref.Function, "seen-value set", ref.Name, "entity", set.EntityField); msg != "" {
				errs = append(errs, msg)
			}
			valueTable, ok := model.Tables[set.TableName]
			valueField, fieldOK := valueTable.Fields[set.ValueField]
			if !ok || !fieldOK {
				errs = append(errs, fmt.Sprintf("%s: seen-value set %q records %s.%s, which is not in the tenant model", ref.Function, ref.Name, set.TableName, set.ValueField))
				continue
			}
			if !asteval.StatisticKeyTypeSupported(valueField.Type) {
				errs = append(errs, fmt.Sprintf("%s: seen-value set %q records values of type %s; only string, int, bool and ip_address values are supported", ref.Function, ref.Name, valueField.Type))
				continue
			}
			want := asteval.ValueTypeForField(valueField.Type)
			if !statisticalValueTypesCompatible(ref.ValueType, want) {
				errs = append(errs, fmt.Sprintf("%s: value resolves to %s but seen-value set %q records %s values (%s.%s)", ref.Function, ref.ValueType, ref.Name, want, set.TableName, set.ValueField))
			}
		}
	}
	errs = append(errs, aliasErrs...)
	sort.Strings(errs)
	return errs, nil
}

func (c statisticalReferenceChecker) checkAnomalyAliases(ctx context.Context, tenantID, triggerTable string, aliases []string) ([]string, error) {
	if len(aliases) == 0 {
		return nil, nil
	}
	if c.aliases == nil {
		return []string{"anomaly_score is not available: the anomaly model registry is not configured"}, nil
	}
	var errs []string
	for _, name := range aliases {
		alias, found, err := c.aliases.GetAliasByName(ctx, tenantID, name)
		if err != nil {
			return nil, err
		}
		switch {
		case !found:
			errs = append(errs, fmt.Sprintf("anomaly_score references alias %q, which does not exist for this tenant", name))
		case alias.ObjectType != triggerTable:
			errs = append(errs, fmt.Sprintf("anomaly_score references alias %q, which scores %q records, not the trigger object type %q", name, alias.ObjectType, triggerTable))
		}
	}
	return errs, nil
}

// profileNotReadyMessage distinguishes a profile that ingestion is still
// building from one that is disabled; both are rejected.
func profileNotReadyMessage(function, name, status string) string {
	switch status {
	case "capturing", "backfilling":
		return fmt.Sprintf("%s references profile %q, which is not ready yet (definition status %q): ingestion is still building it, and it can be referenced once its status is \"ready\"", function, name, status)
	case "disabled":
		return fmt.Sprintf("%s references profile %q, which is not ready (definition status \"disabled\"): re-create the profile in ingestion to use it again", function, name)
	default:
		return fmt.Sprintf("%s references profile %q, which is not ready (definition status %q)", function, name, status)
	}
}

func statisticalValueTypesCompatible(got, want domainast.ValueType) bool {
	if got == want {
		return true
	}
	return (got == domainast.ValueTypeString && want == domainast.ValueTypeIPAddress) ||
		(got == domainast.ValueTypeIPAddress && want == domainast.ValueTypeString)
}

// statisticalFormulasPresent reports whether any formula uses a statistical
// function, without needing a tenant model.
func statisticalFormulasPresent(formulas []json.RawMessage) bool {
	for _, raw := range formulas {
		if len(raw) == 0 {
			continue
		}
		var node domainast.Node
		if err := json.Unmarshal(raw, &node); err != nil {
			continue
		}
		if len(asteval.CollectStatisticalReferences(node, ports.TenantModel{}, "")) > 0 || len(asteval.CollectAnomalyAliases(node)) > 0 {
			return true
		}
	}
	return false
}
