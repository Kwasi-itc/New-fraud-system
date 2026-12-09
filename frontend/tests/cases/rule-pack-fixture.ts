import { expect, type Page, type Route } from "@playwright/test";

// Mocked decision-engine routes for starter rule packs and the review of one
// import (decision-engine README "Starter rule packs"). Field and pack names
// are fictional.
export const tenant = "11111111-1111-4111-8111-111111111111";
export const importId = "81818181-8181-4818-8818-818181818181";
const packId = "demo-key-misuse";
const generator = `rule-pack:${packId}@1`;

const param = (id: string, label: string, type: string, value: unknown) => ({ id, label, description: "", type, default: value });
const roles = [
  { id: "event_time", label: "Event time", description: "When the request happened", types: ["timestamp"], name_hints: ["created_at"] },
  { id: "api_key", label: "API key", description: "The key used", types: ["string"], name_hints: ["api_key"] },
  { id: "source_ip", label: "Source IP", description: "Caller address", types: ["ip_address", "string"], name_hints: ["ip"] },
  { id: "callback_url", label: "Callback URL", description: "Where results are sent", types: ["string"], name_hints: ["callback"] },
];
const fields: Record<string, { field: string; type: string }> = {
  event_time: { field: "created_at", type: "timestamp" },
  api_key: { field: "key_id", type: "string" },
  source_ip: { field: "client_ip", type: "ip_address" },
  callback_url: { field: "callback_target", type: "string" },
};
const rules = [
  { id: "new_source_ip", name: "New source IP for key", description: "First request from this address", rationale: "r", score: 20, needs: ["api_key", "source_ip"], definitions: ["key_source_ips"], lists: [], params: [param("lookback", "Look back", "duration", "P30D")] },
  { id: "revoked_key", name: "Revoked key used", description: "Key is on the revoked list", rationale: "r", score: 40, needs: ["api_key"], definitions: [], lists: ["dmk_revoked_api_keys"], params: [] },
  { id: "callback_pattern", name: "Out-of-band callback", description: "Callback outside the expected pattern", rationale: "r", score: 100, needs: ["callback_url"], definitions: [], lists: [], params: [param("pattern", "Pattern", "pattern", "^https://")] },
];

export const detail = {
  id: packId, version: 1, title: "Demo key misuse", summary: "Rules on how API keys are used.", generator,
  rule_count: rules.length, role_count: roles.length, definition_count: 1, list_count: 1,
  description: "Fixed rules for API key misuse.", roles, parameters: [],
  definitions: [], lists: [],
  scenario: { title: "Key misuse", description: "", thresholds: { review: 30, block_and_review: 60, decline: 100 } },
  rules: rules.map((r) => ({ id: r.id, name: r.name, description: r.description, rationale: r.rationale, score: r.score, parameters: r.params, variants: [] })),
  limitations: ["Lists start empty."], tables: [{ name: "api_requests", bound_roles: 4, available_rules: 3 }, { name: "accounts", bound_roles: 0, available_rules: 0 }],
};

type Selection = { object_type?: string; roles?: Record<string, string>; rules?: { id: string; score?: number; parameters?: Record<string, unknown> }[]; thresholds?: unknown; parameters?: unknown };

