import { test, expect } from "@playwright/test";

test("persisted Go API evidence and atomic native draft through the browser", async ({
  page,
  context,
  request,
}) => {
  test.skip(
    !process.env.AI_ASSIST_LIVE_URL,
    "explicit retained disposable Go fixture required",
  );
  const base = process.env.AI_ASSIST_LIVE_URL!;
  const meta = (await (await request.get(base + "/fixture/meta")).json()) as {
    tenant: string;
    run: string;
    proposal: string;
  };
  try {
    await context.addCookies([
      {
        name: "case_test_session",
        value: "fixture-ai-live",
        domain: "127.0.0.1",
        path: "/",
      },
    ]);
    await page.goto("/ai-assist");
    await expect(
      page.getByRole("heading", { name: "Run history", exact: true }),
    ).toBeVisible();
    const queuedResponse = page.waitForResponse(
      (response) =>
        response.request().method() === "POST" &&
        response.url().includes("/adaptation/run-requests"),
    );
    await page.getByRole("button", { name: "Run review", exact: true }).click();
    await page
      .getByRole("combobox", { name: "Review period", exact: true })
      .selectOption("6");
    await page
      .getByRole("button", { name: "Queue review", exact: true })
      .click();
    const queued = await queuedResponse;
    expect(queued.status()).toBe(202);
    const queuedBody = await queued.json();
    expect(queuedBody).toMatchObject({ status: "queued" });
    expect(
      Date.parse(queuedBody.window_end) - Date.parse(queuedBody.window_start),
    ).toBe(6 * 3600000);
    await expect(
      page.getByRole("button", { name: "Review queued" }),
    ).toBeDisabled();
    await page.goto("/ai-assist/runs");
    await expect(
      page.getByRole("table", { name: "Manual review requests" }),
    ).toBeVisible();
    await page.goto(`/ai-assist/runs/${meta.run}`);
    await page
      .getByRole("button", { name: /Repeated 9000 USD transfers/ })
      .click();
    await page
      .getByRole("button", { name: /Inspect saved evidence payment-1/ })
      .click();
    await expect(
      page.getByRole("dialog").getByText("9000", { exact: true }),
    ).toBeVisible();
    await page.keyboard.press("Escape");
    await page.goto(`/ai-assist/proposals/${meta.proposal}`);
    await page
      .getByRole("button", { name: "Approve and create draft" })
      .click();
    await page
      .getByRole("button", { name: "Create draft", exact: true })
      .click();
    await expect(page).toHaveURL(/\/detection\/[^/]+\/edit\?iterationId=/);
    await page.goto(`/ai-assist/proposals/${meta.proposal}`);
    await expect(
      page.getByRole("link", { name: "Open created draft" }),
    ).toBeVisible();
    await page.screenshot({
      path: "test-results/ai-assist-live-approved.png",
      fullPage: true,
    });
  } finally {
    await request.post(base + "/fixture/stop");
  }
});
