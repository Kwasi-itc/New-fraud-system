import type { RuleFunction, RuleFunctionArgument } from "@/lib/decision-engine-api";

// Machine-readable argument contracts of the decision engine's function
// catalogue (GET /v1/rule-functions: `allowed_values`, `constraints`,
// `value_kind`, `requires_feature`). They are generated from the same Go
// constants as validation, so the client keeps no copy of its own: when an
// older backend omits them, the client checks nothing and the server's
// validation errors are shown instead.

export type TenantFeatureKey = "statistical_functions" | "anomaly_scoring" | "network_owner_lookup" | "geoip" | "monitors";
export const TENANT_FEATURE_KEYS: TenantFeatureKey[] = ["statistical_functions", "anomaly_scoring", "network_owner_lookup", "geoip", "monitors"];
export type TenantFeatures = Record<TenantFeatureKey, boolean>;

export type RuleCatalogue = ReadonlyMap<string, RuleFunction>;

export function catalogueFromList(functions: readonly RuleFunction[] | undefined): RuleCatalogue {
  return new Map((functions ?? []).filter((item) => typeof item?.name === "string").map((item) => [item.name, item]));
}

export function catalogueArgument(catalogue: RuleCatalogue | undefined, functionName: string, argument: string): RuleFunctionArgument | undefined {
  return catalogue?.get(functionName)?.arguments?.find((item) => item.name === argument);
}

/** The closed set of values validation accepts for an argument, or null when the catalogue publishes none. */
export function allowedValues(catalogue: RuleCatalogue | undefined, functionName: string, argument: string): string[] | null {
  const values = catalogueArgument(catalogue, functionName, argument)?.allowed_values;
  return Array.isArray(values) && values.length > 0 ? values.filter((value) => typeof value === "string") : null;
}

export function argumentConstraints(catalogue: RuleCatalogue | undefined, functionName: string, argument: string) {
  return catalogueArgument(catalogue, functionName, argument)?.constraints ?? null;
}

/**
 * Compiles a catalogue RE2 pattern for a client-side pre-check. The published
 * patterns are anchored character-class patterns that JavaScript reads the
 * same way; a pattern JavaScript cannot compile is not checked here (the
 * server still validates it).
 */
export function compileCataloguePattern(pattern: string | undefined | null): RegExp | null {
  if (!pattern) return null;
  try {
    return new RegExp(`^(?:${pattern})$`);
  } catch {
    return null;
  }
}

/**
 * Plain-language readings of patterns the catalogue publishes today, keyed by
 * the exact pattern. A pattern missing here is shown as it is.
 */
const PATTERN_PROSE: ReadonlyMap<string, string> = new Map([
  ["^[a-z][a-z0-9_]{0,63}$", "start with a lowercase letter and use only lowercase letters, digits and underscores, at most 64 characters"],
  ["^[a-z0-9][a-z0-9_.:-]{0,99}$", "start with a lowercase letter or digit and use only lowercase letters, digits and _ . : -, at most 100 characters"],
  ["^[a-z][a-z0-9_]{0,62}$", "start with a lowercase letter and use only lowercase letters, digits and underscores, at most 63 characters"],
]);

export function utf8ByteLength(value: string) {
  return new TextEncoder().encode(value).length;
}

/**
 * Checks a constant against the argument's published pattern and byte limit.
 * Returns a message naming the rule that failed, or null (also when the
 * catalogue publishes no constraint).
 */
export function constantConstraintError(catalogue: RuleCatalogue | undefined, functionName: string, argument: string, value: string, describe: string): string | null {
  const constraints = argumentConstraints(catalogue, functionName, argument);
  if (!constraints) return null;
  if (constraints.max_bytes && utf8ByteLength(value) > constraints.max_bytes) return `${describe} must be at most ${constraints.max_bytes} bytes.`;
  const pattern = compileCataloguePattern(constraints.pattern);
  if (pattern && !pattern.test(value)) {
    const prose = constraints.pattern ? PATTERN_PROSE.get(constraints.pattern) : undefined;
    return prose ? `${describe} must ${prose} (${constraints.pattern}).` : `${describe} must match ${constraints.pattern}.`;
  }
  return null;
}

/** Whether `value` is in the argument's allowed values (respecting `case_insensitive`); true when none are published. */
export function isAllowedValue(catalogue: RuleCatalogue | undefined, functionName: string, argument: string, value: string) {
  const values = allowedValues(catalogue, functionName, argument);
  if (!values) return true;
  const insensitive = Boolean(argumentConstraints(catalogue, functionName, argument)?.case_insensitive);
  return values.some((candidate) => (insensitive ? candidate.toLowerCase() === value.toLowerCase() : candidate === value));
}

/**
 * Orders allowed values for a picker: values with a presentation entry first,
 * in the presentation order, then values this client has no label for under
 * their raw name. Values the presentation map lists but the catalogue does not
 * are dropped (validation would reject them).
 */
export function presentAllowedValues<T extends { label: string }>(values: readonly string[], presentation: ReadonlyMap<string, T>): Array<{ value: string; label: string; known: boolean; info: T | null }> {
  const allowed = new Set(values);
  const known = [...presentation.entries()].filter(([value]) => allowed.has(value)).map(([value, info]) => ({ value, label: info.label, known: true, info }));
  const unknown = values.filter((value) => !presentation.has(value)).map((value) => ({ value, label: value, known: false, info: null }));
  return [...known, ...unknown];
}

/** Parses the features read; anything but an object of booleans is a failed read. */
export function parseTenantFeatures(body: unknown): TenantFeatures {
  const features = (body as { features?: unknown } | null)?.features;
  if (!features || typeof features !== "object") throw new Error("The features response has no features object.");
  const out = {} as TenantFeatures;
  for (const key of TENANT_FEATURE_KEYS) {
    const value = (features as Record<string, unknown>)[key];
    if (typeof value !== "boolean") throw new Error(`The features response has no boolean ${key}.`);
    out[key] = value;
  }
  return out;
}

/**
 * Whether the catalogue function can be offered: it must be listed, and when
 * it names a required feature that feature must be on. When the features read
 * failed or is pending (`features` null) the function is offered (fail open);
 * the server reports its own error when the rule is used.
 */
export function isFunctionAvailable(catalogue: RuleCatalogue, features: TenantFeatures | null, functionName: string) {
  const entry = catalogue.get(functionName);
  if (!entry) return false;
  const required = entry.requires_feature as TenantFeatureKey | undefined;
  if (!required || !features) return true;
  return features[required] !== false;
}

export function availableFunctionNames(catalogue: RuleCatalogue, features: TenantFeatures | null): Set<string> {
  return new Set([...catalogue.keys()].filter((name) => isFunctionAvailable(catalogue, features, name)));
}

/** Catalogue functions hidden because their feature is off in this deployment. */
export function featureDisabledFunctions(catalogue: RuleCatalogue, features: TenantFeatures | null) {
  if (!features) return [];
  return [...catalogue.values()].filter((entry) => entry.requires_feature && features[entry.requires_feature as TenantFeatureKey] === false);
}

/**
 * Drops derived accessors (IP geolocation and network-owner functions listed by
 * the editor identifiers) whose catalogue function needs a feature that is off.
 */
export function featureGatedAccessors<T extends { name?: string; function?: string }>(nodes: readonly T[], catalogue: RuleCatalogue, features: TenantFeatures | null): T[] {
  if (!features) return [...nodes];
  return nodes.filter((node) => {
    const name = node.function ?? node.name;
    return !name || !catalogue.has(name) || isFunctionAvailable(catalogue, features, name);
  });
}
