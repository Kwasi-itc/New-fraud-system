import { expect, test, type BrowserContext, type Page, type Request } from "@playwright/test";

// The Playwright web server has no INGESTION_SERVICE_URL, so the ingestion
// statistical-definition endpoints (ingestion openapi.yaml, tag "Statistical
// Definitions") and the tenant data model are answered in the browser by the
// stateful mock below. It follows the documented shapes: SimpleError
// {"error": string}, DefinitionConflict with current/expected_model_revision,
// 201 {definitions:[ProfileWithRollup]} for a profile, 201
// SeenValueSetDefinition for a set and 200 {"status"} for a disable. Lists are
// keyset pages ({definitions, next_cursor}, `cursor` from the previous page,
// 400 invalid_cursor otherwise). Creates honour Idempotency-Key as the
// handler does: an identical retry replays the original body with 200 and
// Idempotent-Replayed: true, a different request under the key is 409
// idempotency_key_reused, a malformed key is 400 invalid_idempotency_key, and a
// failed create keeps no key. The real BFF proxy and ingestion capability
// checks are not exercised here.

const tenant = "11111111-1111-4111-8111-111111111111";
const revision = "rev-7";
const stamp = "2026-12-01T08:00:00Z";
const field = (name: string, data_type: string) => ({ id: `f-${name}`, name, description: "", data_type, nullable: true, is_enum: false, is_unique: false, archived: false, enum_values: [] });
const table = (name: string, fields: Array<[string, string]>) => ({ id: `t-${name}`, name, description: "", alias: "", semantic_type: "", caption_field: "", archived: false, fields: Object.fromEntries(fields.map(([key, type]) => [key, field(key, type)])), links_to_single: {}, navigation_options: [] });
const dataModel = (revisionId: string) => ({
  data_model: {
    revision_id: revisionId,
    ingestion_contract: { tenant_status: "active", writable: true, managed_system_fields: ["object_id", "updated_at"], record_lookup_field: "object_id", partial_updates: true },
    tables: {
      transactions: table("transactions", [["merchant_id", "string"], ["amount", "float"], ["created_at", "timestamp"], ["product_type", "string"], ["mcc", "string"]]),
      logins: table("logins", [["account_id", "string"], ["device_id", "string"], ["ip_address", "ip_address"], ["created_at", "timestamp"]]),
    },
    pivots: [],
  },
});

function profile(name: string, scope: "entity" | "peer_group", group: string, status: string, extra: Record<string, unknown> = {}) {
  const id = `${name}-${scope}`;
  return {
    profile: { tenant_id: tenant, definition_id: `p-${id}`, name, scope, ...(scope === "peer_group" ? { entity_definition_id: `p-${name}-entity`, segment_field: group } : {}), value_window_days: 90, hourly_window_days: 30, cap_quantile: 0.999, min_samples: 30, created_at: stamp, updated_at: stamp, ...(status === "ready" ? { last_refreshed_at: "2026-12-03T02:00:00Z" } : {}) },
    rollup: { tenant_id: tenant, id: `r-${id}`, table_name: "transactions", group_field: group, time_field: "created_at", value_field: "amount", value_type: "float", purpose: "profile", model_version: "rev-6", status, created_at: stamp, updated_at: stamp, ...extra },
  };
}

type Options = {
  conflictOnce?: boolean;
  /** Page sizes of the two lists (the service default is 500). */
  profilePage?: number;
  setPage?: number;
  /** Row of the rollup backfill progress per profile name. */
  backfills?: Record<string, Record<string, unknown>>;
};
type Stored = { hash: string; status: number; body: unknown };

