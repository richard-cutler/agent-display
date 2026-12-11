import { expect, nonBlank, openViewer, test, tile, viewerCanvas } from "./fixtures.ts";

const name = "billing-api";

test("the viewer paints a real frame and sends pointer and keys", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  expect(mock.openStreams(name).filter((s) => !s.viewOnly)).toHaveLength(1);
  const canvas = viewerCanvas(page);
  await canvas.click({ position: { x: 60, y: 60 } });
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-keyboard", "");
  await expect.poll(() => mock.inputOf(name, false).pointers).toBeGreaterThan(0);
  await page.keyboard.type("hi");
  await expect.poll(() => mock.inputOf(name, false).keysyms).toEqual(expect.arrayContaining([0x68, 0x69]));
  // Page shortcuts stay quiet while the desktop has the keyboard.
  await page.keyboard.press("g");
  await expect(page).toHaveURL(new RegExp(`#/s/${name}$`));
  await expect(page.getByTestId("conn-status")).toHaveText("Connected, interactive");
});

test("view only reconnects with a view-only stream that sends no input", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  await page.getByRole("radiogroup", { name: "Input" }).getByRole("radio", { name: "View only" }).click();
  await expect.poll(() => mock.openStreams(name).map((s) => s.viewOnly)).toEqual([true]);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
  await expect(page.getByTestId("conn-status")).toHaveText("Connected, view only");
  // The new stream opened only after the old one closed.
  expect(mock.maxBySession.get(name)).toBe(1);
  await viewerCanvas(page).click({ position: { x: 80, y: 80 } });
  await page.keyboard.type("abc");
  await page.mouse.move(200, 200);
  await page.waitForTimeout(300);
  const vo = mock.inputOf(name, true);
  expect(vo.pointers + vo.keys + vo.cuts.length + vo.resizes.length).toBe(0);
  await expect(page.getByRole("button", { name: "Send keys" })).toBeDisabled();
  await expect(page.getByRole("radio", { name: "Resize desktop" })).toBeDisabled();
  await expect(page.getByTestId("screen").locator("..")).toHaveAttribute("role", "img");
  // And back.
  await page.keyboard.press("Escape");
  await page.getByTestId("panel").click({ position: { x: 5, y: 300 } });
  await page.keyboard.press("v");
  await expect.poll(() => mock.openStreams(name).map((s) => s.viewOnly)).toEqual([false]);
});

test("scaling: Fit scales down, 1:1 is crisp, Resize desktop follows the window", async ({ page, mock, problems }) => {
  // noVNC reads its canvas back when the desktop is resized.
  problems.expect(/willReadFrequently/);
  await openViewer(page, mock, name);
  const canvas = viewerCanvas(page);
  const cssWidth = () => canvas.evaluate((c: HTMLCanvasElement) => c.getBoundingClientRect().width);
  // Fit: 1600 px of desktop in the stage left of the panel.
  const stage = await page.locator(".stage").boundingBox();
  expect(await cssWidth()).toBeLessThan(1600);
  expect(Math.round(await cssWidth())).toBe(Math.round(stage!.width));
  await expect(page.getByTestId("resize-note")).toBeHidden();

  await page.getByRole("radio", { name: "1:1" }).click();
  await expect.poll(cssWidth).toBe(1600);
  await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");
  expect(await canvas.evaluate((c) => getComputedStyle(c).imageRendering)).toBe("pixelated");

  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect(page.getByTestId("resize-note")).toBeVisible();
  await expect(page.getByTestId("resize-note")).toContainText("coordinates the agent works with");
  await expect.poll(() => mock.inputOf(name, false).resizes.length).toBeGreaterThan(0);
  const [w, h] = mock.inputOf(name, false).resizes.at(-1)!;
  expect(Math.abs(w - stage!.width)).toBeLessThan(4);
  expect(Math.abs(h - stage!.height)).toBeLessThan(4);
  await expect(page.getByTestId("session-info")).toContainText(`${w} × ${h}`);

  // Fit or 1:1 is remembered; Resize desktop never is.
  await page.reload();
  await expect(page.getByRole("radio", { name: "1:1" })).toHaveAttribute("aria-checked", "true");
  await page.keyboard.press("1");
  await expect(page.getByRole("radio", { name: "Fit" })).toHaveAttribute("aria-checked", "true");
});

