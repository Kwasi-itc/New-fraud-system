package service

import (
	"context"
	"encoding/json"
	"fmt"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

type RuleValidationResult struct {
	RuleID   string   `json:"rule_id"`
	Name     string   `json:"name"`
	Valid    bool     `json:"valid"`
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings,omitempty"`
}

type IterationValidationResult struct {
	Valid         bool                   `json:"valid"`
	ModelRevision string                 `json:"model_revision"`
	TriggerErrors []string               `json:"trigger_errors"`
	RuleResults   []RuleValidationResult `json:"rule_results"`
	Errors        []string               `json:"errors"`
	Warnings      []string               `json:"warnings,omitempty"`
}

type FormulaValidationResult struct {
	Valid         bool     `json:"valid"`
	ModelRevision string   `json:"model_revision"`
	Errors        []string `json:"errors"`
	Warnings      []string `json:"warnings,omitempty"`
}

type IterationValidator interface {
	ValidateIteration(ctx context.Context, tenantID, scenarioID, iterationID string) (IterationValidationResult, error)
}

type ValidationService struct {
	dataModelReader             ports.DataModelReader
	scenarioRepo                ports.ScenarioRepository
	iterationRepo               ports.ScenarioIterationRepository
	ruleRepo                    ports.RuleRepository
	aggregatePushdownMode       string
	aggregatePushdownAggregates []string
	statistics                  statisticalReferenceChecker
}

func NewValidationService(
	dataModelReader ports.DataModelReader,
	scenarioRepo ports.ScenarioRepository,
	iterationRepo ports.ScenarioIterationRepository,
	ruleRepo ports.RuleRepository,
) ValidationService {
	return ValidationService{
		dataModelReader: dataModelReader,
		scenarioRepo:    scenarioRepo,
		iterationRepo:   iterationRepo,
		ruleRepo:        ruleRepo,
	}
}

func (s *ValidationService) SetAggregatePushdownPolicy(mode string, aggregates []string) {
	s.aggregatePushdownMode = mode
	s.aggregatePushdownAggregates = append([]string(nil), aggregates...)
}

// SetStatisticsReaders enables the check that profiles and seen-value sets
// named by statistical functions exist and are usable for the tenant.
// Without readers, formulas using those functions fail validation.
func (s *ValidationService) SetStatisticsReaders(profiles ports.ProfileReader, seenValues ports.SeenValueReader) {
	s.statistics.profiles = profiles
	s.statistics.seenValues = seenValues
}

// SetAnomalyAliasReader enables the check that aliases named by
// anomaly_score exist for the tenant and score the trigger object type.
// Without it, formulas using anomaly_score fail validation.
func (s *ValidationService) SetAnomalyAliasReader(aliases ports.AnomalyAliasReader) {
	s.statistics.aliases = aliases
}

func (s ValidationService) ValidateFormula(ctx context.Context, tenantID, scenarioID string, formula json.RawMessage) (FormulaValidationResult, error) {
	scn, err := s.scenarioRepo.GetByID(ctx, tenantID, scenarioID)
	if err != nil {
		return FormulaValidationResult{}, err
	}
	model, err := s.dataModelReader.GetTenantModel(ctx, tenantID)
	if err != nil {
		return FormulaValidationResult{}, err
	}

	result := FormulaValidationResult{
		Valid:         true,
		ModelRevision: model.RevisionID,
	}
	if _, ok := model.Tables[scn.TriggerObjectType]; !ok {
		result.Valid = false
		result.Errors = append(result.Errors, fmt.Sprintf("trigger object type %q not found in tenant model", scn.TriggerObjectType))
		return result, nil
	}

	valid, errs, warnings := s.validateRuleFormulaBytes(formula, model, scn.TriggerObjectType)
	if valid {
		refErrs, err := s.statistics.check(ctx, tenantID, model, scn.TriggerObjectType, formula)
		if err != nil {
			return FormulaValidationResult{}, err
		}
		if len(refErrs) > 0 {
			valid = false
			errs = append(errs, refErrs...)
		}
	}
	result.Valid = valid
	result.Errors = errs
	result.Warnings = warnings
	return result, nil
}

func (s ValidationService) validateRuleFormulaBytes(
	formula json.RawMessage,
	model ports.TenantModel,
	triggerObjectType string,
) (bool, []string, []string) {
	if len(formula) == 0 {
		return false, []string{"rule formula is required"}, nil
	}
	var node domainast.Node
	if err := json.Unmarshal(formula, &node); err != nil {
		return false, []string{"rule formula is not valid JSON AST"}, nil
	}

	valueType, errs := asteval.ValidateNode(node, model, triggerObjectType)
	if len(s.aggregatePushdownMode) > 0 || len(s.aggregatePushdownAggregates) > 0 {
		errs = append(errs, asteval.ValidateAggregatorPolicy(node, s.aggregatePushdownMode, s.aggregatePushdownAggregates)...)
	}
	warnings := asteval.LintAggregatorWarnings(node)
	if valueType != domainast.ValueTypeBool {
		errs = append(errs, "rule formula must return a boolean")
	}
	return len(errs) == 0, errs, warnings
}

func (s ValidationService) ValidateIteration(ctx context.Context, tenantID, scenarioID, iterationID string) (IterationValidationResult, error) {
	result := IterationValidationResult{
		Valid: true,
	}

	scn, err := s.scenarioRepo.GetByID(ctx, tenantID, scenarioID)
	if err != nil {
		return IterationValidationResult{}, err
	}
	_, err = s.iterationRepo.GetByID(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return IterationValidationResult{}, err
	}
	rules, err := s.ruleRepo.ListByIteration(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return IterationValidationResult{}, err
	}
	model, err := s.dataModelReader.GetTenantModel(ctx, tenantID)
	if err != nil {
		return IterationValidationResult{}, err
	}
	result.ModelRevision = model.RevisionID

	if _, ok := model.Tables[scn.TriggerObjectType]; !ok {
		result.Valid = false
		result.Errors = append(result.Errors, fmt.Sprintf("trigger object type %q not found in tenant model", scn.TriggerObjectType))
		return result, nil
	}

	iteration, err := s.iterationRepo.GetByID(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return IterationValidationResult{}, err
	}

	if len(iteration.TriggerFormula) == 0 {
		result.Valid = false
		result.TriggerErrors = append(result.TriggerErrors, "trigger formula is required")
	} else {
		var triggerNode domainast.Node
		if err := json.Unmarshal(iteration.TriggerFormula, &triggerNode); err != nil {
			result.Valid = false
			result.TriggerErrors = append(result.TriggerErrors, "trigger formula is not valid JSON AST")
		} else {
			valueType, errs := asteval.ValidateNode(triggerNode, model, scn.TriggerObjectType)
			if len(s.aggregatePushdownMode) > 0 || len(s.aggregatePushdownAggregates) > 0 {
				errs = append(errs, asteval.ValidateAggregatorPolicy(triggerNode, s.aggregatePushdownMode, s.aggregatePushdownAggregates)...)
			}
			result.Warnings = append(result.Warnings, asteval.LintAggregatorWarnings(triggerNode)...)
			if len(errs) > 0 {
				result.Valid = false
				result.TriggerErrors = append(result.TriggerErrors, errs...)
			}
			if valueType != domainast.ValueTypeBool {
				result.Valid = false
				result.TriggerErrors = append(result.TriggerErrors, "trigger formula must return a boolean")
			}
		}
	}

	if iteration.ScoreReviewThreshold == nil ||
		iteration.ScoreBlockAndReviewThreshold == nil ||
		iteration.ScoreDeclineThreshold == nil {
		result.Valid = false
		result.Errors = append(result.Errors, "all score thresholds are required")
	} else if *iteration.ScoreBlockAndReviewThreshold < *iteration.ScoreReviewThreshold ||
		*iteration.ScoreDeclineThreshold < *iteration.ScoreBlockAndReviewThreshold {
		result.Valid = false
		result.Errors = append(result.Errors, "thresholds must satisfy review <= block_and_review <= decline")
	}

	for _, rule := range rules {
		valid, errs, ruleWarnings := s.validateRuleFormulaBytes(rule.Formula, model, scn.TriggerObjectType)
		if valid {
			refErrs, err := s.statistics.check(ctx, tenantID, model, scn.TriggerObjectType, rule.Formula)
			if err != nil {
				return IterationValidationResult{}, err
			}
			if len(refErrs) > 0 {
				valid = false
				errs = append(errs, refErrs...)
			}
		}
		ruleResult := RuleValidationResult{
			RuleID:   rule.ID,
			Name:     rule.Name,
			Valid:    valid,
			Errors:   errs,
			Warnings: ruleWarnings,
		}
		result.Warnings = append(result.Warnings, ruleWarnings...)

		if !ruleResult.Valid {
			result.Valid = false
		}
		result.RuleResults = append(result.RuleResults, ruleResult)
	}

	return result, nil
}