async function mockIngestion(page: Page, options: Options = {}) {
  let modelRevision = revision;
  const state = {
    profiles: [
      profile("merchant_amount", "entity", "merchant_id", "ready", options.backfills?.merchant_amount ? { backfill: options.backfills.merchant_amount } : {}),
      profile("merchant_amount", "peer_group", "mcc", "ready"),
      profile("product_amount", "entity", "merchant_id", "backfilling", { partition_field: "product_type", ...(options.backfills?.product_amount ? { backfill: options.backfills.product_amount } : {}) }),
    ],
    sets: [
      { tenant_id: tenant, id: "5e000000-0000-4000-8000-000000000001", name: "account_devices", table_name: "logins", entity_field: "account_id", value_field: "device_id", cardinality_cap: 1000, retention_days: 400, model_version: "rev-6", status: "active", coverage_start_at: "2026-06-01T00:00:00Z", marker_backfill: { state: "complete", records_scanned: 4200, markers_created: 3900 }, created_at: stamp, updated_at: stamp },
      { tenant_id: tenant, id: "5e000000-0000-4000-8000-000000000002", name: "old_ips", table_name: "logins", entity_field: "account_id", value_field: "ip_address", cardinality_cap: 1000, retention_days: 400, model_version: "rev-5", status: "disabled", coverage_start_at: "2026-01-01T00:00:00Z", marker_backfill: { state: "skipped", records_scanned: 0, markers_created: 0 }, created_at: stamp, updated_at: stamp },
    ],
  };
  const writes: Request[] = [];
  let modelReads = 0;
  let conflict = options.conflictOnce ?? false;
  const idempotency = new Map<string, Stored>();
  const control = { abortNextCreateResponse: false, failPages: false, forceNext: null as null | { status: number; code: string; error: string } };
  // (name, scope) keyset order for profiles, name order for sets; the cursor is opaque to the client.
  const pageOf = <T,>(items: T[], size: number | undefined, url: URL) => {
    const cursor = url.searchParams.get("cursor");
    const offset = cursor === null ? 0 : Number(cursor.replace(/^c/, ""));
    if (cursor !== null && (!/^c\d+$/.test(cursor) || offset > items.length)) return null;
    const limit = size ?? 500;
    return { definitions: items.slice(offset, offset + limit), next_cursor: offset + limit < items.length ? `c${offset + limit}` : null };
  };
  await page.route(`**/api/data-model/tenants/${tenant}/data-model`, (route) => { modelReads += 1; return route.fulfill({ json: dataModel(modelRevision) }); });
  await page.route("**/api/ingestion/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace(`/api/ingestion/tenants/${tenant}`, "");
    const fail = (status: number, error: string, extra: Record<string, unknown> = {}) => route.fulfill({ status, json: { error, ...extra } });
    const url = new URL(request.url());
    if (request.method() === "GET" && (path === "/profiles" || path === "/seen-value-sets")) {
      if (url.searchParams.has("cursor") && control.failPages) return fail(503, "ingestion is temporarily unavailable");
      const sorted = path === "/profiles"
        ? [...state.profiles].sort((a, b) => a.profile.name.localeCompare(b.profile.name) || a.profile.scope.localeCompare(b.profile.scope))
        : [...state.sets].sort((a, b) => a.name.localeCompare(b.name));
      const result = pageOf<unknown>(sorted, path === "/profiles" ? options.profilePage : options.setPage, url);
      return result ? route.fulfill({ json: result }) : fail(400, "cursor is not a cursor returned by this endpoint", { code: "invalid_cursor" });
    }
    if (request.method() !== "POST") return fail(404, "not covered by the statistical definitions mock");
    writes.push(request);
    const body = request.postDataJSON();
    const key = request.headers()["idempotency-key"];
    if (path === "/profiles" || path === "/seen-value-sets") {
      if (control.forceNext) { const forced = control.forceNext; control.forceNext = null; return fail(forced.status, forced.error, { code: forced.code }); }
      if (key !== undefined && (key.length < 1 || key.length > 255 || /[^\x20-\x7e]/.test(key))) return fail(400, "Idempotency-Key must be 1-255 printable ASCII characters", { code: "invalid_idempotency_key" });
      const stored = key ? idempotency.get(`${path} ${key}`) : undefined;
      if (stored && stored.hash !== JSON.stringify(body)) return fail(409, "idempotency key was used for a different request", { code: "idempotency_key_reused" });
      if (stored) return route.fulfill({ status: 200, headers: { "Idempotent-Replayed": "true" }, json: stored.body });
    }
    // Stores the created body under the key, then answers (or loses the answer, as a dropped connection would).
    const created = async (status: number, json: unknown) => {
      if (key) idempotency.set(`${path} ${key}`, { hash: JSON.stringify(body), status, body: json });
      if (control.abortNextCreateResponse) { control.abortNextCreateResponse = false; return route.abort("connectionreset"); }
      return route.fulfill({ status, json });
    };
    if (path === "/profiles" || path === "/seen-value-sets") {
      if (conflict) { conflict = false; modelRevision = "rev-8"; return fail(409, "data model revision changed", { current_model_revision: "rev-8", expected_model_revision: body.expected_model_revision }); }
      if (body.expected_model_revision && body.expected_model_revision !== modelRevision) return fail(409, "data model revision changed", { current_model_revision: modelRevision, expected_model_revision: body.expected_model_revision });
      if (!/^[a-z][a-z0-9_]{0,62}$/.test(body.name ?? "")) return fail(400, "name is invalid");
    }
    if (path === "/profiles") {
      if (state.profiles.some((item) => item.profile.name === body.name)) return fail(409, `profile ${body.name} already exists`);
      const rows = [profile(body.name, "entity", body.entity_field, "capturing", { model_version: modelRevision })];
      if (body.segment_field) rows.push(profile(body.name, "peer_group", body.segment_field, "capturing", { model_version: modelRevision }));
      state.profiles.push(...rows);
      return created(201, { definitions: rows });
    }
    if (path === "/seen-value-sets") {
      if (state.sets.some((item) => item.name === body.name)) return fail(409, `seen-value set ${body.name} already exists`);
      const set = { tenant_id: tenant, id: "5e000000-0000-4000-8000-000000000003", name: body.name, table_name: body.table_name, entity_field: body.entity_field, value_field: body.value_field, cardinality_cap: body.cardinality_cap ?? 1000, retention_days: body.retention_days ?? 400, model_version: modelRevision, status: "active", coverage_start_at: "2026-12-04T10:00:00Z", marker_backfill: { state: "not_needed", records_scanned: 0, markers_created: 0 }, created_at: stamp, updated_at: stamp };
      state.sets.push(set);
      return created(201, set);
    }
    const profileDisable = path.match(/^\/profiles\/([^/]+)\/disable$/);
    if (profileDisable) {
      const rows = state.profiles.filter((item) => item.profile.name === profileDisable[1]);
      if (rows.length === 0) return fail(404, "profile not found");
      for (const row of rows) row.rollup.status = "disabled";
      return route.fulfill({ json: { status: "disabled" } });
    }
    const setDisable = path.match(/^\/seen-value-sets\/([^/]+)\/disable$/);
    if (setDisable) {
      const set = state.sets.find((item) => item.id === setDisable[1]);
      if (!set) return fail(404, "seen-value set not found");
      set.status = "disabled";
      return route.fulfill({ json: { status: "disabled" } });
    }
    return fail(404, "not covered by the statistical definitions mock");
  });
  return { state, writes, control, modelReads: () => modelReads, removeProfile: (name: string) => { state.profiles = state.profiles.filter((item) => item.profile.name !== name); } };
}

