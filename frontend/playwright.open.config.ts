import { defineConfig } from "@playwright/test";

export default defineConfig({
  testDir: "./tests",
  testMatch: "open-workspace.spec.ts",
  timeout: 60000,
  expect: { timeout: 15000 },
  workers: 1,
  use: { headless: true, trace: "retain-on-failure" },
});