test("the side panel collapses to a handle and the desktop takes the window", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  await page.getByRole("button", { name: "Hide side panel (p)" }).click();
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-panel", "closed");
  const handle = page.getByRole("button", { name: "Show side panel" });
  await expect(handle).toBeVisible();
  await expect.poll(async () => (await page.locator(".stage").boundingBox())?.width).toBe(1440);
  await expect.poll(async () => Math.round((await viewerCanvas(page).boundingBox())?.height ?? 0)).toBe(810);
  await handle.click();
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-panel", "open");
  await page.keyboard.press("p");
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-panel", "closed");
});

test("send keys menu sends combinations the browser keeps", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  await page.getByRole("button", { name: "Send keys" }).click();
  const menu = page.getByRole("menu", { name: "Send keys" });
  await expect(menu).toBeVisible();
  await menu.getByRole("menuitem", { name: /Ctrl\+Alt\+Del/ }).click();
  await expect(menu).toBeHidden();
  await expect.poll(() => mock.inputOf(name, false).keysyms).toEqual([0xffe3, 0xffe9, 0xffff]);
  await page.getByRole("button", { name: "Send keys" }).click();
  await menu.getByRole("menuitem", { name: /Alt\+F4/ }).click();
  await expect.poll(() => mock.inputOf(name, false).keysyms.slice(3)).toEqual([0xffe9, 0xffc1]);
  await page.getByRole("button", { name: "Send keys" }).click();
  await menu.getByRole("menuitem", { name: /Super/ }).click();
  await expect.poll(() => mock.inputOf(name, false).keysyms.slice(5)).toEqual([0xffeb]);
  // Escape closes it without sending.
  await page.getByRole("button", { name: "Send keys" }).click();
  await page.keyboard.press("Escape");
  await expect(menu).toBeHidden();
  expect(mock.inputOf(name, false).keysyms).toHaveLength(6);
});

test("send keys releases the modifiers after the key, with a pause", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const menu = page.getByRole("menu", { name: "Send keys" });
  const send = async (item: RegExp, n: number) => {
    const from = mock.inputOf(name, false).keyEvents.length;
    await page.getByRole("button", { name: "Send keys" }).click();
    await menu.getByRole("menuitem", { name: item }).click();
    await expect.poll(() => mock.inputOf(name, false).keyEvents.length - from).toBe(n);
    return mock.inputOf(name, false).keyEvents.slice(from);
  };
  const order = (ev: [number, boolean, number][]) => ev.map(([sym, down]) => [sym, down]);
  // Modifier down, key down, key up, then the modifier up about 80 ms later.
  const altTab = await send(/Alt\+Tab/, 4);
  expect(order(altTab)).toEqual([
    [0xffe9, true],
    [0xff09, true],
    [0xff09, false],
    [0xffe9, false],
  ]);
  expect(altTab[3]![2] - altTab[2]![2]).toBeGreaterThanOrEqual(60);
  const cad = await send(/Ctrl\+Alt\+Del/, 6);
  expect(order(cad)).toEqual([
    [0xffe3, true],
    [0xffe9, true],
    [0xffff, true],
    [0xffff, false],
    [0xffe9, false],
    [0xffe3, false],
  ]);
  expect(cad[4]![2] - cad[3]![2]).toBeGreaterThanOrEqual(60);
  expect(order(await send(/Escape/, 2))).toEqual([
    [0xff1b, true],
    [0xff1b, false],
  ]);
});

test("windows list focuses a window on click", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const list = page.getByTestId("windows");
  await expect(list.getByRole("button")).toHaveCount(2);
  const chromium = list.getByRole("button", { name: /Chromium/ });
  await expect(chromium).not.toHaveAttribute("aria-current", "true");
  await chromium.click();
  await expect.poll(() => mock.focusCalls).toEqual([{ name, id: "0x00c00007" }]);
  await expect(chromium).toHaveAttribute("aria-current", "true");
  // It stays where it was clicked: Terminal is still first.
  await expect(list.getByRole("button").nth(1)).toContainText("Chromium");
  await expect(list.getByRole("button", { name: /Terminal/ })).not.toHaveAttribute("aria-current", "true");
  // Titles are text, never markup.
  mock.sessions.get(name)!.windows.push({
    id: "0x1",
    title: "<img src=x onerror=alert(1)>",
    class: "evil",
    pid: 1,
    x: 0,
    y: 0,
    width: 10,
    height: 10,
    focused: false,
  });
  await page.getByRole("button", { name: "Refresh windows" }).click();
  await expect(list.getByText("<img src=x onerror=alert(1)>")).toBeVisible();
  expect(await list.locator("img").count()).toBe(0);
});

