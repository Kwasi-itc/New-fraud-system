import { decisionEngineFetch } from "./decision-engine-api";

// Training exclusions (decision engine openapi.yaml, tag "Training
// Exclusions"): records and account periods left out of baselines and model
// training. Reads need training-exclusions:read, writes and reversals
// training-exclusions:write. Every write carries a client-generated
// operation_id (lowercase UUID): an identical replay by the same actor returns
// 200 with replayed=true; reusing it for a different command is 409.

export type TrainingExclusionSource = "decision_outcome" | "investigator_review" | "screening" | "manual" | "account_period" | "open_case";
export const TRAINING_EXCLUSION_SOURCES: TrainingExclusionSource[] = ["manual", "account_period", "decision_outcome", "investigator_review", "screening", "open_case"];
export type RecordExclusionReason = "confirmed_fraud" | "suspected_fraud" | "test_traffic" | "data_quality" | "other";
export type AccountPeriodReason = "account_takeover" | "confirmed_fraud" | "other";

export type TrainingExclusion = {
  id: string;
  tenant_id: string;
  scope: "record" | "entity_period";
  object_type: string;
  object_id?: string;
  entity_field?: string;
  entity_value?: string;
  time_field?: string;
  period_start?: string;
  period_end?: string;
  source: TrainingExclusionSource;
  source_ref: string;
  reason_code: string;
  note?: string;
  decision_id?: string;
  case_id?: string;
  actor_id?: string;
  excluded_at: string;
  active: boolean;
  reversible: boolean;
  reversed_at?: string;
  reversed_by?: string;
  reversal_note?: string;
  reversal_operation_id?: string;
  change_seq: number | null;
};

export type TrainingExclusionFilter = { objectType?: string; objectId?: string; source?: TrainingExclusionSource; active?: boolean };
export type RecordExclusionCommand = { operation_id: string; object_type: string; object_id: string; reason_code: RecordExclusionReason; note: string; case_id?: string };
export type AccountPeriodCommand = {
  operation_id: string;
  object_type: string;
  entity_field: string;
  entity_value: string;
  time_field: string;
  period_start: string;
  period_end: string;
  reason_code: AccountPeriodReason;
  note: string;
  case_id?: string;
};
type Envelope = { training_exclusion: TrainingExclusion; replayed?: boolean };

/** The longest account period the engine accepts. */
export const ACCOUNT_PERIOD_MAX_DAYS = 366;
export const TRAINING_EXCLUSION_NOTE_LIMIT = 2000;

const base = (tenantId: string) => `/v1/tenants/${tenantId}/training-exclusions`;
const post = (body: unknown): RequestInit => ({ method: "POST", body: JSON.stringify(body) });

export const trainingExclusionApi = {
  list: (tenantId: string, filter: TrainingExclusionFilter, options: { limit?: number; cursor?: string | null } = {}) => {
    const params = new URLSearchParams();
    if (filter.objectType) params.set("object_type", filter.objectType);
    if (filter.objectType && filter.objectId) params.set("object_id", filter.objectId);
    if (filter.source) params.set("source", filter.source);
    if (filter.active !== undefined) params.set("active", String(filter.active));
    if (options.limit) params.set("limit", String(options.limit));
    if (options.cursor) params.set("cursor", options.cursor);
    const query = params.toString();
    return decisionEngineFetch<{ training_exclusions: TrainingExclusion[]; next_cursor: string | null }>(`${base(tenantId)}${query ? `?${query}` : ""}`);
  },
  get: (tenantId: string, id: string) => decisionEngineFetch<Envelope>(`${base(tenantId)}/${encodeURIComponent(id)}`),
  excludeRecord: (tenantId: string, command: RecordExclusionCommand) => decisionEngineFetch<Envelope>(base(tenantId), post(command)),
  excludeAccountPeriod: (tenantId: string, command: AccountPeriodCommand) => decisionEngineFetch<Envelope>(`${base(tenantId)}/account-periods`, post(command)),
  reverse: (tenantId: string, id: string, command: { operation_id: string; note: string }) =>
    decisionEngineFetch<Envelope>(`${base(tenantId)}/${encodeURIComponent(id)}/reverse`, post(command)),
};

/** A backfill of decision-outcome exclusions for historical declines (TrainingExclusionBackfill). */
export type TrainingExclusionBackfill = {
  id: string;
  tenant_id: string;
  operation_id: string;
  status: "queued" | "running" | "completed" | "failed";
  requested_by: string;
  /** Decisions created before this instant are covered. */
  upper_bound: string;
  cursor_outcome?: "block_and_review" | "decline";
  cursor_created_at?: string;
  scanned_count: number;
  inserted_count: number;
  batches: number;
  failed_attempts: number;
  last_error?: string;
  created_at: string;
  updated_at: string;
  started_at?: string;
  completed_at?: string;
};
export const isActiveBackfill = (backfill: Pick<TrainingExclusionBackfill, "status">) => backfill.status === "queued" || backfill.status === "running";

export const trainingExclusionBackfillApi = {
  start: (tenantId: string, operationId: string) =>
    decisionEngineFetch<{ backfill: TrainingExclusionBackfill; replayed: boolean }>(`${base(tenantId)}/backfills`, post({ operation_id: operationId })),
  list: (tenantId: string) => decisionEngineFetch<{ backfills: TrainingExclusionBackfill[] }>(`${base(tenantId)}/backfills`),
  get: (tenantId: string, id: string) => decisionEngineFetch<{ backfill: TrainingExclusionBackfill }>(`${base(tenantId)}/backfills/${encodeURIComponent(id)}`),
};

export const trainingExclusionKeys = {
  backfills: (tenantId: string) => ["training-exclusions", tenantId, "backfills"] as const,
  backfill: (tenantId: string, id: string) => ["training-exclusions", tenantId, "backfills", id] as const,
  all: (tenantId: string) => ["training-exclusions", tenantId] as const,
  list: (tenantId: string, filter: TrainingExclusionFilter) => ["training-exclusions", tenantId, "list", filter.objectType ?? "", filter.objectId ?? "", filter.source ?? "", filter.active === undefined ? "" : String(filter.active)] as const,
};
