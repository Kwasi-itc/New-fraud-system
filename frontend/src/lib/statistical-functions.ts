import type { RuleAstNode } from "@/lib/rule-builder";
import { allowedValues, argumentConstraints, presentAllowedValues, type RuleCatalogue } from "@/lib/rule-catalogue";

// Statistical rule functions of the decision engine
// (internal/runtime/ast_eval/catalog.go and statistics.go). They compare the
// record under evaluation with the history that ingestion keeps in behavioural
// profiles and seen-value sets. Every argument is named; profile, set, stat
// and lookback must be constants. The backend validates every rule again.

export type StatisticalFunctionName =
  | "profile_stat"
  | "z_score"
  | "percentile_rank"
  | "ratio_to_baseline"
  | "is_novel"
  | "time_of_day_rarity";

export const STATISTICAL_FUNCTION_NAMES: StatisticalFunctionName[] = [
  "z_score",
  "percentile_rank",
  "ratio_to_baseline",
  "profile_stat",
  "is_novel",
  "time_of_day_rarity",
];

/** The named argument that takes an expression chosen with the operand picker. */
export type StatisticalOperandArgument = "value" | "aggregate" | "timestamp";

type FunctionSpec = {
  label: string;
  description: string;
  /** Uses a behavioural profile (otherwise a seen-value set). */
  profile: boolean;
  /** Which statistic list applies, when the function takes `stat`. */
  stat?: "profile" | "ratio";
  operand?: { name: StatisticalOperandArgument; label: string; help: string };
  /** The function reads the profile's value statistics (needs a value field). */
  needsValues?: boolean;
  returns: "number" | "boolean";
};

export const STATISTICAL_FUNCTIONS: Record<StatisticalFunctionName, FunctionSpec> = {
  z_score: {
    label: "Z-score against baseline",
    description: "How many standard deviations a number is from the entity's usual value",
    profile: true,
    operand: { name: "value", label: "Value", help: "A number, usually the amount on the trigger record." },
    needsValues: true,
    returns: "number",
  },
  percentile_rank: {
    label: "Percentile rank in baseline",
    description: "Approximate position (0–100) of a number in the entity's value history",
    profile: true,
    operand: { name: "value", label: "Value", help: "A number, usually the amount on the trigger record." },
    needsValues: true,
    returns: "number",
  },
  ratio_to_baseline: {
    label: "Ratio to baseline",
    description: "A number, typically a windowed aggregate, divided by one baseline statistic",
    profile: true,
    stat: "ratio",
    operand: { name: "aggregate", label: "Numerator", help: "Usually an aggregate variable, for example the sum of amounts in the last hour. Create one with Create a variable first, then select it here." },
    returns: "number",
  },
  profile_stat: {
    label: "Profile statistic",
    description: "One statistic of the trigger entity's behavioural profile",
    profile: true,
    stat: "profile",
    returns: "number",
  },
  is_novel: {
    label: "Is new for entity",
    description: "Whether the entity has not used a value within a lookback window",
    profile: false,
    operand: { name: "value", label: "Value", help: "Usually the trigger field the set records, such as the device or IP address." },
    returns: "boolean",
  },
  time_of_day_rarity: {
    label: "Hour-of-week rarity",
    description: "How unusual a timestamp's UTC hour of the week is for the entity (0 to 1)",
    profile: true,
    operand: { name: "timestamp", label: "Timestamp", help: "Usually the trigger record's event time." },
    returns: "number",
  },
};

/**
 * Presentation of statistic names, keyed by the value `stat` takes. The names
 * validation accepts come from the function catalogue (`allowed_values` of
 * profile_stat.stat and ratio_to_baseline.stat); this map only adds labels and
 * whether a statistic is derived from the profile's value field (unavailable on
 * count-only profiles). A catalogue value missing here is offered under its raw
 * name; saved rules may use names neither lists, and they are kept as saved.
 */
