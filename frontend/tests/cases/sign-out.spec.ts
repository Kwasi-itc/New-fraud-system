import { expect, test, type BrowserContext } from "@playwright/test";

// Sign-out must end the identity-provider session too (OIDC RP-initiated logout),
// otherwise the next sign-in silently reuses it. The fixture models the provider.
const fixture = "http://127.0.0.1:3199";
const login = (context: BrowserContext, value = "fixture-analyst") => context.addCookies([{ name: "case_test_session", value, domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);
const providerState = async (request: import("@playwright/test").APIRequestContext) => (await (await request.get(`${fixture}/fixture/provider-logout-state`)).json()) as { signed_in: boolean; requests: { session: string }[] };
const hasCookie = async (context: BrowserContext, name: string) => (await context.cookies()).some(cookie => cookie.name === name);

test.beforeEach(async ({ request }) => { await request.get(`${fixture}/reset`); });
// Sign-out revokes fixture sessions; later spec files reuse them without resetting the fixture.
test.afterEach(async ({ request }) => { await request.get(`${fixture}/reset`); });

test("shell sign-out ends the application and provider sessions", async ({ page, context, request }) => {
  await login(context); await page.goto("/dashboard");
  const sidebar = page.locator("aside");
  await sidebar.getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page).toHaveURL(/\/login\?signed_out=1$/);
  await expect(page.getByRole("status")).toHaveText("You have signed out.");
  expect(await hasCookie(context, "case_test_session")).toBe(false);
  expect(await hasCookie(context, "fraud_logout")).toBe(false);
  const state = await providerState(request);
  expect(state.signed_in).toBe(false);
  expect(state.requests).toEqual([{ session: "fixture-analyst" }]);
  await page.goto("/my-account"); await expect(page).toHaveURL(/\/login$/);
});

test("collapsed shell keeps an accessible sign-out entry", async ({ page, context }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await login(context); await page.goto("/dashboard");
  await page.getByRole("button", { name: "Collapse sidebar" }).click();
  await expect(page.locator("aside").getByRole("button", { name: "Sign out", exact: true })).toBeVisible();
});

test("the BFF redirects to the provider end-session endpoint with a browser-bound state", async ({ page, context }) => {
  await login(context); await page.goto("/my-account");
  const response = await page.request.post("/api/auth/logout", { headers: { Origin: "http://127.0.0.1:3100" }, maxRedirects: 0 });
  expect(response.status()).toBe(303);
  expect(response.headers()["cache-control"]).toContain("no-store");
  const target = new URL(response.headers().location);
  expect(target.origin + target.pathname).toBe(`${fixture}/provider-logout`);
  expect(target.searchParams.get("id_token_hint")).toBe("hint-for-fixture-analyst");
  expect(target.searchParams.get("post_logout_redirect_uri")).toBe("http://127.0.0.1:3100/api/auth/logged-out");
  const stateCookie = (await context.cookies()).find(cookie => cookie.name === "fraud_logout");
  expect(stateCookie?.value).toBe(target.searchParams.get("state"));
  expect(stateCookie?.httpOnly).toBe(true);
  expect(await hasCookie(context, "case_test_session")).toBe(false);
});

test("a provider return without this browser's state does not claim sign-out", async ({ page, context }) => {
  await page.goto("/api/auth/logged-out?state=forged-state-value-forged-state-value");
  await expect(page).toHaveURL(/\/login$/); await expect(page.getByRole("status")).toHaveCount(0);
  await context.addCookies([{ name: "fraud_logout", value: "expected-state-value-expected-state-value", domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);
  await page.goto("/api/auth/logged-out?state=forged-state-value-forged-state-value");
  await expect(page).toHaveURL(/\/login$/);
  expect(await hasCookie(context, "fraud_logout")).toBe(false);
});

for (const mode of ["down", "error"] as const) {
  test(`sign-out clears the local session and warns when the ${mode === "down" ? "provider is unreachable" : "auth service fails"}`, async ({ page, context, request }) => {
    await request.get(`${fixture}/fixture/provider-logout-mode?mode=${mode}`);
    await login(context); await page.goto("/my-account");
    await page.getByRole("main").getByRole("button", { name: "Sign out", exact: true }).first().click();
    await expect(page).toHaveURL(/\/login\?signed_out=incomplete$/);
    await expect(page.getByRole("alert").filter({ hasText: "could not be confirmed" })).toBeVisible();
    await expect(page.getByRole("status")).toHaveCount(0);
    expect(await hasCookie(context, "case_test_session")).toBe(false);
    expect((await providerState(request)).signed_in).toBe(true);
    await page.goto("/my-account"); await expect(page).toHaveURL(/\/login$/);
  });
}

test("signing out this browser from the sessions list also ends the provider session", async ({ page, context, request }) => {
  await login(context); await page.goto("/my-account");
  await page.getByRole("row", { name: /This browser/ }).getByRole("button", { name: "Sign out", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page).toHaveURL(/\/login\?signed_out=1$/);
  expect(await hasCookie(context, "case_test_session")).toBe(false);
  expect((await providerState(request)).signed_in).toBe(false);
});

test("revoking another session leaves this browser and the provider signed in", async ({ page, context, request }) => {
  await login(context); await page.goto("/my-account");
  await page.getByRole("button", { name: "Revoke", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Revoke session", exact: true }).click();
  await expect(page.getByRole("status")).toHaveText("Session revoked.");
  const state = await providerState(request);
  expect(state.signed_in).toBe(true); expect(state.requests).toEqual([]);
  expect(await hasCookie(context, "case_test_session")).toBe(true);
});

test("sign-out without an application session still ends the provider session", async ({ page, request }) => {
  await page.goto("/login");
  const response = await page.request.post("/api/auth/logout", { headers: { Origin: "http://127.0.0.1:3100" }, maxRedirects: 0 });
  expect(response.status()).toBe(303);
  expect(new URL(response.headers().location).searchParams.has("id_token_hint")).toBe(false);
  expect((await providerState(request)).requests).toEqual([{ session: "" }]);
});

test("switching users in one browser context authorises every request as the new user", async ({ page, context, request }) => {
  // First user: a tenant administrator, as in the shared demo browser.
  await login(context, "fixture-admin"); await page.goto("/dashboard");
  await expect(page.getByTestId("signed-in-account")).toContainText("Test investigator");
  expect((await (await page.request.get("/api/auth/profile")).json()).role_id).toBe("tenant_admin");
  expect((await page.request.get("/api/auth/members")).status()).toBe(200);
  await page.locator("aside").getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page).toHaveURL(/\/login\?signed_out=1$/);
  expect((await providerState(request)).requests).toEqual([{ session: "fixture-admin" }]);
  // Second user signs in through the real start/callback routes in the same context, without clearing cookies.
  await page.getByRole("button", { name: "Continue to sign in" }).click();
  await expect(page).toHaveURL(`${fixture}/provider-login`);
  await page.goto("/api/auth/callback?state=fixture-state&code=fixture-code");
  // An investigator's role has no dashboard sections, so sign-in lands on the case inbox.
  await expect(page).toHaveURL(/\/cases$/);
  const sessionCookies = (await context.cookies()).filter(cookie => cookie.name === "case_test_session");
  expect(sessionCookies.map(cookie => cookie.value)).toEqual(["fixture-analyst"]);
  // Every downstream call now carries the investigator's identity, never the administrator's.
  expect((await (await page.request.get("/api/auth/profile")).json()).role_id).toBe("case_investigator");
  expect((await page.request.get("/api/auth/members")).status()).toBe(403);
  // The administrator's ended session cannot be replayed.
  await context.addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);
  expect((await page.request.get("/api/auth/profile")).status()).toBe(401);
});