function preview(body: Selection) {
  const bound: Record<string, string> = body.roles ?? Object.fromEntries(Object.entries(fields).map(([k, v]) => [k, v.field]));
  const choices: NonNullable<Selection["rules"]> = body.rules ?? rules.map((r) => ({ id: r.id }));
  const chosen = new Map(choices.map((c) => [c.id, c]));
  const planRules = rules.map((r) => {
    const missing = r.needs.filter((n) => !bound[n]);
    const choice = chosen.get(r.id);
    return {
      id: r.id, name: r.name, description: r.description, rationale: r.rationale, score: choice?.score ?? r.score,
      parameters: Object.fromEntries(r.params.map((q) => [q.id, choice?.parameters?.[q.id] ?? q.default])), parameter_specs: r.params,
      available: missing.length === 0, selected: !!choice,
      ...(missing.length ? { unavailable_reason: `Needs a field for: ${missing.map((m) => roles.find((x) => x.id === m)!.label).join(", ")}.`, missing_roles: missing } : {}),
      definitions: missing.length ? [] : r.definitions, lists: missing.length ? [] : r.lists,
    };
  });
  const selected = planRules.filter((r) => r.available && r.selected);
  return {
    plan: {
      pack_id: packId, pack_version: 1, object_type: body.object_type ?? "api_requests",
      roles: roles.map((r) => ({ ...r, field: bound[r.id] ?? "", suggested: fields[r.id].field, used_by_rules: 1,
        candidates: Object.values(fields).filter((f) => r.types.includes(f.type)).map((f) => ({ ...f, score: f.field === fields[r.id].field ? 101 : 1 })) })),
      parameters: {}, thresholds: { review: 30, block_and_review: 60, decline: 100 }, trigger_formula: { function: "eq", children: [{ constant: 1 }, { constant: 1 }] },
      definitions: selected.some((r) => r.id === "new_source_ip")
        ? [{ id: "key_source_ips", kind: "seen_value_set", name: "dmk_key_source_ips", description: "", table_name: "api_requests", entity_field: bound.api_key, value_field: bound.source_ip, source: "proposed" }]
        : [],
      lists: selected.some((r) => r.id === "revoked_key") ? [{ id: "revoked", name: "dmk_revoked_api_keys", description: "Revoked keys" }] : [],
      rules: planRules,
    },
    tables: detail.tables,
    validation: { valid: selected.length > 0, model_revision: "rev-7", trigger_errors: [], errors: [], waiting: [], rules: selected.map((r) => ({ rule_id: r.id, valid: true, errors: [], waiting: [] })) },
    importable: selected.length > 0,
    blocking: selected.length ? [] : ["Select at least one available rule."],
    generator, limitations: ["Lists start empty."],
  };
}

const importContent = {
  kind: "tenant_setup", title: "Demo key misuse", object_type: "api_requests",
  summary: "Starter rule pack \"Demo key misuse\" (version 1) bound to api_requests: 2 rule(s) selected.",
  limitations: ["Lists start empty."], notice: "Generated from a starter rule pack, not by AI.",
  definitions: [{ item_id: "def_key_source_ips", kind: "seen_value_set", name: "dmk_key_source_ips", table_name: "api_requests", entity_field: "key_id", time_field: null, value_field: "client_ip", partition_field: null, segment_field: null, value_window_days: null, min_samples: null, cardinality_cap: 1000, retention_days: 400, reason: "Addresses seen per key", fraud_pattern: "Demo key misuse" }],
  feature_set: null,
  scenario: {
    item_id: "scenario", title: "Key misuse", object_type: "api_requests", description: "", trigger_formula_json: '{"function":"eq","children":[{"constant":1},{"constant":1}]}',
    score_review_threshold: 30, score_block_and_review_threshold: 60, score_decline_threshold: 100, threshold_reason: "Pack defaults.", depends_on: [],
    rules: [
      { item_id: "rule_new_source_ip", name: "New source IP for key", description: "First request from this address", formula_json: '{"constant":true}', score_modifier: 20, reason: "r", fraud_pattern: "", depends_on: [{ kind: "seen_value_set", name: "dmk_key_source_ips", source: "proposed", item_id: "def_key_source_ips" }] },
      { item_id: "rule_revoked_key", name: "Revoked key used", description: "Key is on the revoked list", formula_json: '{"constant":true}', score_modifier: 40, reason: "r", fraud_pattern: "", depends_on: [], lists: ["dmk_revoked_api_keys"] },
    ],
  },
  rule_pack: {
    pack_id: packId, pack_version: 1, title: "Demo key misuse", object_type: "api_requests",
    roles: [{ role: "api_key", label: "API key", field: "key_id" }, { role: "callback_url", label: "Callback URL", field: "" }],
    parameters: {}, lists: [{ name: "dmk_revoked_api_keys", description: "Revoked keys" }],
    unavailable_rules: [{ rule_id: "callback_pattern", name: "Out-of-band callback", reason: "Needs a field for: Callback URL.", missing_roles: ["callback_url"] }],
    not_selected_rules: [],
  },
};