export const PROFILE_STATISTIC_PRESENTATION: ReadonlyMap<string, { label: string; values: boolean }> = new Map([
  ["mean", { label: "Mean (winsorized)", values: true }],
  ["variance", { label: "Variance (winsorized)", values: true }],
  ["stddev", { label: "Standard deviation (winsorized)", values: true }],
  ["min", { label: "Minimum", values: true }],
  ["p01", { label: "1st percentile", values: true }],
  ["p05", { label: "5th percentile", values: true }],
  ["p10", { label: "10th percentile", values: true }],
  ["p25", { label: "25th percentile", values: true }],
  ["p50", { label: "Median (p50)", values: true }],
  ["p75", { label: "75th percentile", values: true }],
  ["p90", { label: "90th percentile", values: true }],
  ["p95", { label: "95th percentile", values: true }],
  ["p99", { label: "99th percentile", values: true }],
  ["cap", { label: "Winsorization cap", values: true }],
  ["max", { label: "Maximum (not winsorized)", values: true }],
  ["raw_mean", { label: "Mean (exact, uncapped)", values: true }],
  ["raw_variance", { label: "Variance (exact, uncapped)", values: true }],
  ["raw_stddev", { label: "Standard deviation (exact, uncapped)", values: true }],
  ["sample_count", { label: "Sample count", values: false }],
  ["row_count", { label: "Row count", values: false }],
  ["hourly_count_p50", { label: "Records per hour, median", values: false }],
  ["hourly_count_p95", { label: "Records per hour, 95th percentile", values: false }],
  ["hourly_count_p99", { label: "Records per hour, 99th percentile", values: false }],
  ["hourly_sum_p50", { label: "Value per hour, median", values: true }],
  ["hourly_sum_p95", { label: "Value per hour, 95th percentile", values: true }],
  ["hourly_sum_p99", { label: "Value per hour, 99th percentile", values: true }],
]);

export type StatisticChoice = { name: string; label: string; values: boolean; known: boolean };

/**
 * The statistics `functionName` accepts, from the catalogue's allowed values,
 * in presentation order. Empty when the function takes no statistic or the
 * catalogue publishes no list (the modal then accepts a typed name).
 */
export function statisticsFor(functionName: StatisticalFunctionName, catalogue?: RuleCatalogue): StatisticChoice[] {
  if (!STATISTICAL_FUNCTIONS[functionName].stat) return [];
  const values = allowedValues(catalogue, functionName, "stat");
  if (!values) return [];
  return presentAllowedValues(values, PROFILE_STATISTIC_PRESENTATION).map((item) => ({
    name: item.value,
    label: item.label,
    // Unknown names are treated as value statistics; the backend decides.
    values: item.info?.values ?? true,
    known: item.known,
  }));
}

export function statisticLabel(name: string) {
  return PROFILE_STATISTIC_PRESENTATION.get(name)?.label ?? name;
}

export function statisticNeedsValues(name: string) {
  // Unknown names are treated as value statistics; the backend decides.
  return PROFILE_STATISTIC_PRESENTATION.get(name)?.values ?? true;
}

export function isStatisticalFunctionName(value: string | undefined): value is StatisticalFunctionName {
  return STATISTICAL_FUNCTION_NAMES.includes(value as StatisticalFunctionName);
}

// ---- lookback -------------------------------------------------------------

export type LookbackUnit = "hours" | "days";

/**
 * The largest is_novel lookback in days, from the catalogue's
 * `constraints.max_duration_seconds` of is_novel.lookback; null when the
 * catalogue publishes none (the server still validates).
 */
export function maxLookbackDays(catalogue?: RuleCatalogue): number | null {
  const seconds = argumentConstraints(catalogue, "is_novel", "lookback")?.max_duration_seconds;
  return typeof seconds === "number" && seconds > 0 ? seconds / 86_400 : null;
}

/**
 * Reads a saved lookback written as whole days ("P30D") or whole hours
 * ("720h"). Other spellings the backend accepts (for example "PT36H" or
 * "1h30m") return null and are kept verbatim unless the author replaces them.
 */
export function parseLookback(text: string): { amount: number; unit: LookbackUnit } | null {
  const trimmed = text.trim();
  const days = /^P(\d+)D$/i.exec(trimmed);
  if (days) return { amount: Number(days[1]), unit: "days" };
  const hours = /^(\d+)h$/.exec(trimmed);
  if (hours) return { amount: Number(hours[1]), unit: "hours" };
  return null;
}

/** Serialises a lookback in a format the backend accepts: ISO 8601 days or Go hours. */
export function formatLookback(amount: number, unit: LookbackUnit) {
  return unit === "days" ? `P${amount}D` : `${amount}h`;
}

