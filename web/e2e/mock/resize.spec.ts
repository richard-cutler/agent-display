// Resize desktop is a choice for one viewer and one session: it is never
// saved, never carried to another session, and leaving it (by any route
// the page sees) asks for the old size back. The dashboard restores the
// size when the stream closes; e2e/real covers that part.
import type { Page } from "@playwright/test";
import { expect, openViewer, test, viewerCanvas } from "./fixtures.ts";
import type { MockDashboard } from "./server.ts";

const a = "billing-api";
const b = "scratch";

/** Waits until the desktop has the size the page last asked for, so no resize is still on its way. */
async function resized(page: Page, mock: MockDashboard, name: string): Promise<void> {
  await expect
    .poll(async () => {
      const want = mock.inputOf(name, false).resizes.at(-1);
      const have = await viewerCanvas(page).evaluate((c: HTMLCanvasElement) => [c.width, c.height]);
      return want !== undefined && want[0] === have[0] && want[1] === have[1];
    })
    .toBe(true);
}

test.beforeEach(({ problems }) => {
  // noVNC reads its canvas back when the desktop is resized.
  problems.expect(/willReadFrequently/);
});

test("Resize desktop isn't remembered across a reload", async ({ page, mock }) => {
  await openViewer(page, mock, a);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(a, false).resizes.length).toBeGreaterThan(0);
  await page.reload();
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect(page.getByRole("radio", { name: "Fit" })).toHaveAttribute("aria-checked", "true");
  const before = mock.streams.filter((s) => s.name === a && s.open && !s.viewOnly);
  expect(before).toHaveLength(1);
  await page.waitForTimeout(500);
  expect(before[0]!.input.resizes).toEqual([]);
});

test("Resize desktop doesn't carry over to the next session or a deep link", async ({ page, mock }) => {
  await page.goto(`${mock.url}/#/s/${a}`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await page.getByRole("radio", { name: "1:1" }).click();
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(a, false).resizes.length).toBeGreaterThan(0);
  // ] goes to the next session (scratch, after billing-api).
  await page.getByTestId("panel").click({ position: { x: 5, y: 300 } });
  await page.keyboard.press("]");
  await expect(page).toHaveURL(new RegExp(`#/s/${b}$`));
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect(page.getByRole("radio", { name: "1:1" })).toHaveAttribute("aria-checked", "true");
  // Leaving the first viewer asked for its size back.
  expect(mock.inputOf(a, false).resizes.at(-1)).toEqual([1600, 900]);
  await page.waitForTimeout(500);
  expect(mock.inputOf(b, false).resizes).toEqual([]);

  // A deep link in a new page of the same profile starts in 1:1 too.
  const other = await page.context().newPage();
  await other.goto(`${mock.url}/#/s/agent-display`);
  await expect(other.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect(other.getByRole("radio", { name: "1:1" })).toHaveAttribute("aria-checked", "true");
  await other.waitForTimeout(500);
  expect(mock.inputOf("agent-display", false).resizes).toEqual([]);
  await other.close();
});

test("switching to View only while in Resize desktop puts the size back", async ({ page, mock }) => {
  await openViewer(page, mock, a);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(a, false).resizes.length).toBeGreaterThan(0);
  expect(mock.inputOf(a, false).resizes.at(-1)).not.toEqual([1600, 900]);
  await page.getByRole("radio", { name: "View only" }).click();
  await expect.poll(() => mock.openStreams(a).map((s) => s.viewOnly)).toEqual([true]);
  expect(mock.inputOf(a, false).resizes.at(-1)).toEqual([1600, 900]);
  await expect(page.getByRole("radio", { name: "Fit" })).toHaveAttribute("aria-checked", "true");
  await expect(page.getByRole("radio", { name: "Resize desktop" })).toBeDisabled();
  // Back to Interact: still not resizing.
  await page.getByRole("radio", { name: "Interact" }).click();
  await expect.poll(() => mock.openStreams(a).map((s) => s.viewOnly)).toEqual([false]);
  await page.waitForTimeout(500);
  expect(mock.openStreams(a)[0]!.input.resizes).toEqual([]);
});

