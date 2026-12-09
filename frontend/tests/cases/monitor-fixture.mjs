// Browser contract fixture for the decision engine's monitors
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, tag
// "Monitors"; README "Monitors"). It mirrors the documented capabilities
// (monitors:read / monitors:write), normalization defaults and validation
// messages of internal/domain/monitor/spec.go, expected_version -> 409
// version_conflict, name_taken, monitor_archived, keyset pagination with opaque
// cursors, and the replay limits (1,000 windows, windows × max_groups ≤
// 500,000, 10,000 stored events, 4 active jobs per tenant). Error bodies are
// MonitorError: {"error": {"code", "message", "details": {"fields": [{path,
// code, message}]}}, "validation_errors": [{field, code, message}]} with one
// field per response. Replays and dry runs are asynchronous jobs (README
// "Replay and dry-run jobs"): the job advances one checkpoint per poll (a
// fixture simplification: a checkpoint is at least a third of the windows so a
// test finishes in a few polls; the engine checkpoints every 24 windows).
// Replay results are synthetic but follow the engine's window grid and
// confirmation rules; this is not an implementation of the engine.
import { randomUUID } from "node:crypto";

const tenant = "11111111-1111-4111-8111-111111111111";
export const monitorIds = {
  payoutsRollup: "c1000000-0000-4000-8000-000000000001",
  requestsRollup: "c1000000-0000-4000-8000-000000000002",
  loginsRollup: "c1000000-0000-4000-8000-000000000003",
  monitor: "c2000000-0000-4000-8000-000000000001",
  archived: "c2000000-0000-4000-8000-000000000002",
  detectionSignal: "c3000000-0000-4000-8000-000000000001",
  operationalSignal: "c3000000-0000-4000-8000-000000000002",
  resolvedSignal: "c3000000-0000-4000-8000-000000000003",
  inbox: "22222222-2222-4222-8222-222222222222",
  lookupsRollup: "c1000000-0000-4000-8000-000000000004",
  revisedSignal: "c3000000-0000-4000-8000-000000000004",
  caseId: "33333333-3333-4333-8333-333333333333",
  deliveryFailedSignal: "c3000000-0000-4000-8000-000000000005",
};
const I = monitorIds;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const NAME = /^[a-z][a-z0-9_]{0,62}$/;
const iso = (ms) => new Date(ms).toISOString().replace(".000Z", "Z");
const clone = (value) => JSON.parse(JSON.stringify(value));
const encode = (value) => Buffer.from(JSON.stringify(value)).toString("base64url");
const decode = (value) => { try { return JSON.parse(Buffer.from(value, "base64url").toString()); } catch { return undefined; } };

// A validation failure locating one field (MonitorError details.fields). The
// path defaults to the field the message starts with, as the engine's
// messages do; the code defaults from the message wording.
const TOP_FIELDS = new Set(["kind", "group_by", "max_groups", "name", "description", "severity", "expected_version", "enabled", "limit", "cursor", "state", "monitor_id", "spec", "from", "to"]);
class Invalid extends Error {
  constructor(message, path, code) {
    super(message);
    const lead = /^([a-z_]+(?:\[\d+\])?(?:\.[a-z_]+)*)(?=[ :])/.exec(message)?.[1];
    this.path = path ?? (lead && (lead.includes(".") || lead.includes("[") || TOP_FIELDS.has(lead)) ? lead : "");
    this.code = code ?? (/is required/.test(message) ? "required" : /must be from|at most|at least|must not exceed/.test(message) ? "out_of_range" : "invalid");
  }
}
const invalid = (message, path, code) => { throw new Invalid(message, path, code); };
const invalidBody = (error) => {
  const fields = error.path ? [{ path: error.path, code: error.code, message: error.message }] : [];
  return { error: { code: "invalid_request", message: error.message, ...(fields.length ? { details: { fields } } : {}) }, ...(fields.length ? { validation_errors: fields.map(({ path, code, message }) => ({ field: path, code, message })) } : {}) };
};

let state;

function rollups() {
  return [
    { definition_id: I.payoutsRollup, definition_status: "ready", purpose: "aggregate", table_name: "payouts", group_field: "merchant_id", partition_field: "failure_reason", time_field: "created_at", value_field: "amount", value_type: "float", profile_name: "", profile_scope: "", created_at: "2026-10-01T00:00:00Z", all_activity_from: null },
    { definition_id: I.requestsRollup, definition_status: "ready", purpose: "profile", table_name: "requests", group_field: "merchant_id", partition_field: "user_agent", time_field: "created_at", value_field: "", value_type: "", profile_name: "requests_by_client", profile_scope: "merchant", created_at: "2026-10-01T00:00:00Z", all_activity_from: "2026-12-01T00:00:00Z" },
    { definition_id: I.lookupsRollup, definition_status: "ready", purpose: "profile", table_name: "logins", group_field: "account_id", partition_field: "", time_field: "created_at", value_field: "device_id", value_type: "lookup_count", profile_name: "devices_per_account", profile_scope: "account", created_at: "2026-11-15T00:00:00Z", all_activity_from: null },
    { definition_id: I.loginsRollup, definition_status: "building", purpose: "aggregate", table_name: "logins", group_field: "account_id", partition_field: "", time_field: "created_at", value_field: "", value_type: "", profile_name: "", profile_scope: "", created_at: "2026-11-01T00:00:00Z", all_activity_from: null },
  ];
}

// ---- spec normalization and validation (spec.go Normalize / Validate) ----
function normalize(raw, { keepPopulation = false } = {}) {
  const s = clone(raw ?? {});
  s.kind = typeof s.kind === "string" ? s.kind.trim() : s.kind;
  s.source = s.source ?? {};
  s.metric = s.metric ?? {};
  s.window = s.window ?? {};
  s.confirmation = s.confirmation ?? {};
  if (!s.group_by) s.group_by = s.source.type === "decision_counts" ? "none" : "group";
  // Create without source.population counts all activity (rollup sources); update keeps the stored value (see PUT).
  if (s.source.type === "rollup" && s.source.population === undefined && !keepPopulation) s.source.population = "all_activity";
  if (!s.window.step_minutes) s.window.step_minutes = s.kind === "change_point" ? 60 : 15;
  if (!s.window.minutes && s.kind === "change_point") s.window.minutes = 60;
  if (!s.window.settle_seconds) s.window.settle_seconds = 300;
  if (s.metric.aggregate === "distinct_groups" && !s.metric.min_group_count) s.metric.min_group_count = 1;
  const u = s.metric.filter?.partitions?.unusual;
  if (u) { u.lookback_days ||= 30; u.max_share ||= 0.05; u.min_baseline_rows ||= 50; }
  if (s.change_point) {
    const c = s.change_point;
    c.baseline_weeks ||= 8; c.min_baseline_points ||= 4; c.z_threshold ||= 4; c.direction ||= "up"; c.scale_floor_fraction ||= 0.1;
    c.min_observed ??= 0; c.min_abs_change ??= 0;
  }
  if (!s.confirmation.consecutive_windows) s.confirmation.consecutive_windows = s.kind === "change_point" ? 2 : 1;
  if (!s.confirmation.resolve_after_windows) s.confirmation.resolve_after_windows = 3;
  s.confirmation.update_cooldown_minutes ??= 0;
  if (!s.max_groups) s.max_groups = 1000;
  return s;
}

const finite = (v) => typeof v === "number" && Number.isFinite(v);
const lowerUuid = (v) => typeof v === "string" && UUID.test(v) && v !== "00000000-0000-0000-0000-000000000000";

