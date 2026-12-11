// Session states and details the viewer and grid track over time:
// starting sessions, a stop that never finishes, a page inside its own
// session, bad deep links, owner labels, runs after a reconnect, ticking
// uptimes and putting the desktop size back after Resize desktop.
import { expect, nonBlank, openViewer, test, tile, viewerCanvas } from "./fixtures.ts";

const name = "billing-api";

test("a starting session shows as starting and connects once it is ready", async ({ page, mock }) => {
  mock.addSession({ name: "fresh", state: "starting", display: "" });
  await page.goto(mock.url);
  const t = tile(page, "fresh");
  await expect(t.locator(".badge.state")).toHaveText("Starting");
  await page.goto(`${mock.url}/#/s/fresh`);
  const viewer = page.getByTestId("viewer");
  await expect(viewer).toHaveAttribute("data-state", "starting");
  await expect(page.getByTestId("overlay")).toContainText("fresh is starting");
  await expect(page.getByTestId("conn-status")).toHaveText("Starting…");
  await page.waitForTimeout(1500);
  // No stream, screenshot or window request while it starts.
  expect(mock.streams.filter((s) => s.name === "fresh")).toHaveLength(0);
  expect(mock.screenshots.get("fresh") ?? 0).toBe(0);
  mock.update("fresh", { state: "ready", display: ":120" });
  await expect(viewer).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
  expect(mock.streams.filter((s) => s.name === "fresh")).toHaveLength(1);
});

test.describe("when a stop never finishes", () => {
  test("the viewer says so after 30 s and offers stop again", async ({ page, mock }) => {
    mock.stopHangs = true;
    await page.clock.install();
    await openViewer(page, mock, name);
    await page.getByRole("button", { name: "Stop session" }).click();
    await page.getByTestId("stop-confirm").getByRole("button", { name: "Stop session" }).click();
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "stopping");
    await page.clock.fastForward(31_000);
    await expect(page.getByTestId("viewer")).not.toHaveAttribute("data-state", "stopping");
    await expect(page.locator(".stop-area")).toContainText("hasn't ended 30 s after the stop request");
    await expect(page.locator(".stop-area").getByRole("button", { name: "Stop session" })).toBeEnabled();
  });
});

test("a page inside the session it shows starts in View only", async ({ page, mock }) => {
  mock.inside.add(name);
  await openViewer(page, mock, name);
  await expect(page.getByTestId("conn-status")).toHaveText("Connected, view only");
  await expect(page.getByTestId("inside-note")).toBeVisible();
  // It never opened an interactive stream first.
  expect(mock.streams.filter((s) => s.name === name).map((s) => s.viewOnly)).toEqual([true]);
  // Interact is still one click away.
  await page.getByRole("radio", { name: "Interact" }).click();
  await expect(page.getByTestId("conn-status")).toHaveText("Connected, interactive");
});

test("a deep link with a name that can't exist says no such session", async ({ page, mock }) => {
  await page.goto(`${mock.url}/#/s/MyRepo`);
  const viewer = page.getByTestId("viewer");
  await expect(viewer).toHaveAttribute("data-state", "notfound");
  await expect(page.getByTestId("overlay")).toContainText("No session named MyRepo");
  // A missing session has no record to show.
  await expect(page.getByTestId("session-info")).toBeHidden();
  await expect(page.getByTestId("runs")).toBeHidden();
  await expect(page.getByText("No programs started with run yet")).toBeHidden();
  expect(mock.streams).toHaveLength(0);
  await page.goto(`${mock.url}/#/s/nope`);
  await expect(viewer).toHaveAttribute("data-state", "notfound");
  await expect(page.getByTestId("session-info")).toBeHidden();
});

test("the owner label uses the name the owner was started by", async ({ page, mock }) => {
  mock.addSession({
    name: "dog",
    owner: { pid: 4103797, exe: "/home/u/.local/share/claude/versions/2.1.332", cmdline: ["claude", "--resume"] },
  });
  await page.goto(mock.url);
  await expect(tile(page, "dog").locator(".tile-owner")).toHaveText("claude 4103797");
});

test("runs that changed while the event stream was down are fetched again", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const runs = page.getByTestId("runs");
  await expect(runs.locator(".run").nth(2).locator(".pill")).toHaveText("running");
  mock.dropEvents();
  // The run ends while no stream is connected, so no event carries it.
  const m = mock.sessions.get(name)!;
  m.runs[0] = { ...m.runs[0]!, ended_at: new Date().toISOString(), exit_code: 0 };
  await expect(runs.locator(".run").nth(2).locator(".pill")).toHaveText("exit 0", { timeout: 10_000 });
});

