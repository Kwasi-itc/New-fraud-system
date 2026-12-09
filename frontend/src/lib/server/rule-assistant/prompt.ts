import type { RuleAssistantInput } from "./types";

const MAX_ACCESSORS_IN_PROMPT = 120;
const MAX_LISTS_IN_PROMPT = 40;

export function buildRuleAssistantPrompt(input: RuleAssistantInput): string {
  const accessors = input.schemaContext.accessors
    .slice(0, MAX_ACCESSORS_IN_PROMPT)
    .map((item) => `- ${item.id} (${item.label}; ${item.meta})`)
    .join("\n");

  const operators = input.schemaContext.operators
    .map((op) => {
      const flags = [
        op.unary ? "unary" : "binary",
        op.usesList ? "list-operand" : null,
      ]
        .filter(Boolean)
        .join(", ");
      return `- "${op.value}" (${op.label}; ${flags})`;
    })
    .join("\n");

  const lists =
    input.schemaContext.customLists.length > 0
      ? input.schemaContext.customLists
          .slice(0, MAX_LISTS_IN_PROMPT)
          .map((list) => `- ${list.name} (id: ${list.id})`)
          .join("\n")
      : "- (none configured)";

  const ruleGroups =
    input.schemaContext.ruleGroups.length > 0
      ? input.schemaContext.ruleGroups.join(", ")
      : "General";

  const currentRuleBlock =
    input.mode === "refine" && input.currentRule
      ? [
          "Current rule being edited:",
          JSON.stringify(input.currentRule, null, 2),
          "",
        ].join("\n")
      : "";

  const repairBlock = input.repairContext
    ? [
        "PREVIOUS ATTEMPT FAILED BACKEND AST VALIDATION.",
        "Fix the formula so all validation errors below are resolved:",
        ...input.repairContext.validationErrors.map((err) => `- ${err}`),
        "Failed formula:",
        JSON.stringify(input.repairContext.failedFormula, null, 2),
        "",
      ].join("\n")
    : "";

  return [
    "You are a fraud detection rule builder assistant.",
    "Your ONLY task is to output valid JSON matching the provided output schema.",
    "Do not run shell commands, do not inspect files, and do not invent fields or operators outside the schema below.",
    "",
    `Scenario: ${input.scenarioName}`,
    `Trigger Object Type: ${input.triggerObjectType}`,
    `Mode: ${input.mode}`,
    `Existing Rule Groups: ${ruleGroups}`,
    "",
    "Available Accessors (use these exact strings inside field_ref -> named_children.field.constant):",
    accessors || "- (none provided)",
    "",
    "Supported Operators:",
    operators,
    "",
    "Available Custom Lists (use CustomListAccess -> named_children.customListId.constant):",
    lists,
    "",
    "Canonical AST Node Examples (formula MUST evaluate to boolean):",
    "1) Simple comparison:",
    JSON.stringify({
      function: "gt",
      children: [
        {
          function: "field_ref",
          named_children: { field: { constant: "amount" } },
        },
        { constant: 5000 },
      ],
    }),
    "2) Logical AND with CustomListAccess:",
    JSON.stringify({
      function: "and",
      children: [
        {
          function: "gt",
          children: [
            {
              function: "field_ref",
              named_children: { field: { constant: "amount" } },
            },
            { constant: 1000 },
          ],
        },
        {
          function: "in",
          children: [
            {
              function: "field_ref",
              named_children: { field: { constant: "country" } },
            },
            {
              function: "CustomListAccess",
              named_children: { customListId: { constant: "high_risk_countries" } },
            },
          ],
        },
      ],
    }),
    "",
    currentRuleBlock,
    repairBlock,
    "Analyst request:",
    input.prompt.trim(),
  ]
    .filter((line) => line !== undefined)
    .join("\n");
}
