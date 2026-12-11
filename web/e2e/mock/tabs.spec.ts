// Many dashboard tabs in one browser profile. Chromium allows six
// HTTP/1.1 connections per host, and an event stream per tab over HTTP
// would hold one each, stalling every request from the sixth tab on.
// Events go over a WebSocket, which doesn't count against that limit.
import type { Page } from "@playwright/test";
import { expect, test, tile } from "./fixtures.ts";

const tabs = 20;
const late = '.tile[data-name="late"]';
const apiLimitMs = 10_000;

// Each tab may show every session live (the fixture checks all tabs together against this).
test.use({ mockOptions: { maxLiveTiles: 200 } });

/** Console errors of the extra tabs (the fixture watches the first). */
function watch(p: Page, errors: string[]): void {
  p.on("console", (m) => {
    if (m.type() === "error") errors.push(`${m.text()} (${m.location().url})`);
  });
  p.on("pageerror", (e) => errors.push(`page error: ${e.message}`));
}

/** Times a fetch of the session list from inside the page. */
function apiTime(p: Page): Promise<number> {
  return p.evaluate(async () => {
    const t = performance.now();
    const r = await fetch("/api/sessions");
    await r.json();
    if (!r.ok) throw new Error(String(r.status));
    return performance.now() - t;
  });
}

/**
 * Starts noting, in the page, when the first element matching sel
 * appears (present) or the last one goes (not present). arrived reads
 * the time, in ms since the epoch, so a delay is measured where the
 * page sees the change, not where Playwright polls 20 busy pages.
 */
function watchFor(p: Page, sel: string, present: boolean): Promise<void> {
  return p.evaluate(
    ([sel, present]) => {
      const w = window as unknown as { __arrived?: Record<string, number> };
      w.__arrived ??= {};
      const arrived = w.__arrived;
      const key = `${sel} ${present}`;
      delete arrived[key];
      const obs = new MutationObserver(() => {
        if ((document.querySelector(sel) !== null) !== present) return;
        arrived[key] = performance.timeOrigin + performance.now();
        obs.disconnect();
      });
      obs.observe(document.body, { subtree: true, childList: true, attributes: true });
    },
    [sel, present] as const,
  );
}

function arrived(p: Page, sel: string, present: boolean): Promise<number> {
  return p.evaluate((key) => (window as unknown as { __arrived: Record<string, number> }).__arrived[key]!, `${sel} ${present}`);
}

/**
 * Makes a change in the mock and checks that every page shows it within
 * a second of the mock sending it, timed in the page. Playwright may
 * take longer than that to see it in 20 pages on a busy machine, so its
 * own wait is long.
 */
async function reachesAll(pages: Page[], sel: string, present: boolean, change: () => void): Promise<void> {
  await Promise.all(pages.map((p) => watchFor(p, sel, present)));
  const sent = Date.now();
  change();
  await Promise.all(pages.map((p) => expect(p.locator(sel)).toHaveCount(present ? 1 : 0, { timeout: 15_000 })));
  const delays = (await Promise.all(pages.map((p) => arrived(p, sel, present)))).map((t) => Math.round(t - sent));
  for (const d of delays) expect(d, `delays in ms: ${delays.join(" ")}`).toBeLessThan(1000);
}

