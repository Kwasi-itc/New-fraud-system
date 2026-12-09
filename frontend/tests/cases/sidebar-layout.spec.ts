import { expect, test, type Page } from "@playwright/test";

// On a short desktop viewport the shell's navigation must scroll inside the
// viewport-height sidebar while the account footer stays pinned and reachable.
const fixture = "http://127.0.0.1:3199";

test.beforeEach(async ({ request, context }) => {
  await request.get(`${fixture}/reset`);
  // The tenant administrator sees every navigation section, the longest list.
  await context.addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);
});

async function expectReachableShell(page: Page) {
  const sidebar = page.locator("aside");
  const navigation = sidebar.getByRole("navigation", { name: "Product navigation" });
  const signOut = sidebar.getByRole("button", { name: "Sign out", exact: true });

  // The footer is pinned inside the viewport without any scrolling.
  await expect(signOut).toBeInViewport({ ratio: 1 });
  await signOut.click({ trial: true });

  // The navigation list is taller than the space it is given, so it scrolls itself.
  expect(await navigation.evaluate((element) => element.scrollHeight > element.clientHeight)).toBe(true);
  const lastLink = navigation.getByRole("link").last();
  await lastLink.scrollIntoViewIfNeeded();
  await expect(lastLink).toBeInViewport({ ratio: 1 });
  await lastLink.click({ trial: true });
  // Scrolling the list never moves the footer out of view.
  await expect(signOut).toBeInViewport({ ratio: 1 });

  // The sidebar itself never grows past the viewport.
  const box = await sidebar.boundingBox();
  expect(box).not.toBeNull();
  expect(box!.y + box!.height).toBeLessThanOrEqual(page.viewportSize()!.height + 1);
}

test("a short viewport keeps every navigation link and the sign-out button reachable", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 500 });
  await page.goto("/dashboard");
  await expect(page.getByTestId("signed-in-account")).toBeInViewport();
  await expectReachableShell(page);
  await expect(page.locator("aside").getByRole("navigation", { name: "Product navigation" }).getByRole("link").last()).toHaveText("Statistical definitions");
});

test("the collapsed sidebar on a short viewport keeps the same reach", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 500 });
  await page.goto("/dashboard");
  await page.getByRole("button", { name: "Collapse sidebar" }).click();
  await expectReachableShell(page);
  await expect(page.getByRole("button", { name: "Expand sidebar" })).toBeInViewport({ ratio: 1 });
});
