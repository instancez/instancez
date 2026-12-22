import { defineConfig, devices } from "@playwright/test";

// Realtime browser e2e: real Chromium tabs on the realtime-chat template behind 2 serves and 2 gateways.
const PORT = process.env.RT_PORT || "8765";

export default defineConfig({
  testDir: "./e2e",
  testMatch: /realtime\.spec\.ts/,
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 1 : 0,
  timeout: 60_000,
  reporter: process.env.CI ? "github" : "list",
  use: { baseURL: `http://localhost:${PORT}` },
  projects: [{ name: "chromium", use: { ...devices["Desktop Chrome"] } }],
  webServer: {
    command: "node e2e/realtime-boot.mjs",
    url: `http://127.0.0.1:${PORT}/__ctl/ready`,
    timeout: 120_000,
    reuseExistingServer: false,
    stdout: "pipe",
    stderr: "pipe",
  },
});