async function signIn(context: BrowserContext, session: string) {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

test("an administrator reviews profiles and creates one with a peer-group fallback", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const ingestion = await mockIngestion(page);
  await page.goto("/dashboard");
  await page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Statistical definitions" }).click();
  await expect(page.getByRole("heading", { name: "Statistical definitions", level: 1 })).toBeVisible();
  const profiles = page.getByRole("list", { name: "Profiles" });
  await expect(profiles.getByRole("listitem")).toHaveCount(2);
  const merchant = profiles.getByRole("listitem", { name: "Profile merchant_amount" });
  await expect(merchant).toContainText("Peer group");
  await expect(merchant).toContainText("mcc");
  await expect(profiles.getByRole("listitem", { name: "Profile product_amount" })).toContainText("backfilling");
  await expect(profiles.getByRole("listitem", { name: "Profile product_amount" })).toContainText("product_type");

  await page.getByRole("button", { name: "New profile" }).click();
  const form = page.getByRole("form", { name: "Create a profile" });
  await form.getByRole("textbox", { name: "Profile name" }).fill("Merchant Spend");
  await expect(form.getByText("Lowercase letters, digits and underscores")).toBeVisible();
  await form.getByRole("textbox", { name: "Profile name" }).fill("merchant_spend");
  await form.getByRole("combobox", { name: "Profile table" }).selectOption("transactions");
  // Only timestamp fields can place records in time; only number fields or the lookup field can be profiled.
  await expect(form.getByRole("combobox", { name: "Profile time field" }).locator("option")).toHaveText(["Choose a field", "created_at (timestamp)"]);
  await expect(form.getByRole("combobox", { name: "Profile value field" }).locator("option")).toHaveText(["Choose a field", "object_id (record lookup field)", "amount (float)"]);
  await form.getByRole("combobox", { name: "Profile entity field" }).selectOption("merchant_id");
  await form.getByRole("combobox", { name: "Profile time field" }).selectOption("created_at");
  await form.getByRole("combobox", { name: "Profile value field" }).selectOption("amount");
  await form.getByRole("combobox", { name: "Profile segment field" }).selectOption("merchant_id");
  await expect(form.getByText("Must differ from the entity field.")).toBeVisible();
  await expect(form.getByRole("button", { name: "Create profile" })).toBeDisabled();
  await form.getByRole("combobox", { name: "Profile segment field" }).selectOption("mcc");
  await form.getByRole("textbox", { name: "Cap quantile" }).fill("0.5");
  await expect(form.getByText("More than 0.5 and at most 1.")).toBeVisible();
  await form.getByRole("textbox", { name: "Cap quantile" }).fill("0.99");
  await form.getByRole("textbox", { name: "Hourly window days" }).fill("14");

  const created = page.waitForRequest((request) => request.method() === "POST" && request.url().endsWith(`/api/ingestion/tenants/${tenant}/profiles`));
  await form.getByRole("button", { name: "Create profile" }).click();
  // Defaults are left to the server; the form's model revision guards against a model change.
  expect((await created).postDataJSON()).toEqual({ name: "merchant_spend", table_name: "transactions", entity_field: "merchant_id", time_field: "created_at", value_field: "amount", segment_field: "mcc", hourly_window_days: 14, cap_quantile: 0.99, expected_model_revision: revision });
  await expect(page.getByRole("note", { name: "Definition result" })).toContainText("Created profile merchant_spend with a peer-group fallback");
  await expect(profiles.getByRole("listitem", { name: "Profile merchant_spend" })).toContainText("capturing");
  expect(ingestion.writes).toHaveLength(1);
});

