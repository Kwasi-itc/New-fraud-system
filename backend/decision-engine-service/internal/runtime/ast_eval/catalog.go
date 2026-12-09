package ast_eval

import (
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
)

// FunctionArgument describes one argument of a catalogue function.
//
// ValueKind, AllowedValues and Constraints are machine-readable forms of what
// validation enforces. They are built from the same Go values the validators
// use (catalog_test.go checks that they cannot drift), so clients need no copy
// of their own.
type FunctionArgument struct {
	Name        string
	Kind        string
	Required    bool
	Description string
	// Position is the 1-based index of a positional child; 0 for a named
	// child.
	Position int
	// ValueKind is ArgumentValueConstant when validation requires a literal
	// constant; empty when any expression of Kind is accepted.
	ValueKind string
	// AllowedValues is the closed set of accepted constants, when there is one.
	AllowedValues []string
	// Constraints bounds an open set of constants.
	Constraints *ArgumentConstraints
}

// ArgumentValueConstant marks an argument that must be a literal constant.
const ArgumentValueConstant = "constant"

// Argument constraint formats.
const (
	ArgumentFormatDuration = "duration"
	ArgumentFormatRegexp   = "regexp"
)

// ArgumentConstraints bounds a constant argument whose values are not a closed
// set. Zero fields do not apply.
type ArgumentConstraints struct {
	// Pattern is an RE2 pattern the whole constant must match.
	Pattern string
	// MaxBytes bounds the constant's length in bytes.
	MaxBytes int
	// Format is ArgumentFormatDuration (Go duration such as "720h" or
	// ISO 8601 such as "P30D"; positive) or ArgumentFormatRegexp (Go RE2).
	Format string
	// MaxDuration bounds a duration constant (inclusive).
	MaxDuration time.Duration
	// CaseInsensitive marks AllowedValues compared without regard to case.
	CaseInsensitive bool
}

// Features a function needs at runtime (FunctionDescriptor.RequiresFeature).
// The names match the tenant feature read (GET /v1/tenants/{tenantId}/features).
const (
	FeatureStatisticalFunctions = "statistical_functions"
	FeatureAnomalyScoring       = "anomaly_scoring"
	FeatureNetworkOwnerLookup   = "network_owner_lookup"
	FeatureGeoIP                = "geoip"
)

type FunctionDescriptor struct {
	Name              string
	Category          string
	Description       string
	ReturnType        domainast.ValueType
	PositionalArity   *int
	SupportsNamedArgs bool
	Arguments         []FunctionArgument
	RequiresModel     bool
	RequiresDataRead  bool
	RequiresPlatform  bool
	// RequiresFeature names the deployment feature the function needs at
	// runtime (empty when none). Without it a rule using the function still
	// validates but answers null or fails at evaluation.
	RequiresFeature string
	Example         string
}

// statisticalNameArg is a constant profile, set or alias name argument.
func statisticalNameArg(name, description string) FunctionArgument {
	return FunctionArgument{Name: name, Kind: "string", Required: true, Description: description, ValueKind: ArgumentValueConstant,
		Constraints: &ArgumentConstraints{MaxBytes: maxStatisticalNameLength}}
}

