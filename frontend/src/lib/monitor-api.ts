import { DecisionEngineApiError, decisionEngineFetch } from "@/lib/decision-engine-api";

// Client for the decision engine's monitors
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, tag
// "Monitors"; README "Monitors"). Every route is tenant scoped and reached
// through the same-origin decisions proxy; the engine enforces monitors:read
// and monitors:write on the caller's own token.

export type MonitorKind = "threshold" | "change_point";
export type MonitorSourceType = "rollup" | "decision_counts";
export type MonitorAggregate = "count" | "sum" | "mean" | "distinct_partitions" | "distinct_groups";
export type MonitorGroupBy = "group" | "none" | "scenario";
export type MonitorOperator = ">" | ">=" | "<" | "<=";
export type MonitorDirection = "up" | "down" | "both";
export type MonitorSeverity = "low" | "medium" | "high" | "critical";
export type MonitorStatus = "enabled" | "disabled" | "archived";
export type MonitorWeekday = "mon" | "tue" | "wed" | "thu" | "fri" | "sat" | "sun";
/**
 * Which rollup rows a rollup monitor counts (openapi MonitorSpec
 * source.population). all_activity includes records held out of model
 * training; baseline_eligible counts only what profiles and anomaly models
 * learn from. Not sent for decision_counts sources.
 */
export type MonitorPopulation = "all_activity" | "baseline_eligible";
export type DecisionOutcome = "approve" | "review" | "block_and_review" | "decline";

export type MonitorFilter = {
  partitions?: {
    in?: string[];
    not_in?: string[];
    unusual?: { lookback_days?: number; max_share?: number; min_baseline_rows?: number };
  };
  scenario_ids?: string[];
  outcomes?: DecisionOutcome[];
};

export type MonitorSpec = {
  kind: MonitorKind;
  source: { type: MonitorSourceType; rollup_definition_id?: string; population?: MonitorPopulation };
  metric: {
    aggregate: MonitorAggregate;
    filter?: MonitorFilter;
    ratio?: { denominator: MonitorFilter; min_denominator?: number };
    min_group_count?: number;
  };
  group_by?: MonitorGroupBy;
  window?: { minutes?: number; step_minutes?: number; settle_seconds?: number };
  threshold?: { operator: MonitorOperator; value: number };
  change_point?: {
    baseline_weeks?: number;
    min_baseline_points?: number;
    z_threshold?: number;
    direction?: MonitorDirection;
    min_observed?: number;
    min_abs_change?: number;
    scale_floor_fraction?: number;
  };
  confirmation?: { consecutive_windows?: number; resolve_after_windows?: number; update_cooldown_minutes?: number };
  suppression_windows?: Array<{ days: MonitorWeekday[]; start: string; end: string }>;
  case?: { inbox_id: string; title_template?: string };
  max_groups?: number;
};

export type MonitorState = {
  enabled: boolean;
  spec_version: number;
  watermark: string;
  next_due_at: string;
  lease_until?: string;
  consecutive_failures: number;
  last_error: string;
  last_attempt_at?: string;
  last_success_at?: string;
  waiting_reason: string;
  waiting_since?: string;
  /** Rollup monitors: ingestion bucket changes up to this database time were consumed (README "Late data"). */
  rollup_changes_seen?: string;
  /** Evaluated windows ending after this still need a late-data revision. */
  revise_from?: string;
};

export type Monitor = {
  tenant_id: string;
  id: string;
  name: string;
  description: string;
  status: MonitorStatus;
  severity: MonitorSeverity;
  spec: MonitorSpec;
  version: number;
  created_at: string;
  created_by: string;
  updated_at: string;
  updated_by: string;
  archived_at?: string;
  enabled: boolean;
  /** Open detection signals (list and read responses; 0 in authoring responses). */
  open_signals?: number;
  /** Open operational signals (list and read responses; 0 in authoring responses). */
  open_operational_signals?: number;
  state: MonitorState;
};

export type MonitorEvaluationOutcome = "evaluated" | "suppressed" | "skipped_gap" | "skipped_retention" | "skipped_population_unavailable";

export type MonitorEvaluation = {
  monitor_id: string;
  window_start: string;
  window_end: string;
  spec_version: number;
  outcome: MonitorEvaluationOutcome;
  groups_evaluated: number;
  groups_breached: number;
  groups_truncated: boolean;
  signals_opened: number;
  signals_updated: number;
  signals_resolved: number;
  duration_ms: number;
  evaluated_at: string;
  /** Present when late data changed the window's breaches after it was evaluated; the counts above are those first recorded. */
  revision?: MonitorEvaluationRevision;
};