export function lookbackError(amount: number, unit: LookbackUnit, maxDays: number | null) {
  if (!Number.isInteger(amount) || amount <= 0) return "Enter a whole, positive lookback.";
  const days = unit === "days" ? amount : amount / 24;
  if (maxDays !== null && days > maxDays) return `The lookback can be at most ${formatDays(maxDays)} days.`;
  return null;
}

function formatDays(days: number) {
  return Number.isInteger(days) ? String(days) : days.toFixed(2);
}

export function lookbackDays(amount: number, unit: LookbackUnit) {
  return unit === "days" ? amount : amount / 24;
}

export function describeLookback(text: string) {
  const parsed = parseLookback(text);
  if (!parsed) return text;
  const unit = parsed.unit === "days" ? (parsed.amount === 1 ? "day" : "days") : parsed.amount === 1 ? "hour" : "hours";
  return `${parsed.amount} ${unit}`;
}

// ---- AST ------------------------------------------------------------------

export type StatisticalFunctionDraft = {
  functionName: StatisticalFunctionName;
  profile: string;
  set: string;
  stat: string;
  lookbackAmount: number;
  lookbackUnit: LookbackUnit;
  /** A saved lookback in a spelling the duration input cannot show. */
  lookbackRaw: string | null;
  label: string;
};

export function lookbackConstant(draft: StatisticalFunctionDraft) {
  return draft.lookbackRaw ?? formatLookback(draft.lookbackAmount, draft.lookbackUnit);
}

export function buildStatisticalAst(draft: StatisticalFunctionDraft, operand: RuleAstNode | null): RuleAstNode {
  const spec = STATISTICAL_FUNCTIONS[draft.functionName];
  const named: Record<string, RuleAstNode> = {};
  if (spec.profile) named.profile = { constant: draft.profile };
  else named.set = { constant: draft.set };
  if (spec.stat) named.stat = { constant: draft.stat };
  if (spec.operand && operand) named[spec.operand.name] = operand;
  if (draft.functionName === "is_novel") named.lookback = { constant: lookbackConstant(draft) };
  return { function: draft.functionName, named_children: named };
}

function constantText(node: RuleAstNode | undefined) {
  return typeof node?.constant === "string" ? node.constant : "";
}

/** Reads a saved statistical function back into an editable draft. */
export function parseStatisticalAst(ast: RuleAstNode): { draft: Omit<StatisticalFunctionDraft, "label">; operand: RuleAstNode | null } | null {
  const name = ast.function ?? ast.name;
  if (!isStatisticalFunctionName(name)) return null;
  const spec = STATISTICAL_FUNCTIONS[name];
  const named = ast.named_children ?? {};
  const lookbackText = constantText(named.lookback);
  const lookback = lookbackText ? parseLookback(lookbackText) : null;
  return {
    draft: {
      functionName: name,
      profile: constantText(named.profile),
      set: constantText(named.set),
      stat: constantText(named.stat),
      lookbackAmount: lookback?.amount ?? 30,
      lookbackUnit: lookback?.unit ?? "days",
      lookbackRaw: lookbackText && !lookback ? lookbackText : null,
    },
    operand: spec.operand ? named[spec.operand.name] ?? null : null,
  };
}

/** Default operand label for a saved or new statistical function. */
export function statisticalFunctionLabel(ast: RuleAstNode, describe: (node: RuleAstNode | undefined) => string) {
  const name = ast.function ?? ast.name;
  if (!isStatisticalFunctionName(name)) return null;
  const named = ast.named_children ?? {};
  const profile = constantText(named.profile) || "profile";
  const stat = constantText(named.stat) || "stat";
  switch (name) {
    case "profile_stat":
      return `${stat} of ${profile} profile`;
    case "z_score":
      return `z-score of ${describe(named.value)} vs ${profile}`;
    case "percentile_rank":
      return `Percentile rank of ${describe(named.value)} in ${profile}`;
    case "ratio_to_baseline":
      return `${describe(named.aggregate)} ÷ ${stat} of ${profile}`;
    case "is_novel":
      return `${describe(named.value)} is new for ${constantText(named.set) || "set"} in ${describeLookback(constantText(named.lookback)) || "lookback"}`;
    case "time_of_day_rarity":
      return `Hour-of-week rarity of ${describe(named.timestamp)} for ${profile}`;
  }
}

export function statisticalFunctionValueType(name: string | undefined) {
  if (!isStatisticalFunctionName(name)) return null;
  return STATISTICAL_FUNCTIONS[name].returns;
}
