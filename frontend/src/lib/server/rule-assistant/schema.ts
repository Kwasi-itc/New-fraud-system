import type { ASTNodeDTO } from "@/lib/decision-engine-api";
import type { GeneratedRuleDraft } from "./types";

const astNodeSchema = {
  type: "object",
  additionalProperties: false,
  properties: {
    function: { type: "string" },
    constant: {},
    children: {
      type: "array",
      items: { $ref: "#/$defs/astNode" },
    },
    named_children: {
      type: "object",
      additionalProperties: { $ref: "#/$defs/astNode" },
    },
  },
} as const;

export const generatedRuleOutputSchema = {
  $schema: "https://json-schema.org/draft/2020-12/schema",
  type: "object",
  additionalProperties: false,
  required: [
    "name",
    "description",
    "explanation",
    "score_modifier",
    "rule_group",
    "formula",
  ],
  properties: {
    name: { type: "string", minLength: 1, maxLength: 120 },
    description: { type: "string", maxLength: 500 },
    explanation: { type: "string", minLength: 1, maxLength: 1000 },
    score_modifier: { type: "number" },
    rule_group: { type: "string", maxLength: 120 },
    formula: { $ref: "#/$defs/astNode" },
  },
  $defs: {
    astNode: astNodeSchema,
  },
} as const;

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

export function isValidAstNode(value: unknown, depth = 0): value is ASTNodeDTO {
  if (depth > 25 || !isRecord(value)) {
    return false;
  }

  const hasFunction =
    typeof value.function === "string" && value.function.trim().length > 0;
  const hasConstant = Object.prototype.hasOwnProperty.call(value, "constant");

  if (!hasFunction && !hasConstant) {
    return false;
  }

  if (value.children !== undefined) {
    if (!Array.isArray(value.children)) {
      return false;
    }
    if (!value.children.every((child) => isValidAstNode(child, depth + 1))) {
      return false;
    }
  }

  if (value.named_children !== undefined) {
    if (!isRecord(value.named_children)) {
      return false;
    }
    if (
      !Object.values(value.named_children).every((child) =>
        isValidAstNode(child, depth + 1)
      )
    ) {
      return false;
    }
  }

  return true;
}

export function parseGeneratedRuleDraft(raw: string): GeneratedRuleDraft | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return null;
  }

  if (!isRecord(parsed)) {
    return null;
  }

  if (
    typeof parsed.name !== "string" ||
    parsed.name.trim().length === 0 ||
    typeof parsed.description !== "string" ||
    typeof parsed.explanation !== "string" ||
    parsed.explanation.trim().length === 0 ||
    typeof parsed.score_modifier !== "number" ||
    !Number.isFinite(parsed.score_modifier) ||
    typeof parsed.rule_group !== "string" ||
    !isValidAstNode(parsed.formula)
  ) {
    return null;
  }

  return {
    name: parsed.name.trim().slice(0, 120),
    description: parsed.description.trim().slice(0, 500),
    explanation: parsed.explanation.trim().slice(0, 1000),
    score_modifier: parsed.score_modifier,
    rule_group: parsed.rule_group.trim().slice(0, 120),
    formula: parsed.formula,
  };
}