export type MonitorEvaluationRevision = {
  reason: "late_rollup_data" | "late_decisions";
  revisions: number;
  groups_evaluated: number;
  groups_breached: number;
  groups_changed: number;
  signals_opened: number;
  signals_updated: number;
  signals_resolved: number;
  revised_at: string;
};

export type MonitorSignalCode =
  | "fired"
  | "group_cap_exceeded"
  | "source_unavailable"
  | "source_not_settled"
  | "evaluation_failing"
  | "case_delivery_failed"
  | "windows_skipped";

export type MonitorEvidence = {
  metric?: string;
  source?: string;
  group_field?: string;
  group_value?: string;
  window_start?: string;
  window_end?: string;
  observed?: number | null;
  expected?: number | null;
  statistic?: number | null;
  threshold?: number | null;
  test?: "threshold" | "robust_z_same_hour_of_week";
  operator?: string;
  direction?: string;
  baseline_points?: number;
  baseline_weeks?: number;
  numerator?: number;
  denominator?: number;
  breached?: boolean;
  summary?: string;
};

export type MonitorSignal = {
  tenant_id: string;
  id: string;
  monitor_id: string;
  monitor_name?: string;
  kind: "detection" | "operational";
  code: MonitorSignalCode;
  group_key: string;
  state: "open" | "resolved";
  severity: string;
  spec_version: number;
  first_window_start?: string;
  first_window_end?: string;
  last_window_end?: string;
  last_breach_window_end?: string;
  windows_breached: number;
  normal_streak: number;
  observed?: number;
  expected?: number;
  statistic?: number;
  threshold?: number;
  peak_observed?: number;
  /** Detection: MonitorEvidence of the latest window. Operational: what happened. */
  detail: Record<string, unknown>;
  case_id?: string;
  delivery_sequence: number;
  last_update_delivered_window_end?: string;
  opened_at: string;
  updated_at: string;
  resolved_at?: string;
  resolution?: "returned_to_normal" | "monitor_disabled" | "monitor_archived" | "monitor_changed" | "condition_cleared" | "revised_not_breached";
};

export type MonitorObservation = {
  group_key?: string;
  window_start?: string;
  window_end?: string;
  signal_id?: string;
  breached?: boolean;
  observed?: number;
  expected?: number;
  statistic?: number;
  threshold?: number;
  baseline_points?: number;
  recorded_at?: string;
  /** Set when a late-data revision changed this window's breach; the values are the revised ones. */
  revised_at?: string;
  /**
   * Values first evaluated for a revised window (present only with revised_at).
   * original_breached absent on a revised window means the window had no
   * observation for the group before the revision recorded one.
   */
  original_breached?: boolean;
  original_observed?: number;
  original_expected?: number;
  original_statistic?: number;
  original_threshold?: number;
};

export type MonitorDelivery = {
  id?: string;
  sequence?: number;
  event?: "opened" | "updated" | "resolved";
  status?: "pending" | "delivered" | "failed";
  attempts?: number;
  last_error?: string;
  case_id?: string;
  created_at?: string;
  delivered_at?: string;
  /** Class of the latest failed attempt (absent when none failed or once delivered). */
  failure_class?: MonitorDeliveryFailureClass | null;
  /** Consecutive failed attempts in failure_class. */
  class_failures?: number;
  /** First failure of the current streak. */
  failing_since?: string;
  /** When a pending delivery is next tried. */
  next_attempt_at?: string;
  /** A later event of the signal was delivered after this one failed; it is no longer outstanding. */
  superseded_at?: string;
  /** Needs attention (failed and not superseded, or pending after a failure); a re-drive would re-queue it. */
  redrivable?: boolean;
  redrive_count?: number;
  redriven_at?: string;
  redriven_by?: string;
};

/**
 * Why a case delivery attempt failed (README "Case delivery recovery"):
 * transient failures (network, 408, 425, 429, 5xx) back off and retry;
 * configuration failures (no intake URL, signing, redirect, 401, 403, 404,
 * 405) retry for up to 72 hours from the streak's first failure; rejected
 * ones (400, 409, 422, other 4xx) fail at once.
 */
export type MonitorDeliveryFailureClass = "transient" | "configuration" | "rejected";