function validateFilter(s, f, info, allowUnusual, path) {
  if (s.source.type === "rollup") {
    if (f.scenario_ids?.length || f.outcomes?.length) invalid(`${path}: scenario_ids and outcomes are only for decision_counts sources`);
    const p = f.partitions;
    if (!p) return;
    if (!info.partitioned) invalid(`${path}.partitions needs a partitioned rollup definition`);
    let set = 0;
    for (const values of [p.in, p.not_in]) {
      if (values === undefined) continue;
      set++;
      if (!Array.isArray(values) || values.length === 0 || values.length > 200) invalid(`${path}.partitions lists must hold 1 to 200 values`);
      if (values.some((v) => Buffer.byteLength(String(v)) > 512)) invalid(`${path}.partitions values must be at most 512 bytes`);
    }
    if (p.unusual) {
      set++;
      if (!allowUnusual) invalid(`${path}.partitions.unusual is only accepted in metric.filter`);
      const u = p.unusual;
      if (!(u.lookback_days >= 7 && u.lookback_days <= 60)) invalid(`${path}.partitions.unusual.lookback_days must be from 7 to 60`);
      if (!(finite(u.max_share) && u.max_share > 0 && u.max_share <= 0.5)) invalid(`${path}.partitions.unusual.max_share must be in (0, 0.5]`);
      if (!(u.min_baseline_rows >= 1)) invalid(`${path}.partitions.unusual.min_baseline_rows must be at least 1`);
    }
    if (set !== 1) invalid(`${path}.partitions needs exactly one of in, not_in or unusual`);
    return;
  }
  if (f.partitions) invalid(`${path}.partitions is only for rollup sources`);
  if ((f.scenario_ids ?? []).length > 50) invalid(`${path}.scenario_ids holds at most 50 ids`);
  if ((f.scenario_ids ?? []).some((id) => !lowerUuid(id))) invalid(`${path}.scenario_ids must be nonzero lowercase UUIDs`);
  if ((f.outcomes ?? []).some((o) => !["approve", "review", "block_and_review", "decline"].includes(o))) invalid(`${path}.outcomes must be approve, review, block_and_review or decline`);
}

function validateSpec(s) {
  if (s.kind === "threshold") { if (!s.threshold || s.change_point) invalid("a threshold monitor needs threshold and no change_point", "threshold", "required"); }
  else if (s.kind === "change_point") { if (!s.change_point || s.threshold) invalid("a change_point monitor needs change_point and no threshold", "change_point", "required"); }
  else invalid("kind must be threshold or change_point");
  let info = { found: false, partitioned: false, numeric: false };
  if (s.source.type === "rollup") {
    if (!lowerUuid(s.source.rollup_definition_id)) invalid("source.rollup_definition_id must be a nonzero lowercase UUID");
    const def = state.rollups.find((r) => r.definition_id === s.source.rollup_definition_id);
    if (!def) invalid("source.rollup_definition_id names no rollup definition of the tenant", "source.rollup_definition_id", "not_found");
    info = { found: true, partitioned: Boolean(def.partition_field), numeric: def.value_type === "int" || def.value_type === "float" };
    if (!["group", "none"].includes(s.group_by)) invalid("group_by must be group or none for rollup sources");
    if (s.source.population !== undefined && !["all_activity", "baseline_eligible"].includes(s.source.population)) invalid("source.population must be all_activity or baseline_eligible");
  } else if (s.source.type === "decision_counts") {
    if (s.source.rollup_definition_id) invalid("source.rollup_definition_id is only for rollup sources");
    if (s.source.population !== undefined) invalid("source.population is only for rollup sources", "source.population", "not_allowed");
    if (!["none", "scenario"].includes(s.group_by)) invalid("group_by must be none or scenario for decision_counts sources");
  } else invalid("source.type must be rollup or decision_counts");
  const m = s.metric, rollup = s.source.type === "rollup";
  if (m.aggregate === "sum" || m.aggregate === "mean") { if (!rollup || !info.numeric) invalid(`metric.aggregate ${m.aggregate} needs a rollup source with a numeric value field`); }
  else if (m.aggregate === "distinct_partitions") { if (!rollup || !info.partitioned) invalid("metric.aggregate distinct_partitions needs a partitioned rollup source"); }
  else if (m.aggregate === "distinct_groups") { if (!rollup || s.group_by !== "none") invalid("metric.aggregate distinct_groups needs a rollup source and group_by none"); if (!(m.min_group_count >= 1)) invalid("metric.min_group_count must be at least 1"); }
  else if (m.aggregate !== "count") invalid("metric.aggregate must be count, sum, mean, distinct_partitions or distinct_groups");
  if (m.aggregate !== "distinct_groups" && m.min_group_count) invalid("metric.min_group_count is only for distinct_groups");
  if (m.filter) validateFilter(s, m.filter, info, true, "metric.filter");
  if (m.ratio) {
    if (m.aggregate !== "count" && m.aggregate !== "sum") invalid("metric.ratio is only for count and sum");
    validateFilter(s, m.ratio.denominator ?? {}, info, false, "metric.ratio.denominator");
    if (!(finite(m.ratio.min_denominator ?? 0) && (m.ratio.min_denominator ?? 0) >= 0)) invalid("metric.ratio.min_denominator must be non-negative");
  }
  const w = s.window;
  if (!(w.minutes >= 15 && w.minutes <= 1440 && w.minutes % 15 === 0)) invalid("window.minutes must be a multiple of 15 from 15 to 1440");
  if (!(w.step_minutes >= 15 && w.step_minutes <= 1440 && w.step_minutes % 15 === 0)) invalid("window.step_minutes must be a multiple of 15 from 15 to 1440");
  if (w.step_minutes > w.minutes) invalid("window.step_minutes must not exceed window.minutes (windows would leave gaps)");
  if (1440 % w.step_minutes !== 0) invalid("window.step_minutes must divide a day (15, 30, 45, 60, 90, 120, 180, 240, 360, 480, 720 or 1440)");
  if (!(w.settle_seconds >= 60 && w.settle_seconds <= 3600)) invalid("window.settle_seconds must be from 60 to 3600 (omit it for the default 300); a shorter delay evaluates windows before late-arriving records are ingested");
  if (s.kind === "change_point" && (w.minutes !== 60 || w.step_minutes !== 60)) invalid("change_point monitors use one-hour windows (window.minutes and step_minutes 60): the baseline is the same hour of the week", "window.minutes", "incompatible");
  if (s.threshold) {
    if (![">", ">=", "<", "<="].includes(s.threshold.operator)) invalid("threshold.operator must be one of >, >=, <, <=");
    if (!finite(s.threshold.value)) invalid("threshold.value must be a finite number");
  }
  if (s.change_point) {
    const c = s.change_point;
    if (!(c.baseline_weeks >= 4 && c.baseline_weeks <= 12)) invalid("change_point.baseline_weeks must be from 4 to 12");
    if (!(c.min_baseline_points >= 3 && c.min_baseline_points <= c.baseline_weeks)) invalid("change_point.min_baseline_points must be from 3 to baseline_weeks");
    if (!(c.z_threshold >= 2 && c.z_threshold <= 20)) invalid("change_point.z_threshold must be from 2 to 20");
    if (!["up", "down", "both"].includes(c.direction)) invalid("change_point.direction must be up, down or both");
    if (!(c.min_observed >= 0) || !(c.min_abs_change >= 0)) invalid("change_point.min_observed and min_abs_change must be non-negative");
    if (!(c.scale_floor_fraction >= 0 && c.scale_floor_fraction <= 1)) invalid("change_point.scale_floor_fraction must be from 0 to 1");
    if (m.ratio) invalid("change_point monitors do not accept a ratio metric; use a threshold on the ratio", "metric.ratio", "not_allowed");
  }
  const c = s.confirmation;
  if (!(c.consecutive_windows >= 1 && c.consecutive_windows <= 12)) invalid("confirmation.consecutive_windows must be from 1 to 12");
  if (!(c.resolve_after_windows >= 1 && c.resolve_after_windows <= 96)) invalid("confirmation.resolve_after_windows must be from 1 to 96");
  if (!(c.update_cooldown_minutes >= 0 && c.update_cooldown_minutes <= 1440)) invalid("confirmation.update_cooldown_minutes must be from 0 to 1440");
  const sup = s.suppression_windows ?? [];
  if (sup.length > 20) invalid("at most 20 suppression_windows", "suppression_windows", "too_large");
  sup.forEach((w, i) => {
    const days = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"];
    if (!Array.isArray(w.days) || w.days.length === 0 || w.days.length > 7 || new Set(w.days).size !== w.days.length || w.days.some((d) => !days.includes(d))) invalid(`suppression_windows[${i}]: days must list distinct values of mon, tue, wed, thu, fri, sat, sun`, `suppression_windows[${i}].days`);
    for (const key of ["start", "end"]) {
      if (!/^([01][0-9]|2[0-3]):[0-5][0-9]$/.test(w[key] ?? "")) invalid(`suppression_windows[${i}]: ${key}: must be HH:MM`, `suppression_windows[${i}].${key}`, "malformed");
      if (Number(w[key].slice(3)) % 15 !== 0) invalid(`suppression_windows[${i}]: ${key}: must be on a 15-minute boundary`, `suppression_windows[${i}].${key}`);
    }
    if (w.start === w.end) invalid(`suppression_windows[${i}]: start and end must differ`, `suppression_windows[${i}].end`);
  });
  if (s.case) {
    if (!lowerUuid(s.case.inbox_id)) invalid("case.inbox_id must be a nonzero lowercase UUID");
    const t = s.case.title_template ?? "";
    if (Buffer.byteLength(t) > 200) invalid("case.title_template must be at most 200 bytes");
    for (const match of t.matchAll(/\{([a-z_]*)\}/g)) if (!["monitor_name", "group", "severity", "window_start", "window_end"].includes(match[1])) invalid(`case.title_template: unknown placeholder {${match[1]}}; use {monitor_name}, {group}, {severity}, {window_start} or {window_end}`);
    if (/[\r\n]/.test(t)) invalid("case.title_template must be one line");
  }
  if (!(Number.isInteger(s.max_groups) && s.max_groups >= 1 && s.max_groups <= 10000)) invalid("max_groups must be from 1 to 10000");
}