test("twenty tabs each load, stay live and keep the API usable; closing the first loses nothing", async ({ page, mock }) => {
  test.setTimeout(120_000);
  const errors: string[] = [];
  const pages: Page[] = [page];
  for (let i = 1; i < tabs; i++) {
    const p = await page.context().newPage();
    watch(p, errors);
    pages.push(p);
  }
  for (const p of pages) await p.goto(mock.url, { waitUntil: "commit" });
  for (const p of pages) {
    await expect(p.getByTestId("stream")).toHaveAttribute("data-state", "open", { timeout: 15_000 });
    await expect(p.getByTestId("tile")).toHaveCount(3);
  }
  expect(mock.eventSockets.size).toBe(tabs);

  // API calls answer in every tab at once, with all the tabs' streams
  // and tiles open. A call held behind the event streams would wait
  // until one of them closed, which none does here, so the limit only
  // needs to be finite; it is generous so a starved machine passes.
  const times = await Promise.all(pages.map(apiTime));
  for (const t of times) expect(t).toBeLessThan(apiLimitMs);
  // A detail fetch and a window list too.
  await Promise.all(
    pages.map((p) =>
      p.evaluate(async () => {
        for (const u of ["/api/sessions/scratch", "/api/sessions/scratch/windows"]) {
          const r = await fetch(u);
          if (!r.ok) throw new Error(`${u}: ${r.status}`);
          await r.json();
        }
      }),
    ),
  );

  // A session event reaches every tab within a second.
  await reachesAll(pages, late, true, () => mock.addSession({ name: "late" }));
  // And the new tile goes live everywhere. Until then a tab takes
  // snapshots of it, and one asked for just as the session goes would
  // get a 404, which the console reports.
  await Promise.all(pages.map((p) => expect(tile(p, "late")).toHaveAttribute("data-live", "", { timeout: 15_000 })));

  // Closing the first tab doesn't cost the others anything.
  await pages[0]!.close();
  const rest = pages.slice(1);
  await expect.poll(() => mock.eventSockets.size).toBe(tabs - 1);
  await reachesAll(rest, `${late}[data-driving]`, true, () => mock.update("late", { human_active: true }));
  await reachesAll(rest, late, false, () => mock.remove("late"));
  for (const t of await Promise.all(rest.map(apiTime))) expect(t).toBeLessThan(apiLimitMs);

  // A dashboard restart: every tab reconnects and gets a new snapshot.
  mock.dropEvents();
  mock.addSession({ name: "after-restart" }, false);
  await Promise.all(rest.map((p) => expect(tile(p, "after-restart")).toBeVisible({ timeout: 15_000 })));
  for (const p of rest) await expect(p.getByTestId("stream")).toHaveAttribute("data-state", "open");
  expect(errors).toEqual([]);
  for (const p of rest) await p.close();
});

test("a tab whose stream goes silent reconnects", async ({ page, mock }) => {
  await page.clock.install();
  await page.goto(mock.url);
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open");
  // A tile going live changes a session's viewer count, and the mock
  // sends a session event for it. One that arrived while the clock runs
  // would count as a message and keep the stream alive, so the tiles
  // are live and the count is shown first.
  await expect(page.locator(".tile[data-live]")).toHaveCount(3);
  await expect(page.locator('.tile[data-name="agent-display"] .badge.viewers')).toBeHidden();
  // The mock sends a keepalive every 15 s; with the clock running fast
  // and the mock's own clock real, the page hears nothing for 60 s.
  const opens = mock.eventOpens;
  await page.clock.runFor(60_000);
  await expect.poll(() => mock.eventOpens).toBeGreaterThan(opens);
  await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open");
});

test("snapshots wait while the tab is hidden and fetch at most two at a time", async ({ page, mock }) => {
  for (let i = 0; i < 9; i++) mock.addSession({ name: `snap-${i}` }, false);
  // No live tiles, so every tile takes snapshots.
  mock.info.max_live_tiles = 1;
  await page.addInitScript(() => {
    const w = window as unknown as { __inflight: number; __maxInflight: number };
    w.__inflight = 0;
    w.__maxInflight = 0;
    const orig = window.fetch.bind(window);
    window.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
      const u = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (!u.includes("/screenshot")) return orig(input, init);
      w.__inflight++;
      w.__maxInflight = Math.max(w.__maxInflight, w.__inflight);
      try {
        await new Promise((r) => setTimeout(r, 50));
        return await orig(input, init);
      } finally {
        w.__inflight--;
      }
    };
  });
  await page.setViewportSize({ width: 2400, height: 1600 });
  await page.goto(mock.url);
  await expect(page.getByTestId("tile")).toHaveCount(12);
  await expect.poll(() => page.locator("canvas.snapshot[data-drawn]").count()).toBeGreaterThan(8);
  expect(await page.evaluate(() => (window as unknown as { __maxInflight: number }).__maxInflight)).toBeLessThanOrEqual(2);

  // Hidden: no snapshots; shown: one round at once.
  await page.evaluate(() => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await page.waitForTimeout(500);
  const before = [...mock.screenshots.values()].reduce((a, b) => a + b, 0);
  await page.waitForTimeout(6000);
  const hidden = [...mock.screenshots.values()].reduce((a, b) => a + b, 0);
  expect(hidden - before).toBe(0);
  await page.evaluate(() => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "visible" });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await expect.poll(() => [...mock.screenshots.values()].reduce((a, b) => a + b, 0)).toBeGreaterThan(hidden);
});
