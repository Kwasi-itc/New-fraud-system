import { expect, test, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";
import { aggregatorChoices, timestampPartChoices } from "../../src/lib/rule-choices";
import { catalogueFromList } from "../../src/lib/rule-catalogue";
import type { RuleFunction } from "../../src/lib/decision-engine-api";

// The Aggregator `aggregator` and TimestampExtract `part` choices come from the
// decision engine catalogue (allowed_values). When the catalogue read fails the
// editors fall back to free text and the engine's validation decides.

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const rule = "77777777-7777-4777-8777-777777777777";
const payload = (field: string) => ({ name: "Payload", children: [{ constant: field }] });
const operators = ["eq", "neq", "gt", "gte", "lt", "lte", "in", "IsNotInList", "IsEmpty", "IsNotEmpty"];
const field = (name: string, data_type: string) => ({ id: `f-${name}`, name, description: "", data_type, nullable: true, is_enum: false, is_unique: false, archived: false, enum_values: [] });
const dataModel = { data_model: { revision_id: "rev-7", tables: { transactions: { id: "t-transactions", name: "transactions", description: "", fields: { amount: field("amount", "float"), created_at: field("created_at", "timestamp") }, links_to_single: {}, navigation_options: [] } }, pivots: [] } };

type Options = { functions?: Array<Record<string, unknown>> | "fail" };

async function openRule(page: Page, options: Options = {}) {
  const saved: unknown[] = [];
  await page.route("**/api/data-model/**", route => route.fulfill({ json: dataModel }));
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
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Timing", description: "", stable_rule_id: "timing", rule_group: "", display_order: 1, formula: { constant: true }, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) {
      if (options.functions === "fail") return route.fulfill({ status: 503, json: { error: { code: "unavailable", message: "The catalogue is unavailable." } } });
      json = { rule_functions: options.functions ?? catalogue([...operators, "Aggregator", "TimestampExtract"]) };
    } else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [payload("amount"), payload("created_at")], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/validate")) json = { validation: { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
  await expect(page.getByText("Settings", { exact: true })).toBeVisible();
  return saved;
}

async function openFunctions(page: Page, group: RegExp) {
  await page.getByRole("button", { name: /Select an operand/ }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await page.getByRole("button", { name: group }).click();
}

async function pickTimestampSource(page: Page) {
  await page.getByRole("button", { name: /^Timestamp source/ }).first().click();
  await page.getByRole("searchbox", { name: "Search timestamp fields or time functions" }).or(page.getByRole("textbox", { name: "Search timestamp fields or time functions" })).fill("created_at");
  await page.getByRole("button", { name: /created_at/ }).last().click();
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("choices follow the catalogue's allowed values and keep unknown values under their raw name", () => {
  const list = (entries: Array<Record<string, unknown>>) => catalogueFromList(entries as unknown as RuleFunction[]);
  const published = list(catalogue(["Aggregator", "TimestampExtract"]));
  expect(aggregatorChoices(published)?.map((item) => item.value)).toEqual(["AVG", "COUNT", "COUNT_DISTINCT", "MAX", "MIN", "SUM", "STDDEV", "PCTILE", "MEDIAN"]);
  expect(timestampPartChoices(published)?.map((item) => item.label)).toEqual(["Year", "Month", "Day of month", "Day of week", "Hour"]);
  // A value the client has no label for is offered as it is; one the catalogue drops is not offered.
  const changed = list([{ name: "TimestampExtract", arguments: [{ name: "part", allowed_values: ["hour", "minute"], constraints: { case_insensitive: true } }] }]);
  expect(timestampPartChoices(changed)).toEqual([{ value: "hour", label: "Hour", helper: undefined, known: true }, { value: "minute", label: "minute", helper: undefined, known: false }]);
  // Without published values (an older engine, or a failed read) there is no list: the editors take free text.
  expect(aggregatorChoices(list([{ name: "Aggregator", arguments: [] }]))).toBeNull();
  expect(timestampPartChoices(undefined)).toBeNull();
});

test("TimestampExtract parts come from the catalogue and a part it no longer lists is refused", async ({ page }) => {
  const entries = catalogue([...operators, "Aggregator", "TimestampExtract"]).map((entry) => entry.name !== "TimestampExtract" ? entry : {
    ...entry,
    arguments: [{ name: "timestamp", kind: "timestamp", required: true, description: "Timestamp." }, { name: "part", kind: "string", required: true, description: "Part.", value_kind: "constant", allowed_values: ["year", "month", "day_of_week", "hour", "minute"], constraints: { case_insensitive: true } }],
  });
  await openRule(page, { functions: entries });
  await openFunctions(page, /^Date and platform/);
  await page.getByRole("button", { name: /^Extract time part/ }).click();
  await expect(page.getByRole("heading", { name: "Create timestamp extract" })).toBeVisible();
  const part = page.getByRole("combobox", { name: "Time part" });
  // day_of_month is not published here, so it is not offered; minute has no label and keeps its name.
  await expect(part.locator("option")).toHaveText(["Year", "Month", "Day of week", "Hour", "minute"]);
  await expect(part).toHaveValue("hour");
  await part.selectOption("day_of_week");
  await pickTimestampSource(page);
  await page.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByRole("heading", { name: "Create timestamp extract" })).toHaveCount(0);
  // The default part of a new draft is refused when the catalogue does not list it.
  const withoutHour = entries.map((entry) => entry.name !== "TimestampExtract" ? entry : { ...entry, arguments: [{ name: "timestamp", kind: "timestamp", required: true, description: "Timestamp." }, { name: "part", kind: "string", required: true, description: "Part.", value_kind: "constant", allowed_values: ["year", "month"] }] });
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { functions: withoutHour });
  await openFunctions(page, /^Date and platform/);
  await page.getByRole("button", { name: /^Extract time part/ }).click();
  await expect(page.getByRole("combobox", { name: "Time part" }).locator("option")).toHaveText(["hour (not accepted)", "Year", "Month"]);
  await pickTimestampSource(page);
  await expect(page.getByRole("alert").filter({ hasText: "hour is not a time part the decision engine accepts." })).toBeVisible();
  await expect(page.getByRole("button", { name: "Save function" })).toBeDisabled();
  await page.getByRole("combobox", { name: "Time part" }).selectOption("month");
  await expect(page.getByRole("button", { name: "Save function" })).toBeEnabled();
});