/** Normalizes and validates a request's spec; field paths are reported from the request body ("spec."). */
function prepareSpec(raw, stored) {
  const spec = normalize(raw, { keepPopulation: Boolean(stored) });
  // Update without source.population keeps the stored value of the same rollup source.
  if (stored && spec.source.type === "rollup" && spec.source.population === undefined) spec.source.population = stored.source.type === "rollup" && stored.source.population ? stored.source.population : "all_activity";
  try { validateSpec(spec); } catch (error) {
    if (error instanceof Invalid) throw new Invalid(error.message, error.path ? `spec.${error.path}` : "spec", error.code);
    throw error;
  }
  return spec;
}

/**
 * The case route check at save (README "Case route at save"): the inbox must
 * exist in the tenant, be active, and have the caller as a member unless they
 * hold cases:access-all.
 */
function checkCaseRoute(spec, capabilities) {
  if (!spec.case) return;
  const inbox = state.inboxes.get(spec.case.inbox_id);
  if (!inbox) invalid("case.inbox_id does not name an inbox of this tenant", "spec.case.inbox_id", "not_found");
  if (inbox.status !== "active") invalid("case.inbox_id names an inbox that is not active", "spec.case.inbox_id", "inactive");
  if (!inbox.member && !capabilities.includes("cases:access-all")) invalid("you are not a member of the inbox named by case.inbox_id", "spec.case.inbox_id", "forbidden");
}

function validateFields(cmd) {
  cmd.name = typeof cmd.name === "string" ? cmd.name.trim() : "";
  if (!NAME.test(cmd.name)) invalid("name must match ^[a-z][a-z0-9_]{0,62}$");
  cmd.description = typeof cmd.description === "string" ? cmd.description.trim() : "";
  if (Buffer.byteLength(cmd.description) > 2000) invalid("description must be at most 2000 bytes");
  cmd.severity ||= "medium";
  if (!["low", "medium", "high", "critical"].includes(cmd.severity)) invalid("severity must be low, medium, high or critical");
}

// ---- state ----
const actor = "fixture-admin";
/** Monitor resource; list and read responses carry the open-signal counts (authoring responses report 0). */
function monitorView(m, { counts = false } = {}) {
  const open = counts ? state.signals.filter((s) => s.monitor_id === m.id && s.state === "open") : [];
  return { ...clone(m), open_signals: open.filter((s) => s.kind === "detection").length, open_operational_signals: open.filter((s) => s.kind === "operational").length };
}
function newMonitor({ id = randomUUID(), name, description = "", severity = "medium", spec, enabled = true, status, at = Date.now() }) {
  const step = spec.window.step_minutes * 60000;
  const watermark = Math.floor(at / step) * step;
  const st = status ?? (enabled ? "enabled" : "disabled");
  return {
    tenant_id: tenant, id, name, description, status: st, severity, spec, version: 1,
    created_at: iso(at), created_by: actor, updated_at: iso(at), updated_by: actor, enabled: st === "enabled",
    state: { enabled: st === "enabled", spec_version: 1, watermark: iso(watermark), next_due_at: iso(watermark + step), consecutive_failures: 0, last_error: "", waiting_reason: "" },
  };
}

function seedSpec() {
  return normalize({
    kind: "threshold", source: { type: "rollup", rollup_definition_id: I.payoutsRollup, population: "baseline_eligible" }, group_by: "group",
    metric: { aggregate: "count", filter: { partitions: { in: ["insufficient_funds"] } } },
    window: { minutes: 60, step_minutes: 15, settle_seconds: 120 }, threshold: { operator: ">=", value: 20 },
    confirmation: { consecutive_windows: 1, resolve_after_windows: 4, update_cooldown_minutes: 60 },
    case: { inbox_id: I.inbox, title_template: "Payout failures: {group}" }, max_groups: 1000,
  });
}

