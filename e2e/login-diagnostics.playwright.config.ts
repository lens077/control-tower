import { defineConfig } from "@playwright/test";

// Only local synthetic fixture tests; deliberately does not load operational
// playwright.config.ts/globalSetup or any E2E credentials.
export default defineConfig({
  testDir: "./diagnostics-tests",
  workers: 1,
  retries: 0,
  timeout: 10_000,
  reporter: "list",
  use: { browserName: "chromium" },
});