/** POST .../deliveries/redrive response (openapi MonitorRedriveResult). */
export type MonitorRedriveResult = {
  redrive_id: string;
  scope: "signal" | "monitor";
  monitor_id: string;
  signal_id?: string;
  requeued: number;
  skipped: { superseded: number; in_flight: number };
  limit: number;
  truncated: boolean;
  deliveries: Array<{ id: string; signal_id: string; sequence: number; event: "opened" | "updated" | "resolved"; previous_status: "failed" | "pending"; failure_class: MonitorDeliveryFailureClass }>;
  requested_at: string;
  requested_by: string;
};

/** GET monitor-signals/summary: open counts, each read from at most cap+1 index entries. */
export type MonitorSignalSummary = {
  open_detection: number;
  open_operational: number;
  /** True when either count exceeded `cap` and is reported as `cap`. */
  capped: boolean;
  cap: number;
};

export type MonitorSignalDetail = MonitorSignal & { observations: MonitorObservation[]; deliveries: MonitorDelivery[] };

export type MonitorReplayWindow = {
  window_start?: string;
  window_end?: string;
  outcome?: MonitorEvaluationOutcome;
  groups_evaluated?: number;
  groups_breached?: number;
  groups_truncated?: boolean;
};

export type MonitorReplayEvent = {
  seq?: number;
  window_start?: string;
  window_end?: string;
  group_key?: string;
  action?: "open" | "update" | "resolve";
  case_delivery?: boolean;
  observed?: number | null;
  expected?: number | null;
  statistic?: number | null;
  threshold?: number | null;
  summary?: string;
};

export type MonitorReplayStatus = "queued" | "running" | "succeeded" | "failed" | "cancelled";

/**
 * An asynchronous replay (saved monitor) or dry run (unsaved spec)
 * (openapi MonitorReplayJob; README "Replay and dry-run jobs"). Events and
 * windows are paged separately and readable up to the last checkpoint.
 */
export type MonitorReplayJob = {
  id: string;
  tenant_id: string;
  kind: "replay" | "dry_run";
  monitor_id: string | null;
  monitor_version: number | null;
  proposed_spec: boolean;
  status: MonitorReplayStatus;
  requested_by: string;
  spec: MonitorSpec;
  from: string;
  to: string;
  first_window_end: string;
  last_window_end: string;
  progress: { windows_total: number; windows_done: number; events_total: number };
  result: {
    signals_opened: number;
    signals_updated: number;
    signals_resolved: number;
    open_at_end: string[];
    events_truncated: boolean;
    notes: string[];
  } | null;
  error: { code?: string; message?: string } | null;
  cancel_requested: boolean;
  attempts: number;
  created_at: string;
  started_at: string | null;
  updated_at: string;
  finished_at: string | null;
  expires_at: string;
  links: { self?: string; events?: string; windows?: string; cancel?: string };
};

export const REPLAY_FINISHED: MonitorReplayStatus[] = ["succeeded", "failed", "cancelled"];
export const isReplayActive = (job: Pick<MonitorReplayJob, "status">) => job.status === "queued" || job.status === "running";

export type MonitorRollupSource = {
  definition_id: string;
  definition_status?: string;
  purpose?: "aggregate" | "profile";
  table_name?: string;
  group_field?: string;
  partition_field?: string;
  time_field?: string;
  value_field?: string;
  /** int and float are numeric (sum and mean need one); lookup_count definitions carry counts only. */
  value_type?: "int" | "float" | "lookup_count" | "";
  profile_name?: string;
  profile_scope?: string;
  created_at?: string;
  /** First instant all-activity counts exist for (null: from the start); earlier windows are skipped, not counted as zero. */
  all_activity_from?: string | null;
};

export type MonitorSources = {
  rollups: MonitorRollupSource[];
  decision_counts: { coverage_start?: string; complete_through?: string } | null;
};

export type MonitorCreateCommand = { name: string; description?: string; severity?: MonitorSeverity; spec: MonitorSpec; enabled?: boolean };
export type MonitorUpdateCommand = { name: string; description?: string; severity?: MonitorSeverity; spec: MonitorSpec; expected_version: number };
export type MonitorReplayCommand = { spec?: MonitorSpec; from: string; to: string };
export type MonitorSignalFilter = { state?: "open" | "resolved"; kind?: "detection" | "operational" };
export type MonitorFieldError = { path: string; code: string; message: string };

type Page<K extends string, T> = { [key in K]: T[] } & { next_cursor: string | null };

/** Monitor list pages are at most 200 rows (openapi MonitorLimit). */
export const MONITOR_MAX_PAGE = 200;