export function resetMonitors() {
  const seeded = newMonitor({ id: I.monitor, name: "payout_failures_per_merchant", description: "At least 20 insufficient-funds payout failures for one merchant within an hour.", severity: "high", spec: seedSpec(), at: Date.parse("2026-11-20T00:00:00Z") });
  seeded.state = { ...seeded.state, watermark: "2026-12-03T10:00:00Z", next_due_at: "2026-12-03T10:15:00Z", last_success_at: "2026-12-03T10:02:10Z", last_attempt_at: "2026-12-03T10:02:10Z", waiting_reason: "source_not_settled", waiting_since: "2026-12-03T10:17:00Z" };
  const archived = newMonitor({ id: I.archived, name: "old_payout_check", spec: seedSpec(), status: "archived", at: Date.parse("2026-10-01T00:00:00Z") });
  archived.archived_at = "2026-11-01T00:00:00Z";
  delete archived.spec.source.population; // stored before the engine recorded a population
  const evaluations = new Map([[I.monitor, [
    { window_end: "2026-12-03T10:00:00Z", outcome: "evaluated", groups_evaluated: 1000, groups_breached: 1, groups_truncated: true, signals_opened: 0, signals_updated: 1, signals_resolved: 0 },
    { window_end: "2026-12-03T09:45:00Z", outcome: "evaluated", groups_evaluated: 812, groups_breached: 2, groups_truncated: false, signals_opened: 2, signals_updated: 0, signals_resolved: 0, revision: { reason: "late_rollup_data", revisions: 1, groups_evaluated: 815, groups_breached: 1, groups_changed: 1, signals_opened: 0, signals_updated: 0, signals_resolved: 1, revised_at: "2026-12-03T10:20:00Z" } },
    { window_end: "2026-12-03T09:30:00Z", outcome: "suppressed", groups_evaluated: 790, groups_breached: 0, groups_truncated: false, signals_opened: 0, signals_updated: 0, signals_resolved: 0 },
    { window_end: "2026-12-03T09:15:00Z", outcome: "skipped_gap", groups_evaluated: 0, groups_breached: 0, groups_truncated: false, signals_opened: 0, signals_updated: 0, signals_resolved: 0, window_start: "2026-12-01T09:15:00Z" },
    { window_end: "2026-12-01T09:15:00Z", outcome: "skipped_population_unavailable", groups_evaluated: 0, groups_breached: 0, groups_truncated: false, signals_opened: 0, signals_updated: 0, signals_resolved: 0 },
  ].map((e) => ({ monitor_id: I.monitor, window_start: e.window_start ?? iso(Date.parse(e.window_end) - 3600000), spec_version: 1, duration_ms: 24, evaluated_at: iso(Date.parse(e.window_end) + 130000), ...e })) ]]);
  const evidence = { metric: "count", source: "rollup", group_field: "merchant_id", group_value: "merchant-a", window_start: "2026-12-03T09:00:00Z", window_end: "2026-12-03T10:00:00Z", observed: 31, expected: null, statistic: null, threshold: 20, test: "threshold", operator: ">=", breached: true, summary: "merchant_id=merchant-a count 31 >= 20" };
  const signals = [
    { tenant_id: tenant, id: I.detectionSignal, monitor_id: I.monitor, monitor_name: seeded.name, kind: "detection", code: "fired", group_key: "merchant-a", state: "open", severity: "high", spec_version: 1, first_window_start: "2026-12-03T08:45:00Z", first_window_end: "2026-12-03T09:45:00Z", last_window_end: "2026-12-03T10:00:00Z", last_breach_window_end: "2026-12-03T10:00:00Z", windows_breached: 2, normal_streak: 0, observed: 31, threshold: 20, peak_observed: 31, detail: evidence, case_id: I.caseId, delivery_sequence: 2, opened_at: "2026-12-03T09:47:10Z", updated_at: "2026-12-03T10:02:10Z" },
    { tenant_id: tenant, id: I.operationalSignal, monitor_id: I.monitor, monitor_name: seeded.name, kind: "operational", code: "group_cap_exceeded", group_key: "", state: "open", severity: "medium", spec_version: 1, windows_breached: 0, normal_streak: 0, detail: { max_groups: 1000, groups_seen: 1240, window_end: "2026-12-03T10:00:00Z" }, delivery_sequence: 0, opened_at: "2026-12-03T10:02:10Z", updated_at: "2026-12-03T10:02:11Z" },
    { tenant_id: tenant, id: I.resolvedSignal, monitor_id: I.monitor, monitor_name: seeded.name, kind: "detection", code: "fired", group_key: "merchant-b", state: "resolved", severity: "high", spec_version: 1, first_window_start: "2026-12-02T12:00:00Z", first_window_end: "2026-12-02T13:00:00Z", last_window_end: "2026-12-02T14:00:00Z", windows_breached: 1, normal_streak: 4, observed: 4, threshold: 20, peak_observed: 22, detail: { ...evidence, group_value: "merchant-b", observed: 4, breached: false, summary: "merchant_id=merchant-b count 4 >= 20 is false" }, delivery_sequence: 2, opened_at: "2026-12-02T13:02:00Z", updated_at: "2026-12-02T14:02:00Z", resolved_at: "2026-12-02T14:02:00Z", resolution: "returned_to_normal" },
    { tenant_id: tenant, id: I.revisedSignal, monitor_id: I.monitor, monitor_name: seeded.name, kind: "detection", code: "fired", group_key: "merchant-c", state: "resolved", severity: "high", spec_version: 1, first_window_start: "2026-12-03T08:45:00Z", first_window_end: "2026-12-03T09:45:00Z", last_window_end: "2026-12-03T09:45:00Z", windows_breached: 0, normal_streak: 0, observed: 18, threshold: 20, peak_observed: 21, detail: { ...evidence, group_value: "merchant-c", observed: 18, breached: false, summary: "merchant_id=merchant-c count 18 >= 20 is false" }, delivery_sequence: 0, opened_at: "2026-12-03T09:47:10Z", updated_at: "2026-12-03T10:20:00Z", resolved_at: "2026-12-03T10:20:00Z", resolution: "revised_not_breached" },
  ];
  state = {
    rollups: rollups(),
    // case_manager.inboxes as the case route check reads it; member: the fixture caller belongs to it.
    inboxes: new Map([[I.inbox, { status: "active", member: true }]]),
    replays: new Map(),
    idempotency: new Map(),
    replayMode: "normal",
    caseSignalHistory: 0,
    // GET monitor-signals/summary: reads served, and a forced failure status (0 = none).
    summaryReads: 0,
    summaryFailure: 0,
    decisionCoverage: null,
    // POST .../deliveries/redrive: a forced failure status (0 = none) and the requests served.
    redriveFailure: 0,
    redrives: [],
    monitors: new Map([[seeded.id, seeded], [archived.id, archived]]),
    evaluations,
    signals,
    observations: new Map([[I.detectionSignal, [
      { group_key: "merchant-a", window_start: "2026-12-03T09:00:00Z", window_end: "2026-12-03T10:00:00Z", signal_id: I.detectionSignal, breached: true, observed: 31, threshold: 20, recorded_at: "2026-12-03T10:02:10Z" },
      { group_key: "merchant-a", window_start: "2026-12-03T08:45:00Z", window_end: "2026-12-03T09:45:00Z", signal_id: I.detectionSignal, breached: true, observed: 24, threshold: 20, recorded_at: "2026-12-03T09:47:10Z", revised_at: "2026-12-03T10:20:00Z" },
      { group_key: "merchant-a", window_start: "2026-12-03T08:30:00Z", window_end: "2026-12-03T09:30:00Z", breached: false, observed: 12, threshold: 20, recorded_at: "2026-12-03T09:32:10Z" },
    ]], [I.resolvedSignal, []], [I.revisedSignal, [
      { group_key: "merchant-c", window_start: "2026-12-03T08:45:00Z", window_end: "2026-12-03T09:45:00Z", signal_id: I.revisedSignal, breached: false, observed: 18, threshold: 20, recorded_at: "2026-12-03T09:47:10Z", revised_at: "2026-12-03T10:20:00Z", original_breached: true, original_observed: 21, original_threshold: 20 },
    ]]]),
    deliveries: new Map([[I.detectionSignal, [
      { id: randomUUID(), sequence: 1, event: "opened", status: "delivered", attempts: 1, last_error: "", case_id: I.caseId, created_at: "2026-12-03T09:47:10Z", delivered_at: "2026-12-03T09:47:12Z" },
      { id: randomUUID(), sequence: 2, event: "updated", status: "pending", attempts: 2, last_error: "case-manager returned 503", created_at: "2026-12-03T10:02:10Z", failure_class: "transient", class_failures: 2, failing_since: "2026-12-03T10:02:12Z", next_attempt_at: "2026-12-03T10:03:00Z", redrivable: true, redrive_count: 0 },
    ]], [I.resolvedSignal, [
      { id: randomUUID(), sequence: 1, event: "opened", status: "failed", attempts: 1, last_error: "case-manager returned 400: inbox is not active", created_at: "2026-12-02T13:02:00Z", failure_class: "rejected", class_failures: 1, failing_since: "2026-12-02T13:02:01Z", redrivable: true, redrive_count: 0 },
    ]]]),
  };
}
resetMonitors();

/**
 * Signals attached to the seeded monitor case as case-manager stores them
 * (CaseMonitorSignal), newest first: the open detection signal and, after
 * /fixture/monitors/case-signals?count=N, N earlier resolved episodes of the
 * same group.
 */
function attachedSignals(caseId) {
  const s = state.signals.find((item) => item.id === I.detectionSignal);
  if (!s) return [];
  const current = { tenant_id: tenant, case_id: caseId, signal_id: s.id, monitor_id: s.monitor_id, monitor_name: state.monitors.get(s.monitor_id)?.name ?? s.monitor_name, group_key: s.group_key, group_field: "merchant_id", severity: s.severity, state: s.state, ...(s.resolution ? { resolution: s.resolution } : {}), last_sequence: 2, last_event: s.state === "open" ? "updated" : "resolved", summary: s.detail.summary, evidence: s.detail, first_window_start: s.first_window_start, last_window_end: s.last_window_end, windows_breached: s.windows_breached, opened_at: s.opened_at, created_at: s.opened_at, updated_at: s.updated_at };
  const earlier = Array.from({ length: state.caseSignalHistory }, (_, i) => {
    const end = Date.parse("2026-12-01T10:00:00Z") - i * 6 * 3600000;
    return { ...current, signal_id: `c3100000-0000-4000-8000-${String(i + 1).padStart(12, "0")}`, state: "resolved", resolution: "returned_to_normal", last_sequence: 3, last_event: "resolved", summary: `merchant_id=merchant-a count ${21 + (i % 5)} >= 20`, first_window_start: iso(end - 2 * 3600000), last_window_end: iso(end), windows_breached: 1 + (i % 3), opened_at: iso(end - 3600000), created_at: iso(end - 3600000), updated_at: iso(end + 3600000) };
  });
  return [current, ...earlier];
}

/** GET /cases/{caseId} monitor_signals (the 100 most recently updated attachments). */
export function caseMonitorSignals(caseId) { return attachedSignals(caseId).slice(0, 100); }

/** GET /cases/{caseId}/links/monitor_signals: newest first, keyset paginated, limit 1–500 (default 50). */
export function caseMonitorSignalPage(caseId, url) {
  const raw = url.searchParams.get("limit");
  const limit = raw === null ? 50 : Number(raw);
  if (!Number.isInteger(limit) || limit < 1 || limit > 500) return undefined;
  const rows = attachedSignals(caseId);
  const cursor = url.searchParams.get("cursor");
  const start = cursor ? Number(decode(cursor)) : 0;
  if (!Number.isInteger(start) || start < 0) return undefined;
  const items = rows.slice(start, start + limit);
  return { items, next_cursor: start + limit < rows.length ? encode(start + limit) : null };
}

