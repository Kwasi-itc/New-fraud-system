package ast_eval

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// FunctionAnomalyScore returns the calibrated 0..100 score of the model an
// alias points to (STATISTICAL_INTELLIGENCE_PLAN.md section 3.7).
const FunctionAnomalyScore = "anomaly_score"

// SemanticsV2 is the evaluation semantics feature expressions always use.
const SemanticsV2 = "v2"

var anomalyAliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// AnomalyAliasPattern is the pattern ValidAnomalyAliasName enforces.
func AnomalyAliasPattern() string { return anomalyAliasPattern.String() }

// ValidAnomalyAliasName reports whether name is a well-formed alias name.
func ValidAnomalyAliasName(name string) bool { return anomalyAliasPattern.MatchString(name) }

// AnomalyScorer resolves anomaly_score for one decision evaluation. The
// implementation reads only process memory (the registry snapshot and the
// request's feature vectors); it never reads the database. It memoizes per
// alias, so evidence rebuilding returns the same outcome.
type AnomalyScorer interface {
	ScoreAlias(ctx context.Context, alias string, runtime Runtime) (AnomalyOutcome, error)
}

// AnomalyOutcome is one alias resolution. Score is nil when the engine has
// any doubt; Details then carries a null_reason. Details is the rule
// evidence: alias, model id and checksum, feature set version, score, raw
// score and top contributing inputs.
type AnomalyOutcome struct {
	Score   *float64
	Details map[string]any
}

func anomalyAliasArgument(node domainast.Node) (string, error) {
	alias, ok := constantStringNode(node.NamedChildren["alias"])
	if !ok || !ValidAnomalyAliasName(alias) {
		return "", fmt.Errorf("anomaly_score requires a constant alias name")
	}
	return alias, nil
}

func evaluateAnomalyOutcome(ctx context.Context, node domainast.Node, runtime Runtime) (AnomalyOutcome, error) {
	alias, err := anomalyAliasArgument(node)
	if err != nil {
		return AnomalyOutcome{}, err
	}
	if runtime.Anomaly == nil {
		// Contexts without the anomaly runtime (for example a backtest
		// configured without it) answer null with a reason, never a score.
		return AnomalyOutcome{Details: map[string]any{"alias": alias, "null_reason": "registry_unavailable"}}, nil
	}
	return runtime.Anomaly.ScoreAlias(ctx, alias, runtime)
}

