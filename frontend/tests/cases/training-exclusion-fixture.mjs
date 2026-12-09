// Browser contract fixture for the decision engine's training exclusions
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, tag
// "Training Exclusions"). It mirrors the documented capabilities
// (training-exclusions:read / :write), operation_id idempotency (identical
// replay 200 replayed=true, different command 409), reversibility by source,
// the 366-day account-period limit, filters and opaque keyset cursors. Error
// bodies are {"error": {"code", "message"}}. It is not the engine.
import { randomUUID } from "node:crypto";

const tenant = "11111111-1111-4111-8111-111111111111";
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const SOURCES = ["decision_outcome", "investigator_review", "screening", "manual", "account_period", "open_case"];
const RECORD_REASONS = ["confirmed_fraud", "suspected_fraud", "test_traffic", "data_quality", "other"];
const PERIOD_REASONS = ["account_takeover", "confirmed_fraud", "other"];
// Active tables and fields of the fixture's tenant model.
const MODEL = { transactions: { account_id: "string", created_at: "timestamp", amount: "float" }, logins: { account_id: "string", created_at: "timestamp" } };
export const exclusionIds = {
  decisionOutcome: "e1000000-0000-4000-8000-000000000001",
  manual: "e1000000-0000-4000-8000-000000000002",
  openCase: "e1000000-0000-4000-8000-000000000003",
};

let state;
let seq = 100;
const encode = (value) => Buffer.from(JSON.stringify(value)).toString("base64url");
const decode = (value) => { try { return JSON.parse(Buffer.from(value, "base64url").toString()); } catch { return undefined; } };
const iso = (ms) => new Date(ms).toISOString();

export function resetTrainingExclusions() {
  const base = { tenant_id: tenant, scope: "record", object_type: "transactions", active: true, change_seq: 41 };
  state = {
    rows: [
      { ...base, id: exclusionIds.manual, object_id: "payment-test-17", source: "manual", source_ref: "a0000000-0000-4000-8000-000000000017", reason_code: "test_traffic", note: "Load-test payment", actor_id: "analyst-2", excluded_at: "2026-12-02T09:00:00Z", reversible: true, change_seq: 43 },
      { ...base, id: exclusionIds.openCase, object_id: "payment-981", source: "open_case", source_ref: "44444444-4444-4444-8444-444444444444:3", reason_code: "open_case", decision_id: "44444444-4444-4444-8444-444444444444", case_id: "33333333-3333-4333-8333-333333333333", excluded_at: "2026-12-01T12:05:00Z", reversible: false, change_seq: null },
      { ...base, id: exclusionIds.decisionOutcome, object_id: "payment-950", source: "decision_outcome", source_ref: "45454545-4545-4545-8545-454545454545", reason_code: "decline", decision_id: "45454545-4545-4545-8545-454545454545", excluded_at: "2026-12-01T10:00:00Z", reversible: false, change_seq: 40 },
    ],
    operations: new Map(),
    backfills: [],
    backfillOperations: new Map(),
  };
}

// Backfills of decision-outcome exclusions (POST/GET .../training-exclusions/backfills).
// Each read of a queued or running backfill advances it one step, standing in
// for the River job: queued -> running (block_and_review, then decline) -> completed.
function advanceBackfill(backfill) {
  const now = iso(Date.now());
  if (backfill.status === "queued") Object.assign(backfill, { status: "running", started_at: now, cursor_outcome: "block_and_review", cursor_created_at: "2026-06-01T00:00:00Z", scanned_count: 500, inserted_count: 120, batches: 1, updated_at: now });
  else if (backfill.status === "running" && backfill.cursor_outcome === "block_and_review") Object.assign(backfill, { cursor_outcome: "decline", cursor_created_at: "2026-03-01T00:00:00Z", scanned_count: 1000, inserted_count: 410, batches: 2, updated_at: now });
  else if (backfill.status === "running") Object.assign(backfill, { status: "completed", scanned_count: 1240, inserted_count: 455, batches: 3, completed_at: now, updated_at: now });
}