/** The case's monitor summary on the queue and overview (CaseMonitorSummary). */
export function caseMonitorSummary(caseId) {
  const rows = attachedSignals(caseId);
  const latest = rows[0];
  if (!latest) return undefined;
  const recent = rows.slice(0, 100);
  return {
    signal_id: latest.signal_id, monitor_id: latest.monitor_id, monitor_name: latest.monitor_name, group_field: latest.group_field, group_key: latest.group_key,
    severity: latest.severity, state: latest.state, ...(latest.resolution ? { resolution: latest.resolution } : {}), last_event: latest.last_event,
    first_window_start: latest.first_window_start, last_window_end: latest.last_window_end, windows_breached: latest.windows_breached,
    observed: latest.evidence.observed ?? null, expected: latest.evidence.expected ?? null, threshold: latest.evidence.threshold ?? null,
    summary: latest.summary, updated_at: latest.updated_at, signals: recent.length, open_signals: recent.filter((r) => r.state === "open").length, signals_capped: rows.length > 100,
  };
}

// ---- replay (synthetic series on the engine's grid) ----
const DAY = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"];
function suppressed(spec, startMs) {
  const d = new Date(startMs);
  const minute = d.getUTCHours() * 60 + d.getUTCMinutes();
  const day = DAY[d.getUTCDay()];
  const prev = DAY[(d.getUTCDay() + 6) % 7];
  return (spec.suppression_windows ?? []).some((w) => {
    const s = Number(w.start.slice(0, 2)) * 60 + Number(w.start.slice(3));
    const e = Number(w.end.slice(0, 2)) * 60 + Number(w.end.slice(3));
    if (s < e) return w.days.includes(day) && minute >= s && minute < e;
    return (w.days.includes(day) && minute >= s) || (w.days.includes(prev) && minute < e);
  });
}

/** Validates the period and computes every window and event of a replay (the job reveals them checkpoint by checkpoint). */
function computeReplay(spec, from, to) {
  const fromMs = Date.parse(from ?? ""), toMs = Date.parse(to ?? "");
  if (!Number.isFinite(fromMs)) invalid("from is required (RFC 3339)", "from", from ? "malformed" : "required");
  if (!Number.isFinite(toMs)) invalid("to is required (RFC 3339)", "to", to ? "malformed" : "required");
  if (!(toMs > fromMs)) invalid("to must be after from", "to");
  const step = spec.window.step_minutes * 60000, length = spec.window.minutes * 60000;
  const first = Math.floor(fromMs / step) * step + step;
  let last = Math.floor(toMs / step) * step;
  const latest = Math.floor((Date.now() - spec.window.settle_seconds * 1000) / step) * step;
  if (last > latest) last = latest;
  if (last < first) invalid("no complete window ends in (from, to]", "to");
  const count = (last - first) / step + 1;
  if (count > 1000) invalid(`a replay may cover at most 1000 windows (this one covers ${count}); shorten the range`, "from", "out_of_range");
  if (count * spec.max_groups > 500000) invalid(`windows × max_groups must be at most 500000 (is ${count * spec.max_groups}); shorten the range or lower max_groups`, "from", "out_of_range");
  const allGroups = spec.group_by === "none" ? [""] : spec.group_by === "scenario" ? ["scenario-a", "scenario-b"] : ["merchant-a", "merchant-b", "merchant-c"];
  const groups = allGroups.slice(0, spec.max_groups);
  const truncated = allGroups.length > spec.max_groups;
  const streak = new Map(), normal = new Map(), open = new Map(), lastUpdate = new Map();
  const windows = [], events = [];
  let opened = 0, updated = 0, resolved = 0;
  const conf = spec.confirmation;
  const t = spec.threshold?.value ?? 0;
  for (let i = 0; i < count; i++) {
    const end = first + i * step, start = end - length;
    const isSuppressed = suppressed(spec, start);
    let breachedGroups = 0;
    groups.forEach((group, k) => {
      const breach = (i + k * 5) % 12 < 3;
      if (breach) breachedGroups++;
      let observed, expected = null, statistic = null, threshold = null;
      if (spec.kind === "change_point") { expected = 10; observed = breach ? 40 : 11; statistic = (observed - expected) / Math.sqrt(expected); }
      else { const up = spec.threshold.operator.startsWith(">"); threshold = t; observed = breach === up ? (t === 0 ? 5 : t * 2) : t / 2; }
      if (isSuppressed) return;
      const event = (action) => {
        events.push({ window_start: iso(start), window_end: iso(end), group_key: group, action, case_delivery: Boolean(spec.case), observed, expected, statistic, threshold, summary: `${group || "tenant"} ${spec.metric.aggregate} ${observed}` });
      };
      if (breach) {
        normal.set(group, 0);
        streak.set(group, (streak.get(group) ?? 0) + 1);
        if (!open.get(group) && streak.get(group) >= conf.consecutive_windows) { open.set(group, true); lastUpdate.set(group, end); opened++; event("open"); }
        else if (open.get(group) && end - (lastUpdate.get(group) ?? 0) >= conf.update_cooldown_minutes * 60000) { lastUpdate.set(group, end); updated++; event("update"); }
      } else {
        streak.set(group, 0);
        if (open.get(group)) {
          normal.set(group, (normal.get(group) ?? 0) + 1);
          if (normal.get(group) >= conf.resolve_after_windows) { open.set(group, false); normal.set(group, 0); resolved++; event("resolve"); }
        }
      }
    });
    windows.push({ window_start: iso(start), window_end: iso(end), outcome: isSuppressed ? "suppressed" : "evaluated", groups_evaluated: groups.length, groups_breached: breachedGroups, groups_truncated: truncated });
  }
  const notes = ["Replay evaluates the windows as the engine would, but stores nothing and delivers nothing.", "Breached windows are excluded from change-point baselines as recorded history and as simulated by this replay."];
  if (spec.source.type === "decision_counts" && !state.decisionCoverage) notes.push("Decision counts are not aggregated for this tenant yet (no decision_counts monitor exists); no window is evaluable.");
  return { from: iso(fromMs), to: iso(toMs), windows, events: events.map((event, index) => ({ seq: index + 1, ...event })), result: { signals_opened: opened, signals_updated: updated, signals_resolved: resolved, open_at_end: groups.filter((g) => open.get(g)), events_truncated: events.length > REPLAY_EVENT_CAP, notes } };
}

// ---- replay jobs (README "Replay and dry-run jobs") ----
const REPLAY_EVENT_CAP = 10000;
const REPLAY_MAX_ACTIVE = 4;
const REPLAY_RETENTION_MS = 24 * 3600000;
const IDEMPOTENCY_KEY = /^[\x21-\x7e]{1,128}$/;
const activeJob = (job) => job.status === "queued" || job.status === "running";

function jobLinks(id) {
  const self = `/v1/tenants/${tenant}/monitor-replays/${id}`;
  return { self, events: `${self}/events`, windows: `${self}/windows`, cancel: `${self}/cancel` };
}

/** Queues a job, or answers the submission an Idempotency-Key already made. Returns [status, job | error body]. */
function submitReplay({ kind, monitor, spec, proposed, body, requester, key }) {
  if (key !== undefined && !IDEMPOTENCY_KEY.test(key)) invalid("Idempotency-Key must be 1-128 printable ASCII characters without spaces", "Idempotency-Key", "malformed");
  const scope = key === undefined ? undefined : `${requester}\u0000${key}`;
  const signature = JSON.stringify([kind, monitor?.id ?? "", body]);
  if (scope && state.idempotency.has(scope)) {
    const earlier = state.idempotency.get(scope);
    if (earlier.signature !== signature) return [409, { error: { code: "idempotency_conflict", message: "Idempotency-Key was already used for a different replay request" } }];
    const existing = state.replays.get(earlier.jobId);
    if (existing) return [200, clone(existing.job)];
  }
  const computed = computeReplay(spec, body.from, body.to);
  const active = [...state.replays.values()].filter((r) => activeJob(r.job)).length;
  if (active >= REPLAY_MAX_ACTIVE) return [429, { error: { code: "replay_limit", message: `a tenant may have at most ${REPLAY_MAX_ACTIVE} queued or running replays; wait for one to finish or cancel one` } }];
  const id = randomUUID(), now = iso(Date.now());
  const job = {
    id, tenant_id: tenant, kind, monitor_id: monitor?.id ?? null, monitor_version: monitor ? monitor.version : null, proposed_spec: proposed,
    status: "queued", requested_by: requester, spec, from: computed.from, to: computed.to,
    first_window_end: computed.windows[0].window_end, last_window_end: computed.windows[computed.windows.length - 1].window_end,
    progress: { windows_total: computed.windows.length, windows_done: 0, events_total: 0 }, result: null, error: null,
    cancel_requested: false, attempts: 0, created_at: now, started_at: null, updated_at: now, finished_at: null, expires_at: iso(Date.now() + REPLAY_RETENTION_MS), links: jobLinks(id),
  };
  state.replays.set(id, { job, computed, mode: state.replayMode });
  if (scope) state.idempotency.set(scope, { signature, jobId: id });
  return [202, clone(job)];
}

