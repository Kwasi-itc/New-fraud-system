import { expect, test, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";
import {
  compileConditionGroupsToAst,
  extractAccessorOptions,
  summarizeRuleFormula,
  tryParseAstToAdvancedConditionGroups,
  tryParseAstToConditionGroups,
  tryParseAstToExpressionRuleNode,
  compileExpressionRuleNodeToAst,
} from "../../src/lib/rule-builder";

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const rule = "77777777-7777-4777-8777-777777777777";
const accessor = (field: string) => ({ name: "Payload", children: [{ constant: field }] });
const field = (name: string) => ({ function: "Payload", children: [{ constant: name }] });
const accessors = extractAccessorOptions([accessor("amount"), accessor("channel")], [], []);
type Node = { function?: string; constant?: string | number | boolean; children?: Node[] };
const gt: Node & { children: Node[] } = { function: "gt", children: [field("amount"), { constant: 5 }] };
const neq: Node & { children: Node[] } = { function: "neq", children: [field("channel"), { constant: "web" }] };
const asMatch = (comparison: Node & { children: Node[] }) => ({ function: "or", children: [{ function: "is_null", children: [comparison.children[0]] }, comparison] });
const asNoMatch = (comparison: Node) => ({ function: "coalesce", children: [comparison, { constant: false }] });

function roundTrip(formula: unknown) {
  const groups = tryParseAstToConditionGroups(formula, accessors);
  expect(groups, JSON.stringify(formula)).not.toBeNull();
  return { groups: groups!, compiled: compileConditionGroupsToAst(groups!, accessors) };
}

test("the README idioms load into the simple builder and compile back unchanged", () => {
  for (const formula of [
    asMatch(gt),
    asNoMatch(gt),
    gt,
    { function: "and", children: [asMatch(gt), asNoMatch(neq)] },
    { function: "or", children: [asMatch(gt), neq] },
    { function: "or", children: [asNoMatch(gt), asMatch(neq)] },
  ]) {
    expect(roundTrip(formula).compiled).toEqual(formula);
  }
  const { groups } = roundTrip({ function: "and", children: [asMatch(gt), asNoMatch(neq), gt] });
  expect(groups[0].conditions.map(condition => condition.missingData ?? "skip")).toEqual(["match", "no_match", "skip"]);
  // An idiom inside an or is one condition, not two groups.
  expect(roundTrip(asMatch(gt)).groups).toHaveLength(1);
  expect(summarizeRuleFormula(asMatch(gt))).toBe("amount > 5 (missing data counts as a match)");
  expect(summarizeRuleFormula(asNoMatch(gt))).toBe("amount > 5 (missing data counts as not a match)");
});

test("shapes the simple builder cannot represent fall back to the expression view without loss", () => {
  // is_null of a different value than the comparison's subject is not the idiom.
  const otherSubject = { function: "or", children: [{ function: "is_null", children: [field("channel")] }, gt] };
  // coalesce with a true default is not "count as not a match".
  const trueDefault = { function: "coalesce", children: [gt, { constant: true }] };
  for (const formula of [otherSubject, trueDefault]) {
    expect(tryParseAstToConditionGroups(formula, accessors)).toBeNull();
    expect(tryParseAstToAdvancedConditionGroups(formula, accessors)).toBeNull();
    const expression = tryParseAstToExpressionRuleNode(formula, accessors);
    expect(expression).not.toBeNull();
    expect(compileExpressionRuleNodeToAst(expression!, accessors)).toEqual(formula);
  }
  // The expression view shows a recognised idiom as one readable operand and keeps it intact.
  const idiom = tryParseAstToExpressionRuleNode(asMatch(gt), accessors);
  expect(idiom?.kind === "leaf" && idiom.functionOperand?.label).toBe("amount > 5 (missing data counts as a match)");
  expect(compileExpressionRuleNodeToAst(idiom!, accessors)).toEqual(asMatch(gt));
});

async function openRule(page: Page, formula: unknown) {
  const saved: unknown[] = [];
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/decisions/**", route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    let json: unknown = {};
    if (request.method() === "PUT" && path.endsWith(`/rules/${rule}`)) { const body = request.postDataJSON(); saved.push(body.formula); json = { rule: { id: rule, iteration_id: iteration, ...body } }; }
    else if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: null } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: iteration, scenario_id: scenario, version: 1, status: "draft", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Large amount", description: "", stable_rule_id: "large_amount", rule_group: "", display_order: 1, formula, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: catalogue(["eq", "neq", "gt", "gte", "lt", "lte", "is_null", "coalesce", "or", "and"]) };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [accessor("amount"), accessor("channel")], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/validate")) json = { validation: { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
  await expect(page.getByText("Settings", { exact: true })).toBeVisible();
  return saved;
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("an author chooses what missing data means; the choice saves as the idiom and reloads into the same state", async ({ page }) => {
  const saved = await openRule(page, gt);
  const choice = page.getByLabel("When data is missing");
  await expect(choice).toHaveValue("skip");
  await expect(page.getByText("the rule is skipped and adds no score")).toBeVisible();
  await choice.selectOption("match");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual(asMatch(gt));

  await page.unrouteAll({ behavior: "ignoreErrors" });
  const resaved = await openRule(page, saved[0]);
  await expect(page.getByLabel("When data is missing")).toHaveValue("match");
  await page.getByLabel("When data is missing").selectOption("no_match");
  await expect(page.getByText("coalesce(comparison, false)")).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => resaved.length).toBe(1);
  expect(resaved[0]).toEqual(asNoMatch(gt));

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, resaved[0]);
  await expect(page.getByLabel("When data is missing")).toHaveValue("no_match");
});

test("a variant the simple builder cannot hold opens in the expression view and saves unchanged", async ({ page }) => {
  const formula = { function: "or", children: [{ function: "is_null", children: [field("channel")] }, gt] };
  const saved = await openRule(page, formula);
  await expect(page.getByLabel("When data is missing")).toHaveCount(0);
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual(formula);
});
