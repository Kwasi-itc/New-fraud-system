import { expect, test, type Page } from "@playwright/test";

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const rule = "77777777-7777-4777-8777-777777777777";
const constant = (value: string | number) => ({ constant: value });
const aggregate = (label: string, filtered = true) => ({
  function: "Aggregator",
  named_children: {
    label: constant(label), tableName: constant("transactions"), fieldName: constant("amount"),
    aggregator: constant(filtered ? "SUM" : "PCTILE"),
    ...(filtered ? {
      filters: { function: "List", children: [
        { function: "Filter", named_children: {
          fieldName: constant("customer_id"), operator: constant("="),
          value: { function: "field_ref", named_children: { field: constant("customer_id") } },
        } },
        { function: "Filter", named_children: {
          fieldName: constant("created_at"), operator: constant(">="),
          value: { function: "TimeAdd", named_children: {
            timestampField: { function: "TimeNow" }, sign: constant("-"), duration: constant("PT24H"),
          } },
        } },
      ] },
    } : { percentile: constant(95) }),
  },
});

async function openRule(page: Page, nested = false) {
  const formula = { function: ">", children: [aggregate("Customer total"), nested
    ? { function: "+", children: [aggregate("Reference percentile", false), constant(10)] }
    : aggregate("Reference percentile", false)] };
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/decisions/**", route => {
    const path = new URL(route.request().url()).pathname;
    let json: unknown = {};
    if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: null } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: iteration, scenario_id: scenario, version: 1, status: "draft", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Customer spending", description: "", stable_rule_id: "customer-spending", rule_group: "", display_order: 1, formula, score_modifier: 10, enabled: true }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: [] };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("draft variables show their own aggregation and filters on hover without opening the selector", async ({ page }) => {
  await openRule(page);
  await page.getByRole("button", { name: /Sum amount/ }).hover();
  const details = page.getByRole("tooltip");
  await expect(details).toBeVisible();
  await expect(details).toContainText("SUM");
  await expect(details).toContainText("transactions");
  await expect(details).toContainText("amount");
  await expect(details).toContainText("customer_id = customer_id");
  await expect(details).toContainText("24 hours");
  await expect(page.getByPlaceholder("Select or create an operand")).toHaveCount(0);
  // The details remain readable when the pointer moves onto the tooltip.
  await details.hover();
  await expect(details).toBeVisible();
  await page.getByRole("button", { name: /Percentile amount/ }).hover();
  await expect(details).toHaveCount(1);
  await expect(details).toContainText("PCTILE");
  await expect(details).toContainText("95");
  await expect(details).toContainText("None — all records");
  await page.getByText("Settings", { exact: true }).hover();
  await expect(details).toHaveCount(0);
});

test("keyboard focus shows details, Escape dismisses them, and clicking still opens the operand picker", async ({ page }) => {
  await openRule(page);
  const variable = page.getByRole("button", { name: /Sum amount/ });
  await variable.focus();
  await expect(page.getByRole("tooltip")).toBeVisible();
  await expect(variable).toHaveAttribute("aria-describedby", /.+/);
  await page.keyboard.press("Escape");
  await expect(page.getByRole("tooltip")).toHaveCount(0);
  await expect(variable).toBeFocused();
  await variable.click();
  await expect(page.getByRole("tooltip")).toHaveCount(0);
  await expect(page.getByPlaceholder("Select or create an operand")).toBeVisible();
});

test("variables in bracketed expressions show details within a narrow viewport", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openRule(page, true);
  await page.getByRole("button", { name: /Percentile amount/ }).hover();
  const details = page.getByRole("tooltip");
  await expect(details).toBeVisible();
  await expect(details).toContainText("PCTILE");
  const box = await details.boundingBox();
  expect(box).not.toBeNull();
  expect(box!.x).toBeGreaterThanOrEqual(0);
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);
  expect(box!.y).toBeGreaterThanOrEqual(0);
  expect(box!.y + box!.height).toBeLessThanOrEqual(844);
});