test("a data-model change while the form is open is refused and the fields reload", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const ingestion = await mockIngestion(page, { conflictOnce: true });
  await page.goto("/statistical-definitions");
  await page.getByRole("button", { name: "New seen-value set" }).click();
  const form = page.getByRole("form", { name: "Create a seen-value set" });
  await form.getByRole("textbox", { name: "Set name" }).fill("account_ips");
  await form.getByRole("combobox", { name: "Set table" }).selectOption("logins");
  await form.getByRole("combobox", { name: "Set entity field" }).selectOption("account_id");
  await form.getByRole("combobox", { name: "Set value field" }).selectOption("account_id");
  await expect(form.getByText("Must differ from the entity field.")).toBeVisible();
  await form.getByRole("combobox", { name: "Set value field" }).selectOption("ip_address");
  await form.getByRole("textbox", { name: "Retention days" }).fill("1096");
  await expect(form.getByText("A whole number from 1 to 1095.")).toBeVisible();
  await form.getByRole("textbox", { name: "Retention days" }).fill("180");
  const readsBefore = ingestion.modelReads();
  await form.getByRole("button", { name: "Create seen-value set" }).click();
  await expect(form.getByRole("alert")).toContainText("The data model changed since this form was loaded (now revision rev-8)");
  await expect.poll(() => ingestion.modelReads()).toBeGreaterThan(readsBefore);

  const retried = page.waitForRequest((request) => request.method() === "POST" && request.url().endsWith("/seen-value-sets"));
  await form.getByRole("button", { name: "Create seen-value set" }).click();
  expect((await retried).postDataJSON()).toEqual({ name: "account_ips", table_name: "logins", entity_field: "account_id", value_field: "ip_address", retention_days: 180, expected_model_revision: "rev-8" });
  await expect(page.getByRole("note", { name: "Definition result" })).toContainText("Created seen-value set account_ips");
  const accountIps = page.getByRole("listitem", { name: "Seen-value set account_ips" });
  await accountIps.getByRole("button", { name: "account_ips" }).click();
  await expect(accountIps).toContainText("exact record markers");
});

