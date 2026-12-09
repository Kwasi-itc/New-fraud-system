// Faithful subset of the decision engine's GET /v1/rule-functions entries
// (internal/runtime/ast_eval/catalog.go at the "Close rule-runtime contract
// gaps" commit): argument names, positions, value kinds, allowed values,
// constraints and requires_feature exactly as the catalogue publishes them.
// Functions without a detailed entry here are returned with their name only.

const profileStats = ["cap", "hourly_count_p50", "hourly_count_p95", "hourly_count_p99", "hourly_sum_p50", "hourly_sum_p95", "hourly_sum_p99", "max", "mean", "min", "p01", "p05", "p10", "p25", "p50", "p75", "p90", "p95", "p99", "raw_mean", "raw_stddev", "raw_variance", "row_count", "sample_count", "stddev", "variance"];
const ratioStats = ["cap", "hourly_count_p50", "hourly_count_p95", "hourly_count_p99", "hourly_sum_p50", "hourly_sum_p95", "hourly_sum_p99", "max", "mean", "p25", "p50", "p75", "p90", "p95", "p99", "raw_mean"];
const statName = (name: string) => ({ name, kind: "string", required: true, description: "Constant name.", value_kind: "constant", constraints: { max_bytes: 200 } });
const subjectType = { name: "subject_type", kind: "string", required: true, description: "Constant subject type.", value_kind: "constant", constraints: { pattern: "^[a-z][a-z0-9_]{0,63}$" } };
const statistical = { requires_model: true, requires_data_read: true, requires_platform: false, requires_feature: "statistical_functions", supports_named_args: true, category: "statistics" };

export const catalogueEntries: Record<string, Record<string, unknown>> = {
  profile_stat: { ...statistical, return_type: "number", arguments: [statName("profile"), { name: "stat", kind: "string", required: true, description: "Constant statistic.", value_kind: "constant", allowed_values: profileStats }] },
  z_score: { ...statistical, return_type: "number", arguments: [{ name: "value", kind: "number", required: true, description: "Numeric value." }, statName("profile")] },
  percentile_rank: { ...statistical, return_type: "number", arguments: [{ name: "value", kind: "number", required: true, description: "Numeric value." }, statName("profile")] },
  ratio_to_baseline: { ...statistical, return_type: "number", arguments: [{ name: "aggregate", kind: "number", required: true, description: "Numerator." }, statName("profile"), { name: "stat", kind: "string", required: true, description: "Constant baseline statistic.", value_kind: "constant", allowed_values: ratioStats }] },
  is_novel: { ...statistical, return_type: "bool", arguments: [statName("set"), { name: "value", kind: "any", required: true, description: "Value to test." }, { name: "lookback", kind: "string", required: true, description: "Constant duration.", value_kind: "constant", constraints: { format: "duration", max_duration_seconds: 1095 * 86400 } }] },
  time_of_day_rarity: { ...statistical, return_type: "number", arguments: [statName("profile"), { name: "timestamp", kind: "timestamp", required: true, description: "Timestamp." }] },
  anomaly_score: { ...statistical, category: "anomaly", requires_feature: "anomaly_scoring", return_type: "number", arguments: [{ name: "alias", kind: "string", required: true, description: "Constant alias name.", value_kind: "constant", constraints: { pattern: "^[a-z][a-z0-9_]{0,62}$" } }] },
  risk_signal_score: { category: "platform", return_type: "number", supports_named_args: true, requires_platform: true, arguments: [subjectType, { name: "value", kind: "string", required: true, description: "Subject value." }] },
  has_risk_signal: { category: "platform", return_type: "bool", supports_named_args: true, requires_platform: true, arguments: [subjectType, { name: "value", kind: "string", required: true, description: "Subject value." }, { name: "signal", kind: "string", required: true, description: "Constant signal name.", value_kind: "constant", constraints: { pattern: "^[a-z0-9][a-z0-9_.:-]{0,99}$" } }] },
  matches_pattern: { category: "string", return_type: "bool", positional_arity: 2, arguments: [{ name: "value", kind: "string", required: true, description: "String to test.", position: 1 }, { name: "pattern", kind: "string", required: true, description: "Constant Go RE2 pattern.", position: 2, value_kind: "constant", constraints: { format: "regexp", max_bytes: 512 } }] },
  IPASN: { category: "geoip", return_type: "number", positional_arity: 1, requires_model: true, requires_platform: true, requires_feature: "network_owner_lookup", arguments: [{ name: "ip", kind: "ip_address", required: true, description: "An ip_address field.", position: 1 }] },
  IPASOrg: { category: "geoip", return_type: "string", positional_arity: 1, requires_model: true, requires_platform: true, requires_feature: "network_owner_lookup", arguments: [{ name: "ip", kind: "ip_address", required: true, description: "An ip_address field.", position: 1 }] },
  lower: { category: "transforms", description: "Lowercases one string child.", return_type: "string", positional_arity: 1, supports_named_args: false, arguments: [] },
  upper: { category: "transforms", description: "Uppercases one string child.", return_type: "string", positional_arity: 1, supports_named_args: false, arguments: [] },
  IPCountryCode: { category: "IP geolocation", description: "Returns the ISO 3166-1 alpha-2 country code for an IP address.", return_type: "string", positional_arity: 1, requires_model: true, requires_platform: true, requires_feature: "geoip", arguments: [{ name: "ip", kind: "ip_address", required: true, description: "An ip_address data-model field.", position: 1 }] },
  StringConcat: { category: "marble compatibility", description: "Concatenates string and numeric children, optionally inserting a separator.", return_type: "string", supports_named_args: true, arguments: [{ name: "with_separator", kind: "bool", required: false, description: "Whether to place a separator between rendered children." }] },
  // AggregatorNames(): counts, numeric aggregators, then MIN/MAX; compared case-insensitively.
  Aggregator: { category: "marble compatibility", return_type: "unknown", supports_named_args: true, requires_model: true, requires_data_read: true, arguments: [{ name: "tableName", kind: "string", required: true, description: "Table to scan." }, { name: "fieldName", kind: "string", required: true, description: "Field aggregated across matching records." }, { name: "aggregator", kind: "string", required: true, description: "Aggregator.", value_kind: "constant", allowed_values: ["COUNT", "COUNT_DISTINCT", "SUM", "AVG", "STDDEV", "PCTILE", "MEDIAN", "MIN", "MAX"], constraints: { case_insensitive: true } }, { name: "filters", kind: "list", required: false, description: "Filters." }, { name: "label", kind: "string", required: false, description: "Label." }, { name: "percentile", kind: "number", required: false, description: "Required for PCTILE." }] },
  TimestampExtract: { category: "time", return_type: "number", supports_named_args: true, arguments: [{ name: "timestamp", kind: "timestamp", required: true, description: "Timestamp to inspect." }, { name: "part", kind: "string", required: true, description: "Part.", value_kind: "constant", allowed_values: ["year", "month", "day_of_month", "day_of_week", "hour"], constraints: { case_insensitive: true } }] },
};

/** Catalogue entries for `names`, as the endpoint returns them. */
export function catalogue(names: readonly string[]) {
  return names.map((name) => ({ name, description: "", example: "", arguments: [], ...(catalogueEntries[name] ?? {}) }));
}

export const allFeatures = { statistical_functions: true, anomaly_scoring: true, network_owner_lookup: true, geoip: true, monitors: true };
