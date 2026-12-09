import type { JSONValue, RuleEvaluationNode } from "@/lib/decision-engine-api";
import { ANOMALY_NULL_REASONS } from "@/lib/anomaly-presentation";
import { nullReasonText } from "./statistical-evidence";

// v3 rule evaluation semantics: a node whose result is null (unknown because
// data is missing) has no return_value and records details.null_reason,
// null_operands and operand_null_reasons. It differs from a node that was not
// evaluated at all (skipped: true, short-circuit). See the decision engine
// README "Rule evaluation semantics".

/** Whether an evaluated node's result is unknown (null) rather than a value. */
export function isUnknownNode(node: RuleEvaluationNode) {
  if (node.skipped) return false;
  if (typeof node.details?.null_reason === "string") return true;
  return Boolean(node.function) && (node.return_value === undefined || node.return_value === null);
}

export function operandReasonText(reason: string) {
  if (reason === "null_operand") return "one of its own operands was missing.";
  if (ANOMALY_NULL_REASONS[reason]) return ANOMALY_NULL_REASONS[reason];
  return nullReasonText(reason);
}

function labels(value: JSONValue | undefined) {
  return Array.isArray(value) ? value.filter((item): item is string => typeof item === "string") : [];
}

function reasons(value: JSONValue | undefined): Array<[string, string]> {
  if (!value || typeof value !== "object" || Array.isArray(value)) return [];
  return Object.entries(value).flatMap(([label, reason]) => (typeof reason === "string" ? [[label, reason] as [string, string]] : []));
}

/** Explains a null operator result: which operand was missing and why. */
export function NullOperandSummary({ details }: { details: Record<string, JSONValue> }) {
  if (details.null_reason !== "null_operand") return null;
  const missing = labels(details.null_operands);
  const causes = reasons(details.operand_null_reasons);
  return (
    <div role="note" aria-label="Missing data" className="mb-3 space-y-1 rounded-md border border-amber-200 bg-amber-50 px-3 py-2 text-amber-900">
      <p><span className="font-semibold">Unknown (missing data).</span> {missing.length ? `The ${missing.join(", ")} ${missing.length === 1 ? "was" : "were"} missing, so this result is unknown.` : "An operand was missing, so this result is unknown."}</p>
      {causes.length ? (
        <ul className="list-disc space-y-0.5 pl-4">
          {causes.map(([label, reason]) => <li key={label}><span className="font-medium">{label}:</span> {operandReasonText(reason)}</li>)}
        </ul>
      ) : null}
    </div>
  );
}

export function remainingNullDetails(details: Record<string, JSONValue>) {
  if (details.null_reason !== "null_operand") return details;
  return Object.fromEntries(Object.entries(details).filter(([key]) => !["null_reason", "null_operands", "operand_null_reasons"].includes(key)));
}