export function seedBackfillHistory() {
  state.backfills.push({ id: "bf000000-0000-4000-8000-000000000001", tenant_id: tenant, operation_id: "0f000000-0000-4000-8000-000000000001", status: "failed", requested_by: "analyst-2", upper_bound: "2026-11-01T00:00:00Z", cursor_outcome: "block_and_review", cursor_created_at: "2026-05-01T00:00:00Z", scanned_count: 500, inserted_count: 80, batches: 1, failed_attempts: 10, last_error: "storage unavailable", created_at: "2026-11-01T00:00:00Z", updated_at: "2026-11-01T01:00:00Z", started_at: "2026-11-01T00:00:05Z" });
}
resetTrainingExclusions();

const actorOf = (token) => token || "anonymous";
const byRecency = (row) => `${String(9e15 - Date.parse(row.excluded_at)).padStart(16, "0")}|${row.id}`;

function invalid(send, message) { send(400, { error: { code: "invalid_request", message } }); return true; }

/** Handles /v1/tenants/{tenant}/training-exclusions...; returns true when answered. */
export async function handleTrainingExclusions(req, url, send, capabilitiesFor) {
  if (url.pathname === "/reset") { resetTrainingExclusions(); return false; }
  const match = url.pathname.match(/^\/v1\/tenants\/([^/]+)\/training-exclusions(?:\/(.*))?$/);
  if (!match) return false;
  if (match[1] !== tenant) { send(403, { error: { code: "authorization_denied", message: "tenant mismatch" } }); return true; }
  const token = (req.headers.authorization ?? "").replace(/^Bearer /, "");
  const capabilities = capabilitiesFor(token);
  const required = req.method === "GET" ? "training-exclusions:read" : "training-exclusions:write";
  if (!capabilities.includes(required)) { send(403, { error: { code: "authorization_denied", message: `missing ${required}` } }); return true; }
  let raw = ""; for await (const chunk of req) raw += chunk;
  let body;
  try { body = raw ? JSON.parse(raw) : undefined; } catch { return invalid(send, "request body is not JSON"); }
  const parts = (match[2] ?? "").split("/").filter(Boolean);
  const actor = actorOf(token);

  if (parts.length === 0 && req.method === "GET") {
    const objectType = url.searchParams.get("object_type"), objectId = url.searchParams.get("object_id"), source = url.searchParams.get("source"), active = url.searchParams.get("active");
    if (objectId && !objectType) return invalid(send, "object_id requires object_type");
    if (source && !SOURCES.includes(source)) return invalid(send, "source is not a known source");
    if (active && !["true", "false"].includes(active)) return invalid(send, "active must be true or false");
    const rawLimit = url.searchParams.get("limit");
    const limit = rawLimit === null ? 50 : Number(rawLimit);
    if (!Number.isInteger(limit) || limit < 1 || limit > 200) return invalid(send, "limit must be from 1 to 200");
    const cursor = url.searchParams.get("cursor");
    const after = cursor ? decode(cursor) : undefined;
    if (cursor && typeof after !== "string") return invalid(send, "cursor is invalid");
    const rows = state.rows
      .filter((row) => (!objectType || row.object_type === objectType) && (!objectId || (row.scope === "record" && row.object_id === objectId)) && (!source || row.source === source) && (!active || String(row.active) === active))
      .sort((a, b) => (byRecency(a) < byRecency(b) ? -1 : 1))
      .filter((row) => !after || byRecency(row) > after);
    const page = rows.slice(0, limit);
    send(200, { training_exclusions: page, next_cursor: rows.length > limit ? encode(byRecency(page[page.length - 1])) : null });
    return true;
  }

  const allowedKeys = (command, keys) => Object.keys(command ?? {}).find((key) => !keys.includes(key));
  if (parts[0] === "backfills") {
    if (parts.length === 1 && req.method === "GET") { send(200, { backfills: [...state.backfills].sort((a, b) => (a.created_at < b.created_at ? 1 : -1)).slice(0, 50) }); return true; }
    if (parts.length === 1 && req.method === "POST") {
      const extra = allowedKeys(body, ["operation_id"]);
      if (extra) return invalid(send, `unknown field ${extra}`);
      if (typeof body?.operation_id !== "string" || !UUID.test(body.operation_id)) return invalid(send, "operation_id must be a lowercase UUID");
      const earlier = state.backfillOperations.get(body.operation_id);
      if (earlier) {
        if (earlier.actor !== actor) { send(409, { error: { code: "conflict", message: "operation_id was already used by another actor" } }); return true; }
        send(200, { backfill: state.backfills.find((item) => item.id === earlier.id), replayed: true }); return true;
      }
      const active = state.backfills.find((item) => item.status === "queued" || item.status === "running");
      if (active) { send(409, { error: { code: "training_exclusion_backfill_active", message: "A training exclusion backfill is already queued or running for the tenant.", details: { backfill_id: active.id, status: active.status } } }); return true; }
      const now = iso(Date.now());
      const created = { id: randomUUID(), tenant_id: tenant, operation_id: body.operation_id, status: "queued", requested_by: actor, upper_bound: now, scanned_count: 0, inserted_count: 0, batches: 0, failed_attempts: 0, created_at: now, updated_at: now };
      state.backfills.push(created);
      state.backfillOperations.set(body.operation_id, { actor, id: created.id });
      send(202, { backfill: created, replayed: false });
      return true;
    }
    if (parts.length === 2 && req.method === "GET") {
      const backfill = state.backfills.find((item) => item.id === parts[1]);
      if (!backfill) { send(404, { error: { code: "not_found", message: "backfill not found" } }); return true; }
      const snapshot = { ...backfill };
      advanceBackfill(backfill);
      send(200, { backfill: snapshot });
      return true;
    }
    send(404, { error: { code: "not_found", message: "route not covered by the training-exclusion fixture" } });
    return true;
  }

  const idempotent = (command, kind, make) => {
    if (typeof command?.operation_id !== "string" || !UUID.test(command.operation_id)) return invalid(send, "operation_id must be a lowercase UUID");
    const signature = JSON.stringify([kind, actor, command]);
    const earlier = state.operations.get(command.operation_id);
    if (earlier) {
      if (earlier.signature !== signature) { send(409, { error: { code: "conflict", message: "operation_id was already used for a different command" } }); return true; }
      send(200, { training_exclusion: state.rows.find((row) => row.id === earlier.id), replayed: true });
      return true;
    }
    const row = make();
    if (!row) return true;
    state.operations.set(command.operation_id, { signature, id: row.id });
    return row;
  };
  const allowed = (command, keys) => Object.keys(command ?? {}).find((key) => !keys.includes(key));

  if (parts.length === 0 && req.method === "POST") {
    const extra = allowed(body, ["operation_id", "object_type", "object_id", "reason_code", "note", "case_id"]);
    if (extra) return invalid(send, `unknown field ${extra}`);
    const row = idempotent(body, "record", () => {
      if (!MODEL[body.object_type]) { invalid(send, "object_type must be an active table of the tenant model"); return undefined; }
      if (typeof body.object_id !== "string" || !body.object_id || body.object_id.length > 1024) { invalid(send, "object_id is required"); return undefined; }
      if (!RECORD_REASONS.includes(body.reason_code)) { invalid(send, "reason_code is not a known reason"); return undefined; }
      if (typeof body.note !== "string" || body.note.length > 2000) { invalid(send, "note is required"); return undefined; }
      if (body.case_id !== undefined && !UUID.test(body.case_id)) { invalid(send, "case_id must be a lowercase UUID"); return undefined; }
      const created = { tenant_id: tenant, id: randomUUID(), scope: "record", object_type: body.object_type, object_id: body.object_id, source: "manual", source_ref: body.operation_id, reason_code: body.reason_code, note: body.note, ...(body.case_id ? { case_id: body.case_id } : {}), actor_id: actor, excluded_at: iso(Date.now()), active: true, reversible: true, change_seq: null };
      state.rows.push(created);
      return created;
    });
    if (row === true) return true;
    send(201, { training_exclusion: row, replayed: false });
    return true;
  }

  if (parts[0] === "account-periods" && parts.length === 1 && req.method === "POST") {
    const extra = allowed(body, ["operation_id", "object_type", "entity_field", "entity_value", "time_field", "period_start", "period_end", "reason_code", "note", "case_id"]);
    if (extra) return invalid(send, `unknown field ${extra}`);
    const row = idempotent(body, "period", () => {
      const fields = MODEL[body.object_type];
      if (!fields) { invalid(send, "object_type must be an active table of the tenant model"); return undefined; }
      if (!fields[body.entity_field]) { invalid(send, "entity_field must be an active field of object_type"); return undefined; }
      if (fields[body.time_field] !== "timestamp") { invalid(send, "time_field must be a timestamp field of object_type"); return undefined; }
      if (typeof body.entity_value !== "string" || !body.entity_value) { invalid(send, "entity_value is required"); return undefined; }
      const start = Date.parse(body.period_start ?? ""), end = Date.parse(body.period_end ?? "");
      if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) { invalid(send, "period_end must be after period_start"); return undefined; }
      if (end - start > 366 * 86400000) { invalid(send, "the period may span at most 366 days"); return undefined; }
      if (!PERIOD_REASONS.includes(body.reason_code)) { invalid(send, "reason_code is not a known reason"); return undefined; }
      if (typeof body.note !== "string" || body.note.length > 2000) { invalid(send, "note is required"); return undefined; }
      const created = { tenant_id: tenant, id: randomUUID(), scope: "entity_period", object_type: body.object_type, entity_field: body.entity_field, entity_value: body.entity_value, time_field: body.time_field, period_start: iso(start), period_end: iso(end), source: "account_period", source_ref: body.operation_id, reason_code: body.reason_code, note: body.note, ...(body.case_id ? { case_id: body.case_id } : {}), actor_id: actor, excluded_at: iso(Date.now()), active: true, reversible: true, change_seq: null };
      state.rows.push(created);
      return created;
    });
    if (row === true) return true;
    send(201, { training_exclusion: row, replayed: false });
    return true;
  }

  const row = state.rows.find((item) => item.id === parts[0]);
  if (!row) { send(404, { error: { code: "not_found", message: "training exclusion not found" } }); return true; }
  if (parts.length === 1 && req.method === "GET") { send(200, { training_exclusion: row }); return true; }
  if (parts[1] === "reverse" && parts.length === 2 && req.method === "POST") {
    const extra = allowed(body, ["operation_id", "note"]);
    if (extra) return invalid(send, `unknown field ${extra}`);
    if (typeof body?.note !== "string" || body.note.length > 2000) return invalid(send, "note is required");
    if (typeof body.operation_id !== "string" || !UUID.test(body.operation_id)) return invalid(send, "operation_id must be a lowercase UUID");
    if (!row.reversible) { send(409, { error: { code: "conflict", message: `${row.source} exclusions are not reversible here` } }); return true; }
    if (!row.active) {
      if (row.reversal_operation_id === body.operation_id && row.reversed_by === actor && row.reversal_note === body.note) { send(200, { training_exclusion: row, replayed: true }); return true; }
      send(409, { error: { code: "conflict", message: "the exclusion was already reversed by another operation" } }); return true;
    }
    Object.assign(row, { active: false, reversed_at: iso(Date.now()), reversed_by: actor, reversal_note: body.note, reversal_operation_id: body.operation_id, change_seq: ++seq });
    send(200, { training_exclusion: row, replayed: false });
    return true;
  }
  send(404, { error: { code: "not_found", message: "route not covered by the training-exclusion fixture" } });
  return true;
}

/** Reverses an exclusion as another analyst would (to exercise 409 on a stale page). */
export function reverseElsewhere(id) {
  const row = state.rows.find((item) => item.id === id);
  if (row) Object.assign(row, { active: false, reversed_at: iso(Date.now()), reversed_by: "other-analyst", reversal_note: "Reversed elsewhere", reversal_operation_id: randomUUID(), change_seq: ++seq });
}
