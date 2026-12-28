import { defineConfig, devices } from "@playwright/test";

// The rig serves the built UI and its own Pocket ID. The shell wrapper supplies
// the browser-facing origin and a fresh sign-in link.
export default defineConfig({
  testDir: "test/hosts",
  workers: 1,
  timeout: 240_000,
  reporter: [["list"]],
  use: {
    ...devices["Desktop Chrome"],
    baseURL: process.env.MENAGERIE_HOSTS_BROWSER_SITE,
    ignoreHTTPSErrors: true,
    viewport: { width: 1360, height: 900 },
  },
});
