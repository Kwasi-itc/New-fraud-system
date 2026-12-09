import type { AnomalyFeature } from "@/lib/anomaly-api";
import type { ExpressionScope } from "@/lib/expression-tree";

// Anomaly feature expressions (AnomalyFeature.expression) edited as an
// expression tree, and the engine's feature-set validation message split by
// feature.

/** Any positional function; the engine's allow-list and type check stay authoritative. */
export const FEATURE_SCOPE: ExpressionScope = { returnTypes: null, allowDataRead: true, constants: new Set(["string", "number", "boolean"]) };

/**
 * The engine joins feature-set validation problems into one message:
 * `feature set is invalid: feature "a": …; feature "b": …; a feature set may use …`.
 * Problems naming a feature are attributed to it; the rest stay general.
 */
export function splitFeatureSetErrors(message: string): { byFeature: Map<string, string[]>; general: string[] } {
  const byFeature = new Map<string, string[]>();
  const general: string[] = [];
  const body = message.replace(/^feature set is invalid:\s*/, "");
  if (body === message) return { byFeature, general: [message] };
  for (const part of body.split(/; (?=feature "|a feature set |object type ")/)) {
    const match = /^feature "([^"]+)": ([\s\S]+)$/.exec(part.trim());
    if (match) byFeature.set(match[1], [...(byFeature.get(match[1]) ?? []), match[2]]);
    else if (part.trim()) general.push(part.trim());
  }
  return { byFeature, general };
}

/** How the feature becomes model inputs (anomaly.EncodeValue and NullPolicy; impute defaults to 0). */
export function featureEncoding(feature: Pick<AnomalyFeature, "name" | "kind" | "categories" | "null_policy">): { inputs: string[]; text: string } {
  const name = feature.name || "name";
  const inputs = [name, ...(feature.null_policy?.missing_indicator ? [`${name}__missing`] : [])];
  const categories = feature.categories ?? [];
  const value = feature.kind === "numeric"
    ? "the number itself"
    : feature.kind === "boolean"
      ? "1 for true, 0 for false"
      : categories.length
        ? `the category's position (${categories.slice(0, 4).map((category, index) => `${category} → ${index}`).join(", ")}${categories.length > 4 ? ", …" : ""}); any other value → ${categories.length}`
        : "the category's position in the list; any other value → the number of categories";
  const missing = feature.null_policy?.impute !== undefined
    ? `missing → ${feature.null_policy.impute}`
    : "missing → 0 (no impute value set)";
  const indicator = feature.null_policy?.missing_indicator ? `; ${name}__missing is 1 when missing, else 0` : "";
  return { inputs, text: `${value}; ${missing}${indicator}` };
}
