import { decisionEngineFetch, type JSONValue } from "./decision-engine-api";

/** Starter rule packs (decision-engine README "Starter rule packs"). */
export type RulePackSummary = {
  id: string;
  version: number;
  title: string;
  summary: string;
  generator: string;
  rule_count: number;
  role_count: number;
  definition_count: number;
  list_count: number;
};

export type RulePackRole = {
  id: string;
  label: string;
  description: string;
  types: string[];
  name_hints: string[];
};

export type RulePackParameter = {
  id: string;
  label: string;
  description?: string;
  type: "number" | "integer" | "duration" | "text" | "pattern";
  default: JSONValue;
  min?: number;
  max?: number;
  max_bytes?: number;
};

export type RulePackThresholds = { review: number; block_and_review: number; decline: number };

export type RulePackTable = { name: string; bound_roles: number; available_rules: number };

export type RulePackDetail = RulePackSummary & {
  description: string;
  roles: RulePackRole[];
  parameters: RulePackParameter[];
  scenario: { title: string; description: string; thresholds: RulePackThresholds };
  rules: { id: string; name: string; description: string; rationale: string; score: number; parameters: RulePackParameter[] }[];
  limitations: string[];
  tables: RulePackTable[];
};

export type RulePackRoleView = RulePackRole & {
  field: string;
  field_type?: string;
  suggested: string;
  used_by_rules: number;
  candidates: { field: string; type: string; score: number }[];
};

export type RulePackPlannedRule = {
  id: string;
  name: string;
  description: string;
  rationale: string;
  score: number;
  parameters: Record<string, JSONValue>;
  parameter_specs: RulePackParameter[];
  available: boolean;
  unavailable_reason?: string;
  missing_roles?: string[];
  selected: boolean;
  variant_note?: string;
  formula?: JSONValue;
  definitions: string[];
  lists: string[];
};

export type RulePackPlannedDefinition = {
  id: string;
  kind: "profile" | "seen_value_set";
  name: string;
  description: string;
  table_name: string;
  entity_field: string;
  value_field: string;
  source: "proposed" | "existing";
  status?: string;
};

export type RulePackRuleCheck = { rule_id: string; valid: boolean; errors: string[]; waiting: string[]; warnings?: string[] };

export type RulePackPreview = {
  plan: {
    pack_id: string;
    pack_version: number;
    object_type: string;
    roles: RulePackRoleView[];
    parameters: Record<string, JSONValue>;
    thresholds: RulePackThresholds;
    trigger_formula: JSONValue;
    trigger_note?: string;
    definitions: RulePackPlannedDefinition[];
    lists: { id: string; name: string; description: string }[];
    rules: RulePackPlannedRule[];
  };
  tables: RulePackTable[];
  validation: {
    valid: boolean;
    model_revision: string;
    trigger_errors: string[];
    errors: string[];
    waiting: string[];
    rules: RulePackRuleCheck[];
  };
  importable: boolean;
  blocking: string[];
  generator: string;
  limitations: string[];
};

export type RulePackRuleChoice = { id: string; score?: number; parameters?: Record<string, JSONValue> };

export type RulePackSelection = {
  object_type?: string;
  roles?: Record<string, string>;
  parameters?: Record<string, JSONValue>;
  rules?: RulePackRuleChoice[];
  thresholds?: RulePackThresholds;
};

export type RulePackImportResult = {
  proposal_id: string;
  revision: number;
  status: "pending";
  pack_id: string;
  pack_version: number;
  generator: { provider: "none"; model: string };
  object_type: string;
  rules: number;
  definitions: number;
  lists: number;
  review_path: string;
};

export type RulePackImportPage = {
  items: {
    proposal_id: string;
    status: string;
    title: string;
    object_type: string;
    created_at: string;
    pack_id: string;
    pack_version: number;
    generator: string;
    review_path: string;
    counts: { rules: number; definitions: number; lists: number; unavailable: number };
  }[];
  next_cursor?: string;
};

/** A selection problem (422 rule_pack_selection_invalid details). */
export type RulePackProblem = { path: string; message: string };

const base = (tenant: string) => `/v1/tenants/${encodeURIComponent(tenant)}`;
const pack = (tenant: string, id: string) => `${base(tenant)}/rule-packs/${encodeURIComponent(id)}`;

export const rulePackApi = {
  list: (tenant: string) => decisionEngineFetch<{ items: RulePackSummary[] }>(`${base(tenant)}/rule-packs`),
  get: (tenant: string, id: string) => decisionEngineFetch<RulePackDetail>(pack(tenant, id)),
  preview: (tenant: string, id: string, selection: RulePackSelection) =>
    decisionEngineFetch<RulePackPreview>(`${pack(tenant, id)}/preview`, { method: "POST", body: JSON.stringify(selection) }),
  importPack: (tenant: string, id: string, key: string, command: RulePackSelection & { pack_version: number }) =>
    decisionEngineFetch<RulePackImportResult>(`${pack(tenant, id)}/imports`, {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify(command),
    }),
  imports: (tenant: string, cursor?: string) =>
    decisionEngineFetch<RulePackImportPage>(
      `${base(tenant)}/rule-pack-imports${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`,
    ),
};