test("uptimes tick in the grid and the viewer", async ({ page, mock }) => {
  mock.addSession({ name: "young", started_at: new Date(Date.now() - 5_000).toISOString() });
  await page.goto(mock.url);
  const up = tile(page, "young").locator(".tile-uptime");
  const first = await up.textContent();
  expect(first).toMatch(/^\d+s$/);
  await expect(up).not.toHaveText(first!, { timeout: 3000 });
  await page.goto(`${mock.url}/#/s/young`);
  const info = page.getByTestId("session-info");
  const uptime = info.locator("dd").nth(5);
  const before = await uptime.textContent();
  await expect(uptime).not.toHaveText(before!, { timeout: 3000 });
});

test("leaving Resize desktop puts the desktop back to its size", async ({ page, mock, problems }) => {
  problems.expect(/willReadFrequently/);
  await openViewer(page, mock, name);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(name, false).resizes.length).toBeGreaterThan(0);
  const [w, h] = mock.inputOf(name, false).resizes.at(-1)!;
  const note = page.getByTestId("resize-note");
  await expect(note).toContainText(`now ${w}×${h}`);
  await expect(note).toContainText("Leaving Resize desktop puts it back to 1600×900");
  await page.getByRole("radio", { name: "Fit" }).click();
  await expect.poll(() => mock.inputOf(name, false).resizes.at(-1)).toEqual([1600, 900]);
  await expect(page.getByTestId("session-info")).toContainText("1600 × 900");
  await expect(note).toBeHidden();
});

test("entering Resize desktop at the desktop's own size still sends the size", async ({ page, mock, problems }) => {
  problems.expect(/willReadFrequently/);
  await openViewer(page, mock, name);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(name, false).resizes.length).toBeGreaterThan(0);
  const [w, h] = mock.inputOf(name, false).resizes.at(-1)!;
  await page.getByRole("radio", { name: "1:1" }).click();
  await expect.poll(() => mock.inputOf(name, false).resizes.at(-1)).toEqual([1600, 900]);
  // Asking for the size from before the first resize ended the restore.
  await expect.poll(() => mock.sessions.get(name)!.restore ?? null).toBeNull();
  // A desktop already at the window's size: the request goes out anyway,
  // so the dashboard counts this stream as one in Resize desktop.
  mock.update(name, { width: w, height: h });
  for (const st of mock.openStreams(name)) st.rfb?.serverResize(w, h);
  await expect(page.locator("[data-testid=screen] canvas")).toHaveJSProperty("width", w);
  const n = mock.inputOf(name, false).resizes.length;
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(name, false).resizes.length).toBe(n + 1);
  expect(mock.inputOf(name, false).resizes.at(-1)).toEqual([w, h]);
  const note = page.getByTestId("resize-note");
  await expect(note).toContainText(`now ${w}×${h}`);
  await expect(note).toContainText(`Leaving Resize desktop puts it back to ${w}×${h}`);
  // Only once: noVNC's own checks after the answer send nothing more.
  await page.waitForTimeout(500);
  expect(mock.inputOf(name, false).resizes.length).toBe(n + 1);
});

test("a session that is stopping shows as stopping until it is removed", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const viewer = page.getByTestId("viewer");
  // As the dashboard does: the session says it is stopping and its
  // streams close with 4000; the list drops it once it has exited.
  mock.update(name, { state: "stopping" });
  mock.drop(name, 4000);
  await expect(viewer).toHaveAttribute("data-state", "stopping");
  await expect(page.getByTestId("overlay")).toContainText(`Stopping ${name}`);
  await expect(page.getByTestId("conn-status")).toHaveText("Stopping…");
  await page.waitForTimeout(1000);
  await expect(viewer).toHaveAttribute("data-state", "stopping");
  await expect(page.getByTestId("overlay")).not.toContainText("has ended");
  mock.remove(name);
  await expect(viewer).toHaveAttribute("data-state", "ended");
  await expect(page.getByTestId("overlay")).toContainText(`${name} has ended`);
  // No reconnect after 4000.
  expect(mock.streams.filter((s) => s.name === name)).toHaveLength(1);
});

test("focusing a window that is gone says so", async ({ page, mock, problems }) => {
  problems.expect(/status of 404/);
  await openViewer(page, mock, name);
  const chromium = page.getByTestId("windows").getByRole("button", { name: /Chromium/ });
  await expect(chromium).toBeVisible();
  mock.sessions.get(name)!.windows.pop();
  await chromium.click();
  await expect(page.locator(".toast")).toContainText("no window with id 0x00c00007");
});
