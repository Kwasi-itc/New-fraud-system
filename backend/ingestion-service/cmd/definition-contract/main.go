// definition-contract validates proposed statistical definitions (profiles
// and seen-value sets) for the decision-engine-owned AI Assist worker. It is
// read-only: it fetches the tenant's published data model with the signed
// data-model client and applies the same validation as ingestion's create
// handlers (ingestion.ValidateProfileRequest/ValidateSeenValueSetRequest).
// Nothing is created. Name uniqueness and profile equivalence (the store's
// active-identity rule: same table, entity, time, value and partition field)
// are checked against the "existing" definitions the caller supplies and
// earlier definitions in the request. Per-table caps, and equivalence with
// definitions the caller did not list, are checked by the store when a
// definition is created through the API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/clients/datamodel"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

const maxDefinitions = 50

type definition struct {
	Kind             string   `json:"kind"`
	Name             string   `json:"name"`
	TableName        string   `json:"table_name"`
	EntityField      string   `json:"entity_field"`
	TimeField        string   `json:"time_field"`
	ValueField       string   `json:"value_field"`
	PartitionField   string   `json:"partition_field"`
	SegmentField     string   `json:"segment_field"`
	ValueWindowDays  *int     `json:"value_window_days"`
	HourlyWindowDays *int     `json:"hourly_window_days"`
	CapQuantile      *float64 `json:"cap_quantile"`
	MinSamples       *int     `json:"min_samples"`
	CardinalityCap   *int     `json:"cardinality_cap"`
	RetentionDays    *int     `json:"retention_days"`
}

// existingDefinition is a definition the tenant already has. Kind and name
// are required; the identity fields and status are needed for the profile
// equivalence check and are ignored for seen-value sets.
type existingDefinition struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	TableName      string `json:"table_name"`
	EntityField    string `json:"entity_field"`
	TimeField      string `json:"time_field"`
	ValueField     string `json:"value_field"`
	PartitionField string `json:"partition_field"`
}

type definitionName struct {
	Kind string
	Name string
}

// profileIdentity mirrors the store's uniqueness rule for non-disabled
// profile rollups (createProfileDefinitionTx).
type profileIdentity struct {
	TableName, GroupField, TimeField, ValueField, PartitionField string
}

type request struct {
	TenantID    string               `json:"tenant_id"`
	Definitions []definition         `json:"definitions"`
	Existing    []existingDefinition `json:"existing"`
}

type result struct {
	Valid     bool     `json:"valid"`
	Errors    []string `json:"errors"`
	ValueType string   `json:"value_type"`
}

type modelReader interface {
	GetPublishedDataModel(ctx context.Context, tenantID uuid.UUID) (ingestion.PublishedDataModel, error)
}

