package dto

import (
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

type RuleFunctionArgumentResponse struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
	// Additive, machine-readable forms of what validation enforces.
	Position      int                                 `json:"position,omitempty"`
	ValueKind     string                              `json:"value_kind,omitempty"`
	AllowedValues []string                            `json:"allowed_values,omitempty"`
	Constraints   *RuleFunctionArgumentConstraintsDTO `json:"constraints,omitempty"`
}

// RuleFunctionArgumentConstraintsDTO bounds an open set of constants.
type RuleFunctionArgumentConstraintsDTO struct {
	Pattern            string `json:"pattern,omitempty"`
	MaxBytes           int    `json:"max_bytes,omitempty"`
	Format             string `json:"format,omitempty"`
	MaxDurationSeconds int64  `json:"max_duration_seconds,omitempty"`
	CaseInsensitive    bool   `json:"case_insensitive,omitempty"`
}

type RuleFunctionResponse struct {
	Name              string                         `json:"name"`
	Category          string                         `json:"category"`
	Description       string                         `json:"description"`
	ReturnType        string                         `json:"return_type"`
	PositionalArity   *int                           `json:"positional_arity,omitempty"`
	SupportsNamedArgs bool                           `json:"supports_named_args"`
	Arguments         []RuleFunctionArgumentResponse `json:"arguments"`
	RequiresModel     bool                           `json:"requires_model"`
	RequiresDataRead  bool                           `json:"requires_data_read"`
	RequiresPlatform  bool                           `json:"requires_platform"`
	RequiresFeature   string                         `json:"requires_feature,omitempty"`
	Example           string                         `json:"example"`
}

func AdaptRuleFunctionCatalog(items []ast_eval.FunctionDescriptor) []RuleFunctionResponse {
	out := make([]RuleFunctionResponse, len(items))
	for i, item := range items {
		args := make([]RuleFunctionArgumentResponse, len(item.Arguments))
		for j, arg := range item.Arguments {
			args[j] = RuleFunctionArgumentResponse{
				Name:          arg.Name,
				Kind:          arg.Kind,
				Required:      arg.Required,
				Description:   arg.Description,
				Position:      arg.Position,
				ValueKind:     arg.ValueKind,
				AllowedValues: arg.AllowedValues,
			}
			if c := arg.Constraints; c != nil {
				args[j].Constraints = &RuleFunctionArgumentConstraintsDTO{
					Pattern:            c.Pattern,
					MaxBytes:           c.MaxBytes,
					Format:             c.Format,
					MaxDurationSeconds: int64(c.MaxDuration.Seconds()),
					CaseInsensitive:    c.CaseInsensitive,
				}
			}
		}
		out[i] = RuleFunctionResponse{
			Name:              item.Name,
			Category:          item.Category,
			Description:       item.Description,
			ReturnType:        string(item.ReturnType),
			PositionalArity:   item.PositionalArity,
			SupportsNamedArgs: item.SupportsNamedArgs,
			Arguments:         args,
			RequiresModel:     item.RequiresModel,
			RequiresDataRead:  item.RequiresDataRead,
			RequiresPlatform:  item.RequiresPlatform,
			RequiresFeature:   item.RequiresFeature,
			Example:           item.Example,
		}
	}
	return out
}

// NameConstraintResponse is the validation of one kind of name authored
// outside rule formulas but referenced by them.
type NameConstraintResponse struct {
	Pattern           string   `json:"pattern"`
	MaxBytes          int      `json:"max_bytes,omitempty"`
	ForbiddenSuffixes []string `json:"forbidden_suffixes,omitempty"`
}

// NameConstraintsResponse lists the names the decision engine validates.
// Statistical profile and seen-value set names are owned and published by
// ingestion-service (GET /v1/statistical-definitions/name-constraints).
type NameConstraintsResponse struct {
	AnomalyAlias      NameConstraintResponse `json:"anomaly_alias"`
	AnomalyFeatureSet NameConstraintResponse `json:"anomaly_feature_set"`
	AnomalyFeature    NameConstraintResponse `json:"anomaly_feature"`
}

// RuleNameConstraints is built from the validators' own patterns.
func RuleNameConstraints() NameConstraintsResponse {
	return NameConstraintsResponse{
		AnomalyAlias:      NameConstraintResponse{Pattern: ast_eval.AnomalyAliasPattern()},
		AnomalyFeatureSet: NameConstraintResponse{Pattern: ast_eval.AnomalyAliasPattern()},
		AnomalyFeature: NameConstraintResponse{Pattern: anomaly.FeatureNamePattern(), MaxBytes: anomaly.MaxFeatureNameBytes,
			ForbiddenSuffixes: []string{anomaly.MissingIndicatorSuffix}},
	}
}
