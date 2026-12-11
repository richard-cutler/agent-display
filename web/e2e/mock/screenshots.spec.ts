// Screenshots of the grid and the viewer in both themes, for review.
// They land in test-results/screens.
import { expect, nonBlank, openViewer, test, tile } from "./fixtures.ts";

for (const scheme of ["light", "dark"] as const) {
  test.describe(`${scheme} theme`, () => {
    test.use({ colorScheme: scheme });

    test(`grid and viewer @screens`, async ({ page, mock, problems }) => {
      // noVNC reads its canvas back when the desktop is resized.
      problems.expect(/willReadFrequently/);
      mock.update("agent-display", { human_active: true, viewers: 2 });
      mock.addSession({ name: "web-e2e", state: "starting", cwd: "/home/dev/work/very/deep/path/to/web-e2e" }, false);
      await page.goto(mock.url);
      await expect(tile(page, "billing-api")).toHaveAttribute("data-live", "");
      await expect.poll(() => nonBlank(tile(page, "billing-api").locator(".tile-live canvas"))).toBeGreaterThan(1000);
      await page.screenshot({ path: `test-results/screens/grid-${scheme}.png`, animations: "disabled" });

      await openViewer(page, mock, "billing-api");
      await page.waitForTimeout(400);
      await page.screenshot({ path: `test-results/screens/viewer-${scheme}.png`, animations: "disabled" });

      await page.getByRole("button", { name: "Send keys" }).click();
      await page.screenshot({ path: `test-results/screens/viewer-menu-${scheme}.png`, animations: "disabled" });
      await page.keyboard.press("Escape");
      await page.getByRole("radio", { name: "Resize desktop" }).click();
      await page.getByRole("button", { name: "Stop session" }).click();
      await page.screenshot({ path: `test-results/screens/viewer-resize-stop-${scheme}.png`, animations: "disabled" });
      await page.getByRole("button", { name: "Cancel" }).click();
      await page.getByRole("radio", { name: "Fit" }).click();

      await page.getByRole("button", { name: "Hide side panel (p)" }).click();
      await page.waitForTimeout(300);
      await page.screenshot({ path: `test-results/screens/viewer-closed-${scheme}.png`, animations: "disabled" });

      mock.drop("billing-api");
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "retrying");
      await page.getByRole("button", { name: "Show side panel" }).click();
      await page.waitForTimeout(250);
      await page.screenshot({ path: `test-results/screens/viewer-retrying-${scheme}.png`, animations: "disabled" });
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
      mock.remove("billing-api");
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "ended");
      await page.screenshot({ path: `test-results/screens/viewer-ended-${scheme}.png`, animations: "disabled" });

      await page.keyboard.press("?");
      await page.screenshot({ path: `test-results/screens/help-${scheme}.png`, animations: "disabled" });
    });

    test(`empty grid @screens`, async ({ page, mock }) => {
      for (const n of [...mock.sessions.keys()]) mock.remove(n);
      await page.goto(mock.url);
      await expect(page.getByTestId("empty")).toBeVisible();
      await page.screenshot({ path: `test-results/screens/empty-${scheme}.png`, animations: "disabled" });
    });
  });
}

test("small and large windows @screens", async ({ page, mock }) => {
  for (let i = 0; i < 5; i++) mock.addSession({ name: `agent-${i + 1}`, human_active: i === 1 }, false);
  await page.setViewportSize({ width: 680, height: 860 });
  await page.goto(mock.url);
  await expect(tile(page, "agent-1")).toHaveAttribute("data-live", "");
  await page.screenshot({ path: "test-results/screens/grid-small.png", animations: "disabled" });
  await openViewer(page, mock, "scratch");
  await page.screenshot({ path: "test-results/screens/viewer-small.png", animations: "disabled" });
  await page.setViewportSize({ width: 1920, height: 1080 });
  await page.goto(mock.url);
  await expect(page.locator(".tile[data-live]")).toHaveCount(6);
  await page.waitForTimeout(300);
  await page.screenshot({ path: "test-results/screens/grid-large.png", animations: "disabled" });
});

for (const scheme of ["light", "dark"] as const) {
  test.describe(`${scheme} theme, panel details`, () => {
    test.use({ colorScheme: scheme });

    test(`clipboard too large, paste box focus and window classes @screens`, async ({ page, mock, context }) => {
      await context.grantPermissions(["clipboard-read", "clipboard-write"]);
      mock.sessions.get("billing-api")!.windows.push({
        id: "0x00e00001",
        title: "New Tab - Google Chrome",
        class: "google-chrome (/tmp/chrome-profile).Google-chrome",
        pid: 90003,
        x: 0,
        y: 0,
        width: 1200,
        height: 800,
        focused: false,
      });
      await openViewer(page, mock, "billing-api");
      await page.evaluate(() => navigator.clipboard.writeText("x".repeat(3 << 20)));
      await page
        .getByTestId("screen")
        .locator("canvas")
        .click({ position: { x: 50, y: 50 } });
      await expect(page.getByTestId("clipboard-status")).toContainText("too large");
      await page.screenshot({ path: `test-results/screens/viewer-clip-large-${scheme}.png`, animations: "disabled" });
      await page.locator(".clip-fallback").evaluate((e) => e.removeAttribute("hidden"));
      await page.locator(".paste-box").focus();
      await page.getByTestId("panel").screenshot({ path: `test-results/screens/panel-paste-focus-${scheme}.png`, animations: "disabled" });
    });
  });

  test.describe(`${scheme} theme, token notice`, () => {
    test.use({ colorScheme: scheme, mockOptions: { token: "c2VjcmV0" } });
    test(`token notice @screens`, async ({ page, mock, problems }) => {
      problems.expect(/401 \(Unauthorized\)/);
      await page.goto(mock.url);
      await expect(page.getByTestId("notice")).toContainText("needs a token");
      await page.screenshot({ path: `test-results/screens/token-notice-${scheme}.png`, animations: "disabled" });
    });
  });
}