func decode(source io.Reader) (request, error) {
	var input request
	decoder := json.NewDecoder(io.LimitReader(source, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return input, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return input, errors.New("expected one JSON request")
	}
	if id, err := uuid.Parse(input.TenantID); err != nil || id == uuid.Nil {
		return input, errors.New("valid tenant_id required")
	}
	if len(input.Definitions) > maxDefinitions || len(input.Existing) > 2000 {
		return input, fmt.Errorf("at most %d definitions allowed", maxDefinitions)
	}
	return input, nil
}

// validate applies the create handlers' checks to every definition.
func validate(model ingestion.PublishedDataModel, input request) []result {
	taken := map[definitionName]bool{}
	profiles := map[profileIdentity]string{}
	for _, e := range input.Existing {
		taken[definitionName{e.Kind, e.Name}] = true
		if e.Kind == "profile" && e.Status != string(ingestion.RollupStatusDisabled) && e.TableName != "" {
			profiles[profileIdentity{e.TableName, e.EntityField, e.TimeField, e.ValueField, e.PartitionField}] = e.Name
		}
	}
	results := make([]result, 0, len(input.Definitions))
	for _, d := range input.Definitions {
		r := result{Errors: []string{}}
		if !ingestion.DefinitionNamePattern.MatchString(d.Name) {
			r.Errors = append(r.Errors, "name must match "+ingestion.DefinitionNamePattern.String())
		}
		key := definitionName{d.Kind, d.Name}
		switch d.Kind {
		case "profile":
			validated, err := ingestion.ValidateProfileRequest(model, ingestion.ProfileRequest{
				Name: d.Name, TableName: d.TableName, EntityField: d.EntityField, TimeField: d.TimeField,
				ValueField: d.ValueField, PartitionField: d.PartitionField, SegmentField: d.SegmentField,
				ValueWindowDays: d.ValueWindowDays, HourlyWindowDays: d.HourlyWindowDays,
				CapQuantile: d.CapQuantile, MinSamples: d.MinSamples,
			})
			if err != nil {
				r.Errors = append(r.Errors, err.Error())
			} else {
				r.ValueType = string(validated.ValueType)
				identity := profileIdentity{d.TableName, d.EntityField, d.TimeField, d.ValueField, d.PartitionField}
				if other, found := profiles[identity]; found {
					r.Errors = append(r.Errors, fmt.Sprintf("profile %q already measures %s.%s per %s with the same time and partition fields; reference it instead of proposing a duplicate", other, d.TableName, d.ValueField, d.EntityField))
				} else {
					profiles[identity] = d.Name
				}
			}
			if d.CardinalityCap != nil || d.RetentionDays != nil {
				r.Errors = append(r.Errors, "cardinality_cap and retention_days apply to seen-value sets only")
			}
		case "seen_value_set":
			if _, _, err := ingestion.ValidateSeenValueSetRequest(model, ingestion.SeenValueSetRequest{
				Name: d.Name, TableName: d.TableName, EntityField: d.EntityField, ValueField: d.ValueField,
				CardinalityCap: d.CardinalityCap, RetentionDays: d.RetentionDays,
			}); err != nil {
				r.Errors = append(r.Errors, err.Error())
			}
			if d.TimeField != "" || d.PartitionField != "" || d.SegmentField != "" || d.ValueWindowDays != nil ||
				d.HourlyWindowDays != nil || d.CapQuantile != nil || d.MinSamples != nil {
				r.Errors = append(r.Errors, "time_field, partition_field, segment_field and window settings apply to profiles only")
			}
		default:
			r.Errors = append(r.Errors, "kind must be profile or seen_value_set")
		}
		if taken[key] {
			r.Errors = append(r.Errors, fmt.Sprintf("a %s named %q already exists for this tenant or earlier in this request", d.Kind, d.Name))
		}
		taken[key] = true
		r.Valid = len(r.Errors) == 0
		results = append(results, r)
	}
	return results
}

func run(source io.Reader, target io.Writer, reader modelReader) error {
	input, err := decode(source)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tenant := uuid.MustParse(input.TenantID)
	model, err := reader.GetPublishedDataModel(ctx, tenant)
	if err != nil {
		return fmt.Errorf("resolve published model: %w", err)
	}
	if model.TenantID != uuid.Nil && model.TenantID != tenant {
		return errors.New("published model belongs to a different tenant")
	}
	pattern := ingestion.DefinitionNamePattern.String()
	return json.NewEncoder(target).Encode(map[string]any{
		"model_revision": model.RevisionID,
		"name_constraints": map[string]any{
			"profile": map[string]string{"pattern": pattern}, "seen_value_set": map[string]string{"pattern": pattern},
		},
		"results": validate(model, input),
	})
}

func main() {
	url := os.Getenv("DATA_MODEL_SERVICE_URL")
	if url == "" {
		fmt.Fprintln(os.Stderr, "DATA_MODEL_SERVICE_URL required")
		os.Exit(1)
	}
	if err := run(os.Stdin, os.Stdout, datamodel.NewHTTPClient(url, 20*time.Second)); err != nil {
		// Authentication and transport errors are operational failures, never
		// a definition verdict; the worker records the exit failure.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
