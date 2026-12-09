import { expect, test, type Page } from "@playwright/test";
import { catalogue, catalogueEntries, allFeatures } from "./rule-catalogue-fixture";
import { allowedValues, availableFunctionNames, catalogueFromList, constantConstraintError, isFunctionAvailable, parseTenantFeatures, presentAllowedValues } from "../../src/lib/rule-catalogue";
import type { RuleFunction } from "../../src/lib/decision-engine-api";

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const rule = "77777777-7777-4777-8777-777777777777";
const payload = (field: string) => ({ name: "Payload", children: [{ constant: field }] });
const operators = ["eq", "neq", "gt", "gte", "lt", "lte"];
const statistical = ["profile_stat", "z_score", "percentile_rank", "ratio_to_baseline", "is_novel", "time_of_day_rarity"];
const profiles = [{ profile: { definition_id: "p1", name: "merchant_amount", scope: "entity", value_window_days: 90, hourly_window_days: 28, min_samples: 30 }, rollup: { id: "r1", table_name: "transactions", group_field: "merchant_id", time_field: "created_at", value_field: "amount", value_type: "float", status: "ready" } }];
const seenValueSets = [{ id: "s1", name: "account_devices", table_name: "transactions", entity_field: "account_id", value_field: "device_id", cardinality_cap: 1000, retention_days: 1000, status: "active", coverage_start_at: "2026-01-01T00:00:00Z" }];

type Options = { functions?: unknown[]; features?: unknown; featuresStatus?: number };

