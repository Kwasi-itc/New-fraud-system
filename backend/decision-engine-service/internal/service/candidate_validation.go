package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// CandidateDefinition is an unpublished, complete proposed iteration. It does
// not identify a persisted scenario and validation has no authoring effects.
type CandidateDefinition struct {
	ObjectType                   string          `json:"object_type"`
	TriggerFormula               json.RawMessage `json:"trigger_formula"`
	ScoreReviewThreshold         int             `json:"score_review_threshold"`
	ScoreBlockAndReviewThreshold int             `json:"score_block_and_review_threshold"`
	ScoreDeclineThreshold        int             `json:"score_decline_threshold"`
	Rules                        []CandidateRule `json:"rules"`
}

type CandidateRule struct {
	Name          string          `json:"name"`
	Formula       json.RawMessage `json:"formula"`
	ScoreModifier int             `json:"score_modifier"`
}

func (s ValidationService) ValidateCandidate(ctx context.Context, tenantID string, candidate CandidateDefinition) (IterationValidationResult, error) {
	model, err := s.dataModelReader.GetTenantModel(ctx, tenantID)
	if err != nil {
		return IterationValidationResult{}, err
	}
	return s.ValidateCandidateWithModel(model, candidate), nil
}

// ValidateCandidateWithModel also permits repeatable validation of a captured
// model in tests. Live callers resolve the model from the authenticated service.
func (s ValidationService) ValidateCandidateWithModel(model ports.TenantModel, candidate CandidateDefinition) IterationValidationResult {
	result := IterationValidationResult{Valid: true, ModelRevision: model.RevisionID}
	// Existing AST validation resolves fields and paths. Removing archived
	// metadata ensures new proposals cannot introduce archived references.
	active := model
	active.Tables = make(map[string]ports.TenantModelTable)
	for name, table := range model.Tables {
		if table.Archived {
			continue
		}
		copyTable := table
		copyTable.Fields = make(map[string]ports.TenantModelField)
		for key, field := range table.Fields {
			if !field.Archived {
				copyTable.Fields[key] = field
			}
		}
		active.Tables[name] = copyTable
	}
	if _, ok := active.Tables[candidate.ObjectType]; !ok {
		result.Valid = false
		result.Errors = append(result.Errors, fmt.Sprintf("object type %q is not active in tenant model", candidate.ObjectType))
		return result
	}
	valid, errs, warnings := s.validateRuleFormulaBytes(candidate.TriggerFormula, active, candidate.ObjectType)
	result.Valid = valid
	result.TriggerErrors = errs
	result.Warnings = warnings
	if candidate.ScoreReviewThreshold > candidate.ScoreBlockAndReviewThreshold || candidate.ScoreBlockAndReviewThreshold > candidate.ScoreDeclineThreshold {
		result.Valid = false
		result.Errors = append(result.Errors, "thresholds must satisfy review <= block_and_review <= decline")
	}
	if len(candidate.Rules) == 0 || len(candidate.Rules) > 100 {
		result.Valid = false
		result.Errors = append(result.Errors, "candidate requires between 1 and 100 rules")
	}
	for index, rule := range candidate.Rules {
		valid, errs, warnings := s.validateRuleFormulaBytes(rule.Formula, active, candidate.ObjectType)
		if rule.Name == "" {
			valid = false
			errs = append(errs, "rule name is required")
		}
		result.RuleResults = append(result.RuleResults, RuleValidationResult{RuleID: fmt.Sprint(index), Name: rule.Name, Valid: valid, Errors: errs, Warnings: warnings})
		result.Warnings = append(result.Warnings, warnings...)
		result.Valid = result.Valid && valid
	}
	return result
}