test("disabling asks for confirmation; a definition removed elsewhere reloads the list", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const ingestion = await mockIngestion(page);
  await page.goto("/statistical-definitions");
  const sets = page.getByRole("list", { name: "Seen-value sets" });
  // Disabled sets are listed last and offer no action.
  await expect(sets.getByRole("listitem")).toHaveText([/account_devices/, /old_ips/]);
  await expect(sets.getByRole("listitem", { name: "Seen-value set old_ips" }).getByRole("button", { name: "Disable" })).toHaveCount(0);
  const devices = sets.getByRole("listitem", { name: "Seen-value set account_devices" });
  await devices.getByRole("button", { name: "account_devices" }).click();
  await expect(devices).toContainText("record markers complete (4,200 scanned, 3,900 created)");
  await devices.getByRole("button", { name: "Disable" }).click();
  await devices.getByRole("group", { name: "Disable seen-value set account_devices" }).getByRole("button", { name: "Keep" }).click();
  expect(ingestion.writes).toHaveLength(0);
  await devices.getByRole("button", { name: "Disable" }).click();
  const disabled = page.waitForRequest((request) => request.method() === "POST" && request.url().endsWith("/seen-value-sets/5e000000-0000-4000-8000-000000000001/disable"));
  await devices.getByRole("button", { name: "Confirm disable" }).click();
  await disabled;
  await expect(page.getByRole("note", { name: "Definition result" })).toContainText("Disabled seen-value set account_devices");
  await expect(devices).toContainText("disabled");
  await expect(devices.getByRole("button", { name: "Disable" })).toHaveCount(0);

  const product = page.getByRole("listitem", { name: "Profile product_amount" });
  await product.getByRole("button", { name: "Disable" }).click();
  ingestion.removeProfile("product_amount");
  await product.getByRole("button", { name: "Confirm disable" }).click();
  await expect(page.getByRole("note", { name: "Definition result" })).toContainText("Not disabled: profile product_amount no longer exists. The list has been reloaded.");
  await expect(page.getByRole("listitem", { name: "Profile product_amount" })).toHaveCount(0);
});