func evaluateAnomalyScore(ctx context.Context, node domainast.Node, runtime Runtime) (any, error) {
	outcome, err := evaluateAnomalyOutcome(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	if outcome.Score == nil {
		return nil, nil
	}
	return *outcome.Score, nil
}

func anomalyScoreDetails(ctx context.Context, node domainast.Node, runtime Runtime) (map[string]any, error) {
	outcome, err := evaluateAnomalyOutcome(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	return outcome.Details, nil
}

func validateAnomalyScore(node domainast.Node) (domainast.ValueType, []string) {
	var errs []string
	if len(node.Children) > 0 {
		errs = append(errs, "anomaly_score does not accept positional children; use the named child \"alias\"")
	}
	for name := range node.NamedChildren {
		if name != "alias" {
			errs = append(errs, fmt.Sprintf("anomaly_score does not accept named child %q", name))
		}
	}
	sort.Strings(errs)
	aliasNode, ok := node.NamedChildren["alias"]
	switch {
	case !ok:
		errs = append(errs, "anomaly_score requires named child \"alias\"")
	case aliasNode.Function != "" && aliasNode.Function != "constant":
		errs = append(errs, "anomaly_score alias must be a constant string")
	default:
		if alias, isString := aliasNode.Constant.(string); !isString || !ValidAnomalyAliasName(alias) {
			errs = append(errs, "anomaly_score alias must be a constant name matching ^[a-z][a-z0-9_]{0,62}$")
		}
	}
	if len(errs) > 0 {
		return domainast.ValueTypeUnknown, errs
	}
	return domainast.ValueTypeNumber, nil
}

// CollectAnomalyAliases returns the distinct constant alias names used by
// anomaly_score in node, sorted.
func CollectAnomalyAliases(node domainast.Node) []string {
	seen := map[string]bool{}
	walkASTNodes(node, func(n domainast.Node) {
		if canonicalFunctionName(n.Function) != FunctionAnomalyScore {
			return
		}
		if alias, ok := constantStringNode(n.NamedChildren["alias"]); ok {
			seen[alias] = true
		}
	})
	out := make([]string, 0, len(seen))
	for alias := range seen {
		out = append(out, alias)
	}
	sort.Strings(out)
	return out
}

// Feature expressions (anomaly feature sets) use a subset of the rule
// language. A feature must mean the same thing whenever it is evaluated (at
// collection, at scoring, and in every decision of a multi-scenario
// request), and its cost is paid on every decision of the object type, so:
//
//   - allowed: pure functions (tier 0), cached local reads and statistical
//     baselines (tier 1), and Aggregator (tier 3, at most
//     MaxFeatureAggregators per feature set, shared with rules through the
//     per-decision aggregate cache);
//   - denied: anomaly_score (a feature cannot depend on a model),
//     past_decision_count (depends on how many decisions earlier scenarios
//     of the same request already wrote), the tier-2 lookups related_count,
//     related_records, related_field and database_access (unbounded per-call
//     reads), fuzzy matching, string building, ScoreComputation and Switch
//     (string or scoring outputs, not features), and the list helpers that
//     act on lists produced by the denied lookups.
var featureAllowedFunctions = map[string]bool{
	"constant": true, "field_ref": true, "payload": true,
	"and": true, "or": true, "not": true,
	"eq": true, "neq": true, "gt": true, "gte": true, "lt": true, "lte": true,
	"contains": true, "string_not_contain": true, "in": true, "contains_any": true, "contains_none": true,
	"starts_with": true, "ends_with": true, "lower": true, "upper": true,
	"is_null": true, "is_empty": true, "is_not_empty": true, "coalesce": true,
	"add": true, "subtract": true, "multiply": true, "divide": true,
	"in_custom_list": true, "custom_list_access": true, "record_has_tag": true, "record_risk_level": true,
	"has_ip_flag": true, "ip_country": true, "ip_country_code": true, "ip_region": true, "ip_region_code": true,
	"ip_continent_code": true, "ip_geo_found": true, "ip_asn": true, "ip_as_org": true,
	"risk_signal_score": true, "has_risk_signal": true, "matches_pattern": true,
	"list": true, "filter": true, "aggregator": true,
	"time_now": true, "parse_time": true, "timestamp_extract": true, "time_add": true,
	"is_in_list": true, "is_not_in_list": true, "is_multiple_of": true,
	FunctionProfileStat: true, FunctionZScore: true, FunctionPercentileRank: true,
	FunctionRatioToBaseline: true, FunctionIsNovel: true, FunctionTimeOfDayRarity: true,
}

// MaxFeatureAggregators bounds the Aggregator nodes across one feature set.
const MaxFeatureAggregators = 8

// FeatureFunctionAllowed reports whether a feature expression may use the
// function (canonical or authored spelling).
func FeatureFunctionAllowed(name string) bool {
	if name == "" {
		return true
	}
	return featureAllowedFunctions[canonicalFunctionName(name)]
}

// ValidateFeatureExpression validates one feature expression against the
// tenant model: the function allow-list and the rule validator's type
// checks. It returns the result type and the number of Aggregator nodes.
func ValidateFeatureExpression(node domainast.Node, model ports.TenantModel, table string) (domainast.ValueType, int, []string) {
	var errs []string
	aggregators := 0
	denied := map[string]bool{}
	walkASTNodes(node, func(n domainast.Node) {
		canonical := canonicalFunctionName(n.Function)
		if canonical == "aggregator" {
			aggregators++
		}
		if !FeatureFunctionAllowed(n.Function) && !denied[canonical] {
			denied[canonical] = true
			errs = append(errs, fmt.Sprintf("function %q is not allowed in feature expressions", n.Function))
		}
	})
	if len(errs) > 0 {
		sort.Strings(errs)
		return domainast.ValueTypeUnknown, aggregators, errs
	}
	valueType, typeErrs := ValidateNode(node, model, table)
	return valueType, aggregators, typeErrs
}

// EvaluateFeature evaluates one feature expression under v2 semantics with
// the decision's runtime (sharing its evaluation, aggregate and statistics
// caches).
func EvaluateFeature(ctx context.Context, node domainast.Node, runtime Runtime) (any, error) {
	runtime.EvaluationSemantics = SemanticsV2
	return EvaluateNode(ctx, node, runtime)
}

// featureReplayableFunctions are the feature functions whose value depends
// only on the trigger record's own fields and the evaluation time, so a
// feature built from them can be recomputed for a historical decision from
// the request fields it stored, at its own decision time, without reading
// any state that may have changed since (no look-ahead). Every read of
// mutable state (custom lists, tags, IP flags, risk signals, profiles,
// seen-value sets, aggregates, GeoIP and network-owner files, field_ref
// through links) is excluded.
var featureReplayableFunctions = map[string]bool{
	"constant": true, "payload": true,
	"and": true, "or": true, "not": true,
	"eq": true, "neq": true, "gt": true, "gte": true, "lt": true, "lte": true,
	"contains": true, "string_not_contain": true, "in": true, "contains_any": true, "contains_none": true,
	"starts_with": true, "ends_with": true, "lower": true, "upper": true,
	"is_null": true, "is_empty": true, "is_not_empty": true, "coalesce": true,
	"add": true, "subtract": true, "multiply": true, "divide": true,
	"matches_pattern": true, "list": true,
	"time_now": true, "parse_time": true, "timestamp_extract": true, "time_add": true,
	"is_in_list": true, "is_not_in_list": true, "is_multiple_of": true,
}

// FeatureNotReplayable returns the distinct functions of node that prevent
// replaying the feature over a historical decision (sorted; empty when the
// feature is replayable).
func FeatureNotReplayable(node domainast.Node) []string {
	seen := map[string]bool{}
	walkASTNodes(node, func(n domainast.Node) {
		canonical := canonicalFunctionName(n.Function)
		if canonical == "" {
			return
		}
		if !featureReplayableFunctions[canonical] {
			seen[canonical] = true
		}
	})
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// AnomalyThreshold is one comparison of anomaly_score(alias) with a numeric
// constant, normalised to "score <Operator> Value".
type AnomalyThreshold struct {
	Operator string
	Value    float64
}

var mirroredComparison = map[string]string{"gt": "lt", "gte": "lte", "lt": "gt", "lte": "gte"}

// ExtractAnomalyThresholds returns every comparison of anomaly_score(alias)
// against a numeric constant in node, and how many references to the alias
// it could not reduce to such a comparison (for example a comparison with
// another expression, or a score used inside arithmetic).
func ExtractAnomalyThresholds(node domainast.Node, alias string) ([]AnomalyThreshold, int) {
	var out []AnomalyThreshold
	references, extracted := 0, 0
	isScore := func(n domainast.Node) bool {
		if canonicalFunctionName(n.Function) != FunctionAnomalyScore {
			return false
		}
		name, ok := constantStringNode(n.NamedChildren["alias"])
		return ok && name == alias
	}
	walkASTNodes(node, func(n domainast.Node) {
		if isScore(n) {
			references++
		}
		op := canonicalFunctionName(n.Function)
		if _, ok := mirroredComparison[op]; !ok || len(n.Children) != 2 {
			return
		}
		left, right := n.Children[0], n.Children[1]
		switch {
		case isScore(left):
			if v, ok := numericConstant(right); ok {
				out = append(out, AnomalyThreshold{Operator: op, Value: v})
				extracted++
			}
		case isScore(right):
			if v, ok := numericConstant(left); ok {
				out = append(out, AnomalyThreshold{Operator: mirroredComparison[op], Value: v})
				extracted++
			}
		}
	})
	return out, references - extracted
}

func numericConstant(n domainast.Node) (float64, bool) {
	if n.Function != "" && !strings.EqualFold(n.Function, "constant") {
		return 0, false
	}
	switch v := n.Constant.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	}
	return 0, false
}
