// adaptation-contract exposes read-only model/catalog and AST validation to the
// scheduled Python worker. Requests and responses are single JSON documents.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/datamodel"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/dto"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	"github.com/google/uuid"
)

type request struct {
	TenantID   string                        `json:"tenant_id"`
	Candidates []service.CandidateDefinition `json:"candidates"`
	// Tenant-setup keys (setup.go). Absent in hourly review requests, whose
	// response is unchanged.
	StatisticalDefinitions *statisticalDefinitions `json:"statistical_definitions,omitempty"`
	FeatureSets            []featureSetRequest     `json:"feature_sets,omitempty"`
}

func run(source io.Reader, target io.Writer) error {
	var input request
	decoder := json.NewDecoder(io.LimitReader(source, 2<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("expected one JSON request")
	}
	if id, err := uuid.Parse(input.TenantID); err != nil || id == uuid.Nil {
		return errors.New("valid tenant_id required")
	}
	if len(input.Candidates) > 10 {
		return errors.New("at most 10 candidates allowed")
	}
	if len(input.FeatureSets) > maxFeatureSets {
		return fmt.Errorf("at most %d feature sets allowed", maxFeatureSets)
	}
	setup := input.StatisticalDefinitions != nil || input.FeatureSets != nil
	definitions, err := newOverlay(input.StatisticalDefinitions)
	if err != nil {
		return err
	}
	url := os.Getenv("DATA_MODEL_SERVICE_URL")
	if url == "" {
		return errors.New("DATA_MODEL_SERVICE_URL required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reader := datamodel.NewHTTPClient(url, 20*time.Second)
	model, err := reader.GetTenantModel(ctx, input.TenantID)
	if err != nil {
		return fmt.Errorf("resolve tenant model: %w", err)
	}
	validator := service.NewValidationService(reader, nil, nil, nil)
	mode := os.Getenv("AGGREGATE_PUSHDOWN_MODE")
	if mode == "" {
		mode = "enabled"
	}
	aggregates := os.Getenv("AGGREGATE_PUSHDOWN_AGGREGATES")
	if aggregates == "" {
		aggregates = "count,sum,avg,count_distinct"
	}
	validator.SetAggregatePushdownPolicy(mode, strings.Split(aggregates, ","))
	results := make([]service.IterationValidationResult, 0, len(input.Candidates))
	if !setup {
		for _, candidate := range input.Candidates {
			results = append(results, validator.ValidateCandidateWithModel(model, candidate))
		}
	}
	catalog, err := canonicalFunctionCatalog()
	if err != nil {
		return err
	}
	response := map[string]any{
		"model": model, "rule_functions": catalog,
		"aggregate_policy": map[string]any{"mode": mode, "allowed": strings.Split(aggregates, ",")},
		"validations":      results,
	}
	if setup {
		// The real reference checker, over existing plus proposed definitions.
		validator.SetStatisticsReaders(definitions, definitions)
		references := make([][][]reference, 0, len(input.Candidates))
		for _, candidate := range input.Candidates {
			result, err := validator.ValidateCandidateAgainst(ctx, input.TenantID, model, candidate)
			if err != nil {
				return err
			}
			results = append(results, result)
			perRule := make([][]reference, 0, len(candidate.Rules))
			for _, rule := range candidate.Rules {
				perRule = append(perRule, definitions.references(model, candidate.ObjectType, rule.Formula))
			}
			references = append(references, append([][]reference{definitions.references(model, candidate.ObjectType, candidate.TriggerFormula)}, perRule...))
		}
		featureResults := make([]featureSetValidation, 0, len(input.FeatureSets))
		for _, set := range input.FeatureSets {
			result, err := definitions.validateFeatureSet(ctx, input.TenantID, model, set, service.ValidateFeatureSetDraft)
			if err != nil {
				return err
			}
			featureResults = append(featureResults, result)
		}
		response["validations"] = results
		// candidate_references[i][0] is the trigger; [i][1+k] is rule k.
		response["candidate_references"] = references
		response["feature_validations"] = featureResults
		response["feature_functions"] = asteval.FeatureFunctions()
		response["name_constraints"] = dto.RuleNameConstraints()
	}
	return json.NewEncoder(target).Encode(response)
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		// Authentication and transport errors are operational failures, never an
		// AST verdict. The parent records the exit failure separately.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
