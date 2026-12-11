import { expect, nonBlank, test, tile } from "./fixtures.ts";

test("tiles show live view-only desktops under the CSP, with labels and badges", async ({ page, mock }) => {
  mock.update("agent-display", { human_active: true });
  await page.goto(mock.url);
  await expect(page.getByTestId("tile")).toHaveCount(3);
  // Name order, as the API sorts.
  await expect(page.locator(".tile-name")).toHaveText(["agent-display", "billing-api", "scratch"]);
  const t = tile(page, "billing-api");
  await expect(t).toHaveAttribute("data-live", "");
  await expect.poll(() => nonBlank(t.locator(".tile-live canvas"))).toBeGreaterThan(1000);
  await expect(t.locator(".tile-owner")).toHaveText("claude 41233");
  await expect(t.locator(".tile-cwd")).toHaveText("…/src/billing-api");
  await expect(t.locator(".tile-cwd")).toHaveAttribute("title", "/home/dev/src/billing-api");
  await expect(t.locator(".tile-uptime")).toHaveText("47m");
  await expect(tile(page, "agent-display").locator(".badge.driving")).toBeVisible();
  await expect(t.locator(".badge.driving")).toBeHidden();
  // Every stream the grid opened is a tile stream (view only), and none sent input.
  await expect.poll(() => mock.openStreams().length).toBe(3);
  expect(mock.streams.every((s) => s.viewOnly && s.tile)).toBe(true);
  // Tiles aren't viewers: no badge on a session nobody watches.
  await expect(t.locator(".badge.viewers")).toBeHidden();
  await expect(page.getByTestId("session-count")).toHaveText("3 sessions");
});