// Moving the window to a monitor with another device pixel ratio
// (here 1 to 1.5, the same CSS size) asks for the size that ratio needs.
// Emulating the ratio doesn't fire the media query's change event, so
// the spec fires it on the page's own query lists.
test("Resize desktop asks again when the device pixel ratio changes", async ({ page, mock }) => {
  await page.addInitScript(() => {
    const lists: MediaQueryList[] = [];
    const orig = window.matchMedia.bind(window);
    window.matchMedia = (q: string) => {
      const m = orig(q);
      lists.push(m);
      return m;
    };
    (window as unknown as { mediaLists: MediaQueryList[] }).mediaLists = lists;
  });
  await openViewer(page, mock, a);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(a, false).resizes.length).toBeGreaterThan(0);
  await resized(page, mock, a);
  const [w1, h1] = mock.inputOf(a, false).resizes.at(-1)!;
  const vp = page.viewportSize()!;
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Emulation.setDeviceMetricsOverride", { width: vp.width, height: vp.height, deviceScaleFactor: 1.5, mobile: false });
  await page.evaluate(() => {
    for (const m of [...(window as unknown as { mediaLists: MediaQueryList[] }).mediaLists]) m.dispatchEvent(new Event("change"));
  });
  // 1.5 device pixels per CSS pixel over 2 per desktop pixel: 0.75 times.
  await expect
    .poll(() => {
      const [w, h] = mock.inputOf(a, false).resizes.at(-1)!;
      return Math.abs(w - Math.floor(w1 * 0.75)) <= 2 && Math.abs(h - Math.floor(h1 * 0.75)) <= 2;
    })
    .toBe(true);
  await cdp.detach();
});

// The dashboard says which size it will restore (HeaderRestore): after
// a first viewer resized the desktop to 799x777 and closed while the
// restore to 1280x720 was still being tried, a new viewer in Resize
// desktop names 1280x720 and asks for it when it leaves by Fit, whether
// its own size is the desktop's (same), another (diff), or a second
// viewer resizes too (two).
for (const scenario of ["same", "diff", "two"] as const) {
  test(`Resize desktop names and asks for the size the dashboard restores (${scenario})`, async ({ browser, mock }) => {
    const sess = mock.sessions.get(b)!;
    const open = async (vp: { width: number; height: number }) => {
      const ctx = await browser.newContext({ viewport: vp });
      const page = await ctx.newPage();
      await openViewer(page, mock, b);
      return page;
    };
    const viewport = { width: 1111, height: 777 };
    // The size this window asks for, to start the "same" case there.
    let own: [number, number] = [799, 777];
    if (scenario === "same") {
      const p = await open(viewport);
      await p.getByRole("radio", { name: "Resize desktop" }).click();
      await expect.poll(() => mock.inputOf(b, false).resizes.length).toBeGreaterThan(0);
      await resized(p, mock, b);
      own = mock.inputOf(b, false).resizes.at(-1)!;
      await p.context().close();
      await expect.poll(() => mock.openStreams(b).length).toBe(0);
    }
    mock.update(b, { width: own[0], height: own[1] });
    sess.restore = { w: 1280, h: 720 };
    sess.resizedBy = new Set();

    const p2 = await open(scenario === "diff" ? { width: 1000, height: 700 } : viewport);
    const s2 = mock.openStreams(b).find((s) => !s.viewOnly)!;
    await p2.getByRole("radio", { name: "Resize desktop" }).click();
    await expect.poll(() => s2.input.resizes.length).toBeGreaterThan(0);
    if (scenario === "same") expect(s2.input.resizes.at(-1)).toEqual(own);
    if (scenario === "diff") expect(s2.input.resizes.at(-1)).not.toEqual(own);
    const note = (p: typeof p2) => p.getByTestId("resize-note");
    await expect(note(p2)).toContainText("Leaving Resize desktop puts it back to 1280×720.");
    let p3: typeof p2 | null = null;
    if (scenario === "two") {
      p3 = await open({ width: 1000, height: 700 });
      const s3 = mock.openStreams(b).find((s) => !s.viewOnly && s !== s2)!;
      await p3.getByRole("radio", { name: "Resize desktop" }).click();
      await expect.poll(() => s3.input.resizes.length).toBeGreaterThan(0);
      await expect(note(p3)).toContainText("Leaving Resize desktop puts it back to 1280×720.");
      await expect(note(p2)).toContainText("Leaving Resize desktop puts it back to 1280×720.");
      await p3.getByRole("radio", { name: "Fit" }).click();
      await expect.poll(() => s3.input.resizes.at(-1)).toEqual([1280, 720]);
      await p3.context().close();
    }
    await p2.getByRole("radio", { name: "Fit" }).click();
    // In "two" the desktop is at 1280x720 already, so nothing is sent.
    if (scenario !== "two") await expect.poll(() => s2.input.resizes.at(-1)).toEqual([1280, 720]);
    await expect.poll(() => [sess.s.width, sess.s.height]).toEqual([1280, 720]);
    await p2.context().close();
  });
}

// Without the dashboard's answer the viewer names and asks for the
// size the desktop had when it entered Resize desktop.
test("Resize desktop falls back to its own recorded size", async ({ page, mock }) => {
  await page.route(/\/api\/sessions\/billing-api$/, async (route) => {
    const r = await route.fetch();
    const headers = { ...r.headers() };
    delete headers["x-agent-display-restore-size"];
    await route.fulfill({ response: r, headers });
  });
  await openViewer(page, mock, a);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => mock.inputOf(a, false).resizes.length).toBeGreaterThan(0);
  await expect(page.getByTestId("resize-note")).toContainText("Leaving Resize desktop puts it back to 1600×900.");
  await page.getByRole("radio", { name: "Fit" }).click();
  await expect.poll(() => mock.inputOf(a, false).resizes.at(-1)).toEqual([1600, 900]);
});

