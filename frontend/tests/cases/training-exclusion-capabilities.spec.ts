import { expect, test } from "@playwright/test";

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/" }]);
});

test("training-exclusion capabilities are labelled and the service-only case-events capability is not offered", async ({ page }) => {
  // The same flags as backend/platform-auth/capabilities.json.
  const definitions = [
    { name: "cases:read", human: true, service: false, client: "" },
    { name: "training-exclusions:read", human: true, service: false, client: "" },
    { name: "training-exclusions:write", human: true, service: false, client: "" },
    { name: "training-exclusions:case-events", human: false, service: true, client: "" },
  ];
  await page.route("**/api/identity/**", route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/capabilities")) return route.fulfill({ json: { capabilities: definitions } });
    return route.fulfill({ json: { roles: [] } });
  });
  await page.goto("/administration/roles/new");
  const detection = page.getByRole("region", { name: "Detection" });
  await expect(detection).toContainText("View training exclusions");
  await expect(detection).toContainText("Manage training exclusions");
  await expect(page.getByRole("checkbox", { name: "training-exclusions:write", exact: true })).toBeEnabled();
  await expect(page.getByRole("checkbox", { name: "training-exclusions:case-events", exact: true })).toHaveCount(0);
});
