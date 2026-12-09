import { expect, test } from "@playwright/test";
import { decision, decisionDetail, decisionPageRoutes, routeExplainedDecision, tenant, unavailable } from "./anomaly-explanation-fixture";

const fixture = "http://127.0.0.1:3199";

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

async function signIn(context: import("@playwright/test").BrowserContext, session = "fixture-admin") {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

async function openRule(page: import("@playwright/test").Page, name: RegExp) {
  await page.getByRole("button", { name }).click();
  return page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for anomaly_score" });
}

test("the inspector explains the score with a bar and a plain sentence per input", async ({ page, context }) => {
  await signIn(context);
  await routeExplainedDecision(page, decisionDetail(), decisionPageRoutes);
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  const details = await openRule(page, /Unusual payment/);
  const why = details.getByRole("region", { name: "Why is this unusual?" });
  await expect(why).toContainText("contributed most to the anomaly score");
  await expect(why).toContainText("not what caused it");
  const items = why.getByRole("list", { name: "Inputs that contributed most to the score" }).getByRole("listitem");
  await expect(items).toHaveCount(3);
  await expect(items.nth(0)).toContainText("amount was 98,000, above every training value (highest 4,200)");
  // Bars are decorative; the weight is given as text.
  await expect(items.nth(0)).toContainText("weight 71%");
  await expect(items.nth(0).locator("[aria-hidden='true']")).toHaveCount(1);
  await expect(items.nth(2)).toContainText("weight under 1%");
  // The explanation replaces the input-ranking table.
  await expect(details.getByRole("table", { name: "Top contributing inputs" })).toHaveCount(0);
  // The decision's lineage carries the same explanation.
  await expect(page.getByRole("region", { name: "Anomaly model lineage" }).getByRole("region", { name: "Why is this unusual? (payments_anomaly)" })).toContainText("amount was 98,000");
});

test("a model trained before explanations says the explanation is unavailable and keeps the input ranking", async ({ page, context }) => {
  await signIn(context);
  await routeExplainedDecision(page, decisionDetail(), decisionPageRoutes);
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  const details = await openRule(page, /Old model check/);
  await expect(details.getByRole("region", { name: "Why is this unusual?" }).getByRole("note")).toContainText("Explanation unavailable for this model version");
  await expect(details.getByRole("table", { name: "Input ranking (no reasons for this model version)" })).toBeVisible();
});

test("a decision where nothing stood out says so", async ({ page, context }) => {
  await signIn(context);
  await routeExplainedDecision(page, decisionDetail(), decisionPageRoutes);
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  const details = await openRule(page, /Quiet model check/);
  await expect(details.getByRole("region", { name: "Why is this unusual?" })).toContainText("found nothing that stood out");
  await expect(details.getByRole("table")).toHaveCount(0);
});

test("the case view of a decision shows why the anomaly score is unusual", async ({ page, context }) => {
  await signIn(context);
  await routeExplainedDecision(page);
  await page.goto(`/cases/decisions/${decision}?tenant=${tenant}`);
  const why = page.getByRole("region", { name: /Why is this unusual\? Anomaly score 97.2 \(payments_anomaly\)/ });
  await expect(why).toContainText("amount was 98,000, above every training value");
  await expect(why).toContainText("weight 71%");
  await expect(why).toContainText("channel was a value outside its declared categories");
});

test("the case view shows the unavailable state for a model trained before explanations", async ({ page, context }) => {
  await signIn(context);
  await routeExplainedDecision(page, decisionDetail(unavailable));
  await page.goto(`/cases/decisions/${decision}?tenant=${tenant}`);
  await expect(page.getByRole("region", { name: /Why is this unusual\?/ }).getByRole("note")).toContainText("Explanation unavailable for this model version");
});

test("a disagreement example decision expands to the active model's explanation on demand", async ({ page, context }) => {
  await signIn(context);
  let decisionReads = 0;
  page.on("request", request => { if (request.method() === "GET" && new URL(request.url()).pathname.endsWith(`/decisions/${decision}`)) decisionReads++; });
  await routeExplainedDecision(page);
  await page.goto("/models");
  await page.getByRole("list", { name: "Approval requests" }).getByRole("link", { name: "Review" }).click();
  const table = page.getByRole("table", { name: "Largest disagreements" });
  const why = table.getByRole("button", { name: /Why is decision 44444444 unusual\?/ });
  await expect(why).toHaveAttribute("aria-expanded", "false");
  expect(decisionReads).toBe(0);
  await why.click();
  await expect(why).toHaveAttribute("aria-expanded", "true");
  const explanation = table.getByRole("region", { name: /Why the active model scored 97.2 \(payments_anomaly\)/ });
  await expect(explanation).toContainText("amount was 98,000");
  expect(decisionReads).toBeGreaterThan(0);
  await why.click();
  await expect(explanation).toHaveCount(0);
});
