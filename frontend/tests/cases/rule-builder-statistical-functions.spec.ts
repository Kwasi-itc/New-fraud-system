import { expect, test, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";
import { formatLookback, lookbackError, parseLookback } from "../../src/lib/statistical-functions";

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const rule = "77777777-7777-4777-8777-777777777777";
const payload = (field: string) => ({ name: "Payload", children: [{ constant: field }] });
const savedPayload = (field: string) => ({ function: "Payload", children: [{ constant: field }] });
const operators = ["eq", "neq", "gt", "gte", "lt", "lte", "in", "IsNotInList", "IsEmpty", "IsNotEmpty"];
const statistical = ["profile_stat", "z_score", "percentile_rank", "ratio_to_baseline", "is_novel", "time_of_day_rarity"];
const rollup = (table: string, status: string, valueType = "float") => ({ id: `${table}-${status}`, table_name: table, group_field: "merchant_id", time_field: "created_at", value_field: "amount", value_type: valueType, status });
const profiles = [
  { profile: { definition_id: "p1", name: "merchant_amount", scope: "entity", value_window_days: 90, hourly_window_days: 28, min_samples: 30 }, rollup: rollup("transactions", "ready") },
  { profile: { definition_id: "p1-peer", name: "merchant_amount", scope: "peer_group", value_window_days: 90, hourly_window_days: 28, min_samples: 30 }, rollup: rollup("transactions", "ready") },
  { profile: { definition_id: "p2", name: "card_amount", scope: "entity", value_window_days: 90, hourly_window_days: 28, min_samples: 30 }, rollup: rollup("transactions", "backfilling") },
  { profile: { definition_id: "p3", name: "customer_logins", scope: "entity", value_window_days: 90, hourly_window_days: 28, min_samples: 30 }, rollup: rollup("logins", "ready") },
  { profile: { definition_id: "p4", name: "merchant_volume", scope: "entity", value_window_days: 90, hourly_window_days: 28, min_samples: 30 }, rollup: rollup("transactions", "ready", "lookup_count") },
];
const seenValueSets = [
  { id: "s1", name: "account_devices", table_name: "transactions", entity_field: "account_id", value_field: "device_id", cardinality_cap: 1000, retention_days: 400, status: "active", coverage_start_at: "2026-01-01T00:00:00Z" },
  { id: "s2", name: "old_devices", table_name: "transactions", entity_field: "account_id", value_field: "device_id", cardinality_cap: 1000, retention_days: 400, status: "disabled", coverage_start_at: "2026-01-01T00:00:00Z" },
];
const hourlySpend = { function: "Aggregator", named_children: { tableName: { constant: "transactions" }, fieldName: { constant: "amount" }, aggregator: { constant: "SUM" }, label: { constant: "Hourly spend" } } };

type Options = { formula?: unknown; functions?: string[] };

async function openRule(page: Page, options: Options = {}) {
  const saved: unknown[] = [];
  const functions = options.functions ?? [...operators, ...statistical];
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/ingestion/tenants/*/profiles", route => route.fulfill({ json: { definitions: profiles } }));
  await page.route("**/api/ingestion/tenants/*/seen-value-sets", route => route.fulfill({ json: { definitions: seenValueSets } }));
  await page.route("**/api/decisions/**", route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    let json: unknown = {};
    if (request.method() === "PUT" && path.endsWith(`/rules/${rule}`)) {
      const body = request.postDataJSON();
      saved.push(body.formula);
      json = { rule: { id: rule, iteration_id: iteration, ...body } };
    } else if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: null } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: iteration, scenario_id: scenario, version: 1, status: "draft", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Baseline", description: "", stable_rule_id: "baseline", rule_group: "", display_order: 1, formula: options.formula ?? { constant: true }, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: catalogue(functions) };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [payload("amount"), payload("device_id"), payload("created_at")], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/validate")) json = { validation: { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
  await expect(page.getByText("Settings", { exact: true })).toBeVisible();
  return saved;
}

async function openStatisticalFunctions(page: Page, operand: RegExp = /Select an operand/) {
  await page.getByRole("button", { name: operand }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await page.getByRole("button", { name: /^Statistical baselines/ }).click();
}

async function pickField(dialog: ReturnType<Page["getByRole"]>, field: string) {
  await dialog.getByRole("button", { name: "Select a field or variable..." }).click();
  await dialog.getByRole("button", { name: /^Fields/ }).click();
  await dialog.getByRole("button", { name: /^From transactions/ }).click();
  await dialog.getByRole("button", { name: new RegExp(`^${field}`) }).click();
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("z_score offers only ready profiles of the trigger object and saves named constants", async ({ page }) => {
  const saved = await openRule(page);
  await openStatisticalFunctions(page);
  await page.getByRole("button", { name: /^Z-score against baseline/ }).click();
  const dialog = page.getByRole("dialog", { name: "Z-score against baseline" });
  await expect(dialog.getByRole("alert")).toContainText("Select the value.");
  await pickField(dialog, "amount");
  const profile = dialog.getByLabel("Profile");
  // Definitions are managed in their own workspace, opened beside the rule.
  const manage = dialog.getByRole("link", { name: /^Manage profiles/ });
  await expect(manage).toHaveAttribute("href", "/statistical-definitions#profiles");
  await expect(manage).toHaveAttribute("target", "_blank");
  await expect(profile.locator("option", { hasText: "card_amount — backfilling" })).toHaveAttribute("disabled", "");
  await expect(profile.locator("option", { hasText: "customer_logins — profiles logins, not transactions" })).toHaveAttribute("disabled", "");
  await expect(profile.locator("option", { hasText: "merchant_volume — count-only profile" })).toHaveAttribute("disabled", "");
  await expect(profile.locator("option", { hasText: "merchant_amount · peer-group fallback" })).not.toHaveAttribute("disabled", "");
  await profile.selectOption("merchant_amount");
  await expect(dialog.getByRole("alert")).toHaveCount(0);
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByText("z-score of amount vs merchant_amount")).toBeVisible();
  await page.getByRole("button", { name: "...", exact: true }).click();
  await page.getByRole("button", { name: ">=", exact: true }).click();
  await page.getByRole("button", { name: "Select an operand..." }).click();
  await page.getByPlaceholder("Select or create an operand").fill("3");
  await page.getByRole("button", { name: /^3 Number/ }).click();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual({
    function: "gte",
    children: [
      { function: "z_score", named_children: { profile: { constant: "merchant_amount" }, value: savedPayload("amount") } },
      { constant: 3 },
    ],
  });
});

test("is_novel validates the lookback, defaults to 'is true' and reloads for editing", async ({ page }) => {
  const saved = await openRule(page);
  await openStatisticalFunctions(page);
  await page.getByRole("button", { name: /^Is new for entity/ }).click();
  const dialog = page.getByRole("dialog", { name: "Is new for entity" });
  await pickField(dialog, "device_id");
  await expect(dialog.getByLabel("Seen-value set").locator("option", { hasText: "old_devices" })).toHaveAttribute("disabled", "");
  await expect(dialog.getByRole("link", { name: /^Manage seen-value sets/ })).toHaveAttribute("href", "/statistical-definitions#seen-value-sets");
  await dialog.getByLabel("Seen-value set").selectOption("account_devices");
  await dialog.getByLabel("Lookback", { exact: true }).fill("1096");
  await expect(dialog.getByRole("alert")).toContainText("at most 1095 days");
  await dialog.getByLabel("Lookback", { exact: true }).fill("401");
  await expect(dialog.getByRole("alert")).toContainText("exceeds the set's 400-day retention");
  await dialog.getByLabel("Lookback", { exact: true }).fill("48");
  await dialog.getByLabel("Lookback unit").selectOption("hours");
  await expect(dialog).toContainText("Saved as 48h");
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByText("device_id is new for account_devices in 48 hours")).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  const novel = { function: "is_novel", named_children: { set: { constant: "account_devices" }, value: savedPayload("device_id"), lookback: { constant: "48h" } } };
  expect(saved[0]).toEqual({ function: "eq", children: [novel, { constant: true }] });

  // Reload the saved rule: the function is recognised and its constants are editable.
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { formula: saved[0] });
  await expect(page.getByText("device_id is new for account_devices in 48 hours")).toBeVisible();
  await openStatisticalFunctions(page, /device_id is new for/);
  await page.getByRole("button", { name: /^Edit is new for entity/ }).click();
  const edit = page.getByRole("dialog", { name: "Is new for entity" });
  await expect(edit.getByLabel("Seen-value set")).toHaveValue("account_devices");
  await expect(edit.getByLabel("Lookback", { exact: true })).toHaveValue("48");
  await expect(edit.getByLabel("Lookback unit")).toHaveValue("hours");
  await expect(edit.getByRole("button", { name: "Select a field or variable..." })).toHaveCount(0);
});

test("ratio_to_baseline takes an existing aggregate as numerator", async ({ page }) => {
  const saved = await openRule(page, { formula: { function: "gt", children: [hourlySpend, { constant: 2 }] } });
  await expect(page.getByRole("button", { name: /Sum amount/ }).first()).toBeVisible();
  await openStatisticalFunctions(page, /Sum amount/);
  await page.getByRole("button", { name: /^Ratio to baseline/ }).click();
  const dialog = page.getByRole("dialog", { name: "Ratio to baseline" });
  await dialog.getByRole("button", { name: "Select a field or variable..." }).click();
  await dialog.getByRole("button", { name: /^Variables/ }).click();
  await dialog.getByRole("button", { name: /^Sum amount/ }).click();
  await dialog.getByLabel("Profile").selectOption("merchant_amount");
  const stat = dialog.getByLabel("Statistic");
  await expect(stat).toHaveValue("hourly_sum_p99");
  // Only stable location statistics are offered as a denominator.
  await expect(stat.locator("option", { hasText: "variance" })).toHaveCount(0);
  await expect(stat.locator("option", { hasText: "sample_count" })).toHaveCount(0);
  await expect(stat.locator("option", { hasText: "· p01" })).toHaveCount(0);
  await expect(stat.locator("option", { hasText: "· min" })).toHaveCount(0);
  await expect(stat.locator("option", { hasText: "· p75" })).toHaveCount(1);
  await stat.selectOption("p95");
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByText("Sum amount on transactions ÷ p95 of merchant_amount")).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual({
    function: "gt",
    children: [
      { function: "ratio_to_baseline", named_children: { profile: { constant: "merchant_amount" }, stat: { constant: "p95" }, aggregate: hourlySpend } },
      { constant: 2 },
    ],
  });
});

test("saved statistics unknown to this client are kept and statistical functions are gated on the catalogue", async ({ page }) => {
  const formula = { function: "gt", children: [{ function: "profile_stat", named_children: { profile: { constant: "merchant_amount" }, stat: { constant: "p999" } } }, { constant: 10 }] };
  await openRule(page, { formula });
  await expect(page.getByText("p999 of merchant_amount profile")).toBeVisible();
  await openStatisticalFunctions(page, /p999 of merchant_amount/);
  await page.getByRole("button", { name: /^Edit profile statistic/ }).click();
  const dialog = page.getByRole("dialog", { name: "Profile statistic" });
  await expect(dialog.getByLabel("Statistic")).toHaveValue("p999");
  await expect(dialog.getByLabel("Statistic").locator("option:checked")).toHaveText("p999 (saved)");
  await dialog.getByRole("button", { name: "Cancel" }).click();

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { functions: operators });
  await page.getByRole("button", { name: "Select an operand..." }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await expect(page.getByRole("button", { name: /^Date and platform/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Statistical baselines/ })).toHaveCount(0);
});

test("lookback serialisation accepts the backend's day and hour formats", () => {
  expect(parseLookback("P30D")).toEqual({ amount: 30, unit: "days" });
  expect(parseLookback("720h")).toEqual({ amount: 720, unit: "hours" });
  expect(parseLookback("PT36H")).toBeNull();
  expect(formatLookback(30, "days")).toBe("P30D");
  expect(formatLookback(36, "hours")).toBe("36h");
  expect(lookbackError(1095, "days", 1095)).toBeNull();
  expect(lookbackError(26281, "hours", 1095)).toContain("1095");
  // Without a published limit the server is left to validate the upper bound.
  expect(lookbackError(26281, "hours", null)).toBeNull();
  expect(lookbackError(0, "days", 1095)).not.toBeNull();
});

test("the profile picker follows next_cursor instead of silently truncating the list", async ({ page }) => {
  await openRule(page);
  // Registered after openRule's routes, so it answers first: two keyset pages.
  const cursors: Array<string | null> = [];
  await page.route("**/api/ingestion/tenants/*/profiles*", route => {
    const cursor = new URL(route.request().url()).searchParams.get("cursor");
    cursors.push(cursor);
    return route.fulfill({ json: cursor === null ? { definitions: profiles.slice(0, 2), next_cursor: "opaque-1" } : { definitions: profiles.slice(2), next_cursor: null } });
  });
  await openStatisticalFunctions(page);
  await page.getByRole("button", { name: /^Z-score against baseline/ }).click();
  const dialog = page.getByRole("dialog", { name: "Z-score against baseline" });
  const profile = dialog.getByLabel("Profile");
  await expect(profile.locator("option", { hasText: "merchant_amount" })).toHaveCount(1);
  await expect(profile.locator("option", { hasText: "card_amount" })).toHaveCount(0);
  const more = dialog.getByRole("group", { name: "More definitions" });
  await expect(more).toContainText("More profiles exist than are listed below");
  await more.getByRole("button", { name: "Load more profiles" }).click();
  await expect(profile.locator("option", { hasText: "card_amount — backfilling" })).toHaveCount(1);
  await expect(more).toHaveCount(0);
  expect(cursors).toEqual([null, "opaque-1"]);
});