test("session info and recent runs stay current", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const info = page.getByTestId("session-info");
  await expect(info).toContainText("claude 41233");
  await expect(info).toContainText("/home/dev/src/billing-api");
  await expect(info).toContainText(":101");
  await expect(info).toContainText("1600 × 900");
  await expect(info).toContainText("47m");
  const runs = page.getByTestId("runs");
  await expect(runs.locator(".run")).toHaveCount(3);
  // Newest first.
  await expect(runs.locator(".run").first()).toContainText("false");
  await expect(runs.locator(".run").first().locator(".pill")).toHaveText("exit 1");
  await expect(runs.locator(".run").nth(1)).toContainText(`pnpm test -- --grep "it's slow"`);
  await expect(runs.locator(".run").nth(2).locator(".pill")).toHaveText("running");
  const r = mock.addRun(name, { argv: ["make", "build"], detached: true });
  await expect(runs.locator(".run").first()).toContainText("make build");
  await expect(runs.locator(".run").first().locator(".pill")).toHaveText("running");
  mock.addRun(name, { ...r, ended_at: new Date().toISOString(), signal: "SIGTERM" });
  await expect(runs.locator(".run").first().locator(".pill")).toHaveText("SIGTERM");
  mock.update(name, { human_active: true, viewers: 3 });
  await expect(page.getByTestId("panel").locator(".chips")).toContainText("Person driving");
  await expect(page.getByTestId("panel").locator(".chips")).toContainText("3 viewers");
});

test("stop asks inside the page, then the viewer shows the session ended", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  await page.getByRole("button", { name: "Stop session" }).click();
  const confirm = page.getByTestId("stop-confirm");
  await expect(confirm).toContainText(`Stop ${name}?`);
  await confirm.getByRole("button", { name: "Cancel" }).click();
  await expect(confirm).toBeHidden();
  expect(mock.stopCalls).toEqual([]);
  await page.getByRole("button", { name: "Stop session" }).click();
  await confirm.getByRole("button", { name: "Stop session" }).click();
  await expect.poll(() => mock.stopCalls).toEqual([name]);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "ended");
  await expect(page.getByTestId("overlay")).toContainText(`${name} has ended`);
  await expect(page.getByTestId("conn-status")).toHaveText("Session ended");
  // No reconnect after 4000.
  await page.waitForTimeout(1500);
  expect(mock.streams.filter((s) => s.name === name)).toHaveLength(1);
  await page.getByRole("link", { name: "Back to all sessions" }).click();
  await expect(page).toHaveURL(/#\/$/);
  await expect(tile(page, name)).toHaveCount(0);
  await expect(page.getByTestId("tile")).toHaveCount(2);
});

test("a dropped stream reconnects after a countdown, with backoff and a reconnect button", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  mock.wsRefuse = 1011;
  mock.drop(name);
  const viewer = page.getByTestId("viewer");
  await expect(viewer).toHaveAttribute("data-state", "retrying");
  await expect(page.getByTestId("overlay")).toContainText("Connection lost");
  await expect(page.getByTestId("countdown")).toHaveText(/^[01]$/);
  await expect(page.getByTestId("conn-status")).toHaveText(/Reconnecting in [01] s/);
  // The last frame stays behind the overlay.
  await expect(page.locator(".backdrop")).toBeVisible();
  // The retry fails too; the next wait is longer.
  await expect.poll(() => mock.streams.filter((s) => s.name === name).length, { timeout: 4000 }).toBeGreaterThanOrEqual(2);
  await expect(page.getByTestId("countdown")).toHaveText(/^[12]$/);
  mock.wsRefuse = null;
  await page.getByRole("button", { name: "Reconnect now" }).click();
  await expect(viewer).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
  expect(mock.maxBySession.get(name)).toBe(1);
});

test("close code 4000 ends the viewer without retrying", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  mock.drop(name, 4000);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "ended");
  await expect(page.getByTestId("overlay")).toContainText("has ended");
  await page.waitForTimeout(1500);
  expect(mock.streams.filter((s) => s.name === name)).toHaveLength(1);
});