test("a click on a live tile opens the viewer and never reaches the desktop", async ({ page, mock }) => {
  await page.goto(mock.url);
  const t = tile(page, "scratch");
  await expect(t).toHaveAttribute("data-live", "");
  await t.locator(".tile-screen").click();
  await expect(page).toHaveURL(/#\/s\/scratch$/);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  const vo = mock.inputOf("scratch", true);
  expect(vo.pointers + vo.keys).toBe(0);
});

test.describe("with a live cap of 2", () => {
  test.use({ mockOptions: { maxLiveTiles: 2 } });

  test("visible tiles go live in grid order up to the cap; the rest are snapshots every 5 s", async ({ page, mock }) => {
    for (const n of ["tile-d", "tile-e"]) mock.addSession({ name: n }, false);
    await page.clock.install();
    await page.goto(mock.url);
    await expect(page.locator(".tile[data-live]")).toHaveCount(2);
    await expect(tile(page, "agent-display")).toHaveAttribute("data-live", "");
    await expect(tile(page, "billing-api")).toHaveAttribute("data-live", "");
    await expect(tile(page, "scratch")).not.toHaveAttribute("data-live", "");
    for (const n of ["scratch", "tile-d", "tile-e"]) {
      await expect(tile(page, n).locator("canvas.snapshot[data-drawn]")).toHaveCount(1);
    }
    expect(mock.sockets).toBe(2);
    const before = mock.screenshots.get("scratch") ?? 0;
    await page.clock.runFor(5100);
    await expect.poll(() => mock.screenshots.get("scratch") ?? 0).toBeGreaterThan(before);
    // Live tiles don't fetch snapshots.
    const liveShots = mock.screenshots.get("agent-display") ?? 0;
    await page.clock.runFor(10_200);
    expect(mock.screenshots.get("agent-display") ?? 0).toBe(liveShots);
  });

  test("a snapshot tile takes no snapshots of a session that is stopping", async ({ page, mock }) => {
    await page.clock.install();
    await page.goto(mock.url);
    await expect(tile(page, "scratch").locator("canvas.snapshot[data-drawn]")).toHaveCount(1);
    mock.update("scratch", { state: "stopping" });
    await expect(tile(page, "scratch").locator(".badge.state")).toHaveText("Stopping");
    const shots = mock.screenshots.get("scratch") ?? 0;
    await page.clock.runFor(15_300);
    expect(mock.screenshots.get("scratch") ?? 0).toBe(shots);
  });

  test("tiles scrolled out of view give their slot to the next visible tile", async ({ page, mock }) => {
    for (let i = 0; i < 9; i++) mock.addSession({ name: `extra-${i}` }, false);
    await page.setViewportSize({ width: 800, height: 600 });
    await page.goto(mock.url);
    await expect(tile(page, "agent-display")).toHaveAttribute("data-live", "");
    await expect(tile(page, "billing-api")).toHaveAttribute("data-live", "");
    await tile(page, "scratch").scrollIntoViewIfNeeded();
    await expect(tile(page, "agent-display")).not.toHaveAttribute("data-live", "");
    await expect(page.locator(".tile[data-live]")).toHaveCount(2);
    for (const t of await page.locator(".tile[data-live]").all()) await expect(t).toBeInViewport();
    await expect.poll(() => mock.sockets).toBeLessThanOrEqual(2);
  });
});

test("a background tab lets its streams go and shows snapshots", async ({ page, mock }) => {
  await page.clock.install();
  await page.goto(mock.url);
  await expect(page.locator(".tile[data-live]")).toHaveCount(3);
  await page.evaluate(() => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await page.clock.runFor(10_500);
  await expect(page.locator(".tile[data-live]")).toHaveCount(0);
  await expect.poll(() => mock.sockets).toBe(0);
  await expect(page.locator("canvas.snapshot[data-drawn]")).toHaveCount(3);
  await page.evaluate(() => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "visible" });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await expect(page.locator(".tile[data-live]")).toHaveCount(3);
});

test("sessions come and go through the event stream", async ({ page, mock }) => {
  await page.goto(mock.url);
  await expect(page.getByTestId("tile")).toHaveCount(3);
  mock.addSession({ name: "new-one", state: "starting" });
  await expect(tile(page, "new-one")).toBeVisible();
  await expect(tile(page, "new-one").locator(".badge.state")).toHaveText("Starting");
  mock.update("new-one", { state: "ready", human_active: true });
  await expect(tile(page, "new-one").locator(".badge.state")).toBeHidden();
  await expect(tile(page, "new-one")).toHaveAttribute("data-driving", "");
  await expect(tile(page, "new-one")).toHaveAttribute("data-live", "");
  mock.remove("billing-api");
  await expect(tile(page, "billing-api")).toHaveCount(0);
  await expect(page.getByTestId("session-count")).toHaveText("3 sessions");
});

test("agent-written text stays text", async ({ page, mock }) => {
  mock.addSession(
    { name: "evil", cwd: "/tmp/<img src=x onerror=alert(1)>", owner: { pid: 1, exe: "/bin/<b>sh</b>", cmdline: ["<script>"] } },
    false,
  );
  await page.goto(mock.url);
  const t = tile(page, "evil");
  await expect(t.locator(".tile-cwd")).toHaveText("/tmp/<img src=x onerror=alert(1)>");
  expect(await t.locator("img, b, script").count()).toBe(0);
});

test("the empty state says how to start a session", async ({ page, mock }) => {
  for (const n of [...mock.sessions.keys()]) mock.remove(n);
  await page.goto(mock.url);
  await expect(page.getByTestId("empty")).toContainText("No sessions running");
  await expect(page.getByTestId("empty")).toContainText("agent-display session");
  mock.addSession({ name: "first" });
  await expect(page.getByTestId("empty")).toBeHidden();
  await expect(tile(page, "first")).toBeVisible();
});

test("the grid shows when the event stream is lost and recovers", async ({ page, mock }) => {
  await page.goto(mock.url);
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open");
  mock.dropEvents();
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", /lost|open/);
  mock.addSession({ name: "after-drop" }, false);
  // The event stream reconnects by itself and starts with a snapshot.
  await expect(tile(page, "after-drop")).toBeVisible({ timeout: 10_000 });
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open");
});

test("tiles grow to use a wide window", async ({ page, mock }) => {
  for (let i = 0; i < 5; i++) mock.addSession({ name: `wide-${i}` }, false);
  await page.setViewportSize({ width: 3440, height: 1440 });
  await page.goto(mock.url);
  await expect(page.getByTestId("tile")).toHaveCount(8);
  const boxes = await page.getByTestId("tile").evaluateAll((els) => els.map((e) => e.getBoundingClientRect().toJSON() as DOMRect));
  for (const b of boxes) expect(b.width).toBeGreaterThan(500);
  // The first row reaches across the window.
  const right = Math.max(...boxes.filter((b) => b.top === boxes[0]!.top).map((b) => b.right));
  expect(right).toBeGreaterThan(3440 - 60);
});

for (const scheme of ["light", "dark"] as const) {
  test(`keyboard focus is visible on tiles and segmented controls (${scheme})`, async ({ page, mock }) => {
    await page.emulateMedia({ colorScheme: scheme });
    await page.goto(mock.url);
    await expect(page.getByTestId("tile")).toHaveCount(3);
    const ring = (sel: string) =>
      page
        .locator(sel)
        .first()
        .evaluate((e) => getComputedStyle(e).boxShadow);
    const first = page.locator(".tile-link").first();
    await page.keyboard.press("Tab");
    // Tab through the top bar to the first tile.
    for (let i = 0; i < 5 && !(await first.evaluate((e) => e === document.activeElement)); i++) await page.keyboard.press("Tab");
    await expect(first).toBeFocused();
    const unfocused = await page
      .locator(".tile-link")
      .nth(1)
      .evaluate((e) => getComputedStyle(e).boxShadow);
    expect(await ring(".tile-link:focus-visible")).not.toBe(unfocused);
    expect(await ring(".tile-link:focus-visible")).toMatch(/rgb|color/);
    // The checked radio of a segmented control.
    await page.keyboard.press("Enter");
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    const fit = page.getByRole("radio", { name: "Fit" });
    const before = await fit.evaluate((e) => getComputedStyle(e).boxShadow);
    await page.getByRole("radio", { name: "Interact" }).focus();
    await page.keyboard.press("Tab");
    await expect(fit).toBeFocused();
    const after = await fit.evaluate((e) => getComputedStyle(e).boxShadow);
    expect(after).not.toBe(before);
    await page.screenshot({ path: `test-results/screens/focus-${scheme}.png`, animations: "disabled" });
  });
}

// Tiles the dashboard has no room for show snapshots, quietly (the
// fixture fails on console errors), and the event stream refused for
// the same reason says so instead of "Lost the connection".
test("refused for too many streams, tiles show snapshots and the list says why", async ({ page, mock }) => {
  mock.wsRefuse = 4004;
  await page.goto(mock.url);
  await expect(page.getByTestId("tile")).toHaveCount(3);
  const t = tile(page, "scratch");
  await expect(t.locator("canvas.snapshot[data-drawn]")).toHaveCount(1, { timeout: 8000 });
  expect(mock.screenshots.get("scratch") ?? 0).toBeGreaterThan(0);
  await expect(t).not.toHaveAttribute("data-live", "");
  mock.eventsRefuse = 4004;
  mock.dropEvents();
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "full");
  await expect(page.locator(".banner")).toContainText("Too many open streams");
  await expect(page.locator(".banner")).not.toContainText("Lost the connection");
  mock.eventsRefuse = null;
  mock.wsRefuse = null;
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open", { timeout: 10_000 });
  await expect(page.locator(".banner")).toBeHidden();
});

