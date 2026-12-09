// Package anomaly holds the code-independent contracts of the anomaly model
// (STATISTICAL_INTELLIGENCE_PLAN.md section 3.7): feature definitions and
// feature sets, the "tree ensemble v1" artifact format, its scorer and the
// parity check. Nothing here performs I/O.
package anomaly

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// Feature kinds: the declared output of a feature expression and how it is
// encoded as one float64 model input.
const (
	// FeatureKindNumeric: the expression returns a number; encoded as is.
	// Non-finite values are treated as missing.
	FeatureKindNumeric = "numeric"
	// FeatureKindBoolean: the expression returns a bool; true = 1, false = 0.
	FeatureKindBoolean = "boolean"
	// FeatureKindCategorical: the expression returns a string; encoded as the
	// 0-based index of the value in Categories, len(Categories) for any other
	// value ("other").
	FeatureKindCategorical = "categorical"
)

// Limits of one feature set. They bound the per-decision evaluation cost and
// the logged vector size.
const (
	MaxFeatures            = 64
	MaxAggregatorFeatures  = 8
	MaxCategories          = 256
	MaxCategoryBytes       = 200
	MaxFeatureNameBytes    = 63
	MaxExpressionBytes     = 16 << 10
	MissingIndicatorSuffix = "__missing"
)

var featureNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// FeatureNamePattern is the pattern ValidateFeatureShape enforces on feature
// names (which additionally must not end with MissingIndicatorSuffix).
func FeatureNamePattern() string { return featureNamePattern.String() }

// NullPolicy says how a null (missing) feature value is presented to a model.
// Impute is the input value used when the feature is null. MissingIndicator
// adds a derived 0/1 input "<name>__missing" right after the feature.
type NullPolicy struct {
	Impute           float64 `json:"impute"`
	MissingIndicator bool    `json:"missing_indicator"`
}

// Feature is one named rule-language expression with a declared encoding.
type Feature struct {
	Name       string         `json:"name"`
	Kind       string         `json:"kind"`
	Expression domainast.Node `json:"expression"`
	// Categories is required for categorical features and forbidden otherwise.
	Categories []string   `json:"categories,omitempty"`
	NullPolicy NullPolicy `json:"null_policy"`
}

// Input is one model input derived from a feature: the feature value itself,
// or its missing indicator.
type Input struct {
	Name string
	// Feature is the index of the source feature.
	Feature int
	// Indicator is true for the derived "<name>__missing" input.
	Indicator bool
	Impute    float64
}

// Error is a validation error of a feature set or artifact; its message is
// safe to return to the caller. Details, when present, itemise a feature-set
// validation failure; Message always carries the same findings as one string.
type Error struct {
	Code    string
	Message string
	Details []Detail
}

// Detail is one structured feature-set validation finding.
type Detail struct {
	// Feature is the feature's name; empty for a finding about the whole set.
	Feature string `json:"feature,omitempty"`
	// Code is a stable machine-readable DetailCode* value.
	Code string `json:"code"`
	// Message describes the finding without the "feature \"name\": " prefix.
	Message string `json:"message"`
}

// Stable Detail codes. Clients may branch on them; add new codes rather than
// changing the meaning of existing ones.
const (
	// Feature shape, checked without the tenant model.
	DetailCodeInvalidName          = "invalid_name"
	DetailCodeDuplicateName        = "duplicate_name"
	DetailCodeInputNameCollision   = "input_name_collision"
	DetailCodeInvalidKind          = "invalid_kind"
	DetailCodeCategoriesNotAllowed = "categories_not_allowed"
	DetailCodeInvalidCategories    = "invalid_categories"
	DetailCodeInvalidImpute        = "invalid_impute"
	DetailCodeConstantExpression   = "constant_expression"
	DetailCodeExpressionTooLarge   = "expression_too_large"
	DetailCodeFeatureCount         = "feature_count"
	// Checked against the tenant model.
	DetailCodeObjectTypeInactive = "object_type_inactive"
	DetailCodeInvalidExpression  = "invalid_expression"
	DetailCodeKindMismatch       = "kind_mismatch"
	DetailCodeTooManyAggregators = "too_many_aggregators"
	// DetailCodeInvalidReference covers statistical-function and anomaly
	// alias references, which are checked across the whole set at once.
	DetailCodeInvalidReference = "invalid_reference"
)

