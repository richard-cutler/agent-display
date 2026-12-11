// Every mock spec gets its own dashboard and fails on console errors,
// page errors and CSP violations it didn't announce, and on more live
// streams than the cap.
import { test as base, expect, type Locator, type Page } from "@playwright/test";
import { nonBlank, type Problems, problemsFixture } from "../shared.ts";
import { MockDashboard, type MockOptions } from "./server.ts";

export { nonBlank };

interface Fixtures {
  mockOptions: MockOptions;
  mock: MockDashboard;
  problems: Problems;
}

export const test = base.extend<Fixtures>({
  mockOptions: [{}, { option: true }],
  mock: async ({ mockOptions }, use) => {
    const m = await new MockDashboard(mockOptions).start();
    await use(m);
    await m.close();
    expect(m.maxSockets, "live streams at once").toBeLessThanOrEqual(m.info.max_live_tiles);
  },
  problems: [problemsFixture, { auto: true }],
});

export { expect };

export function tile(page: Page, name: string): Locator {
  return page.locator(`.tile[data-name="${name}"]`);
}

export function viewerCanvas(page: Page): Locator {
  return page.getByTestId("screen").locator("canvas");
}

/** Opens a session's viewer and waits for its first frame. */
export async function openViewer(page: Page, mock: MockDashboard, name: string): Promise<void> {
  await page.goto(`${mock.url}/#/s/${name}`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
}
