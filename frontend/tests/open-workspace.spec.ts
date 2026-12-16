import { test, expect } from "@playwright/test";

test("switch tenants and create a case with a self-reported profile", async ({ browser }) => {
  const origin = `http://localhost:${process.env.POSTGRES_GATEWAY_PORT || "8088"}`;
  const context = await browser.newContext({ baseURL: origin });
  const page = await context.newPage();
  const errors: string[] = [];
  page.on("pageerror", error => errors.push(error.message));
  const tenants = (await (await context.request.get("/services/data-model/v1/tenants")).json()).tenants;
  const north = tenants.find((t: {external_key: string}) => t.external_key === "open_demo_north");
  const south = tenants.find((t: {external_key: string}) => t.external_key === "open_demo_south");
  await page.goto("/tenants");
  await page.getByLabel("Name", { exact: true }).fill("Alex Reviewer");
  await page.getByLabel("Email", { exact: true }).fill("alex@example.test");
  await page.getByRole("button", { name: /North Demo/ }).click();
  await expect(page).toHaveURL(/\/dashboard$/);
  await expect(page.getByRole("link", { name: "Switch tenant" })).toContainText("North Demo");
  const path = `/api/cases/tenants/${north.id}`;
  const inbox = (await (await context.request.get(path + "/inboxes")).json()).inboxes[0];
  const response = await context.request.post(path + "/cases", {
    headers: { Origin: origin }, data: { name: "Browser review", inbox_id: inbox.id },
  });
  expect(response.status(), await response.text()).toBe(201);
  const id = (await response.json()).case.id;
  await page.goto(`/cases/${id}`);
  await expect(page.getByText(/alex@example.test/).first()).toBeVisible();
  await page.getByRole("link", { name: "Switch tenant" }).click();
  await page.getByRole("button", { name: /South Demo/ }).click();
  await expect(page.getByRole("link", { name: "Switch tenant" })).toContainText("South Demo");
  expect((await context.cookies()).some(c => c.name === "fraud_case_profile")).toBe(false);
  expect((await context.request.get(path + "/cases")).ok()).toBe(false);
  expect((await context.request.get(`/api/cases/tenants/${south.id}/cases`)).ok()).toBe(true);
  expect(errors).toEqual([]);
  await context.close();
});