test("a deep link opens the viewer; an unknown name says so", async ({ page, mock }) => {
  await page.goto(`${mock.url}/#/s/scratch`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-name", "scratch");
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect(page).toHaveTitle("scratch · agent-display");
  await page.goto(`${mock.url}/#/s/nope`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "notfound");
  await expect(page.getByTestId("overlay")).toContainText("No session named nope");
});

test("keyboard shortcuts: g, [, ], v, p and the ? help", async ({ page, mock }) => {
  await openViewer(page, mock, "billing-api");
  const viewer = page.getByTestId("viewer");
  await page.keyboard.press("]");
  await expect(page).toHaveURL(/#\/s\/scratch$/);
  await expect(viewer).toHaveAttribute("data-name", "scratch");
  await expect(viewer).toHaveAttribute("data-state", "connected");
  await page.keyboard.press("]");
  await expect(page).toHaveURL(/#\/s\/agent-display$/);
  // A quick press before the viewer switched still counts from the address bar.
  await page.keyboard.press("[");
  await expect(page).toHaveURL(/#\/s\/scratch$/);
  await expect(viewer).toHaveAttribute("data-name", "scratch");
  await expect(viewer).toHaveAttribute("data-state", "connected");
  // One viewer stream at a time while switching.
  for (const n of ["billing-api", "scratch", "agent-display"]) expect(mock.maxBySession.get(n) ?? 0).toBeLessThanOrEqual(1);
  await page.keyboard.press("v");
  await expect(page.getByRole("radio", { name: "View only" })).toHaveAttribute("aria-checked", "true");
  await page.keyboard.press("?");
  const help = page.getByTestId("help");
  await expect(help).toBeVisible();
  await expect(help).toContainText("Previous session");
  await expect(help).toContainText("Full screen");
  await page.keyboard.press("Escape");
  await expect(help).toBeHidden();
  await page.keyboard.press("g");
  await expect(page).toHaveURL(/#\/$/);
  await expect(page.getByTestId("grid")).toBeVisible();
  await page.keyboard.press("?");
  await expect(help).toBeVisible();
});

test("full screen collapses the panel and comes back", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  await page.keyboard.press("f");
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-fullscreen", "");
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-panel", "closed");
  expect(await page.evaluate(() => document.fullscreenElement?.getAttribute("data-testid"))).toBe("viewer");
  await page.evaluate(() => document.exitFullscreen());
  await expect(page.getByTestId("viewer")).not.toHaveAttribute("data-fullscreen", "");
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-panel", "open");
  // Holding Escape leaves full screen; a tap goes to the desktop.
  await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
  await page.keyboard.press("f");
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-fullscreen", "");
  await expect.poll(() => page.evaluate(() => document.activeElement?.tagName)).toBe("CANVAS");
  await page.keyboard.press("Escape");
  await page.waitForTimeout(1200);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-fullscreen", "");
  await expect.poll(() => mock.inputOf(name, false).keysyms).toContain(0xff1b);
  await page.keyboard.down("Escape");
  await expect(page.getByTestId("viewer")).not.toHaveAttribute("data-fullscreen", "", { timeout: 3000 });
  await page.keyboard.up("Escape");
});

test("screenshot downloads a PNG", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download screenshot" }).click();
  const d = await download;
  // Local time, as the person reads their clock.
  const now = new Date();
  const day = `${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, "0")}-${String(now.getDate()).padStart(2, "0")}`;
  expect(d.suggestedFilename()).toMatch(new RegExp(`^${name}-${day}-\\d\\d-\\d\\d-\\d\\d\\.png$`));
  expect(mock.screenshots.get(name)).toBeGreaterThan(0);
});

test.describe("with clipboard permissions", () => {
  test.use({ permissions: ["clipboard-read", "clipboard-write"] });

  test("screenshot copies a PNG to the clipboard", async ({ page, mock }) => {
    await openViewer(page, mock, name);
    await page.getByRole("button", { name: "Copy screenshot to the clipboard" }).click();
    await expect(page.locator(".toast")).toContainText("Screenshot copied (1600×900)");
    const types = await page.evaluate(async () => (await navigator.clipboard.read()).flatMap((i) => i.types));
    expect(types).toContain("image/png");
  });
});

test("the windows list refreshes itself, in window id order, as one tab stop", async ({ page, mock }) => {
  const wins = mock.sessions.get(name)!.windows;
  for (let i = 0; i < 30; i++) {
    wins.push({
      id: `0x${(0x01000000 + i).toString(16)}`,
      title: `window ${i}`,
      class: "xterm",
      pid: 100 + i,
      x: 0,
      y: 0,
      width: 300,
      height: 200,
      focused: false,
    });
  }
  await openViewer(page, mock, name);
  const list = page.getByTestId("windows");
  await expect(list.getByRole("button")).toHaveCount(32);
  await expect(list.getByRole("button").first()).toContainText("Terminal");
  // A title change and a new focus show up without a click.
  wins[0]!.title = "Terminal: make test";
  for (const w of wins) w.focused = w.title === "window 7";
  // The focused window is marked where it is, not moved to the top.
  await expect(list.getByRole("button", { name: /window 7\b/ })).toHaveAttribute("aria-current", "true", { timeout: 5000 });
  await expect(list.getByRole("button").nth(9)).toContainText("window 7");
  await expect(list.getByRole("button").first()).toContainText("Terminal");
  await expect(list.getByRole("button", { name: /Terminal: make test/ })).toBeVisible();
  // The list is scrollable rather than as tall as its windows.
  const box = (await list.boundingBox())!;
  expect(box.height).toBeLessThanOrEqual(325);
  // One tab stop: Tab into the list, arrows move, Tab leaves it.
  await list.getByRole("button").first().focus();
  await page.keyboard.press("ArrowDown");
  await expect(list.getByRole("button").nth(1)).toBeFocused();
  await page.keyboard.press("End");
  await expect(list.getByRole("button").last()).toBeFocused();
  await page.keyboard.press("Home");
  await page.keyboard.press("ArrowDown");
  const focused = await page.evaluate(() => document.activeElement?.getAttribute("data-id"));
  // A refresh keeps the keyboard on the same window.
  wins[3]!.title = "renamed";
  await expect(list.getByRole("button", { name: /renamed/ })).toBeVisible({ timeout: 5000 });
  expect(await page.evaluate(() => document.activeElement?.getAttribute("data-id"))).toBe(focused);
  expect(await list.locator('button[tabindex="0"]').count()).toBe(1);
  await page.keyboard.press("Tab");
  expect(await page.evaluate(() => document.activeElement?.closest("[data-testid=windows]") === null)).toBe(true);
});

test("a foreground run that ended says why it has no exit status", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const runs = page.getByTestId("runs");
  const fg = runs.locator(".run").filter({ hasText: "pnpm test" });
  await expect(fg.locator(".pill")).toHaveText("ended");
  await expect(fg.locator(".pill")).toHaveAttribute("title", /not available for foreground runs/);
  // A detached run keeps its exit code and no such note.
  const det = runs.locator(".run").filter({ hasText: /^false/ });
  await expect(det.locator(".pill")).toHaveText("exit 1");
  await expect(det.locator(".pill")).not.toHaveAttribute("title", /.+/);
});

test("program-written text loses bidi overrides and is isolated; window classes are short", async ({ page, mock }) => {
  const m = mock.sessions.get(name)!;
  m.windows = [
    {
      id: "0x2",
      title: "safe ‮txt.exe‬ name",
      class: "google-chrome (/tmp/profiles/a/very/long/profile).Google-chrome",
      pid: 3,
      x: 0,
      y: 0,
      width: 10,
      height: 10,
      focused: true,
    },
    { id: "0x3", title: "Terminal", class: "xterm.XTerm", pid: 4, x: 0, y: 0, width: 10, height: 10, focused: false },
  ];
  mock.addRun(name, { argv: ["xterm", "-T", "‮evil⁦"], detached: true });
  await openViewer(page, mock, name);
  const list = page.getByTestId("windows");
  const first = list.locator(".window").first();
  await expect(first.locator(".window-title")).toHaveText("safe txt.exe name");
  await expect(first.locator(".window-class")).toHaveText("Google-chrome");
  expect(await first.getAttribute("title")).not.toMatch(/[‪-‮⁦-⁩]/);
  expect(await first.getAttribute("title")).toContain("google-chrome (/tmp/profiles/a/very/long/profile).Google-chrome");
  await expect(list.locator(".window").nth(1).locator(".window-class")).toHaveText("XTerm");
  const argv = page.getByTestId("runs").locator(".run-argv").first();
  await expect(argv).toHaveText("xterm -T evil");
  for (const el of [first.locator(".window-title"), argv]) {
    expect(await el.evaluate((e) => getComputedStyle(e).unicodeBidi)).toBe("isolate");
  }
});

for (const scheme of ["light", "dark"] as const) {
  test(`the paste box shows the focus ring (${scheme})`, async ({ page, mock, context }) => {
    await context.clearPermissions();
    await page.emulateMedia({ colorScheme: scheme });
    await openViewer(page, mock, name);
    const box = page.locator(".paste-box");
    await box.evaluate((e) => (e.closest(".clip-fallback") as HTMLElement).removeAttribute("hidden"));
    const before = await box.evaluate((e) => getComputedStyle(e).boxShadow);
    await box.focus();
    const after = await box.evaluate((e) => getComputedStyle(e).boxShadow);
    expect(after).not.toBe(before);
    expect(after).toMatch(/rgb|color/);
    await box.screenshot({ path: `test-results/screens/paste-focus-${scheme}.png` });
  });
}

test("the screenshot button says where the file goes", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const b = page.getByRole("button", { name: "Download screenshot" });
  await expect(b).toHaveAttribute("title", /download folder/);
});

// A stream the dashboard has no room for (4004) says so, not
// "Connection lost", and backs off.
test("a viewer refused for too many streams says so and backs off", async ({ page, mock }) => {
  mock.wsRefuse = 4004;
  await page.goto(`${mock.url}/#/s/${name}`);
  const viewer = page.getByTestId("viewer");
  await expect(viewer).toHaveAttribute("data-state", "retrying");
  await expect(page.getByTestId("overlay")).toContainText("Too many open streams");
  await expect(page.getByTestId("overlay")).not.toContainText("Connection lost");
  await expect(page.getByTestId("conn-status")).toHaveText(/Too many open streams; trying again in [01] s/);
  await expect.poll(() => mock.streams.filter((s) => s.name === name).length, { timeout: 4000 }).toBeGreaterThanOrEqual(2);
  await expect(page.getByTestId("countdown")).toHaveText(/^[12]$/);
  mock.wsRefuse = null;
  await page.getByRole("button", { name: "Try now" }).click();
  await expect(viewer).toHaveAttribute("data-state", "connected");
});

test("the send keys menu is one tab stop: arrow keys, Home and End move in it, Escape leaves it", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const button = page.getByRole("button", { name: "Send keys" });
  const menu = page.getByRole("menu", { name: "Send keys" });
  const items = menu.getByRole("menuitem");
  await button.focus();
  await page.keyboard.press("ArrowDown");
  await expect(items.first()).toBeFocused();
  await page.keyboard.press("ArrowDown");
  await expect(items.nth(1)).toBeFocused();
  await page.keyboard.press("End");
  await expect(items.last()).toBeFocused();
  // Past either end it wraps around.
  await page.keyboard.press("ArrowDown");
  await expect(items.first()).toBeFocused();
  await page.keyboard.press("ArrowUp");
  await expect(items.last()).toBeFocused();
  await page.keyboard.press("Home");
  await expect(items.first()).toBeFocused();
  expect(await items.evaluateAll((els) => els.filter((e) => (e as HTMLElement).tabIndex === 0).length)).toBe(1);
  await page.keyboard.press("Escape");
  await expect(menu).toBeHidden();
  await expect(button).toBeFocused();
  // ArrowUp on the button opens the menu at its last item.
  await page.keyboard.press("ArrowUp");
  await expect(items.last()).toBeFocused();
  // Enter sends the item, and none of the keys above went to the desktop.
  await page.keyboard.press("Enter");
  await expect(menu).toBeHidden();
  await expect.poll(() => mock.inputOf(name, false).keysyms).toEqual([0xff1b]);
});

test("connection changes are announced once each, and the stop confirmation is described", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const said = page.getByTestId("conn-announce");
  await expect(said).toHaveAttribute("role", "status");
  await expect(said).toHaveText("Connected, interactive");
  mock.update(name, { human_active: true });
  await expect(page.getByTestId("panel").locator(".badge.driving")).toHaveAttribute("title", "A person is using this desktop");
  await page.getByRole("button", { name: "Stop session" }).click();
  const confirm = page.getByRole("alertdialog", { name: "Confirm stop" });
  await expect(confirm).toHaveAccessibleDescription(new RegExp(`^Stop ${name}\\? Every program on this desktop is closed`));
  await confirm.getByRole("button", { name: "Cancel" }).click();
  mock.drop(name);
  // No countdown in it: the text changes once for the drop.
  await expect(said).toHaveText("Connection lost. Reconnecting.");
  await expect(said).toHaveText("Connected, interactive");
  mock.remove(name);
  await expect(said).toHaveText(`${name} has ended. The session stopped and its desktop is gone.`);
});