test("a viewer with records:read only sees definitions without create or disable", async ({ page, context }) => {
  await signIn(context, "fixture-platform");
  await mockIngestion(page);
  await page.goto("/statistical-definitions");
  await expect(page.getByRole("list", { name: "Profiles" }).getByRole("listitem")).toHaveCount(2);
  await expect(page.getByRole("list", { name: "Seen-value sets" }).getByRole("listitem")).toHaveCount(2);
  await expect(page.getByRole("button", { name: "New profile" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Disable" })).toHaveCount(0);
});

test("without records:read there is no Statistical definitions section", async ({ page, context }) => {
  await signIn(context, "fixture-analyst");
  await page.goto("/statistical-definitions");
  await expect(page.getByText("You do not have permission to view statistical definitions.")).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Statistical definitions" })).toHaveCount(0);
});

const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const createRequest = (page: Page, suffix: string) => page.waitForRequest((request) => request.method() === "POST" && request.url().endsWith(suffix));

async function fillSetForm(page: Page, name: string) {
  const form = page.getByRole("form", { name: "Create a seen-value set" });
  await form.getByRole("textbox", { name: "Set name" }).fill(name);
  await form.getByRole("combobox", { name: "Set table" }).selectOption("logins");
  await form.getByRole("combobox", { name: "Set entity field" }).selectOption("account_id");
  await form.getByRole("combobox", { name: "Set value field" }).selectOption("device_id");
  return form;
}

test("both lists follow next_cursor with Load more, and a failed page keeps what is listed", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const ingestion = await mockIngestion(page, { profilePage: 2, setPage: 1 });
  await page.goto("/statistical-definitions");
  const profiles = page.getByRole("list", { name: "Profiles" });
  // The first page holds merchant_amount's entity and peer-group rows; product_amount is on the next page.
  await expect(profiles.getByRole("listitem")).toHaveCount(1);
  await expect(profiles.getByRole("listitem", { name: "Profile merchant_amount" })).toContainText("Peer group");
  const moreProfiles = page.getByRole("group", { name: "More profiles" });
  await expect(moreProfiles).toContainText("More profiles exist than are listed here");
  const next = page.waitForRequest((request) => request.url().includes("/profiles?cursor=c2"));
  await moreProfiles.getByRole("button", { name: "Load more" }).click();
  await next;
  await expect(profiles.getByRole("listitem")).toHaveCount(2);
  await expect(profiles.getByRole("listitem", { name: "Profile product_amount" })).toBeVisible();
  await expect(moreProfiles).toHaveCount(0);

  const sets = page.getByRole("list", { name: "Seen-value sets" });
  await expect(sets.getByRole("listitem")).toHaveCount(1);
  const moreSets = page.getByRole("group", { name: "More seen-value sets" });
  ingestion.control.failPages = true;
  await moreSets.getByRole("button", { name: "Load more" }).click();
  // The query retries once before reporting the failure.
  await expect(moreSets.getByRole("alert")).toContainText("The next page of seen-value sets could not be loaded: ingestion is temporarily unavailable", { timeout: 10000 });
  await expect(sets.getByRole("listitem", { name: "Seen-value set account_devices" })).toBeVisible();
  ingestion.control.failPages = false;
  await moreSets.getByRole("button", { name: "Load more" }).click();
  await expect(sets.getByRole("listitem")).toHaveCount(2);
  await expect(moreSets).toHaveCount(0);
});

test("a create is retried with the same Idempotency-Key after a lost response and reports the replay", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const ingestion = await mockIngestion(page);
  await page.goto("/statistical-definitions");
  await page.getByRole("button", { name: "New seen-value set" }).click();
  const form = await fillSetForm(page, "account_phones");

  ingestion.control.abortNextCreateResponse = true;
  const first = createRequest(page, "/seen-value-sets");
  await form.getByRole("button", { name: "Create seen-value set" }).click();
  const firstKey = (await first).headers()["idempotency-key"];
  expect(firstKey).toMatch(UUID_V4);
  await expect(form.getByRole("alert")).toBeVisible();

  // The same submission again: same key, so the server replays the set it created instead of a name conflict.
  const retry = createRequest(page, "/seen-value-sets");
  await form.getByRole("button", { name: "Create seen-value set" }).click();
  expect((await retry).headers()["idempotency-key"]).toBe(firstKey);
  await expect(page.getByRole("note", { name: "Definition result" })).toContainText("Seen-value set account_phones was already created by an earlier attempt of this submission; nothing new was created.");
  expect(ingestion.state.sets.filter((set) => set.name === "account_phones")).toHaveLength(1);

  // A new submission gets a new key.
  await page.getByRole("button", { name: "New seen-value set" }).click();
  const second = await fillSetForm(page, "account_emails");
  const changed = createRequest(page, "/seen-value-sets");
  await second.getByRole("button", { name: "Create seen-value set" }).click();
  const changedKey = (await changed).headers()["idempotency-key"];
  expect(changedKey).toMatch(UUID_V4);
  expect(changedKey).not.toBe(firstKey);
  await expect(page.getByRole("note", { name: "Definition result" })).toContainText("Created seen-value set account_emails");
});

test("a changed submission after a failure gets a new key; reused and invalid keys are explained", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const ingestion = await mockIngestion(page);
  await page.goto("/statistical-definitions");
  await page.getByRole("button", { name: "New profile" }).click();
  const form = page.getByRole("form", { name: "Create a profile" });
  await form.getByRole("textbox", { name: "Profile name" }).fill("merchant_spend");
  await form.getByRole("combobox", { name: "Profile table" }).selectOption("transactions");
  await form.getByRole("combobox", { name: "Profile entity field" }).selectOption("merchant_id");
  await form.getByRole("combobox", { name: "Profile time field" }).selectOption("created_at");
  await form.getByRole("combobox", { name: "Profile value field" }).selectOption("amount");

  ingestion.control.abortNextCreateResponse = true;
  const first = createRequest(page, "/profiles");
  await form.getByRole("button", { name: "Create profile" }).click();
  const firstKey = (await first).headers()["idempotency-key"];
  await expect(form.getByRole("alert")).toBeVisible();

  // The user changes the submission: it is a different request, so it gets a different key.
  await form.getByRole("textbox", { name: "Hourly window days" }).fill("14");
  ingestion.control.forceNext = { status: 409, code: "idempotency_key_reused", error: "idempotency key was used for a different request" };
  const changed = createRequest(page, "/profiles");
  await form.getByRole("button", { name: "Create profile" }).click();
  const changedKey = (await changed).headers()["idempotency-key"];
  expect(changedKey).not.toBe(firstKey);
  await expect(form.getByRole("alert")).toContainText("Nothing was created: this submission's retry key was already used for a different request. Submit again to send it as a new submission.");

  // A definite refusal ends the submission: the next attempt uses a fresh key.
  ingestion.control.forceNext = { status: 400, code: "invalid_idempotency_key", error: "Idempotency-Key must be 1-255 printable ASCII characters" };
  const refused = createRequest(page, "/profiles");
  await form.getByRole("button", { name: "Create profile" }).click();
  const refusedKey = (await refused).headers()["idempotency-key"];
  expect(refusedKey).not.toBe(changedKey);
  await expect(form.getByRole("alert")).toContainText("Nothing was created: the server refused the submission's retry key");

  const accepted = createRequest(page, "/profiles");
  await form.getByRole("button", { name: "Create profile" }).click();
  expect((await accepted).headers()["idempotency-key"]).not.toBe(refusedKey);
  // The profile the lost response created under the first key is the same name, so the new submission is a name conflict.
  await expect(form.getByRole("alert")).toContainText("Not created: profile merchant_spend already exists");
});