// DetailText renders one detail as it appears in Error.Message.
func DetailText(d Detail) string {
	if d.Feature == "" {
		return d.Message
	}
	return fmt.Sprintf("feature %q: %s", d.Feature, d.Message)
}

// JoinDetails renders details as one "; "-separated string.
func JoinDetails(details []Detail) string {
	parts := make([]string, len(details))
	for i, d := range details {
		parts[i] = DetailText(d)
	}
	return strings.Join(parts, "; ")
}

// InvalidFeatureSet returns a validation error whose message is prefix
// followed by the joined details, and which carries the details.
func InvalidFeatureSet(prefix string, details []Detail) *Error {
	return &Error{Code: "invalid_request", Message: prefix + JoinDetails(details), Details: details}
}

// invalidFeature returns a validation error about one feature: the message is
// "feature \"name\": <message>" with a matching detail.
func invalidFeature(feature, code, format string, args ...any) *Error {
	d := Detail{Feature: feature, Code: code, Message: fmt.Sprintf(format, args...)}
	return &Error{Code: "invalid_request", Message: DetailText(d), Details: []Detail{d}}
}

func (e *Error) Error() string { return e.Message }

// Invalid returns a validation error.
func Invalid(format string, args ...any) *Error {
	return &Error{Code: "invalid_request", Message: fmt.Sprintf(format, args...)}
}

// Conflict returns a state conflict error.
func Conflict(format string, args ...any) *Error {
	return &Error{Code: "conflict", Message: fmt.Sprintf(format, args...)}
}

// NotFound returns a not-found error.
func NotFound(format string, args ...any) *Error {
	return &Error{Code: "not_found", Message: fmt.Sprintf(format, args...)}
}

// ValidateFeatureShape checks one feature without the tenant model: name,
// kind, categories and null policy. Expression semantics (functions, fields,
// result type) are validated against the tenant model by the rule runtime.
func ValidateFeatureShape(f Feature) error {
	if !featureNamePattern.MatchString(f.Name) || strings.HasSuffix(f.Name, MissingIndicatorSuffix) {
		return &Error{Code: "invalid_request",
			Message: fmt.Sprintf("feature name %q must match ^[a-z][a-z0-9_]{0,62}$ and must not end with %q", f.Name, MissingIndicatorSuffix),
			Details: []Detail{{Feature: f.Name, Code: DetailCodeInvalidName,
				Message: fmt.Sprintf("name must match ^[a-z][a-z0-9_]{0,62}$ and must not end with %q", MissingIndicatorSuffix)}}}
	}
	switch f.Kind {
	case FeatureKindNumeric, FeatureKindBoolean:
		if len(f.Categories) > 0 {
			return invalidFeature(f.Name, DetailCodeCategoriesNotAllowed, "categories are only allowed for categorical features")
		}
	case FeatureKindCategorical:
		if len(f.Categories) == 0 || len(f.Categories) > MaxCategories {
			return invalidFeature(f.Name, DetailCodeInvalidCategories, "categorical features need 1 to %d categories", MaxCategories)
		}
		seen := make(map[string]bool, len(f.Categories))
		for _, c := range f.Categories {
			if c == "" || len(c) > MaxCategoryBytes || seen[c] {
				return invalidFeature(f.Name, DetailCodeInvalidCategories, "categories must be unique non-empty strings of at most %d bytes", MaxCategoryBytes)
			}
			seen[c] = true
		}
	default:
		return invalidFeature(f.Name, DetailCodeInvalidKind, "kind must be numeric, boolean or categorical")
	}
	if math.IsNaN(f.NullPolicy.Impute) || math.IsInf(f.NullPolicy.Impute, 0) {
		return invalidFeature(f.Name, DetailCodeInvalidImpute, "null_policy.impute must be a finite number")
	}
	if f.Expression.Function == "" || strings.EqualFold(f.Expression.Function, "constant") {
		return invalidFeature(f.Name, DetailCodeConstantExpression, "expression must be a function, not a constant")
	}
	raw, err := json.Marshal(f.Expression)
	if err != nil {
		return invalidFeature(f.Name, DetailCodeInvalidExpression, "expression cannot be encoded: %v", err)
	}
	if len(raw) > MaxExpressionBytes {
		return invalidFeature(f.Name, DetailCodeExpressionTooLarge, "expression is larger than %d bytes", MaxExpressionBytes)
	}
	return nil
}

