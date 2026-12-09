import type { DecisionAnomalyLineage, JSONValue } from "@/lib/decision-engine-api";

// Per-decision explanation of an anomaly score, as the decision engine stores
// it in anomaly_score evidence details ("explanation") and in the decision's
// anomaly_lineage.models[].explanation (OpenAPI AnomalyExplanation).

export type AnomalyExplanationStatus = "available" | "unavailable" | "nothing_stood_out";

export type AnomalyExplanationFeature = {
  feature: string;
  kind: string;
  weight: number;
  share: number | null;
  value: number | null;
  missing: boolean;
  category: string | null;
  code: string;
  statement: string;
};

export type AnomalyExplanation = {
  status: AnomalyExplanationStatus;
  reason: string | null;
  message: string;
  method: string | null;
  features: AnomalyExplanationFeature[];
};

type JSONObject = { [key: string]: JSONValue };

function isObject(value: JSONValue | undefined): value is JSONObject {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

function text(value: JSONValue | undefined) {
  return typeof value === "string" && value ? value : null;
}

function number(value: JSONValue | undefined) {
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

const STATUSES = new Set<AnomalyExplanationStatus>(["available", "unavailable", "nothing_stood_out"]);

/** Parses stored explanation JSON defensively; null when absent or not recognised. */
export function parseAnomalyExplanation(value: JSONValue | undefined): AnomalyExplanation | null {
  if (!isObject(value)) return null;
  const status = text(value.status);
  if (!status || !STATUSES.has(status as AnomalyExplanationStatus)) return null;
  const features = Array.isArray(value.features)
    ? value.features.flatMap((item): AnomalyExplanationFeature[] => {
        if (!isObject(item)) return [];
        const feature = text(item.feature);
        const statement = text(item.statement);
        if (!feature || !statement) return [];
        const weight = number(item.weight);
        return [{
          feature,
          kind: text(item.kind) ?? "numeric",
          weight: weight === null ? 0 : Math.min(1, Math.max(0, weight)),
          share: number(item.share),
          value: number(item.value),
          missing: item.missing === true,
          category: text(item.category),
          code: text(item.code) ?? "",
          statement,
        }];
      })
    : [];
  return {
    status: status as AnomalyExplanationStatus,
    reason: text(value.reason),
    message: text(value.message) ?? defaultMessage(status as AnomalyExplanationStatus),
    method: text(value.method),
    features,
  };
}

function defaultMessage(status: AnomalyExplanationStatus) {
  switch (status) {
    case "unavailable":
      return "Explanation unavailable for this model version.";
    case "nothing_stood_out":
      return "The model found nothing that stood out in this decision.";
    default:
      return "These inputs contributed most to the anomaly score.";
  }
}

/** Whole-number percentage for a 0..1 weight, never 0% for a listed feature. */
export function weightPercent(weight: number) {
  const pct = Math.round(weight * 100);
  return pct === 0 && weight > 0 ? "under 1%" : `${pct}%`;
}

export type LineageModel = NonNullable<DecisionAnomalyLineage["models"]>[number];

/** Scored lineage models that carry a recognised explanation. */
export function explainedLineageModels(lineage: DecisionAnomalyLineage | undefined) {
  return (lineage?.models ?? []).flatMap((model) => {
    if (model.score == null) return [];
    const explanation = parseAnomalyExplanation(model.explanation);
    return explanation ? [{ model, explanation }] : [];
  });
}
