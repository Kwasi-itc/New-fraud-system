import { allowedValues, presentAllowedValues, type RuleCatalogue } from "@/lib/rule-catalogue";

// Choices of the Aggregator `aggregator` and TimestampExtract `part`
// arguments. The values come from the decision engine's function catalogue
// (allowed_values); the maps below only give them labels and order. When the
// catalogue read fails or publishes no values the editors fall back to a free
// text entry and the engine's validation decides, as for profile statistics.

export type ArgumentChoice = { value: string; label: string; helper?: string; known: boolean };

/** Labels for aggregator names, in picker order. Compared case-insensitively (the catalogue marks the argument case_insensitive). */
export const AGGREGATOR_PRESENTATION: ReadonlyMap<string, { label: string; helper?: string }> = new Map([
  ["AVG", { label: "Average" }],
  ["COUNT", { label: "Count" }],
  ["COUNT_DISTINCT", { label: "Count distinct" }],
  ["MAX", { label: "Max" }],
  ["MIN", { label: "Min" }],
  ["SUM", { label: "Sum" }],
  ["STDDEV", { label: "Standard deviation", helper: "Heavier to compute on large result sets." }],
  ["PCTILE", { label: "Percentile", helper: "Requires a percentile value and can be expensive on large result sets." }],
  ["MEDIAN", { label: "Median", helper: "Heavier to compute on large result sets." }],
]);

/** Labels for TimestampExtract parts, in picker order. */
export const TIMESTAMP_PART_PRESENTATION: ReadonlyMap<string, { label: string }> = new Map([
  ["year", { label: "Year" }],
  ["month", { label: "Month" }],
  ["day_of_month", { label: "Day of month" }],
  ["day_of_week", { label: "Day of week" }],
  ["hour", { label: "Hour" }],
]);

function choices(catalogue: RuleCatalogue | undefined, functionName: string, argument: string, presentation: ReadonlyMap<string, { label: string; helper?: string }>, normalize: (value: string) => string): ArgumentChoice[] | null {
  const values = allowedValues(catalogue, functionName, argument);
  if (!values) return null;
  return presentAllowedValues(values.map(normalize), presentation).map((item) => ({ value: item.value, label: item.label, helper: item.info?.helper, known: item.known }));
}

/** Aggregators the catalogue accepts, labelled; null when the catalogue publishes none (free text entry). */
export function aggregatorChoices(catalogue: RuleCatalogue | undefined) {
  return choices(catalogue, "Aggregator", "aggregator", AGGREGATOR_PRESENTATION, (value) => value.toUpperCase());
}

/** TimestampExtract parts the catalogue accepts, labelled; null when the catalogue publishes none (free text entry). */
export function timestampPartChoices(catalogue: RuleCatalogue | undefined) {
  return choices(catalogue, "TimestampExtract", "part", TIMESTAMP_PART_PRESENTATION, (value) => value.toLowerCase());
}

export function aggregatorLabel(aggregator: string) {
  return AGGREGATOR_PRESENTATION.get(aggregator.toUpperCase())?.label ?? aggregator;
}

export function aggregatorHelper(aggregator: string) {
  return AGGREGATOR_PRESENTATION.get(aggregator.toUpperCase())?.helper;
}

/** PCTILE needs a percentile argument (compared case-insensitively, as the engine does). */
export function aggregatorNeedsPercentile(aggregator: string) {
  return aggregator.trim().toUpperCase() === "PCTILE";
}

/** Whether a choice list (or the free-text fallback when null) accepts `value`. */
export function isListedChoice(list: ArgumentChoice[] | null, value: string) {
  if (!value.trim()) return false;
  return list === null || list.some((item) => item.value === value);
}