const base = (tenantId: string) => `/v1/tenants/${encodeURIComponent(tenantId)}`;
const seg = encodeURIComponent;

function query(params: Record<string, string | number | boolean | null | undefined>) {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) if (value !== undefined && value !== null && value !== "") search.set(key, String(value));
  const text = search.toString();
  return text ? `?${text}` : "";
}

const send = (method: string, body: unknown): RequestInit => ({ method, body: JSON.stringify(body) });

export const monitorApi = {
  list: (tenantId: string, options: { includeArchived?: boolean; limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"monitors", Monitor>>(`${base(tenantId)}/monitors${query({ include_archived: options.includeArchived || undefined, limit: options.limit, cursor: options.cursor })}`),
  get: (tenantId: string, monitorId: string) => decisionEngineFetch<Monitor>(`${base(tenantId)}/monitors/${seg(monitorId)}`),
  create: (tenantId: string, command: MonitorCreateCommand) => decisionEngineFetch<Monitor>(`${base(tenantId)}/monitors`, send("POST", command)),
  update: (tenantId: string, monitorId: string, command: MonitorUpdateCommand) =>
    decisionEngineFetch<Monitor>(`${base(tenantId)}/monitors/${seg(monitorId)}`, send("PUT", command)),
  archive: (tenantId: string, monitorId: string, expectedVersion: number) =>
    decisionEngineFetch<Monitor>(`${base(tenantId)}/monitors/${seg(monitorId)}`, send("DELETE", { expected_version: expectedVersion })),
  enable: (tenantId: string, monitorId: string, expectedVersion: number) =>
    decisionEngineFetch<Monitor>(`${base(tenantId)}/monitors/${seg(monitorId)}/enable`, send("POST", { expected_version: expectedVersion })),
  disable: (tenantId: string, monitorId: string, expectedVersion: number) =>
    decisionEngineFetch<Monitor>(`${base(tenantId)}/monitors/${seg(monitorId)}/disable`, send("POST", { expected_version: expectedVersion })),
  /** Queues a dry run (202, or 200 for an identical repeat of the Idempotency-Key). */
  dryRun: (tenantId: string, command: MonitorReplayCommand & { spec: MonitorSpec }, idempotencyKey: string) =>
    decisionEngineFetch<MonitorReplayJob>(`${base(tenantId)}/monitors/dry-run`, { ...send("POST", command), headers: { "Idempotency-Key": idempotencyKey } }),
  /** Queues a replay of a saved monitor; with spec, of a proposed change (monitors:write). */
  replay: (tenantId: string, monitorId: string, command: MonitorReplayCommand, idempotencyKey: string) =>
    decisionEngineFetch<MonitorReplayJob>(`${base(tenantId)}/monitors/${seg(monitorId)}/replay`, { ...send("POST", command), headers: { "Idempotency-Key": idempotencyKey } }),
  replays: (tenantId: string, options: { monitorId?: string; limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"replays", MonitorReplayJob>>(`${base(tenantId)}/monitor-replays${query({ monitor_id: options.monitorId, limit: options.limit, cursor: options.cursor })}`),
  replayJob: (tenantId: string, jobId: string) => decisionEngineFetch<MonitorReplayJob>(`${base(tenantId)}/monitor-replays/${seg(jobId)}`),
  replayEvents: (tenantId: string, jobId: string, options: { limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"events", MonitorReplayEvent>>(`${base(tenantId)}/monitor-replays/${seg(jobId)}/events${query({ limit: options.limit, cursor: options.cursor })}`),
  replayWindows: (tenantId: string, jobId: string, options: { limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"windows", MonitorReplayWindow>>(`${base(tenantId)}/monitor-replays/${seg(jobId)}/windows${query({ limit: options.limit, cursor: options.cursor })}`),
  /** No request body (openapi). */
  cancelReplay: (tenantId: string, jobId: string) => decisionEngineFetch<MonitorReplayJob>(`${base(tenantId)}/monitor-replays/${seg(jobId)}/cancel`, { method: "POST" }),
  evaluations: (tenantId: string, monitorId: string, options: { limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"evaluations", MonitorEvaluation>>(`${base(tenantId)}/monitors/${seg(monitorId)}/evaluations${query({ limit: options.limit, cursor: options.cursor })}`),
  monitorSignals: (tenantId: string, monitorId: string, options: MonitorSignalFilter & { limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"signals", MonitorSignal>>(
      `${base(tenantId)}/monitors/${seg(monitorId)}/signals${query({ state: options.state, kind: options.kind, limit: options.limit, cursor: options.cursor })}`
    ),
  /** Tenant signals, most recently updated first; monitorId narrows to one monitor. */
  signals: (tenantId: string, options: MonitorSignalFilter & { monitorId?: string; limit?: number; cursor?: string | null } = {}) =>
    decisionEngineFetch<Page<"signals", MonitorSignal>>(`${base(tenantId)}/monitor-signals${query({ monitor_id: options.monitorId, state: options.state, kind: options.kind, limit: options.limit, cursor: options.cursor })}`),
  /** Open-signal counts for navigation; each count is capped (capped=true means at least `cap`). */
  signalSummary: (tenantId: string) => decisionEngineFetch<MonitorSignalSummary>(`${base(tenantId)}/monitor-signals/summary`),
  signal: (tenantId: string, signalId: string) => decisionEngineFetch<MonitorSignalDetail>(`${base(tenantId)}/monitor-signals/${seg(signalId)}`),
  sources: (tenantId: string) => decisionEngineFetch<MonitorSources>(`${base(tenantId)}/monitor-sources`),
  /** Re-queues the signal's case deliveries that need attention (monitors:write; the body must be empty). */
  redriveSignalDeliveries: (tenantId: string, signalId: string) =>
    decisionEngineFetch<MonitorRedriveResult>(`${base(tenantId)}/monitor-signals/${seg(signalId)}/deliveries/redrive`, send("POST", {})),
  /** Re-queues, oldest first, up to limit (1–200, default 200) of the monitor's case deliveries that need attention. */
  redriveMonitorDeliveries: (tenantId: string, monitorId: string, limit?: number) =>
    decisionEngineFetch<MonitorRedriveResult>(`${base(tenantId)}/monitors/${seg(monitorId)}/deliveries/redrive`, send("POST", limit === undefined ? {} : { limit })),
};

export const monitorKeys = {
  all: (tenantId: string) => ["monitors", tenantId] as const,
  list: (tenantId: string, includeArchived: boolean) => ["monitors", tenantId, "list", includeArchived] as const,
  monitor: (tenantId: string, id: string) => ["monitors", tenantId, "monitor", id] as const,
  evaluations: (tenantId: string, id: string) => ["monitors", tenantId, "monitor", id, "evaluations"] as const,
  monitorSignals: (tenantId: string, id: string, filter: MonitorSignalFilter) => ["monitors", tenantId, "monitor", id, "signals", filter.state ?? "", filter.kind ?? ""] as const,
  signals: (tenantId: string, filter: MonitorSignalFilter & { monitorId?: string }) => ["monitors", tenantId, "signals", filter.monitorId ?? "", filter.state ?? "", filter.kind ?? ""] as const,
  replays: (tenantId: string, monitorId?: string) => ["monitors", tenantId, "replays", monitorId ?? ""] as const,
  replay: (tenantId: string, jobId: string) => ["monitors", tenantId, "replay", jobId] as const,
  signal: (tenantId: string, id: string) => ["monitors", tenantId, "signal", id] as const,
  /** Under the tenant's monitors key, so invalidating monitors after a change refreshes the badge too. */
  signalSummary: (tenantId: string) => ["monitors", tenantId, "signal-summary"] as const,
  sources: (tenantId: string) => ["monitors", tenantId, "sources"] as const,
};

/** The engine's machine code for a failed monitor request (handlers/monitor.go). */
export function monitorErrorCode(error: unknown): string | undefined {
  if (!(error instanceof DecisionEngineApiError)) return undefined;
  const body = error.body?.error;
  return typeof body === "object" && body ? body.code : undefined;
}

/**
 * The located validation failures of a monitor error (openapi MonitorError
 * error.details.fields; one field per response today). Empty for errors that
 * locate no field.
 */
export function monitorFieldErrors(error: unknown): MonitorFieldError[] {
  if (!(error instanceof DecisionEngineApiError)) return [];
  const details = error.body?.error?.details;
  const fields = details && typeof details === "object" ? details.fields : undefined;
  if (Array.isArray(fields)) return fields.filter((field): field is MonitorFieldError => typeof field?.path === "string" && typeof field?.message === "string");
  return (error.body?.validation_errors ?? []).map((item) => ({ path: item.field, code: item.code, message: item.message }));
}

export function isVersionConflict(error: unknown) {
  return error instanceof DecisionEngineApiError && error.status === 409 && monitorErrorCode(error) === "version_conflict";
}