test("profiles show their rollup backfill progress", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await mockIngestion(page, {
    backfills: {
      product_amount: { run_id: "b1000000-0000-4000-8000-000000000001", started_at: "2026-12-04T08:00:00Z", updated_at: "2026-12-04T08:20:00Z", completed_at: null, rows_scanned: 4200, rows_estimate: 10000, chunks: 5 },
      merchant_amount: { run_id: "b1000000-0000-4000-8000-000000000002", started_at: "2026-12-01T08:00:00Z", updated_at: "2026-12-01T09:00:00Z", completed_at: "2026-12-01T09:00:00Z", rows_scanned: 125000, rows_estimate: 120000, chunks: 13 },
    },
  });
  await page.goto("/statistical-definitions");
  const product = page.getByRole("listitem", { name: "Profile product_amount" });
  await expect(product.getByRole("progressbar", { name: "Backfill progress of product_amount" })).toHaveAttribute("value", "0.42");
  await expect(product).toContainText("about 42%");
  await expect(product).toContainText("4,200 rows scanned of about 10,000 in 5 chunks");
  // A completed run reports its own count; rows_scanned may exceed the planner's estimate.
  const merchant = page.getByRole("listitem", { name: "Profile merchant_amount" });
  await merchant.getByRole("button", { name: "merchant_amount" }).click();
  await expect(merchant).toContainText("125,000 rows scanned in 13 chunks");
  await expect(merchant.getByRole("progressbar")).toHaveCount(0);
});