// An event socket that stays connecting (the upgrade never
// answered) is given up after about 10 s and opened again.
test("an event socket stuck connecting is opened again", async ({ page, mock, problems }) => {
  test.setTimeout(45_000);
  problems.expect(/closed before the connection is established/);
  await page.goto(mock.url);
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open");
  mock.eventsHang = true;
  const before = mock.eventUpgrades;
  mock.dropEvents();
  await expect.poll(() => mock.eventUpgrades).toBeGreaterThan(before);
  const stuck = mock.eventUpgrades;
  mock.eventsHang = false;
  await expect.poll(() => mock.eventUpgrades, { timeout: 20_000 }).toBeGreaterThan(stuck);
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open", { timeout: 5000 });
});

test("a tile's link is named by its session and described by the tile's details", async ({ page, mock }) => {
  mock.update("agent-display", { human_active: true });
  mock.addSession({ name: "later", state: "starting" });
  await page.goto(mock.url);
  await expect(page.getByRole("link", { name: "agent-display", exact: true })).toHaveAccessibleDescription(
    /^Owner codex 51002, directory \/home\/dev\/src\/agent-display, up 1h \d+m, person driving/,
  );
  await expect(page.getByRole("link", { name: "later", exact: true })).toHaveAccessibleDescription(/, starting$/);
});