async function openRule(page: Page, options: Options = {}) {
  const featureReads: string[] = [];
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/ingestion/tenants/*/profiles", route => route.fulfill({ json: { definitions: profiles } }));
  await page.route("**/api/ingestion/tenants/*/seen-value-sets", route => route.fulfill({ json: { definitions: seenValueSets } }));
  await page.route("**/api/decisions/**", route => {
    const path = new URL(route.request().url()).pathname;
    let json: unknown = {};
    if (path.endsWith(`/tenants/${tenant}/features`)) {
      featureReads.push(path);
      return options.featuresStatus ? route.fulfill({ status: options.featuresStatus, json: { error: { message: "unavailable" } } }) : route.fulfill({ json: options.features ?? { features: allFeatures } });
    }
    if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: null } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: iteration, scenario_id: scenario, version: 1, status: "draft", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Baseline", description: "", stable_rule_id: "baseline", rule_group: "", display_order: 1, formula: { constant: true }, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: options.functions ?? catalogue([...operators, ...statistical, "anomaly_score"]) };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [payload("amount"), payload("device_id")], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/validate")) json = { validation: { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
  await expect(page.getByText("Settings", { exact: true })).toBeVisible();
  return featureReads;
}

async function openFunctions(page: Page) {
  await page.getByRole("button", { name: /Select an operand/ }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("catalogue helpers read allowed values, constraints and features", () => {
  const entries = catalogueFromList(catalogue(["profile_stat", "matches_pattern", "has_risk_signal", "anomaly_score", "eq"]) as unknown as RuleFunction[]);
  expect(allowedValues(entries, "profile_stat", "stat")).toContain("hourly_sum_p99");
  expect(allowedValues(entries, "eq", "stat")).toBeNull();
  expect(constantConstraintError(entries, "matches_pattern", "pattern", "a".repeat(513), "Pattern")).toBe("Pattern must be at most 512 bytes.");
  expect(constantConstraintError(entries, "matches_pattern", "pattern", "é".repeat(256), "Pattern")).toBeNull();
  expect(constantConstraintError(entries, "matches_pattern", "pattern", "é".repeat(257), "Pattern")).not.toBeNull();
  expect(constantConstraintError(entries, "has_risk_signal", "signal", "Bad", "Signal name")).toContain("^[a-z0-9][a-z0-9_.:-]{0,99}$");
  // An unknown pattern is shown as published rather than paraphrased.
  const custom = catalogueFromList([{ ...catalogue(["anomaly_score"])[0], arguments: [{ name: "alias", kind: "string", required: true, description: "", constraints: { pattern: "^x+$" } }] }] as unknown as RuleFunction[]);
  expect(constantConstraintError(custom, "anomaly_score", "alias", "y", "The alias name")).toBe("The alias name must match ^x+$.");
  // Labels are presentation only: unknown values stay selectable under their raw name; labelled values the catalogue omits are dropped.
  const presented = presentAllowedValues(["p50", "p999"], new Map([["p50", { label: "Median" }], ["p01", { label: "1st" }]]));
  expect(presented.map(item => [item.value, item.label])).toEqual([["p50", "Median"], ["p999", "p999"]]);
  // Feature gating: off hides, unknown (failed read) fails open, functions without requires_feature are unaffected.
  expect(isFunctionAvailable(entries, { ...allFeatures, anomaly_scoring: false }, "anomaly_score")).toBe(false);
  expect(isFunctionAvailable(entries, null, "anomaly_score")).toBe(true);
  expect(isFunctionAvailable(entries, { ...allFeatures, statistical_functions: false }, "eq")).toBe(true);
  expect([...availableFunctionNames(entries, { ...allFeatures, statistical_functions: false })]).not.toContain("profile_stat");
  expect(() => parseTenantFeatures({ features: { ...allFeatures, geoip: "yes" } })).toThrow();
  expect(parseTenantFeatures({ features: allFeatures })).toEqual(allFeatures);
});

test("the statistic list and lookback limit follow the catalogue, including values this client has no label for", async ({ page }) => {
  const profileStat = { ...catalogue(["profile_stat"])[0], arguments: [(catalogueEntries.profile_stat.arguments as unknown[])[0], { name: "stat", kind: "string", required: true, description: "", value_kind: "constant", allowed_values: ["mean", "p50", "p999"] }] };
  const isNovel = { ...catalogue(["is_novel"])[0], arguments: [...(catalogueEntries.is_novel.arguments as Array<Record<string, unknown>>).slice(0, 2), { name: "lookback", kind: "string", required: true, description: "", value_kind: "constant", constraints: { format: "duration", max_duration_seconds: 400 * 86400 } }] };
  await openRule(page, { functions: [...catalogue(operators), profileStat, isNovel] });
  await openFunctions(page);
  await page.getByRole("button", { name: /^Statistical baselines/ }).click();
  await page.getByRole("button", { name: /^Profile statistic/ }).click();
  const dialog = page.getByRole("dialog", { name: "Profile statistic" });
  const stat = dialog.getByLabel("Statistic");
  await expect(stat.locator("option")).toHaveText(["Select a statistic", "Mean (winsorized) · mean", "Median (p50) · p50", "p999"]);
  await stat.selectOption("p999");
  await dialog.getByLabel("Profile").selectOption("merchant_amount");
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByText("p999 of merchant_amount profile")).toBeVisible();

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { functions: [...catalogue(operators), profileStat, isNovel] });
  await openFunctions(page);
  await page.getByRole("button", { name: /^Statistical baselines/ }).click();
  await page.getByRole("button", { name: /^Is new for entity/ }).click();
  const novel = page.getByRole("dialog", { name: "Is new for entity" });
  await novel.getByLabel("Lookback", { exact: true }).fill("401");
  await expect(novel.getByRole("alert")).toContainText("at most 400 days");
  await expect(novel).toContainText("At most 400 days.");
});

test("functions whose deployment feature is off are not offered; a failed features read fails open", async ({ page }) => {
  const reads = await openRule(page, { features: { features: { ...allFeatures, statistical_functions: false, anomaly_scoring: false } } });
  await openFunctions(page);
  await expect(page.getByRole("button", { name: /^Date and platform/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Statistical baselines/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: /^Anomaly models/ })).toHaveCount(0);
  expect(reads.length).toBeGreaterThan(0);

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { featuresStatus: 503 });
  await openFunctions(page);
  await expect(page.getByRole("button", { name: /^Statistical baselines/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Anomaly models/ })).toBeVisible();
});

test("navigation hides Models and Monitors only when the capability is held and the feature is off", async ({ page, context, request }) => {
  await context.clearCookies();
  await context.addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/" }]);
  const navigation = page.getByRole("navigation", { name: "Product navigation" });
  await page.goto("/dashboard");
  await expect(navigation.getByRole("link", { name: "Models", exact: true })).toBeVisible();
  await expect(navigation.getByRole("link", { name: "Monitors", exact: true })).toBeVisible();

  await request.get("http://127.0.0.1:3199/fixture/features?monitors=false&anomaly_scoring=false");
  await page.goto("/dashboard");
  await expect(navigation.getByRole("link", { name: "Statistical definitions", exact: true })).toBeVisible();
  await expect(navigation.getByRole("link", { name: "Models", exact: true })).toHaveCount(0);
  await expect(navigation.getByRole("link", { name: "Monitors", exact: true })).toHaveCount(0);

  // A failing features read falls back to capability gating.
  await request.get("http://127.0.0.1:3199/fixture/features?fail=503");
  await page.goto("/dashboard");
  await expect(navigation.getByRole("link", { name: "Models", exact: true })).toBeVisible();
  await expect(navigation.getByRole("link", { name: "Monitors", exact: true })).toBeVisible();

  // Without the capability the section stays hidden whatever the feature says.
  await request.get("http://127.0.0.1:3199/fixture/features?fail=0&monitors=true&anomaly_scoring=true");
  await context.clearCookies();
  await context.addCookies([{ name: "case_test_session", value: "fixture-analyst", domain: "127.0.0.1", path: "/" }]);
  await page.goto("/dashboard");
  await expect(navigation).toBeVisible();
  await expect(navigation.getByRole("link", { name: "Monitors", exact: true })).toHaveCount(0);
  await expect(navigation.getByRole("link", { name: "Models", exact: true })).toHaveCount(0);
});

test("the features read goes through the same-origin BFF and requires scenarios:read", async ({ page, context }) => {
  await context.clearCookies();
  await context.addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/" }]);
  await page.goto("/dashboard");
  const ok = await page.request.get(`/api/decisions/tenants/${tenant}/features`);
  expect(ok.status()).toBe(200);
  expect(await ok.json()).toEqual({ features: allFeatures });
  const foreign = await page.request.get("/api/decisions/tenants/22222222-2222-4222-8222-222222222222/features");
  expect(foreign.status()).toBe(403);
});