// A restore to 1280x720 waits (the session was busy) after a viewer at
// 799x777 closed. A new viewer in Resize desktop must not name or ask
// for its own 799x777 before the dashboard's answer comes, and a slow
// first answer still counts when a later lookup has started.
async function pendingRestore(mock: MockDashboard) {
  const sess = mock.sessions.get(b)!;
  mock.update(b, { width: 799, height: 777 });
  sess.restore = { w: 1280, h: 720 };
  sess.resizedBy = new Set();
  sess.asked = new Set(["799x777"]);
  return sess;
}

/** Delays the answers of the session's detail, the nth (from 0) by delays[n] ms. */
async function delayDetail(page: Page, delays: number[]): Promise<void> {
  let n = 0;
  await page.route(new RegExp(`/api/sessions/${b}$`), async (route) => {
    const d = delays[n++] ?? 0;
    const r = await route.fetch();
    await new Promise((res) => setTimeout(res, d));
    await route.fulfill({ response: r });
  });
}

/** Every text the Resize note shows from now on. */
async function recordNote(page: Page): Promise<() => Promise<string[]>> {
  await page.evaluate(() => {
    const el = document.querySelector("[data-testid=resize-note]")!;
    const seen: string[] = [];
    (window as unknown as { noteSeen: string[] }).noteSeen = seen;
    new MutationObserver(() => {
      if (!(el as HTMLElement).hidden) seen.push(el.textContent ?? "");
    }).observe(el, { childList: true, characterData: true, subtree: true, attributes: true });
  });
  return () => page.evaluate(() => (window as unknown as { noteSeen: string[] }).noteSeen);
}

test("Resize desktop says it is checking until the dashboard answers, and keeps a slow answer", async ({ browser, mock }) => {
  await pendingRestore(mock);
  const ctx = await browser.newContext({ viewport: { width: 1000, height: 700 } });
  const page = await ctx.newPage();
  await openViewer(page, mock, b);
  // The first lookup answers after 800 ms; the one after the desktop's
  // size changed would answer only after 5 s.
  await delayDetail(page, [800, 5000, 5000]);
  const seen = await recordNote(page);
  const s = mock.openStreams(b).find((x) => !x.viewOnly)!;
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => s.input.resizes.length).toBeGreaterThan(0);
  const note = page.getByTestId("resize-note");
  await expect(note).toContainText("Checking which size leaving Resize desktop puts it back to.");
  await expect(note).toContainText("Leaving Resize desktop puts it back to 1280×720.", { timeout: 2500 });
  expect((await seen()).filter((t) => /puts it back to (?!1280×720)/.test(t))).toEqual([]);
  await page.getByRole("radio", { name: "Fit" }).click();
  await expect.poll(() => s.input.resizes.at(-1)).toEqual([1280, 720]);
  await ctx.close();
});

for (const delay of [600, 2500]) {
  test(`leaving Resize desktop before the dashboard answers waits for the answer (${delay} ms)`, async ({ browser, mock }) => {
    const sess = await pendingRestore(mock);
    const ctx = await browser.newContext({ viewport: { width: 1000, height: 700 } });
    const page = await ctx.newPage();
    await openViewer(page, mock, b);
    await delayDetail(page, [delay, delay, delay]);
    const s = mock.openStreams(b).find((x) => !x.viewOnly)!;
    await page.getByRole("radio", { name: "Resize desktop" }).click();
    await expect.poll(() => s.input.resizes.length).toBeGreaterThan(0);
    const entered = s.input.resizes.length;
    await page.waitForTimeout(150);
    const left = Date.now();
    await page.getByRole("radio", { name: "Fit" }).click();
    if (delay < 1000) {
      // The answer names 1280x720; nothing else is asked for.
      await expect.poll(() => s.input.resizes.at(-1)).toEqual([1280, 720]);
      expect(s.input.resizes.slice(entered)).toEqual([[1280, 720]]);
      await expect.poll(() => sess.restore ?? null).toBeNull();
    } else {
      // No answer within a second: the viewer's own size.
      await expect.poll(() => s.input.resizes.at(-1)).toEqual([799, 777]);
      const took = Date.now() - left;
      expect(took).toBeGreaterThan(800);
      expect(took).toBeLessThan(2400);
    }
    await page.waitForTimeout(delay + 300);
    expect(s.input.resizes.length).toBe(entered + 1);
    await ctx.close();
  });
}