export type Call = { method: string; path: string; body?: unknown; key?: string };

export async function mockRulePacks(page: Page, options: { previewError?: { status: number; json: unknown } } = {}) {
  const calls: Call[] = [];
  const items = new Map<string, { item_id: string; status: string; version: number; applied?: Record<string, unknown> }>();
  await page.route("**/api/decisions/tenants/*/rule-pack*/**", (route) => handle(route));
  await page.route("**/api/decisions/tenants/*/rule-pack*", (route) => handle(route));
  async function handle(route: Route) {
    const request = route.request();
    const u = new URL(request.url());
    expect(u.pathname).toContain(tenant);
    const p = u.pathname.split(`/tenants/${tenant}/`)[1];
    const method = request.method();
    if (method !== "GET") calls.push({ method, path: p, body: request.postDataJSON(), key: request.headers()["idempotency-key"] });
    if (p === "rule-packs") return route.fulfill({ json: { items: [{ ...detail }] } });
    if (p === `rule-packs/${packId}`) return route.fulfill({ json: detail });
    if (p === `rule-packs/${packId}/preview`) return route.fulfill(options.previewError ?? { json: preview(request.postDataJSON()) });
    if (p === `rule-packs/${packId}/imports`)
      return route.fulfill({ status: 201, json: { proposal_id: importId, revision: 1, status: "pending", pack_id: packId, pack_version: 1, generator: { provider: "none", model: generator }, object_type: "api_requests", rules: 2, definitions: 1, lists: 1, review_path: `/detection/rule-packs/imports/${importId}` } });
    if (p === "rule-pack-imports")
      return route.fulfill({ json: { items: [{ proposal_id: importId, status: "pending", title: "Demo key misuse", object_type: "api_requests", created_at: "2026-12-01T10:00:00Z", pack_id: packId, pack_version: 1, generator, review_path: `/detection/rule-packs/imports/${importId}`, counts: { rules: 2, definitions: 1, lists: 1, unavailable: 1 } }] } });
    return route.fulfill({ status: 404, json: { error: { message: "Unknown fixture route" } } });
  }
  await page.route("**/api/decisions/tenants/*/adaptation/**", async (route) => {
    const request = route.request();
    const p = new URL(request.url()).pathname.split("/adaptation/")[1];
    const method = request.method();
    if (method !== "GET") calls.push({ method, path: p, body: request.postDataJSON(), key: request.headers()["idempotency-key"] });
    if (p === `proposals/${importId}`)
      return route.fulfill({ json: {
        id: importId, run_id: null, title: "Demo key misuse", kind: "tenant_setup", object_type: "api_requests", status: "pending", source: "rule_pack",
        review_version: 0, revision: 1, created_at: "2026-12-01T10:00:00Z", validation: { valid: true }, generator: { provider: "none", model: generator },
        content: importContent, setup: { items: [...items.values()], scenario_draft: null },
      } });
    const decision = p.match(/^proposals\/[^/]+\/setup-items\/([^/]+)\/decision$/);
    if (decision) {
      const body = request.postDataJSON();
      const id = decodeURIComponent(decision[1]);
      const next = { item_id: id, status: body.decision === "accept" ? "accepted" : "rejected", version: (items.get(id)?.version ?? 0) + 1 };
      items.set(id, next);
      return route.fulfill({ json: next });
    }
    if (p === `proposals/${importId}/setup-apply`) return route.fulfill({ status: 201, json: { section: request.postDataJSON().section } });
    return route.fulfill({ status: 404, json: { error: { message: "Unknown fixture route" } } });
  });
  return { calls, items };
}

export async function signIn(page: Page, session = "fixture-admin") {
  await page.context().addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}