/** Runs one checkpoint of a job (the fixture's worker runs when the job is polled). */
function advanceReplay(record) {
  const { job, computed } = record;
  const now = iso(Date.now());
  const total = job.progress.windows_total;
  const finish = (status, extra = {}) => Object.assign(job, { status, finished_at: now, updated_at: now, expires_at: iso(Date.now() + REPLAY_RETENTION_MS), ...extra });
  const checkpoint = (limit = total) => {
    const chunk = Math.max(24, Math.ceil(total / 2 / 24) * 24);
    const done = Math.min(limit, job.progress.windows_done + chunk);
    if (done <= job.progress.windows_done) return;
    const lastEnd = computed.windows[done - 1].window_end;
    job.progress = { ...job.progress, windows_done: done, events_total: computed.events.filter((e) => e.window_end <= lastEnd).length };
    job.updated_at = now;
  };
  if (job.status === "queued") Object.assign(job, { status: "running", started_at: now, attempts: 1, updated_at: now });
  else if (job.status !== "running") return;
  if (job.cancel_requested) { checkpoint(Math.max(job.progress.windows_done, total - 1)); finish("cancelled"); return; }
  // hold: one partial checkpoint, then the job keeps running until it is cancelled.
  if (record.mode === "hold") { if (job.progress.windows_done === 0) checkpoint(Math.max(1, total - 1)); return; }
  if (record.mode === "fail") { checkpoint(Math.max(1, total - 1)); finish("failed", { attempts: 3, error: { code: "replay_failed", message: "reading rollup buckets failed: canceling statement due to statement timeout" } }); return; }
  checkpoint();
  if (job.progress.windows_done === total) finish("succeeded", { result: clone(computed.result) });
}

/** Events and windows stored up to the job's last checkpoint. */
function storedReplay(record) {
  const done = record.job.progress.windows_done;
  if (done === 0) return { windows: [], events: [] };
  const lastEnd = record.computed.windows[done - 1].window_end;
  return { windows: record.computed.windows.slice(0, done), events: record.computed.events.filter((e) => e.window_end <= lastEnd).slice(0, REPLAY_EVENT_CAP) };
}
const bySeq = (e) => String(e.seq).padStart(8, "0");
const byWindowEnd = (w) => w.window_end;
const byJobRecency = (j) => `${String(9e15 - Date.parse(j.created_at)).padStart(16, "0")}|${j.id}`;

// ---- paging (opaque keyset cursors) ----
function keysetPage(items, url, key, sortKey) {
  const raw = url.searchParams.get("limit");
  let limit = 50;
  if (raw !== null) { limit = Number(raw); if (!Number.isInteger(limit) || limit < 1 || limit > 200) invalid("limit must be an integer from 1 to 200"); }
  const cursor = url.searchParams.get("cursor");
  let start = 0;
  if (cursor) {
    const after = decode(cursor);
    if (after === undefined) invalid("cursor is invalid");
    start = items.findIndex((item) => sortKey(item) > after);
    if (start < 0) start = items.length;
  }
  const slice = items.slice(start, start + limit);
  const more = start + limit < items.length;
  return { [key]: slice, next_cursor: more ? encode(sortKey(slice[slice.length - 1])) : null };
}
const ascending = (key) => (a, b) => (key(a) < key(b) ? -1 : key(a) > key(b) ? 1 : 0);
const byName = (m) => m.name + "\u0000" + m.id;
const bySignalRecency = (s) => `${String(9e15 - Date.parse(s.updated_at)).padStart(16, "0")}|${s.id}`;
const byOpenedRecency = (s) => `${String(9e15 - Date.parse(s.opened_at)).padStart(16, "0")}|${s.id}`;
const byWindowRecency = (e) => String(9e15 - Date.parse(e.window_end)).padStart(16, "0");

const ALLOWED = {
  create: ["name", "description", "severity", "spec", "enabled", "expected_version"],
  update: ["name", "description", "severity", "spec", "enabled", "expected_version"],
  status: ["expected_version"],
  replay: ["spec", "from", "to"],
};
function documented(body, kind) {
  if (!body || typeof body !== "object" || Array.isArray(body)) invalid("request body must be a single JSON object with only documented fields", "", "malformed");
  const unknown = Object.keys(body).find((key) => !ALLOWED[kind].includes(key));
  if (unknown) invalid(`request body must be a single JSON object with only documented fields: json: unknown field "${unknown}"`, unknown, "unknown_field");
}

function resolveOpen(monitorId, resolution, kinds = ["detection", "operational"]) {
  const now = iso(Date.now());
  for (const s of state.signals) if (s.monitor_id === monitorId && s.state === "open" && kinds.includes(s.kind)) Object.assign(s, { state: "resolved", resolution, resolved_at: now, updated_at: now });
}

/** MonitorOpenSignalSummaryCap of the engine's monitor service. */
const SIGNAL_SUMMARY_CAP = 999;

