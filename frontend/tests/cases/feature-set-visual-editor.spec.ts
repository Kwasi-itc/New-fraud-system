import { expect, test, type Locator, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";
import { catalogueFromList } from "../../src/lib/rule-catalogue";
import { compileExpressionTree, parseExpressionTree } from "../../src/lib/expression-tree";
import { FEATURE_SCOPE, featureEncoding, splitFeatureSetErrors } from "../../src/lib/feature-expression";
import type { RuleFunction } from "../../src/lib/decision-engine-api";

// The visual feature-expression editor of anomaly feature sets, against
// anomaly-fixture.mjs through the real BFF proxy (feature-set versions) with
// the catalogue and data model mocked.

const featureSet = "a1000000-0000-4000-8000-000000000001";
const functions = catalogue(["lower", "IPASN", "IPASOrg", "z_score", "is_novel", "eq"]);
const lib = catalogueFromList(functions as unknown as RuleFunction[]);
const payload = (field: string) => ({ function: "Payload", children: [{ constant: field }] });

test("feature expressions round-trip through the tree; engine problems are attributed to their feature", () => {
  for (const ast of [payload("amount"), { function: "IPASN", children: [payload("ip_address")] }, { function: "lower", children: [payload("channel")] }]) {
    const tree = parseExpressionTree(ast, lib, FEATURE_SCOPE);
    expect(tree, JSON.stringify(ast)).not.toBeNull();
    expect(compileExpressionTree(tree!)).toEqual(ast);
  }
  // Named arguments (statistical baselines, Aggregators) stay JSON.
  expect(parseExpressionTree({ function: "z_score", named_children: { value: payload("amount"), profile: { constant: "p" } } }, lib, FEATURE_SCOPE)).toBeNull();

  const split = splitFeatureSetErrors('feature set is invalid: feature "a": kind numeric needs a number expression, got string; feature "b": unknown field x; a feature set may use at most 8 Aggregator nodes (has 9)');
  expect(split.byFeature.get("a")).toEqual(["kind numeric needs a number expression, got string"]);
  expect(split.byFeature.get("b")).toEqual(["unknown field x"]);
  expect(split.general).toEqual(["a feature set may use at most 8 Aggregator nodes (has 9)"]);
  expect(splitFeatureSetErrors("name bound to another object type")).toEqual({ byFeature: new Map(), general: ["name bound to another object type"] });

  expect(featureEncoding({ name: "channel", kind: "categorical", categories: ["web", "mobile"] }).text).toBe("the category's position (web → 0, mobile → 1); any other value → 2; missing → 0 (no impute value set)");
  expect(featureEncoding({ name: "amount", kind: "numeric", null_policy: { impute: -1, missing_indicator: true } })).toEqual({ inputs: ["amount", "amount__missing"], text: "the number itself; missing → -1; amount__missing is 1 when missing, else 0" });
});

async function setup(page: Page) {
  await page.context().addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/" }]);
  await page.route("**/rule-functions*", route => route.fulfill({ json: { rule_functions: functions } }));
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: { t1: { name: "transactions", fields: {
    f1: { name: "amount", data_type: "float", archived: false },
    f2: { name: "channel", data_type: "string", archived: false },
    f3: { name: "ip_address", data_type: "ip_address", archived: false },
  } } } } } }));
}

async function pick(slot: Locator, search: string, option: RegExp) {
  await slot.getByRole("button").first().click();
  await slot.getByPlaceholder("Search fields and functions, or type a value").fill(search);
  await slot.getByRole("button", { name: option }).first().click();
}

test.beforeEach(async ({ request }) => {
  await request.get("http://127.0.0.1:3199/reset");
});

test("saved features open visually with their encodings; a new feature is built visually and survives the JSON round-trip", async ({ page }) => {
  await setup(page);
  await page.goto(`/models/feature-sets/${featureSet}`);
  await page.getByRole("button", { name: "New version" }).click();
  const form = page.getByRole("form", { name: "New feature set version" });
  await expect(form.getByLabel("Feature 1 expression reads as")).toHaveText("amount");
  await expect(form.getByLabel("Feature 1 encoding")).toHaveText("Model inputs: amount, amount__missing · encoded as the number itself; missing → 0; amount__missing is 1 when missing, else 0.");
  await expect(form.getByLabel("Feature 2 encoding")).toContainText("web → 0, mobile → 1, pos → 2); any other value → 3");

  await form.getByRole("button", { name: "Add feature" }).click();
  await form.getByRole("textbox", { name: "Feature 3 name" }).fill("owner_asn");
  await pick(form.getByRole("group", { name: "Feature 3 expression", exact: true }), "IPASN", /^IPASN/);
  await expect(form.getByLabel("Feature 3 expression reads as")).toHaveText("IPASN(…)");
  await expect(form.getByRole("button", { name: "Create version" })).toBeDisabled();
  await pick(form.getByRole("group", { name: "Feature 3 expression › IPASN ip" }), "ip_", /^ip_address/);
  await expect(form.getByLabel("Feature 3 expression reads as")).toHaveText("IPASN(ip_address)");

  // Advanced JSON shows the same expression, and returning keeps it.
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).check();
  const json = form.getByRole("textbox", { name: "Feature 3 expression" });
  expect(JSON.parse(await json.inputValue())).toEqual({ function: "IPASN", children: [payload("ip_address")] });
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).uncheck();
  await expect(form.getByLabel("Feature 3 expression reads as")).toHaveText("IPASN(ip_address)");

  // An expression with named arguments cannot be shown visually and stays JSON.
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).check();
  await json.fill(JSON.stringify({ function: "z_score", named_children: { value: payload("amount"), profile: { constant: "merchant_amount" } } }));
  // The switch is refused, so the box stays checked.
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).click();
  await expect(form.getByRole("alert").filter({ hasText: "cannot show without changing them" })).toBeVisible();
  await expect(form.getByRole("checkbox", { name: "Feature 3 edit as JSON" })).toBeChecked();
  await json.fill(JSON.stringify({ function: "IPASN", children: [payload("ip_address")] }));
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).uncheck();

  const created = page.waitForRequest(request => request.method() === "POST" && request.url().endsWith("/anomaly/feature-set-versions"));
  await form.getByRole("button", { name: "Create version" }).click();
  const body = (await created).postDataJSON();
  expect(body.features[0].expression).toEqual(payload("amount"));
  expect(body.features[2]).toEqual({ name: "owner_asn", kind: "numeric", expression: { function: "IPASN", children: [payload("ip_address")] } });
  await expect(page.getByRole("note", { name: "Feature set result" })).toContainText("Version 3 created");
});

test("the engine's refusal is shown under the feature it names", async ({ page }) => {
  await setup(page);
  await page.goto(`/models/feature-sets/${featureSet}`);
  await page.getByRole("button", { name: "New version" }).click();
  const form = page.getByRole("form", { name: "New feature set version" });
  await form.getByRole("button", { name: "Add feature" }).click();
  await form.getByRole("textbox", { name: "Feature 3 name" }).fill("chained_score");
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).check();
  await form.getByRole("textbox", { name: "Feature 3 expression" }).fill(JSON.stringify({ function: "anomaly_score", children: [{ constant: "payments" }] }));
  await form.getByRole("button", { name: "Create version" }).click();
  await expect(form.getByRole("alert", { name: "Feature 3 problems" })).toHaveText("The engine refused this feature: function anomaly_score is not allowed in features");
  await expect(form.getByRole("alert", { name: "Feature 1 problems" })).toHaveCount(0);
  await expect(form).toContainText("The engine refused the version; the problems are shown under each feature.");
});
