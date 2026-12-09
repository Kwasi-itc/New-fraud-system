// Workflow-authoring error codes of the decision engine (OpenAPI
// WorkflowAuthoringError: {error, code, details}).

export type WorkflowErrorDetails = Record<string, unknown>;


function detailText(details: WorkflowErrorDetails, key: string) {
  const value = details[key];
  return typeof value === "string" || typeof value === "number" ? String(value) : "";
}

function formatSavedAt(value: string) {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? value : `${date.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "medium", timeZone: "UTC" })} UTC`;
}

/**
 * A precise explanation of a workflow-authoring error from its `code` and
 * `details` (decision engine OpenAPI WorkflowAuthoringError). Errors without a
 * known code keep the server's message.
 */
export function describeWorkflowError(status: number, code: string, details: WorkflowErrorDetails, serverMessage: string) {
  const fallback = serverMessage.trim() || "Workflow request failed.";
  switch (code) {
    case "workflow_rule_version_stale": {
      const at = detailText(details, "current_updated_at");
      return `This rule was changed by someone else after you opened it${at ? ` (saved version from ${formatSavedAt(at)})` : ""}. Your edit was not saved.`;
    }
    case "workflow_rule_not_found":
      return "This rule no longer exists: it was deleted after you opened it. Your edit was not saved.";
    case "workflow_rule_id_in_use":
      return "This rule's ID is already used by another rule or risk signal, so it cannot be created with it.";
    case "workflow_risk_signal_id_in_use": {
      const ids = Array.isArray(details.risk_signal_ids) ? details.risk_signal_ids.filter((id): id is string => typeof id === "string") : [];
      return `${ids.length === 1 ? "A risk signal ID is" : "Risk signal IDs are"} already used elsewhere${ids.length ? ` (${ids.join(", ")})` : ""}. Each signal needs an ID no other rule or signal has used.`;
    }
    case "workflow_trigger_changed": {
      const expected = detailText(details, "expected_trigger_object_type");
      const current = detailText(details, "current_trigger_object_type");
      return `The scenario's trigger object changed from ${expected || "the type this editor loaded"} to ${current || "another type"} after this page loaded. Conditions and risk-signal subjects refer to ${expected || "the old type"}'s fields, so the rule was not saved. Reload and review it against ${current || "the new type"}.`;
    }
    case "workflow_legacy_workflows_active":
      return "This scenario still has active legacy workflows. Migrate or disable them before saving rules here; saving would change which workflow system runs.";
    case "workflow_rule_limit_reached": {
      const limit = detailText(details, "limit");
      return `The scenario already has the maximum of ${limit || "500"} workflow rules. Delete a rule before creating another.`;
    }
    case "workflow_rule_unsupported":
      return "The stored rule uses configuration this editor cannot represent, so it cannot be changed here. It keeps running as stored.";
    case "workflow_body_too_large": {
      const limit = Number(details.limit_bytes);
      return `The rule is too large to save${Number.isFinite(limit) && limit > 0 ? `: requests are limited to ${limit.toLocaleString("en-US")} bytes (${Math.round(limit / 1024)} KiB)` : ""}. Shorten subject expressions, names or tags.`;
    }
    case "workflow_conflict":
      return `${fallback.replace(/\.?$/, ".")} The stored workflow no longer matches this edit. Reload and compare before retrying.`;
  }
  if (status === 409) {
    return `${fallback.replace(/\.?$/, ".")} The rule was not saved because the stored workflow no longer matches this edit: another user may have saved a newer version, a risk-signal ID may already be in use, the scenario's trigger object may have changed, or the scenario may still have legacy workflows.`;
  }
  return fallback;
}