test("aggregators come from the catalogue; without it the name is typed and the engine decides", async ({ page }) => {
  await openRule(page);
  await openFunctions(page, /^Create a variable/);
  // Catalogue order is replaced by the presentation order; every published aggregator is offered.
  for (const label of ["Average", "Count", "Count distinct", "Max", "Min", "Sum", "Standard deviation", "Percentile", "Median"]) {
    await expect(page.getByRole("button", { name: new RegExp(`^${label}`) }).first()).toBeVisible();
  }
  await page.getByRole("button", { name: /^Percentile/ }).first().click();
  await expect(page.getByRole("heading", { name: "Create a variable" })).toBeVisible();
  const select = page.getByRole("combobox", { name: "Aggregation function" });
  await expect(select).toHaveValue("PCTILE");
  await expect(page.getByText("Requires a percentile value")).toBeVisible();
  await expect(select.locator("option")).toHaveCount(9);
  await page.getByRole("button", { name: "Close create variable modal" }).click();

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { functions: "fail" });
  await openFunctions(page, /^Create a variable/);
  await page.getByRole("button", { name: /^Aggregation/ }).first().click();
  const typed = page.getByRole("textbox", { name: "Aggregation function" });
  await expect(typed).toHaveValue("");
  await expect(page.getByText("The function list could not be loaded; enter an aggregator name.")).toBeVisible();
  await typed.fill("pctile");
  // Typed names are upper-cased, as the catalogue publishes them.
  await expect(typed).toHaveValue("PCTILE");
  // PCTILE is compared case-insensitively, as the engine does: the percentile input appears.
  await expect(page.getByText("Percentile", { exact: true })).toBeVisible();
});

test("without the catalogue the time part is typed", async ({ page }) => {
  await openRule(page, { functions: "fail" });
  await openFunctions(page, /^Date and platform/);
  await page.getByRole("button", { name: /^Extract time part/ }).click();
  const typed = page.getByRole("textbox", { name: "Time part" });
  await expect(typed).toHaveValue("hour");
  await expect(page.getByText("The part list could not be loaded; enter a part name.")).toBeVisible();
  await typed.fill("");
  await pickTimestampSource(page);
  await expect(page.getByRole("alert").filter({ hasText: "Choose a time part." })).toBeVisible();
  await typed.fill("week");
  // The engine validates a typed part; the client does not keep its own list.
  await expect(page.getByRole("button", { name: "Save function" })).toBeEnabled();
});
