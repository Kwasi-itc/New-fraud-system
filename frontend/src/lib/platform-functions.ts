import type { ASTNodeDTO } from "@/lib/decision-engine-api";
import type { RuleAstNode } from "@/lib/rule-builder";
import { argumentConstraints, constantConstraintError, type RuleCatalogue } from "@/lib/rule-catalogue";

// Constraints come from the function catalogue (has_risk_signal.subject_type /
// signal patterns, matches_pattern.pattern byte limit). The backend remains
// authoritative: these checks only stop obviously invalid input before a save.
export const RISK_SUBJECT_TYPE_SUGGESTIONS = ["ip", "api_key", "merchant"];

export type PlatformFunctionName = "risk_signal_score" | "has_risk_signal" | "matches_pattern";
export const PLATFORM_FUNCTION_NAMES: PlatformFunctionName[] = [
  "risk_signal_score",
  "has_risk_signal",
  "matches_pattern",
];
export const NETWORK_OWNER_FUNCTION_NAMES = ["IPASN", "IPASOrg"] as const;

export const PLATFORM_FUNCTION_LABELS: Record<PlatformFunctionName, { label: string; description: string }> = {
  risk_signal_score: {
    label: "Risk signal score",
    description: "Sum of the weights of unexpired risk signals on a subject (0 when none)",
  },
  has_risk_signal: {
    label: "Has risk signal",
    description: "Whether a subject carries an unexpired risk signal with a given name",
  },
  matches_pattern: {
    label: "Matches pattern",
    description: "Whether a text value matches a regular expression (RE2 syntax)",
  },
};

export function isPlatformFunctionName(value: string | undefined): value is PlatformFunctionName {
  return PLATFORM_FUNCTION_NAMES.includes(value as PlatformFunctionName);
}

export { utf8ByteLength } from "@/lib/rule-catalogue";

export function riskSubjectTypeError(value: string, catalogue?: RuleCatalogue) {
  if (!value) return "Enter a subject type.";
  return constantConstraintError(catalogue, "risk_signal_score", "subject_type", value, "Subject type")
    ?? constantConstraintError(catalogue, "has_risk_signal", "subject_type", value, "Subject type");
}

export function riskSignalNameError(value: string, catalogue?: RuleCatalogue) {
  if (!value) return "Enter a signal name.";
  return constantConstraintError(catalogue, "has_risk_signal", "signal", value, "Signal name");
}

/** The pattern byte limit published by the catalogue, or null. */
export function maxPatternBytes(catalogue?: RuleCatalogue) {
  return argumentConstraints(catalogue, "matches_pattern", "pattern")?.max_bytes ?? null;
}

export function patternError(value: string, catalogue?: RuleCatalogue) {
  if (!value) return "Enter a pattern.";
  return constantConstraintError(catalogue, "matches_pattern", "pattern", value, "Pattern");
}

export type PlatformFunctionDraft = {
  functionName: PlatformFunctionName;
  subjectType: string;
  signal: string;
  pattern: string;
  label: string;
};

export function platformFunctionDraftErrors(draft: PlatformFunctionDraft, hasValue: boolean, catalogue?: RuleCatalogue) {
  const errors: string[] = [];
  if (!hasValue) errors.push("Select the value to check.");
  if (draft.functionName === "matches_pattern") {
    const error = patternError(draft.pattern, catalogue);
    if (error) errors.push(error);
    return errors;
  }
  const subjectError = riskSubjectTypeError(draft.subjectType, catalogue);
  if (subjectError) errors.push(subjectError);
  if (draft.functionName === "has_risk_signal") {
    const signalError = riskSignalNameError(draft.signal, catalogue);
    if (signalError) errors.push(signalError);
  }
  return errors;
}

export function buildPlatformFunctionAst(draft: PlatformFunctionDraft, valueAst: RuleAstNode): RuleAstNode {
  if (draft.functionName === "matches_pattern") {
    return { function: "matches_pattern", children: [valueAst, { constant: draft.pattern }] };
  }
  return {
    function: draft.functionName,
    named_children: {
      subject_type: { constant: draft.subjectType },
      value: valueAst,
      ...(draft.functionName === "has_risk_signal" ? { signal: { constant: draft.signal } } : {}),
    },
  };
}

/** Reads a saved risk or pattern function back into an editable draft. */
export function parsePlatformFunctionAst(ast: RuleAstNode): { draft: Omit<PlatformFunctionDraft, "label">; valueAst: RuleAstNode | null } | null {
  const name = ast.function ?? ast.name;
  if (!isPlatformFunctionName(name)) return null;
  if (name === "matches_pattern") {
    const pattern = ast.children?.[1]?.constant;
    return {
      draft: { functionName: name, subjectType: "", signal: "", pattern: typeof pattern === "string" ? pattern : "" },
      valueAst: ast.children?.[0] ?? null,
    };
  }
  const subjectType = ast.named_children?.subject_type?.constant;
  const signal = ast.named_children?.signal?.constant;
  return {
    draft: {
      functionName: name,
      subjectType: typeof subjectType === "string" ? subjectType : "",
      signal: typeof signal === "string" ? signal : "",
      pattern: "",
    },
    valueAst: ast.named_children?.value ?? null,
  };
}

/**
 * The editor-identifiers endpoint lists IP geolocation accessors for every
 * ip_address field reachable from the trigger object. IPASN and IPASOrg take
 * the same ip_address argument, so they are offered on those same sources when
 * the function catalogue includes them. Each source is added once.
 */
export function withNetworkOwnerAccessors(
  derivedAccessors: ASTNodeDTO[],
  availableFunctions: ReadonlySet<string>
): ASTNodeDTO[] {
  const names = NETWORK_OWNER_FUNCTION_NAMES.filter((name) => availableFunctions.has(name));
  if (names.length === 0) return derivedAccessors;
  const existing = new Set<string>();
  const sources = new Map<string, ASTNodeDTO>();
  for (const node of derivedAccessors) {
    const source = node.children?.[0];
    if (!source) continue;
    const key = JSON.stringify(source);
    existing.add(`${node.name ?? ""}:${key}`);
    sources.set(key, source);
  }
  const added: ASTNodeDTO[] = [];
  for (const [key, source] of sources) {
    for (const name of names) {
      if (!existing.has(`${name}:${key}`)) added.push({ name, children: [source] });
    }
  }
  return [...derivedAccessors, ...added];
}
