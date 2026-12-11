import { defineConfig, devices } from "@playwright/test";

// Two targets:
//
//   pnpm e2e                       the specs in e2e/mock, each against its
//                                  own mock dashboard (e2e/mock/server.ts)
//                                  serving web/dist; run `pnpm build` first.
//   AGENT_DISPLAY_E2E=real pnpm e2e
//                                  the specs in e2e/real against a real
//                                  dashboard and sessions, started from
//                                  ../bin/agent-display (AGENT_DISPLAY_BIN)
//                                  by e2e/real/setup.ts in a private
//                                  installation under /tmp, listening on
//                                  127.0.0.1:17475 (AGENT_DISPLAY_LISTEN)
//                                  and the port after it. Needs Xvnc,
//                                  openbox, xterm and friends.
//
// Output, and the review screenshots from `pnpm e2e --grep @screens`,
// go to test-results/ (ignored by git).
const real = process.env.AGENT_DISPLAY_E2E === "real";

// Maps a non-loopback name to the mock, for the insecure-origin specs:
// http://agent-display.test is not a secure context, so it has no
// Clipboard API, like a dashboard reached over plain HTTP on a LAN.
const hostRules = "--host-resolver-rules=MAP agent-display.test 127.0.0.1";

export default defineConfig({
  testDir: real ? "e2e/real" : "e2e/mock",
  outputDir: "test-results/results",
  reporter: "list",
  timeout: real ? 90_000 : 30_000,
  expect: { timeout: real ? 15_000 : 5_000 },
  fullyParallel: !real,
  ...(real ? { workers: 1 } : {}),
  ...(real ? { globalSetup: "./e2e/real/setup.ts" } : {}),
  use: { trace: "off" },
  projects: [
    {
      name: real ? "real" : "mock",
      use: {
        ...devices["Desktop Chrome"],
        viewport: { width: 1440, height: 900 },
        launchOptions: { args: real ? [] : [hostRules] },
      },
    },
  ],
});
