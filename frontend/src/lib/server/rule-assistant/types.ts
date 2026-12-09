import type { ASTNodeDTO } from "@/lib/decision-engine-api";

export type RuleAssistantMode = "create" | "refine";

export type RuleAssistantAccessorContext = {
  id: string;
  label: string;
  meta: string;
};

export type RuleAssistantOperatorContext = {
  label: string;
  value: string;
  usesList?: boolean;
  unary?: boolean;
};

export type RuleAssistantListContext = {
  id: string;
  name: string;
};

export type RuleAssistantSchemaContext = {
  accessors: RuleAssistantAccessorContext[];
  operators: RuleAssistantOperatorContext[];
  customLists: RuleAssistantListContext[];
  ruleGroups: string[];
};

export type RuleAssistantCurrentRule = {
  name: string;
  description: string;
  score_modifier: number;
  rule_group: string;
  formula: ASTNodeDTO;
};

export type RuleAssistantInput = {
  prompt: string;
  mode: RuleAssistantMode;
  scenarioName: string;
  triggerObjectType: string;
  currentRule?: RuleAssistantCurrentRule;
  schemaContext: RuleAssistantSchemaContext;
  repairContext?: {
    failedFormula: ASTNodeDTO;
    validationErrors: string[];
  };
};

export type GeneratedRuleDraft = {
  name: string;
  description: string;
  explanation: string;
  score_modifier: number;
  rule_group: string;
  formula: ASTNodeDTO;
};

export interface RuleAssistantProvider {
  readonly name: string;
  generateRule(
    input: RuleAssistantInput,
    signal?: AbortSignal
  ): Promise<GeneratedRuleDraft>;
}

export class RuleAssistantError extends Error {
  constructor(
    message: string,
    public readonly status: number,
    public readonly code: string
  ) {
    super(message);
    this.name = "RuleAssistantError";
  }
}

export class RuleAssistantConfigError extends RuleAssistantError {
  constructor(message: string) {
    super(message, 503, "rule_assistant_unavailable");
  }
}

export class RuleAssistantRateLimitError extends RuleAssistantError {
  constructor(message: string) {
    super(message, 429, "rule_assistant_rate_limited");
  }
}

export class RuleAssistantTimeoutError extends RuleAssistantError {
  constructor(message: string) {
    super(message, 504, "rule_assistant_timeout");
  }
}

export class RuleAssistantOutputError extends RuleAssistantError {
  constructor(message: string) {
    super(message, 502, "rule_assistant_invalid_output");
  }
}
