import type { ASTNodeDTO } from "@/lib/decision-engine-api";

export type RuleAssistantMode = "create" | "refine";

export type RuleAssistantRequest = {
  scenarioId: string;
  prompt: string;
  mode: RuleAssistantMode;
  currentRule?: {
    name: string;
    description: string;
    score_modifier: number;
    rule_group: string;
    formula: ASTNodeDTO;
  };
  schemaContext: {
    accessors: Array<{ id: string; label: string; meta: string }>;
    operators: Array<{
      label: string;
      value: string;
      usesList?: boolean;
      unary?: boolean;
    }>;
    customLists: Array<{ id: string; name: string }>;
    ruleGroups: string[];
  };
};

export type RuleAssistantResponse = {
  draft: {
    name: string;
    description: string;
    explanation: string;
    score_modifier: number;
    rule_group: string;
    formula: ASTNodeDTO;
  };
  validation: {
    valid: boolean;
    model_revision?: string;
    errors: string[];
    warnings?: string[];
  };
  repaired: boolean;
};

export class RuleAssistantApiError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message: string
  ) {
    super(message);
    this.name = "RuleAssistantApiError";
  }
}

export async function generateRuleWithAssistant(
  payload: RuleAssistantRequest,
  signal?: AbortSignal
): Promise<RuleAssistantResponse> {
  const response = await fetch("/api/detection/rule-assistant", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Accept: "application/json",
    },
    body: JSON.stringify(payload),
    signal,
  });

  const body = (await response.json().catch(() => null)) as
    | RuleAssistantResponse
    | { error?: { code?: string; message?: string } }
    | null;

  if (!response.ok) {
    const err = body && "error" in body ? body.error : undefined;
    throw new RuleAssistantApiError(
      response.status,
      err?.code ?? "rule_assistant_failed",
      err?.message ?? `Rule assistant request failed (${response.status}).`
    );
  }

  return body as RuleAssistantResponse;
}