/** Handles the Monitors routes; returns true when the request was answered. */
export async function handleMonitors(req, url, send, capabilitiesFor) {
  if (url.pathname === "/reset") { resetMonitors(); return false; }
  if (url.pathname === "/fixture/monitors/bump") {
    const m = [...state.monitors.values()].find((item) => item.name === url.searchParams.get("name"));
    if (!m) { send(404, {}); return true; }
    m.version += 1; m.description = `${m.description} (changed elsewhere)`.trim(); m.updated_at = iso(Date.now()); m.updated_by = "other-author";
    send(204); return true;
  }
  // A rollup definition removed in ingestion after the browser listed the sources.
  if (url.pathname === "/fixture/monitors/drop-rollup") { state.rollups = state.rollups.filter((r) => r.definition_id !== url.searchParams.get("id")); send(204); return true; }
  if (url.pathname === "/fixture/monitors/bulk") {
    const count = Number(url.searchParams.get("count") ?? 0);
    for (let i = 0; i < count; i++) { const m = newMonitor({ name: `filler_monitor_${String(i).padStart(3, "0")}`, spec: seedSpec(), enabled: false }); state.monitors.set(m.id, m); }
    send(204); return true;
  }
  // The seeded case inbox as case-manager holds it: ?status=active|inactive|missing&member=true|false.
  if (url.pathname === "/fixture/monitors/inbox") {
    const status = url.searchParams.get("status") ?? "active";
    if (status === "missing") state.inboxes.delete(I.inbox);
    else state.inboxes.set(I.inbox, { status, member: url.searchParams.get("member") !== "false" });
    send(204); return true;
  }
  // Adds open signals of the seeded monitor: ?detection=N&operational=M (synthetic groups).
  if (url.pathname === "/fixture/monitors/open-signals") {
    const seed = state.signals.find((item) => item.id === I.detectionSignal);
    for (const kind of ["detection", "operational"]) {
      const count = Number(url.searchParams.get(kind) ?? 0);
      for (let i = 0; i < count; i++) state.signals.push({ ...clone(seed), id: randomUUID(), kind, code: kind === "detection" ? "fired" : "source_unavailable", group_key: `${kind}-group-${i}`, case_id: undefined, opened_at: iso(Date.now()), updated_at: iso(Date.now()) });
    }
    send(204); return true;
  }
  // The summary's reads so far, and ?fail=STATUS to make it fail (0 restores it).
  if (url.pathname === "/fixture/monitors/summary") {
    if (url.searchParams.has("fail")) state.summaryFailure = Number(url.searchParams.get("fail"));
    send(200, { reads: state.summaryReads }); return true;
  }
  // A configuration failure of the open detection signal's pending delivery, with
  // the case_delivery_failed operational signal it raises (README "Case delivery recovery").
  if (url.pathname === "/fixture/monitors/delivery-failure") {
    const pending = state.deliveries.get(I.detectionSignal).find((d) => d.status === "pending");
    Object.assign(pending, { failure_class: "configuration", class_failures: 3, failing_since: "2026-12-03T10:02:12Z", next_attempt_at: "2026-12-03T10:20:12Z", last_error: "case-manager returned 404", redrivable: true });
    state.signals.push({ tenant_id: tenant, id: I.deliveryFailedSignal, monitor_id: I.monitor, monitor_name: "payout_failures_per_merchant", kind: "operational", code: "case_delivery_failed", group_key: "", state: "open", severity: "medium", spec_version: 1, windows_breached: 0, normal_streak: 0, detail: { delivery_id: pending.id, signal_id: I.detectionSignal, event: pending.event, sequence: pending.sequence, error: pending.last_error, failure_class: "configuration", retrying: true, next_attempt_at: pending.next_attempt_at }, delivery_sequence: 0, opened_at: "2026-12-03T10:05:12Z", updated_at: "2026-12-03T10:05:12Z" });
    send(204); return true;
  }
  // The re-drives served so far, and ?fail=STATUS to make the next ones fail (0 restores them).
  if (url.pathname === "/fixture/monitors/redrive") {
    if (url.searchParams.has("fail")) state.redriveFailure = Number(url.searchParams.get("fail"));
    send(200, { redrives: state.redrives }); return true;
  }
  // Earlier resolved episodes attached to the seeded monitor case.
  if (url.pathname === "/fixture/monitors/case-signals") { state.caseSignalHistory = Number(url.searchParams.get("count") ?? 0); send(204); return true; }
  // How jobs submitted from now on run: normal, hold (stay running until cancelled) or fail (fail after one checkpoint).
  if (url.pathname === "/fixture/monitors/replay-mode") { state.replayMode = url.searchParams.get("mode") ?? "normal"; send(204); return true; }
  // Fills the tenant's active-job budget with held replays of the seeded monitor.
  if (url.pathname === "/fixture/monitors/fill-replays") {
    const previous = state.replayMode; state.replayMode = "hold";
    const m = state.monitors.get(I.monitor);
    const to = Math.floor((Date.now() - 3600000) / 900000) * 900000;
    for (let i = 0; i < REPLAY_MAX_ACTIVE; i++) submitReplay({ kind: "replay", monitor: m, spec: m.spec, proposed: false, body: { from: iso(to - (i + 1) * 3600000), to: iso(to) }, requester: "other-author" });
    state.replayMode = previous;
    send(204); return true;
  }
  const match = url.pathname.match(/^\/v1\/tenants\/([^/]+)\/(monitors|monitor-signals|monitor-sources|monitor-replays)(?:\/(.*))?$/);
  if (!match) return false;
  const reply = (status, data) => { send(status, data); return true; };
  const fail = (status, code, message) => reply(status, { error: { code, message } });
  if (match[1] !== tenant) return fail(403, "authorization_denied", "tenant mismatch");
  const token = (req.headers.authorization ?? "").replace(/^Bearer /, "");
  const capabilities = capabilitiesFor(token);
  const method = req.method;
  const canWrite = capabilities.includes("monitors:write");
  // Replays of the saved spec and everything under monitor-replays need only
  // monitors:read (proposed specs and dry runs are checked below); every other write needs monitors:write.
  const readOnlyWrite = match[2] === "monitor-replays" || /^[^/]+\/replay$/.test(match[3] ?? "");
  const required = method === "GET" || readOnlyWrite ? "monitors:read" : "monitors:write";
  if (!capabilities.includes(required)) return fail(403, "authorization_denied", `missing ${required}`);
  let raw = ""; for await (const chunk of req) raw += chunk;
  let body;
  try { body = raw ? JSON.parse(raw) : undefined; } catch { return fail(400, "invalid_request", "request body must be a single JSON object with only documented fields: invalid JSON"); }
  const parts = (match[3] ?? "").split("/").filter(Boolean);
  try {
    if (match[2] === "monitor-sources" && method === "GET" && parts.length === 0) return reply(200, { rollups: state.rollups, decision_counts: state.decisionCoverage });
    if (match[2] === "monitor-replays") {
      if (parts.length === 0 && method === "GET") {
        const monitorId = url.searchParams.get("monitor_id");
        if (monitorId !== null && !UUID.test(monitorId)) invalid("monitor_id must be a UUID", "monitor_id", "malformed");
        const jobs = [...state.replays.values()].map((r) => r.job)
          .filter((j) => (!monitorId || j.monitor_id === monitorId) && (canWrite || !j.proposed_spec))
          .sort(ascending(byJobRecency));
        return reply(200, keysetPage(jobs.map(clone), url, "replays", byJobRecency));
      }
      const record = state.replays.get(parts[0]);
      if (!record) return fail(404, "not_found", "replay job not found");
      if (record.job.proposed_spec && !canWrite) return fail(403, "authorization_denied", "missing monitors:write");
      if (parts.length === 1 && method === "GET") { advanceReplay(record); return reply(200, clone(record.job)); }
      if (parts.length === 2 && parts[1] === "cancel" && method === "POST") {
        if (raw) invalid("cancel takes no request body", "", "not_allowed");
        const job = record.job;
        if (job.status === "queued") Object.assign(job, { status: "cancelled", cancel_requested: true, finished_at: iso(Date.now()), updated_at: iso(Date.now()), expires_at: iso(Date.now() + REPLAY_RETENTION_MS) });
        else if (job.status === "running") Object.assign(job, { cancel_requested: true, updated_at: iso(Date.now()) });
        return reply(200, clone(job));
      }
      if (parts.length === 2 && parts[1] === "events" && method === "GET") return reply(200, keysetPage(storedReplay(record).events, url, "events", bySeq));
      if (parts.length === 2 && parts[1] === "windows" && method === "GET") return reply(200, keysetPage(storedReplay(record).windows, url, "windows", byWindowEnd));
      return fail(404, "not_found", "not found");
    }
    if (match[2] === "monitor-signals" && method === "GET") {
      if (parts.length === 0) {
        const monitorId = url.searchParams.get("monitor_id");
        if (monitorId !== null && !UUID.test(monitorId)) invalid("monitor_id must be a UUID", "monitor_id", "malformed");
        return reply(200, listSignals(url, (s) => !monitorId || s.monitor_id === monitorId, bySignalRecency));
      }
      if (parts.length === 1 && parts[0] === "summary") {
        // MonitorService.SignalSummary: open counts per kind, each read from at most cap+1 index entries.
        state.summaryReads += 1;
        if (state.summaryFailure) return fail(state.summaryFailure, "monitors_unavailable", "monitor storage unavailable");
        const open = (kind) => state.signals.filter((item) => item.state === "open" && item.kind === kind).length;
        const detection = open("detection"), operational = open("operational");
        return reply(200, { open_detection: Math.min(detection, SIGNAL_SUMMARY_CAP), open_operational: Math.min(operational, SIGNAL_SUMMARY_CAP), capped: detection > SIGNAL_SUMMARY_CAP || operational > SIGNAL_SUMMARY_CAP, cap: SIGNAL_SUMMARY_CAP });
      }
      const signal = state.signals.find((item) => item.id === parts[0]);
      if (!signal || parts.length > 1) return fail(404, "not_found", "monitor signal not found");
      return reply(200, { ...signal, observations: state.observations.get(signal.id) ?? [], deliveries: state.deliveries.get(signal.id) ?? [] });
    }
    if (match[2] === "monitor-signals" && method === "POST" && parts.length === 3 && parts[1] === "deliveries" && parts[2] === "redrive") {
      if (body !== undefined && (typeof body !== "object" || Array.isArray(body) || body === null || Object.keys(body).length)) invalid("request body must be an empty JSON object", "", "not_allowed");
      const signal = state.signals.find((item) => item.id === parts[0]);
      if (!signal) return fail(404, "not_found", "monitor signal not found");
      return redrive({ scope: "signal", monitorId: signal.monitor_id, signalIds: [signal.id], limit: 100, token, reply, fail });
    }
    if (match[2] !== "monitors") return fail(404, "not_found", "not found");
    if (parts.length === 0 && method === "GET") {
      const all = [...state.monitors.values()].filter((m) => url.searchParams.get("include_archived") === "true" || m.status !== "archived").sort(ascending(byName));
      return reply(200, keysetPage(all.map((m) => monitorView(m, { counts: true })), url, "monitors", byName));
    }
    if (parts.length === 0 && method === "POST") {
      documented(body, "create");
      if (body.expected_version) invalid("expected_version is not accepted on create");
      validateFields(body);
      const spec = prepareSpec(body.spec);
      checkCaseRoute(spec, capabilities);
      const active = [...state.monitors.values()].filter((m) => m.status !== "archived");
      if (active.length >= 500) return fail(409, "monitor_limit", "the tenant has 500 monitors that are not archived");
      if (active.some((m) => m.name === body.name)) return fail(409, "name_taken", `a monitor named "${body.name}" already exists`);
      const m = newMonitor({ name: body.name, description: body.description, severity: body.severity, spec, enabled: body.enabled ?? true });
      state.monitors.set(m.id, m);
      if (spec.source.type === "decision_counts" && !state.decisionCoverage) state.decisionCoverage = { coverage_start: iso(Date.now() - 14 * 86400000), complete_through: iso(Date.now() - 5 * 60000) };
      state.evaluations.set(m.id, []);
      return reply(201, monitorView(m));
    }
    if (parts[0] === "dry-run" && parts.length === 1 && method === "POST") {
      documented(body, "replay");
      if (!body.spec) invalid("spec is required", "spec", "required");
      const [status, result] = submitReplay({ kind: "dry_run", monitor: null, spec: prepareSpec(body.spec), proposed: true, body, requester: token, key: req.headers["idempotency-key"] });
      return reply(status, result);
    }
    const m = state.monitors.get(parts[0]);
    if (!m) return fail(404, "not_found", "monitor not found");
    if (parts.length === 1 && method === "GET") return reply(200, monitorView(m, { counts: true }));
    if (parts.length === 1 && method === "PUT") {
      documented(body, "update");
      if (body.enabled !== undefined) invalid("enabled is not accepted on update; use the enable and disable actions");
      if (!body.expected_version) invalid("expected_version is required");
      validateFields(body);
      const spec = prepareSpec(body.spec, m.spec);
      checkCaseRoute(spec, capabilities);
      if (m.status === "archived") return fail(409, "monitor_archived", "the monitor is archived");
      if (body.expected_version !== m.version) return fail(409, "version_conflict", `the monitor is at version ${m.version}, not ${body.expected_version}`);
      if ([...state.monitors.values()].some((o) => o.id !== m.id && o.status !== "archived" && o.name === body.name)) return fail(409, "name_taken", `a monitor named "${body.name}" already exists`);
      const changed = JSON.stringify(spec) !== JSON.stringify(m.spec);
      if (changed) { resolveOpen(m.id, "monitor_changed", ["detection"]); m.state.spec_version += 1; }
      Object.assign(m, { name: body.name, description: body.description, severity: body.severity, spec, version: m.version + 1, updated_at: iso(Date.now()), updated_by: actor });
      return reply(200, monitorView(m));
    }
    if ((parts.length === 1 && method === "DELETE") || (parts.length === 2 && ["enable", "disable"].includes(parts[1]) && method === "POST")) {
      documented(body ?? {}, "status");
      if (!body?.expected_version) invalid("expected_version is required");
      if (m.status === "archived") return fail(409, "monitor_archived", "the monitor is archived");
      if (body.expected_version !== m.version) return fail(409, "version_conflict", `the monitor is at version ${m.version}, not ${body.expected_version}`);
      const action = parts[1] ?? "archive";
      if (action === "enable" && m.status === "enabled") return reply(200, monitorView(m));
      if (action === "disable" && m.status === "disabled") return reply(200, monitorView(m));
      const now = iso(Date.now());
      if (action === "archive") { resolveOpen(m.id, "monitor_archived"); Object.assign(m, { status: "archived", enabled: false, archived_at: now }); }
      if (action === "disable") { resolveOpen(m.id, "monitor_disabled"); Object.assign(m, { status: "disabled", enabled: false }); }
      if (action === "enable") Object.assign(m, { status: "enabled", enabled: true });
      m.state.enabled = m.enabled;
      Object.assign(m, { version: m.version + 1, updated_at: now, updated_by: actor });
      return reply(200, monitorView(m));
    }
    if (parts[1] === "replay" && parts.length === 2 && method === "POST") {
      documented(body, "replay");
      if (body.spec && !canWrite) return fail(403, "authorization_denied", "replaying a proposed spec requires monitors:write");
      const [status, result] = submitReplay({ kind: "replay", monitor: m, spec: body.spec ? prepareSpec(body.spec) : m.spec, proposed: Boolean(body.spec), body, requester: token, key: req.headers["idempotency-key"] });
      return reply(status, result);
    }
    if (parts[1] === "deliveries" && parts[2] === "redrive" && parts.length === 3 && method === "POST") {
      const command = body ?? {};
      if (typeof command !== "object" || Array.isArray(command) || command === null) invalid("request body must be a single JSON object with only documented fields", "", "malformed");
      const unknown = Object.keys(command).find((key) => key !== "limit");
      if (unknown) invalid(`request body must be a single JSON object with only documented fields: json: unknown field "${unknown}"`, unknown, "unknown_field");
      const limit = command.limit ?? 200;
      if (!Number.isInteger(limit) || limit < 1 || limit > 200) invalid("limit must be an integer from 1 to 200", "limit", "out_of_range");
      return redrive({ scope: "monitor", monitorId: m.id, signalIds: state.signals.filter((item) => item.monitor_id === m.id).map((item) => item.id), limit, token, reply, fail });
    }
    if (parts[1] === "evaluations" && parts.length === 2 && method === "GET") {
      const rows = [...(state.evaluations.get(m.id) ?? [])].sort(ascending(byWindowRecency));
      return reply(200, keysetPage(rows, url, "evaluations", byWindowRecency));
    }
    if (parts[1] === "signals" && parts.length === 2 && method === "GET") return reply(200, listSignals(url, (s) => s.monitor_id === m.id, byOpenedRecency));
    return fail(404, "not_found", "not found");
  } catch (error) {
    if (error instanceof Invalid) return reply(400, invalidBody(error));
    throw error;
  }
}

