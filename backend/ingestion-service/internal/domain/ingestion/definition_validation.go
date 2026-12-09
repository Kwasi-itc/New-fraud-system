package ingestion

import (
	"errors"
	"regexp"
	"strings"
)

// Validation of statistical definition create requests against the
// published data model. The create handlers (POST .../profiles and
// POST .../seen-value-sets) and the read-only definition-contract command
// use these functions, so a definition that validates here is accepted by
// the API under the same model revision (name uniqueness, equivalence and
// per-table caps are checked by the store when it is created).

// DefinitionNamePattern validates profile and seen-value set names. It is
// the source of truth that GET /v1/statistical-definitions/name-constraints
// publishes.
var DefinitionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// ProfileRequest is the model-dependent part of a profile create request.
// Nil optional settings take the ingestion defaults.
type ProfileRequest struct {
	Name             string
	TableName        string
	EntityField      string
	TimeField        string
	ValueField       string
	PartitionField   string
	SegmentField     string
	ValueWindowDays  *int
	HourlyWindowDays *int
	CapQuantile      *float64
	MinSamples       *int
}

// ValidatedProfile is a profile request resolved against the model.
type ValidatedProfile struct {
	Settings  ProfileDefinition
	Table     ObjectSchema
	ValueType RollupValueType
}

// SeenValueSetRequest is the model-dependent part of a seen-value set create
// request. Nil optional settings take the ingestion defaults.
type SeenValueSetRequest struct {
	Name           string
	TableName      string
	EntityField    string
	ValueField     string
	CardinalityCap *int
	RetentionDays  *int
}

// ActiveField returns the field when it exists and is not archived.
func ActiveField(table ObjectSchema, name string) (FieldSchema, bool) {
	f, ok := table.Fields[name]
	if !ok || f.Archived {
		return FieldSchema{}, false
	}
	return f, true
}

// IsTimestampType reports whether a model data type is a time.
func IsTimestampType(dt string) bool {
	s := strings.ToLower(strings.TrimSpace(dt))
	return strings.Contains(s, "time") || s == "date"
}

// ResolveRollupValueType maps the value field to a rollup value type: the
// record lookup field counts rows, int and float fields carry values.
func ResolveRollupValueType(model PublishedDataModel, table ObjectSchema, valueField string) (RollupValueType, bool) {
	if valueField == model.RecordLookupField {
		return RollupValueTypeLookupCount, true
	}
	f, ok := table.Fields[valueField]
	if !ok {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(f.DataType)) {
	case "int", "integer", "int4", "int8", "bigint":
		return RollupValueTypeInt, true
	case "float", "float8", "double precision", "numeric":
		return RollupValueTypeFloat, true
	default:
		return "", false
	}
}

func intOrDefault(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}

// ValidateProfileRequest checks the request against the model, in the same
// order and with the same messages as the create handler. It does not check
// the name pattern (the handler checks it before the idempotency claim; see
// DefinitionNamePattern).
func ValidateProfileRequest(model PublishedDataModel, req ProfileRequest) (ValidatedProfile, error) {
	table, ok := model.Tables[req.TableName]
	if !ok || table.Archived {
		return ValidatedProfile{}, errors.New("table_name not found in published model")
	}
	if _, ok := ActiveField(table, req.EntityField); !ok && req.EntityField != model.RecordLookupField {
		return ValidatedProfile{}, errors.New("entity_field not found on table")
	}
	if tf, ok := ActiveField(table, req.TimeField); !ok || !IsTimestampType(tf.DataType) {
		return ValidatedProfile{}, errors.New("time_field must be TIMESTAMPTZ")
	}
	valueType, ok := ResolveRollupValueType(model, table, req.ValueField)
	if !ok {
		return ValidatedProfile{}, errors.New("value_field must be int, float, or record lookup field")
	}
	for _, extra := range []struct{ name, label string }{{req.PartitionField, "partition_field"}, {req.SegmentField, "segment_field"}} {
		if extra.name == "" {
			continue
		}
		if _, ok := ActiveField(table, extra.name); !ok {
			return ValidatedProfile{}, errors.New(extra.label + " not found on table")
		}
		if extra.name == req.EntityField {
			return ValidatedProfile{}, errors.New(extra.label + " must differ from entity_field")
		}
	}
	if req.PartitionField != "" && req.PartitionField == req.SegmentField {
		return ValidatedProfile{}, errors.New("partition_field and segment_field must differ")
	}
	settings := ProfileDefinition{
		Name:             req.Name,
		SegmentField:     req.SegmentField,
		ValueWindowDays:  intOrDefault(req.ValueWindowDays, DefaultProfileValueWindowDays),
		HourlyWindowDays: intOrDefault(req.HourlyWindowDays, DefaultProfileHourlyWindowDays),
		CapQuantile:      DefaultProfileCapQuantile,
		MinSamples:       intOrDefault(req.MinSamples, DefaultProfileMinSamples),
	}
	if req.CapQuantile != nil {
		settings.CapQuantile = *req.CapQuantile
	}
	if err := settings.Validate(); err != nil {
		return ValidatedProfile{}, err
	}
	return ValidatedProfile{Settings: settings, Table: table, ValueType: valueType}, nil
}

// ValidateSeenValueSetRequest checks the request against the model, in the
// same order and with the same messages as the create handler, and returns
// the definition without identity, tenant, model version or creation time.
func ValidateSeenValueSetRequest(model PublishedDataModel, req SeenValueSetRequest) (SeenValueDefinition, ObjectSchema, error) {
	table, ok := model.Tables[req.TableName]
	if !ok || table.Archived {
		return SeenValueDefinition{}, ObjectSchema{}, errors.New("table_name not found in published model")
	}
	for _, f := range []struct{ name, label string }{{req.EntityField, "entity_field"}, {req.ValueField, "value_field"}} {
		if _, ok := ActiveField(table, f.name); !ok && f.name != model.RecordLookupField {
			return SeenValueDefinition{}, ObjectSchema{}, errors.New(f.label + " not found on table")
		}
	}
	def := SeenValueDefinition{
		Name:           req.Name,
		TableName:      table.Name,
		EntityField:    req.EntityField,
		ValueField:     req.ValueField,
		CardinalityCap: intOrDefault(req.CardinalityCap, DefaultSeenValueCardinalityCap),
		RetentionDays:  intOrDefault(req.RetentionDays, DefaultSeenValueRetentionDays),
	}
	if err := def.Validate(); err != nil {
		return SeenValueDefinition{}, ObjectSchema{}, err
	}
	return def, table, nil
}