func SupportedFunctionCatalog() []FunctionDescriptor {
	return []FunctionDescriptor{
		{Name: "constant", Category: "literals", Description: "Returns the provided constant value.", Example: `{"function":"constant","constant":42}`},
		{
			Name:              "field_ref",
			Category:          "record fields",
			Description:       "Reads one field from the current record payload.",
			ReturnType:        domainast.ValueTypeUnknown,
			SupportsNamedArgs: true,
			Arguments:         []FunctionArgument{{Name: "field", Kind: "string", Required: true, Description: "Field name on the current record."}},
			Example:           `{"function":"field_ref","named_children":{"field":{"constant":"amount"}}}`,
		},
		booleanFunc("and", "Returns true only if every child is true. Under v3 semantics: false if any child is false, otherwise null if any child is null.", nil, `{"function":"and","children":[{"function":"eq","children":[{"constant":"a"},{"constant":"a"}]},{"constant":true}]}`),
		booleanFunc("or", "Returns true if any child is true. Under v3 semantics: true if any child is true, otherwise null if any child is null.", nil, `{"function":"or","children":[{"constant":false},{"constant":true}]}`),
		booleanFunc("not", "Negates one boolean child. Under v3 semantics not(null) is null.", intPtr(1), `{"function":"not","children":[{"constant":false}]}`),
		comparisonFunc("eq", "Checks whether two operands are equal."),
		comparisonFunc("neq", "Checks whether two operands are not equal."),
		comparisonFunc("gt", "Checks whether the left operand is greater than the right operand."),
		comparisonFunc("gte", "Checks whether the left operand is greater than or equal to the right operand."),
		comparisonFunc("lt", "Checks whether the left operand is less than the right operand."),
		comparisonFunc("lte", "Checks whether the left operand is less than or equal to the right operand."),
		{Name: "contains", Category: "string and list", Description: "Checks whether a string contains a substring or a list contains a value. Under v3 semantics a null operand gives null.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"function":"contains","children":[{"constant":"hello world"},{"constant":"world"}]}`},
		{Name: "StringNotContain", Category: "marble compatibility", Description: "Returns true when the left string does not contain the right substring. Under v3 semantics a null operand gives null.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"name":"StringNotContain","children":[{"constant":"hello world"},{"constant":"fraud"}]}`},
		{Name: "ContainsAnyOf", Category: "marble compatibility", Description: "Returns true when the left string contains at least one string from the right list. Under v3 semantics a null operand gives null.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"name":"ContainsAnyOf","children":[{"constant":"sanction hit"},{"name":"List","children":[{"constant":"pep"},{"constant":"hit"}]}]}`},
		{Name: "ContainsNoneOf", Category: "marble compatibility", Description: "Returns true when the left string contains none of the strings from the right list. Under v3 semantics a null operand gives null.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"name":"ContainsNoneOf","children":[{"constant":"approved"},{"name":"List","children":[{"constant":"review"},{"constant":"decline"}]}]}`},
		{Name: "in", Category: "string and list", Description: "Checks whether the left value exists inside the right list. Under v3 semantics a null operand gives null (and, as SQL IN, a list holding null gives null when nothing matches).", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"function":"in","children":[{"constant":"review"},{"constant":["approve","review","decline"]}]}`},
		{Name: "IsNotInList", Category: "marble compatibility", Description: "Returns true when the left value does not exist inside the right list. Under v3 semantics a null operand gives null (and, as SQL IN, a list holding null gives null when nothing matches).", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"name":"IsNotInList","children":[{"constant":"review"},{"name":"List","children":[{"constant":"approve"},{"constant":"decline"}]}]}`},
		{Name: "starts_with", Category: "string and list", Description: "Checks whether a string starts with a prefix. Under v3 semantics a null operand gives null.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"function":"starts_with","children":[{"constant":"txn_1001"},{"constant":"txn_"}]}`},
		{Name: "ends_with", Category: "string and list", Description: "Checks whether a string ends with a suffix. Under v3 semantics a null operand gives null.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"function":"ends_with","children":[{"constant":"user@example.com"},{"constant":".com"}]}`},
		{Name: "lower", Category: "transforms", Description: "Lowercases one string child.", ReturnType: domainast.ValueTypeString, PositionalArity: intPtr(1), Example: `{"function":"lower","children":[{"constant":"ABC"}]}`},
		{Name: "upper", Category: "transforms", Description: "Uppercases one string child.", ReturnType: domainast.ValueTypeString, PositionalArity: intPtr(1), Example: `{"function":"upper","children":[{"constant":"abc"}]}`},
		{Name: "is_null", Category: "null handling", Description: "Returns true if the child resolves to null. Never null itself: the explicit test for missing data under every semantics version.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(1), Example: `{"function":"is_null","children":[{"function":"field_ref","named_children":{"field":{"constant":"email"}}}]}`},
		{Name: "IsEmpty", Category: "marble compatibility", Description: "Returns true when the child resolves to null or an empty string.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(1), Example: `{"name":"IsEmpty","children":[{"name":"Payload","children":[{"constant":"middle_name"}]}]}`},
		{Name: "IsNotEmpty", Category: "marble compatibility", Description: "Returns true when the child resolves to a non-empty value.", ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(1), Example: `{"name":"IsNotEmpty","children":[{"name":"Payload","children":[{"constant":"email"}]}]}`},
		{Name: "coalesce", Category: "null handling", Description: "Returns the first non-null child. Under v3 semantics coalesce(comparison, false) treats a comparison on missing data as false.", ReturnType: domainast.ValueTypeUnknown, Example: `{"function":"coalesce","children":[{"function":"field_ref","named_children":{"field":{"constant":"nickname"}}},{"function":"field_ref","named_children":{"field":{"constant":"full_name"}}}]}`},
		arithmeticFunc("add", "Adds two numeric operands."),
		arithmeticFunc("subtract", "Subtracts the right numeric operand from the left operand."),
		arithmeticFunc("multiply", "Multiplies two numeric operands."),
		arithmeticFunc("divide", "Divides the left numeric operand by the right operand."),
		{
			Name:              "in_custom_list",
			Category:          "platform helpers",
			Description:       "Checks whether a value exists in a tenant custom list.",
			ReturnType:        domainast.ValueTypeBool,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "list", Kind: "string", Required: true, Description: "Custom list name."},
				{Name: "value", Kind: "string", Required: true, Description: "Value to check."},
			},
			RequiresPlatform: true,
			Example:          `{"function":"in_custom_list","named_children":{"list":{"constant":"blocked_emails"},"value":{"function":"field_ref","named_children":{"field":{"constant":"email"}}}}}`,
		},
		{
			Name:              "record_has_tag",
			Category:          "platform helpers",
			Description:       "Checks whether the current record has a tenant tag.",
			ReturnType:        domainast.ValueTypeBool,
			SupportsNamedArgs: true,
			Arguments:         []FunctionArgument{{Name: "tag", Kind: "string", Required: true, Description: "Tag name to check."}},
			RequiresPlatform:  true,
			Example:           `{"function":"record_has_tag","named_children":{"tag":{"constant":"vip"}}}`,
		},
		{
			Name:             "record_risk_level",
			Category:         "platform helpers",
			Description:      "Returns the current record risk snapshot level if present.",
			ReturnType:       domainast.ValueTypeString,
			RequiresPlatform: true,
			Example:          `{"function":"record_risk_level"}`,
		},
		{
			Name:              "has_ip_flag",
			Category:          "platform helpers",
			Description:       "Checks whether an IP address has a tenant-scoped flag.",
			ReturnType:        domainast.ValueTypeBool,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "ip", Kind: "ip_address", Required: true, Description: "IP address to inspect."},
				{Name: "flag", Kind: "string", Required: true, Description: "Flag name to check."},
			},
			RequiresPlatform: true,
			Example:          `{"function":"has_ip_flag","named_children":{"ip":{"function":"field_ref","named_children":{"field":{"constant":"ip_address"}}},"flag":{"constant":"tor_exit_node"}}}`,
		},
		geoIPFunc("IPCountry", "Returns the localized country name for an IP address.", domainast.ValueTypeString, `{"function":"IPCountry","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		geoIPFunc("IPCountryCode", "Returns the ISO 3166-1 alpha-2 country code for an IP address.", domainast.ValueTypeString, `{"function":"IPCountryCode","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		geoIPFunc("IPRegion", "Returns the localized first administrative subdivision name for an IP address.", domainast.ValueTypeString, `{"function":"IPRegion","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		geoIPFunc("IPRegionCode", "Returns the first administrative subdivision code for an IP address.", domainast.ValueTypeString, `{"function":"IPRegionCode","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		geoIPFunc("IPContinentCode", "Returns the two-letter continent code for an IP address.", domainast.ValueTypeString, `{"function":"IPContinentCode","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		geoIPFunc("IPGeoFound", "Returns whether the geolocation database contains a record for an IP address.", domainast.ValueTypeBool, `{"function":"IPGeoFound","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		networkOwnerFunc("IPASN", "Returns the autonomous system number announcing an IP address, or null when the network-owner database has no record. Requires GEOIP_ASN_MMDB_PATH.", domainast.ValueTypeNumber, `{"function":"IPASN","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		networkOwnerFunc("IPASOrg", "Returns the organization name of the autonomous system announcing an IP address, or null when unknown. Requires GEOIP_ASN_MMDB_PATH.", domainast.ValueTypeString, `{"function":"IPASOrg","children":[{"function":"Payload","children":[{"constant":"ip_address"}]}]}`),
		{
			Name:              "risk_signal_score",
			Category:          "carried risk state",
			Description:       "Returns the sum of the weights of unexpired risk signals on a subject (0 when none). Signals are written by the set_risk_signal workflow action.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "subject_type", Kind: "string", Required: true, Description: "Constant subject type such as ip, api_key or merchant (lowercase letters, digits, underscore).", ValueKind: ArgumentValueConstant, Constraints: &ArgumentConstraints{Pattern: platform.RiskSubjectTypePattern()}},
				{Name: "value", Kind: "string", Required: true, Description: "Subject value, for example an IP address field. Null skips the rule."},
			},
			RequiresPlatform: true,
			Example:          `{"function":"risk_signal_score","named_children":{"subject_type":{"constant":"ip"},"value":{"function":"Payload","children":[{"constant":"ip_address"}]}}}`,
		},
		{
			Name:              "has_risk_signal",
			Category:          "carried risk state",
			Description:       "Checks whether a subject carries at least one unexpired risk signal with the given name.",
			ReturnType:        domainast.ValueTypeBool,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "subject_type", Kind: "string", Required: true, Description: "Constant subject type such as ip, api_key or merchant.", ValueKind: ArgumentValueConstant, Constraints: &ArgumentConstraints{Pattern: platform.RiskSubjectTypePattern()}},
				{Name: "value", Kind: "string", Required: true, Description: "Subject value. Null skips the rule."},
				{Name: "signal", Kind: "string", Required: true, Description: "Constant signal name.", ValueKind: ArgumentValueConstant, Constraints: &ArgumentConstraints{Pattern: platform.RiskSignalNamePattern()}},
			},
			RequiresPlatform: true,
			Example:          `{"function":"has_risk_signal","named_children":{"subject_type":{"constant":"ip"},"value":{"function":"Payload","children":[{"constant":"ip_address"}]},"signal":{"constant":"reconnaissance"}}}`,
		},
		{
			Name:            "matches_pattern",
			Category:        "string and list",
			Description:     "Checks whether a string matches a regular expression (Go RE2 syntax, linear-time matching). The pattern must be a constant of at most 512 bytes and is compiled when the rule is validated. Use ^ and $ to anchor.",
			ReturnType:      domainast.ValueTypeBool,
			PositionalArity: intPtr(2),
			Arguments: []FunctionArgument{
				{Name: "value", Kind: "string", Required: true, Description: "String to test. Null skips the rule (v1/v2) or gives null (v3).", Position: 1},
				{Name: "pattern", Kind: "string", Required: true, Description: "Constant Go RE2 pattern.", Position: 2, ValueKind: ArgumentValueConstant, Constraints: &ArgumentConstraints{Format: ArgumentFormatRegexp, MaxBytes: MaxPatternLength}},
			},
			Example: `{"function":"matches_pattern","children":[{"function":"Payload","children":[{"constant":"user_agent"}]},{"constant":"(?i)^(curl|python-requests)/"}]}`,
		},
		{
			Name:              FunctionProfileStat,
			Category:          "statistical baselines",
			Description:       "Returns one statistic of the trigger entity's behavioural profile, computed off the decision path by ingestion. The entity (and partition) value comes from the trigger record field named by the profile definition. Returns null (the rule is skipped) when the profile has no row for the entity, is not ready, or has fewer samples than its minimum; when the entity profile is insufficient and a peer-group profile of the same name exists, the peer group of the trigger record's segment field is used. mean, variance, stddev, p01 to p99 and cap are winsorized at the profile cap and accurate to the histogram's 2% relative error; min and max are the lowest and highest histogram bins (same error), and max is not winsorized (max >= cap); raw_* are exact and uncapped; hourly_* are percentiles over complete hours including hours with no activity. min, p01, p05, p10, p25, p75, p90 and max are null on profile rows ingestion has not recomputed since they were added.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				statisticalNameArg("profile", "Constant profile name defined in ingestion."),
				{Name: "stat", Kind: "string", Required: true, Description: "Constant statistic: mean, variance, stddev, min, p01, p05, p10, p25, p50, p75, p90, p95, p99, cap, max, raw_mean, raw_variance, raw_stddev, sample_count, row_count, hourly_count_p50, hourly_count_p95, hourly_count_p99, hourly_sum_p50, hourly_sum_p95 or hourly_sum_p99.", ValueKind: ArgumentValueConstant, AllowedValues: ProfileStatNames()},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureStatisticalFunctions,
			Example:          `{"function":"profile_stat","named_children":{"profile":{"constant":"merchant_amount"},"stat":{"constant":"p99"}}}`,
		},
		{
			Name:              FunctionZScore,
			Category:          "statistical baselines",
			Description:       "Returns (value - mean) / stddev against the trigger entity's profile, using the winsorized mean and standard deviation. Null when the profile is unusable (see profile_stat) or its standard deviation is zero or unknown.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "value", Kind: "number", Required: true, Description: "Numeric value, usually a payload field such as the amount. Null skips the rule."},
				statisticalNameArg("profile", "Constant profile name."),
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureStatisticalFunctions,
			Example:          `{"function":"z_score","named_children":{"value":{"function":"Payload","children":[{"constant":"amount"}]},"profile":{"constant":"merchant_amount"}}}`,
		},
		{
			Name:              FunctionPercentileRank,
			Category:          "statistical baselines",
			Description:       "Approximates the 0-100 position of a value in the trigger entity's value history by linear interpolation between the profile's anchors: min (rank 0), p01, p05, p10, p25, p50, p75, p90, p95, p99, the cap (at the cap quantile) and the uncapped max (rank 100). Exact at an anchor; 0 below min and 100 at or above max. Anchors that are null (rows not recomputed since they were added) are skipped: then the result is null below the lowest available anchor, and the highest anchor's rank (a lower bound) above it. Null when the profile is unusable. The evidence records the anchors and the bracket [rank_lower, rank_upper] in which the true rank lies.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "value", Kind: "number", Required: true, Description: "Numeric value. Null skips the rule."},
				statisticalNameArg("profile", "Constant profile name."),
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureStatisticalFunctions,
			Example:          `{"function":"percentile_rank","named_children":{"value":{"function":"Payload","children":[{"constant":"amount"}]},"profile":{"constant":"merchant_amount"}}}`,
		},
		{
			Name:              FunctionRatioToBaseline,
			Category:          "statistical baselines",
			Description:       "Divides a numeric expression, typically an exact windowed Aggregator, by one baseline statistic of the trigger entity's profile. Null when the baseline is unavailable or zero, or the profile is unusable. An Aggregator numerator keeps the expression in the aggregator cost tier.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "aggregate", Kind: "number", Required: true, Description: "Numerator expression, for example an Aggregator over the last hour. Null skips the rule."},
				statisticalNameArg("profile", "Constant profile name."),
				{Name: "stat", Kind: "string", Required: true, Description: "Constant baseline statistic: mean, p25, p50, p75, p90, p95, p99, cap, max, raw_mean, hourly_count_p50, hourly_count_p95, hourly_count_p99, hourly_sum_p50, hourly_sum_p95 or hourly_sum_p99. Lower-tail statistics (min, p01, p05, p10) are not accepted as baselines.", ValueKind: ArgumentValueConstant, AllowedValues: RatioBaselineStatNames()},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureStatisticalFunctions,
			Example:          `{"function":"ratio_to_baseline","named_children":{"aggregate":{"function":"Payload","children":[{"constant":"amount"}]},"profile":{"constant":"merchant_amount"},"stat":{"constant":"hourly_sum_p99"}}}`,
		},
		{
			Name:              FunctionIsNovel,
			Category:          "statistical baselines",
			Description:       "Returns true when the trigger entity has not used the value within the lookback before the trigger record's own use of it, false when it has, and null (the rule is skipped) when the seen-value set cannot decide: the entity exceeded the set's cardinality cap, the lookback starts before the set's coverage or exceeds its retention, or the daily last-seen throttle makes the boundary ambiguous. Works for inline payloads, stored records and ingestion events alike: the record's own sighting (matched by object_id) never counts, whether the decision is requested before or after the record is ingested.",
			ReturnType:        domainast.ValueTypeBool,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				statisticalNameArg("set", "Constant seen-value set name defined in ingestion. The entity value comes from the trigger record field named by the set."),
				{Name: "value", Kind: "any", Required: true, Description: "Value to test, usually the trigger field the set records (string, ip_address, int or bool). Null skips the rule."},
				{Name: "lookback", Kind: "string", Required: true, Description: "Constant duration such as \"720h\" or \"P30D\", at most 1095 days.", ValueKind: ArgumentValueConstant, Constraints: &ArgumentConstraints{Format: ArgumentFormatDuration, MaxDuration: MaxIsNovelLookback}},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureStatisticalFunctions,
			Example:          `{"function":"is_novel","named_children":{"set":{"constant":"account_devices"},"value":{"function":"Payload","children":[{"constant":"device_id"}]},"lookback":{"constant":"P30D"}}}`,
		},
		{
			Name:              FunctionTimeOfDayRarity,
			Category:          "statistical baselines",
			Description:       "Returns how unusual the timestamp's UTC hour of the week is for the trigger entity, from 0 (its busiest hour) towards 1 (an hour with no activity): 1 - S/(N+168), where N is the entity's activity count over the profile window and S sums (count + 1) over hours at most as busy as this one. Null when the profile is unusable or has no activity.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				statisticalNameArg("profile", "Constant profile name."),
				{Name: "timestamp", Kind: "timestamp", Required: true, Description: "Timestamp to place, usually the trigger record's event time. Null skips the rule."},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureStatisticalFunctions,
			Example:          `{"function":"time_of_day_rarity","named_children":{"profile":{"constant":"merchant_amount"},"timestamp":{"function":"Payload","children":[{"constant":"created_at"}]}}}`,
		},
		{
			Name:              FunctionAnomalyScore,
			Category:          "anomaly models",
			Description:       "Returns the calibrated 0-100 anomaly score of the trigger record from the model the alias currently points to (higher is more unusual). The model scores the record's feature vector, defined by the alias's serving feature set version and evaluated with the decision's caches; scoring runs in memory. Null (the rule is skipped) whenever the engine has any doubt: no such alias for the object type, no active model, a model that failed its parity check, a feature set version that is not serving or is not validated for the current data model revision, a feature that failed to evaluate, or more missing features than the model tolerates. The evidence records the model id and checksum, the feature set version, the score, the top contributing inputs, or the null_reason. Priced like an Aggregator because features may contain Aggregators.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "alias", Kind: "string", Required: true, Description: "Constant alias name, for example \"payments_anomaly\". Aliases are created through the anomaly registry API for one object type.", ValueKind: ArgumentValueConstant, Constraints: &ArgumentConstraints{Pattern: AnomalyAliasPattern()}},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			RequiresFeature:  FeatureAnomalyScoring,
			Example:          `{"function":"anomaly_score","named_children":{"alias":{"constant":"payments_anomaly"}}}`,
		},
		{
			Name:              "past_decision_count",
			Category:          "decision history",
			Description:       "Counts past decisions for the current object, optionally filtered by outcome.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments:         []FunctionArgument{{Name: "outcome", Kind: "string", Required: false, Description: "Optional outcome filter."}},
			RequiresDataRead:  true,
			Example:           `{"function":"past_decision_count","named_children":{"outcome":{"constant":"review"}}}`,
		},
		{
			Name:              "related_count",
			Category:          "related data",
			Description:       "Deprecated runtime helper. Evaluation currently fails explicitly because broad record-list scans are disabled.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "object_type", Kind: "string", Required: true, Description: "Related object type to scan."},
				{Name: "field", Kind: "string", Required: true, Description: "Field to count or compare on."},
				{Name: "equals", Kind: "any", Required: false, Description: "Optional comparison value for the related field."},
			},
			RequiresDataRead: true,
			Example:          `{"function":"related_count","named_children":{"object_type":{"constant":"transactions"},"field":{"constant":"customer_id"},"equals":{"function":"field_ref","named_children":{"field":{"constant":"customer_id"}}}}}`,
		},
		{
			Name:              "related_field",
			Category:          "related data",
			Description:       "Traverses a named link path and returns one field from the resolved related record.",
			ReturnType:        domainast.ValueTypeUnknown,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "path", Kind: "string", Required: true, Description: "Dot-separated links_to_single path."},
				{Name: "field", Kind: "string", Required: true, Description: "Field to read on the resolved related record."},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			Example:          `{"function":"related_field","named_children":{"path":{"constant":"account.customer"},"field":{"constant":"country"}}}`,
		},
		{
			Name:            "Payload",
			Category:        "marble compatibility",
			Description:     "Marble-compatible alias for reading one field from the trigger payload.",
			ReturnType:      domainast.ValueTypeUnknown,
			PositionalArity: intPtr(1),
			Example:         `{"name":"Payload","children":[{"constant":"amount"}]}`,
		},
		{
			Name:              "DatabaseAccess",
			Category:          "marble compatibility",
			Description:       "Marble-compatible database field access using a path of relationship names.",
			ReturnType:        domainast.ValueTypeUnknown,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "tableName", Kind: "string", Required: true, Description: "Trigger table name."},
				{Name: "fieldName", Kind: "string", Required: true, Description: "Field to read from the resolved record."},
				{Name: "path", Kind: "list", Required: true, Description: "Relationship path from the trigger record to the target record."},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			Example:          `{"name":"DatabaseAccess","named_children":{"tableName":{"constant":"transactions"},"fieldName":{"constant":"status"},"path":{"constant":["account"]}}}`,
		},
		{
			Name:        "List",
			Category:    "marble compatibility",
			Description: "Marble-compatible list literal used to hold Filter nodes or plain values.",
			ReturnType:  domainast.ValueTypeList,
			Example:     `{"name":"List","children":[{"constant":"a"},{"constant":"b"}]}`,
		},
		{
			Name:              "Filter",
			Category:          "marble compatibility",
			Description:       "Marble-compatible typed filter descriptor used inside Aggregator filters.",
			ReturnType:        domainast.ValueTypeObject,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "tableName", Kind: "string", Required: true, Description: "Table the filter targets."},
				{Name: "fieldName", Kind: "string", Required: true, Description: "Field the filter targets."},
				{Name: "operator", Kind: "string", Required: true, Description: "Filter operator such as =, <, IsEmpty, or StringStartsWith."},
				{Name: "value", Kind: "any", Required: false, Description: "Comparison value, omitted for unary operators such as IsEmpty."},
			},
			RequiresModel: true,
			Example:       `{"name":"Filter","named_children":{"tableName":{"constant":"transactions"},"fieldName":{"constant":"created_at"},"operator":{"constant":"<"},"value":{"name":"TimeAdd","named_children":{"timestampField":{"name":"Payload","children":[{"constant":"created_at"}]},"duration":{"constant":"PT5M"},"sign":{"constant":"-"}}}}}`,
		},
		{
			Name:              "Aggregator",
			Category:          "marble compatibility",
			Description:       "Marble-compatible aggregation node that scans one table, applies Filter nodes, then computes an aggregate over one field.",
			ReturnType:        domainast.ValueTypeUnknown,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "tableName", Kind: "string", Required: true, Description: "Table to scan."},
				{Name: "fieldName", Kind: "string", Required: true, Description: "Field aggregated across matching records."},
				{Name: "aggregator", Kind: "string", Required: true, Description: "Aggregator such as COUNT, COUNT_DISTINCT, SUM, AVG, MIN, MAX, STDDEV, PCTILE, or MEDIAN.", ValueKind: ArgumentValueConstant, AllowedValues: AggregatorNames(), Constraints: &ArgumentConstraints{CaseInsensitive: true}},
				{Name: "filters", Kind: "list", Required: false, Description: "Optional List of Filter nodes applied with AND semantics."},
				{Name: "label", Kind: "string", Required: false, Description: "Optional human-readable label kept for authoring parity."},
				{Name: "percentile", Kind: "number", Required: false, Description: "Required for PCTILE."},
			},
			RequiresModel:    true,
			RequiresDataRead: true,
			Example:          `{"name":"Aggregator","named_children":{"tableName":{"constant":"transactions"},"fieldName":{"constant":"amount"},"aggregator":{"constant":"SUM"},"filters":{"name":"List","children":[{"name":"Filter","named_children":{"tableName":{"constant":"transactions"},"fieldName":{"constant":"owner_id"},"operator":{"constant":"="},"value":{"name":"Payload","children":[{"constant":"owner_id"}]}}}]}}}`,
		},
		{
			Name:              "TimeAdd",
			Category:          "marble compatibility",
			Description:       "Marble-compatible time arithmetic using ISO-8601-like durations such as PT5M.",
			ReturnType:        domainast.ValueTypeTimestamp,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "timestampField", Kind: "timestamp", Required: true, Description: "Base timestamp."},
				{Name: "duration", Kind: "string", Required: true, Description: "Duration text such as PT5M or 24h."},
				{Name: "sign", Kind: "string", Required: true, Description: "Either + or -."},
			},
			Example: `{"name":"TimeAdd","named_children":{"timestampField":{"name":"Payload","children":[{"constant":"created_at"}]},"duration":{"constant":"PT5M"},"sign":{"constant":"-"}}}`,
		},
		{
			Name:        "TimeNow",
			Category:    "marble compatibility",
			Description: "Marble-compatible current timestamp function.",
			ReturnType:  domainast.ValueTypeTimestamp,
			Example:     `{"name":"TimeNow"}`,
		},
		{
			Name:            "ParseTime",
			Category:        "marble compatibility",
			Description:     "Marble-compatible parser for RFC3339 timestamp strings.",
			ReturnType:      domainast.ValueTypeTimestamp,
			PositionalArity: intPtr(1),
			Example:         `{"name":"ParseTime","children":[{"constant":"2026-05-26T12:00:00Z"}]}`,
		},
		{
			Name:              "TimestampExtract",
			Category:          "marble compatibility",
			Description:       "Extracts one part of a timestamp such as year, month, day_of_month, day_of_week, or hour.",
			ReturnType:        domainast.ValueTypeNumber,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "timestamp", Kind: "timestamp", Required: true, Description: "Timestamp to inspect."},
				{Name: "part", Kind: "string", Required: true, Description: "One of year, month, day_of_month, day_of_week, or hour.", ValueKind: ArgumentValueConstant, AllowedValues: append([]string{}, TimestampExtractParts...), Constraints: &ArgumentConstraints{CaseInsensitive: true}},
			},
			Example: `{"name":"TimestampExtract","named_children":{"timestamp":{"name":"Payload","children":[{"constant":"created_at"}]},"part":{"constant":"hour"}}}`,
		},
		{
			Name:              "FuzzyMatch",
			Category:          "marble compatibility",
			Description:       "Returns a similarity score between two strings using the selected algorithm.",
			ReturnType:        domainast.ValueTypeNumber,
			PositionalArity:   intPtr(2),
			SupportsNamedArgs: true,
			Arguments:         []FunctionArgument{{Name: "algorithm", Kind: "string", Required: true, Description: "Similarity algorithm such as ratio or bag_of_words_similarity."}},
			Example:           `{"name":"FuzzyMatch","named_children":{"algorithm":{"constant":"ratio"}},"children":[{"constant":"John Smith"},{"constant":"Jon Smyth"}]}`,
		},
		{
			Name:              "FuzzyMatchAnyOf",
			Category:          "marble compatibility",
			Description:       "Returns the highest similarity score between one string and any string in a list.",
			ReturnType:        domainast.ValueTypeNumber,
			PositionalArity:   intPtr(2),
			SupportsNamedArgs: true,
			Arguments:         []FunctionArgument{{Name: "algorithm", Kind: "string", Required: true, Description: "Similarity algorithm such as ratio or bag_of_words_similarity."}},
			Example:           `{"name":"FuzzyMatchAnyOf","named_children":{"algorithm":{"constant":"bag_of_words_similarity"}},"children":[{"constant":"John Smith"},{"name":"List","children":[{"constant":"Jon Smyth"},{"constant":"Alice Brown"}]}]}`,
		},
		{
			Name:              "FuzzyMatchOptions",
			Category:          "marble compatibility",
			Description:       "Builds the fuzzy-match filter option object used by monitoring features.",
			ReturnType:        domainast.ValueTypeObject,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "algorithm", Kind: "string", Required: true, Description: "Database-side fuzzy match algorithm."},
				{Name: "threshold", Kind: "number", Required: true, Description: "Similarity threshold from 0 to 100."},
				{Name: "value", Kind: "string", Required: true, Description: "Comparison text."},
			},
			Example: `{"name":"FuzzyMatchOptions","named_children":{"algorithm":{"constant":"bag_of_words_similarity_db"},"threshold":{"constant":85},"value":{"constant":"John Smith"}}}`,
		},
		{
			Name:              "IsMultipleOf",
			Category:          "marble compatibility",
			Description:       "Returns true when value is an exact multiple of divider.",
			ReturnType:        domainast.ValueTypeBool,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "value", Kind: "number", Required: true, Description: "Number to test."},
				{Name: "divider", Kind: "number", Required: true, Description: "Integer divisor."},
			},
			Example: `{"name":"IsMultipleOf","named_children":{"value":{"name":"Payload","children":[{"constant":"amount"}]},"divider":{"constant":5}}}`,
		},
		{
			Name:              "StringTemplate",
			Category:          "marble compatibility",
			Description:       "Interpolates named variables into a template string using %variable% placeholders.",
			ReturnType:        domainast.ValueTypeString,
			PositionalArity:   intPtr(1),
			SupportsNamedArgs: true,
			Arguments:         []FunctionArgument{{Name: "variable_name", Kind: "any", Required: false, Description: "Template variable values are supplied as named children."}},
			Example:           `{"name":"StringTemplate","children":[{"constant":"Hello %first_name%"}],"named_children":{"first_name":{"constant":"Kwasi"}}}`,
		},
		{
			Name:              "StringConcat",
			Category:          "marble compatibility",
			Description:       "Concatenates string and numeric children, optionally inserting a separator.",
			ReturnType:        domainast.ValueTypeString,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "with_separator", Kind: "bool", Required: false, Description: "Whether to place a separator between rendered children."},
				{Name: "separator", Kind: "string", Required: false, Description: "Separator text when with_separator is true."},
			},
			Example: `{"name":"StringConcat","named_children":{"with_separator":{"constant":true},"separator":{"constant":" "}},"children":[{"constant":"risk"},{"constant":"alert"}]}`,
		},
		{
			Name:              "ScoreComputation",
			Category:          "marble compatibility",
			Description:       "Wraps one boolean condition into a score branch with modifier and optional floor.",
			ReturnType:        domainast.ValueTypeObject,
			PositionalArity:   intPtr(1),
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "modifier", Kind: "number", Required: true, Description: "Score modifier when the child condition is true."},
				{Name: "floor", Kind: "number", Required: false, Description: "Optional minimum floor applied by the branch."},
			},
			Example: `{"name":"ScoreComputation","named_children":{"modifier":{"constant":20},"floor":{"constant":50}},"children":[{"name":">","children":[{"name":"Payload","children":[{"constant":"amount"}]},{"constant":1000}]}]}`,
		},
		{
			Name:              "Switch",
			Category:          "marble compatibility",
			Description:       "Chooses the first triggered ScoreComputation branch, or fallback/default when none match.",
			ReturnType:        domainast.ValueTypeObject,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "field", Kind: "any", Required: true, Description: "Presence guard used before checking branches."},
				{Name: "fallback", Kind: "object", Required: false, Description: "Optional fallback score result."},
			},
			Example: `{"name":"Switch","named_children":{"field":{"name":"Payload","children":[{"constant":"amount"}]}},"children":[{"name":"ScoreComputation","named_children":{"modifier":{"constant":10}},"children":[{"name":">","children":[{"name":"Payload","children":[{"constant":"amount"}]},{"constant":100}]}]}]}`,
		},
		{
			Name:              "related_records",
			Category:          "related data",
			Description:       "Deprecated runtime helper. Evaluation currently fails explicitly because broad record-list scans are disabled.",
			ReturnType:        domainast.ValueTypeList,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "object_type", Kind: "string", Required: true, Description: "Related object type to load."},
				{Name: "match_field", Kind: "string", Required: false, Description: "Optional field on the related record to compare."},
				{Name: "equals", Kind: "any", Required: false, Description: "Optional comparison value used with match_field."},
				{Name: "timestamp_field", Kind: "string", Required: false, Description: "Optional timestamp field used for time-window filtering."},
				{Name: "within_hours", Kind: "number", Required: false, Description: "Optional lookback window in hours, used with timestamp_field."},
				{Name: "limit", Kind: "number", Required: false, Description: "Optional maximum number of records to scan."},
			},
			RequiresDataRead: true,
			Example:          `{"function":"related_records","named_children":{"object_type":{"constant":"transactions"},"match_field":{"constant":"customer_id"},"equals":{"function":"field_ref","named_children":{"field":{"constant":"customer_id"}}},"timestamp_field":{"constant":"created_at"},"within_hours":{"constant":24}}}`,
		},
		{
			Name:              "filter_eq",
			Category:          "collection transforms",
			Description:       "Filters a list of object records to only items whose field equals the provided value.",
			ReturnType:        domainast.ValueTypeList,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "items", Kind: "list", Required: true, Description: "List of object records to filter."},
				{Name: "field", Kind: "string", Required: true, Description: "Field name to compare on each object."},
				{Name: "value", Kind: "any", Required: true, Description: "Expected value for the selected field."},
			},
			Example: `{"function":"filter_eq","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"status"},"value":{"constant":"review"}}}`,
		},
		{
			Name:              "map_field",
			Category:          "collection transforms",
			Description:       "Projects one field from each object in a list into a plain list of values.",
			ReturnType:        domainast.ValueTypeList,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "items", Kind: "list", Required: true, Description: "List of object records to project."},
				{Name: "field", Kind: "string", Required: true, Description: "Field name to extract from each object."},
			},
			Example: `{"function":"map_field","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"amount"}}}`,
		},
		{
			Name:            "list_count",
			Category:        "aggregation",
			Description:     "Returns the number of items in a list.",
			ReturnType:      domainast.ValueTypeNumber,
			PositionalArity: intPtr(1),
			Example:         `{"function":"list_count","children":[{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}}]}`,
		},
		{
			Name:            "sum",
			Category:        "aggregation",
			Description:     "Sums a list of numeric values.",
			ReturnType:      domainast.ValueTypeNumber,
			PositionalArity: intPtr(1),
			Example:         `{"function":"sum","children":[{"function":"map_field","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"amount"}}}]}`,
		},
		{
			Name:            "avg",
			Category:        "aggregation",
			Description:     "Returns the average of a list of numeric values.",
			ReturnType:      domainast.ValueTypeNumber,
			PositionalArity: intPtr(1),
			Example:         `{"function":"avg","children":[{"function":"map_field","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"amount"}}}]}`,
		},
		{
			Name:            "min",
			Category:        "aggregation",
			Description:     "Returns the minimum value from a list of numeric values.",
			ReturnType:      domainast.ValueTypeNumber,
			PositionalArity: intPtr(1),
			Example:         `{"function":"min","children":[{"function":"map_field","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"amount"}}}]}`,
		},
		{
			Name:            "max",
			Category:        "aggregation",
			Description:     "Returns the maximum value from a list of numeric values.",
			ReturnType:      domainast.ValueTypeNumber,
			PositionalArity: intPtr(1),
			Example:         `{"function":"max","children":[{"function":"map_field","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"amount"}}}]}`,
		},
		{
			Name:              "group_count",
			Category:          "grouped aggregation",
			Description:       "Groups a list of object records by one field and returns counts per group key.",
			ReturnType:        domainast.ValueTypeObject,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "items", Kind: "list", Required: true, Description: "List of object records to group."},
				{Name: "field", Kind: "string", Required: true, Description: "Field used as the group key."},
			},
			Example: `{"function":"group_count","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"status"}}}`,
		},
		{
			Name:              "group_sum",
			Category:          "grouped aggregation",
			Description:       "Groups a list of object records by one field and sums another numeric field per group key.",
			ReturnType:        domainast.ValueTypeObject,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "items", Kind: "list", Required: true, Description: "List of object records to group."},
				{Name: "group_field", Kind: "string", Required: true, Description: "Field used as the group key."},
				{Name: "value_field", Kind: "string", Required: true, Description: "Numeric field summed inside each group."},
			},
			Example: `{"function":"group_sum","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"group_field":{"constant":"country"},"value_field":{"constant":"amount"}}}`,
		},
		{
			Name:              "object_get",
			Category:          "object access",
			Description:       "Reads one value from an object result such as group_count or group_sum output.",
			ReturnType:        domainast.ValueTypeUnknown,
			SupportsNamedArgs: true,
			Arguments: []FunctionArgument{
				{Name: "object", Kind: "object", Required: true, Description: "Object map to read from."},
				{Name: "key", Kind: "string", Required: true, Description: "Object key to return."},
			},
			Example: `{"function":"object_get","named_children":{"object":{"function":"group_count","named_children":{"items":{"function":"related_records","named_children":{"object_type":{"constant":"transactions"}}},"field":{"constant":"status"}}},"key":{"constant":"review"}}}`,
		},
	}
}

func geoIPFunc(name, description string, returnType domainast.ValueType, example string) FunctionDescriptor {
	return FunctionDescriptor{
		Name:             name,
		Category:         "IP geolocation",
		Description:      description,
		ReturnType:       returnType,
		PositionalArity:  intPtr(1),
		Arguments:        []FunctionArgument{{Name: "ip", Kind: "ip_address", Required: true, Description: "An ip_address data-model field.", Position: 1}},
		RequiresModel:    true,
		RequiresPlatform: true,
		RequiresFeature:  FeatureGeoIP,
		Example:          example,
	}
}

func networkOwnerFunc(name, description string, returnType domainast.ValueType, example string) FunctionDescriptor {
	return FunctionDescriptor{
		Name:             name,
		Category:         "IP network owner",
		Description:      description,
		ReturnType:       returnType,
		PositionalArity:  intPtr(1),
		Arguments:        []FunctionArgument{{Name: "ip", Kind: "ip_address", Required: true, Description: "An ip_address data-model field.", Position: 1}},
		RequiresModel:    true,
		RequiresPlatform: true,
		RequiresFeature:  FeatureNetworkOwnerLookup,
		Example:          example,
	}
}

func booleanFunc(name, description string, arity *int, example string) FunctionDescriptor {
	return FunctionDescriptor{Name: name, Category: "boolean", Description: description, ReturnType: domainast.ValueTypeBool, PositionalArity: arity, Example: example}
}

// comparisonNullNote is appended to every comparison description.
const comparisonNullNote = " Under v3 semantics the result is null when either operand is null (the rule is skipped); use is_null, IsEmpty or coalesce to test for or default missing data. Under v1/v2 a null operand gives false (eq: true when both are null)."

func comparisonFunc(name, description string) FunctionDescriptor {
	return FunctionDescriptor{Name: name, Category: "comparison", Description: description + comparisonNullNote, ReturnType: domainast.ValueTypeBool, PositionalArity: intPtr(2), Example: `{"function":"` + name + `","children":[{"function":"field_ref","named_children":{"field":{"constant":"amount"}}},{"constant":100}]}`}
}

func arithmeticFunc(name, description string) FunctionDescriptor {
	return FunctionDescriptor{Name: name, Category: "arithmetic", Description: description, ReturnType: domainast.ValueTypeNumber, PositionalArity: intPtr(2), Example: `{"function":"` + name + `","children":[{"function":"field_ref","named_children":{"field":{"constant":"amount"}}},{"constant":10}]}`}
}

func intPtr(value int) *int {
	return &value
}