/**
 * Re-queues deliveries that need attention (redrivable), oldest first, up to
 * limit, as the engine's re-drive does: each becomes pending and due now with
 * its streak reset, and the request is recorded.
 */
function redrive({ scope, monitorId, signalIds, limit, token, reply, fail }) {
  if (state.redriveFailure) return fail(state.redriveFailure, state.redriveFailure === 403 ? "authorization_denied" : state.redriveFailure === 404 ? "not_found" : "monitors_unavailable", "re-drive refused by the fixture");
  const now = iso(Date.now());
  const candidates = signalIds.flatMap((signalId) => (state.deliveries.get(signalId) ?? []).filter((d) => d.redrivable).map((d) => ({ signalId, d })))
    .sort((a, b) => (a.d.created_at < b.d.created_at ? -1 : a.d.created_at > b.d.created_at ? 1 : 0));
  const chosen = candidates.slice(0, limit);
  const deliveries = chosen.map(({ signalId, d }) => {
    const row = { id: d.id, signal_id: signalId, sequence: d.sequence, event: d.event, previous_status: d.status, failure_class: d.failure_class };
    Object.assign(d, { status: "pending", failure_class: null, class_failures: 0, failing_since: undefined, next_attempt_at: now, redrivable: false, redrive_count: (d.redrive_count ?? 0) + 1, redriven_at: now, redriven_by: token });
    return row;
  });
  const result = { redrive_id: randomUUID(), scope, monitor_id: monitorId, ...(scope === "signal" ? { signal_id: signalIds[0] } : {}), requeued: deliveries.length, skipped: { superseded: 0, in_flight: 0 }, limit, truncated: candidates.length > limit, deliveries, requested_at: now, requested_by: token };
  state.redrives.push(result);
  return reply(200, result);
}

function listSignals(url, predicate, sortKey) {
  const stateFilter = url.searchParams.get("state") ?? "", kind = url.searchParams.get("kind") ?? "";
  if (stateFilter && !["open", "resolved"].includes(stateFilter)) invalid("state must be open or resolved");
  if (kind && !["detection", "operational"].includes(kind)) invalid("kind must be detection or operational");
  const rows = state.signals
    .filter((s) => predicate(s) && (!stateFilter || s.state === stateFilter) && (!kind || s.kind === kind))
    .map((s) => ({ ...s, monitor_name: state.monitors.get(s.monitor_id)?.name ?? s.monitor_name }))
    .sort(ascending(sortKey));
  return keysetPage(rows, url, "signals", sortKey);
}