// ValidateFeatureList checks the list shape: count and unique names, and the
// derived input names.
func ValidateFeatureList(features []Feature) error {
	if len(features) == 0 || len(features) > MaxFeatures {
		return InvalidFeatureSet("", []Detail{{Code: DetailCodeFeatureCount, Message: fmt.Sprintf("a feature set needs 1 to %d features", MaxFeatures)}})
	}
	names := make(map[string]bool, len(features)*2)
	for _, f := range features {
		if err := ValidateFeatureShape(f); err != nil {
			return err
		}
		if names[f.Name] {
			return &Error{Code: "invalid_request", Message: fmt.Sprintf("feature name %q is used twice", f.Name),
				Details: []Detail{{Feature: f.Name, Code: DetailCodeDuplicateName, Message: "name is used twice"}}}
		}
		names[f.Name] = true
	}
	for _, in := range Inputs(features) {
		if in.Indicator && names[in.Name] {
			return &Error{Code: "invalid_request", Message: fmt.Sprintf("input name %q collides with a feature name", in.Name),
				Details: []Detail{{Feature: features[in.Feature].Name, Code: DetailCodeInputNameCollision,
					Message: fmt.Sprintf("missing-indicator input %q collides with a feature name", in.Name)}}}
		}
	}
	return nil
}

// Inputs expands features into model inputs, in order: each feature, then its
// missing indicator when declared.
func Inputs(features []Feature) []Input {
	out := make([]Input, 0, len(features))
	for i, f := range features {
		out = append(out, Input{Name: f.Name, Feature: i, Impute: f.NullPolicy.Impute})
		if f.NullPolicy.MissingIndicator {
			out = append(out, Input{Name: f.Name + MissingIndicatorSuffix, Feature: i, Indicator: true})
		}
	}
	return out
}

// canonicalFeatureSet is the hashed content of a feature set version. Field
// order is fixed by the struct; encoding/json sorts map keys inside
// expressions, so equal content always hashes equally.
type canonicalFeatureSet struct {
	Format     string    `json:"format"`
	ObjectType string    `json:"object_type"`
	Features   []Feature `json:"features"`
}

// FeatureSetHashFormat versions the hashed content layout.
const FeatureSetHashFormat = "anomaly_feature_set.v1"

// ContentHash returns "sha256:<hex>" over the canonical JSON of the object
// type and the ordered features (names, kinds, expressions, categories, null
// policies). The tenant model revision is deliberately not part of the hash:
// the same features re-validated against a new revision keep their identity,
// so an artifact trained on them stays bound to them (see bindings).
func ContentHash(objectType string, features []Feature) (string, error) {
	raw, err := json.Marshal(canonicalFeatureSet{Format: FeatureSetHashFormat, ObjectType: objectType, Features: features})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// NormalizeFeatures round-trips features through JSON so numbers inside
// expressions have their canonical decoded form (float64) and expressions
// using the legacy "name" key are stored with "function".
func NormalizeFeatures(features []Feature) ([]Feature, error) {
	raw, err := json.Marshal(features)
	if err != nil {
		return nil, err
	}
	var out []Feature
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// EncodeValue encodes one evaluated feature value. missing is true for null
// (and for non-finite numbers). An error means the expression returned a type
// that does not match the declared kind, which validation should have
// prevented; callers treat it as a failed feature.
func EncodeValue(f Feature, value any) (encoded float64, missing bool, err error) {
	if value == nil {
		return 0, true, nil
	}
	switch f.Kind {
	case FeatureKindNumeric:
		v, ok := numberValue(value)
		if !ok {
			return 0, false, fmt.Errorf("feature %q: expected a number, got %T", f.Name, value)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, true, nil
		}
		return v, false, nil
	case FeatureKindBoolean:
		b, ok := value.(bool)
		if !ok {
			return 0, false, fmt.Errorf("feature %q: expected a bool, got %T", f.Name, value)
		}
		if b {
			return 1, false, nil
		}
		return 0, false, nil
	case FeatureKindCategorical:
		s, ok := value.(string)
		if !ok {
			return 0, false, fmt.Errorf("feature %q: expected a string, got %T", f.Name, value)
		}
		for i, c := range f.Categories {
			if c == s {
				return float64(i), false, nil
			}
		}
		return float64(len(f.Categories)), false, nil
	default:
		return 0, false, fmt.Errorf("feature %q: unknown kind %q", f.Name, f.Kind)
	}
}

func numberValue(value any) (float64, bool) {
	switch n := value.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		v, err := n.Float64()
		return v, err == nil
	default:
		return 0, false
	}
}
