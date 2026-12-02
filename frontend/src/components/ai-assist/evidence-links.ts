import type { Evidence } from "@/lib/adaptation-api";

const identifier = (value: unknown): value is string =>
  typeof value === "string" &&
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);

// Never treat model text, transaction IDs, or stable rule IDs as route URLs.
// Only authoritative object identifiers can select an existing source page.
export function evidenceHref(evidence: Evidence, capabilities: string[]) {
  const type = evidence.source_type ?? evidence.record?.source_type;
  const source = evidence.source;
  if (
    (type === "rule" || type === "historical_rule") &&
    capabilities.includes("scenarios:read") &&
    identifier(source?.scenario_id) &&
    identifier(source?.iteration_id) &&
    identifier(source?.rule_id)
  ) {
    return `/detection/${source.scenario_id}/edit/rules/${source.rule_id}?iterationId=${source.iteration_id}`;
  }
  if (
    (type === "scenario" || type === "historical_iteration") &&
    capabilities.includes("scenarios:read") &&
    identifier(source?.scenario_id)
  )
    return `/detection/${source.scenario_id}`;
  const decisionId = source?.decision_id ?? evidence.record?.decision_id;
  if (
    type === "decision" &&
    capabilities.includes("decisions:read") &&
    identifier(decisionId)
  )
    return `/detection/decisions/${decisionId}`;
  return null;
}
