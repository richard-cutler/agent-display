// Crisp rendering: at every device pixel ratio, 1:1 and Fit
// put each desktop pixel on whole device pixels at whole device-pixel
// positions. The mock desktop is a one-pixel checker pattern from edge
// to edge; the spec screenshots it at device resolution and compares
// every device pixel of the desktop.
import type { Browser, Page } from "@playwright/test";
import { decodePNG, pixel } from "../png.ts";
import { expect, nonBlank, test } from "./fixtures.ts";
import { checkerPixel } from "./rfb.ts";
import type { MockDashboard } from "./server.ts";

const name = "pattern";
const fbW = 800;
const fbH = 500;

test.use({ mockOptions: { sessions: [{ name, width: fbW, height: fbH }] } });

async function open(
  browser: Browser,
  mock: MockDashboard,
  dpr: number,
  _size?: { w: number; h: number },
  viewport = { width: 1440, height: 900 },
): Promise<Page> {
  mock.sessions.get(name)!.checker = true;
  const ctx = await browser.newContext({ viewport, deviceScaleFactor: dpr });
  const page = await ctx.newPage();
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.goto(`${mock.url}/#/s/${name}`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(page.getByTestId("screen").locator("canvas"))).toBeGreaterThan(1000);
  await expect(page.locator(".stage-hint")).toBeHidden({ timeout: 6000 });
  expect(errors).toEqual([]);
  return page;
}

/** Whole CSS pixels that are whole device pixels (src/layout.ts pixelGrid). */
function pixelGrid(dpr: number): number {
  for (let m = 1; m <= 64; m++) if (Math.abs(m * dpr - Math.round(m * dpr)) < 1e-6) return m;
  return 1;
}

const whole = (v: number) => Math.abs(v - Math.round(v)) < 0.01;

/** Checks the canvas sits on whole device pixels at dev device pixels per desktop pixel, and that the pattern is exact. */
async function checkPattern(page: Page, dpr: number, dev: number, size = { w: fbW, h: fbH }): Promise<void> {
  const canvas = page.getByTestId("screen").locator("canvas");
  await expect.poll(async () => Math.round((await canvas.boundingBox())!.width * dpr)).toBe(size.w * dev);
  const box = (await canvas.boundingBox())!;
  expect(whole(box.x * dpr), `canvas x ${box.x} at ${dpr}`).toBe(true);
  expect(whole(box.y * dpr), `canvas y ${box.y} at ${dpr}`).toBe(true);
  // Sizes like 1066.67 CSS pixels are laid out in 1/64 pixel steps; the
  // painted canvas still snaps to whole device pixels.
  expect(Math.abs(box.width * dpr - size.w * dev)).toBeLessThan(0.1);
  expect(Math.abs(box.height * dpr - size.h * dev)).toBeLessThan(0.1);
  await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");
  // A clip that starts at the canvas corner and spans a whole number of
  // device pixels, so the screenshot isn't resampled.
  const grid = pixelGrid(dpr);
  const span = (n: number) => Math.ceil((n * dev) / dpr / grid) * grid;
  const shot = await page.screenshot({
    clip: { x: box.x, y: box.y, width: span(size.w), height: span(size.h) },
    scale: "device",
    animations: "disabled",
  });
  const img = decodePNG(shot);
  expect([img.width, img.height]).toEqual([Math.round(span(size.w) * dpr), Math.round(span(size.h) * dpr)]);
  let bad = 0;
  let first = "";
  for (let y = 0; y < size.h; y++) {
    for (let x = 0; x < size.w; x++) {
      const want = checkerPixel(x, y);
      // Every device pixel of the desktop pixel, not only its center.
      for (let dy = 0; dy < dev; dy++) {
        for (let dx = 0; dx < dev; dx++) {
          const got = pixel(img, x * dev + dx, y * dev + dy);
          if (got.some((v, i) => Math.abs(v - (want[i] ?? 0)) > 2)) {
            if (bad === 0) first = `(${x},${y}) +${dx},${dy}: ${got} want ${want}`;
            bad++;
          }
        }
      }
    }
  }
  expect(bad, `pixels off at DPR ${dpr}, first ${first}`).toBe(0);
}

for (const dpr of [1, 1.25, 1.5, 1.75, 2, 2.5, 3]) {
  test(`1:1 and Fit are pixel exact at device pixel ratio ${dpr}`, async ({ browser, mock }) => {
    const page = await open(browser, mock, dpr);
    // 1:1: the nearest whole number of device pixels per desktop pixel.
    await page.getByRole("radio", { name: "1:1" }).click();
    const dev = Math.max(1, Math.round(dpr));
    await checkPattern(page, dpr, dev);
    const note = page.getByTestId("resize-note");
    if (dev !== dpr) await expect(note).toContainText(`scales pages by ${Math.round(dpr * 100)}%`);
    else await expect(note).toBeHidden();

    // Fit: the 800x500 desktop is smaller than the stage, so it is
    // enlarged only by a whole factor of device pixels, and centered.
    await page.getByRole("radio", { name: "Fit" }).click();
    const stage = (await page.locator(".stage").boundingBox())!;
    const f = Math.min(stage.width / fbW, stage.height / fbH) * dpr;
    const k = Math.floor(f + 1e-6);
    await checkPattern(page, dpr, k);
    const box = (await page.getByTestId("screen").locator("canvas").boundingBox())!;
    // Centered to the nearest position on whole device pixels (pixelGrid).
    expect(Math.abs(box.x + box.width / 2 - (stage.x + stage.width / 2))).toBeLessThanOrEqual(pixelGrid(dpr) / 2 + 0.01);
    await page.context().close();
  });
}

// Fit enlarges a small desktop by a large whole factor: 5x for 640x400
// at DPR 3, and more for 320x200.
for (const [dpr, w, h] of [
  [3, 640, 400],
  [1.75, 320, 200],
  [2.5, 320, 200],
  [1.25, 320, 200],
] as const) {
  test(`Fit at a large factor is pixel exact: ${w}x${h} at ${dpr}`, async ({ browser, mock }) => {
    mock.update(name, { width: w, height: h });
    const page = await open(browser, mock, dpr, { w, h });
    await page.getByRole("radio", { name: "Fit" }).click();
    const stage = (await page.locator(".stage").boundingBox())!;
    const k = Math.floor(Math.min(stage.width / w, stage.height / h) * dpr + 1e-6);
    expect(k).toBeGreaterThanOrEqual(4);
    await checkPattern(page, dpr, k, { w, h });
    await page.context().close();
  });
}

// Resize desktop asks for the stage's size in device pixels over
// the same whole factor as 1:1, so it is sharp at fractional ratios.
for (const dpr of [1.25, 1.5, 1.75]) {
  test(`Resize desktop is pixel exact at device pixel ratio ${dpr}`, async ({ browser, mock, problems }) => {
    problems.expect(/willReadFrequently/);
    const page = await open(browser, mock, dpr);
    await page.getByRole("radio", { name: "Resize desktop" }).click();
    await expect.poll(() => mock.inputOf(name, false).resizes.length).toBeGreaterThan(0);
    const k = Math.max(1, Math.round(dpr));
    const screen = (await page.getByTestId("screen").boundingBox())!;
    const [w, h] = mock.inputOf(name, false).resizes.at(-1)!;
    expect(Math.abs(w - Math.floor((screen.width * dpr) / k))).toBeLessThanOrEqual(1);
    expect(Math.abs(h - Math.floor((screen.height * dpr) / k))).toBeLessThanOrEqual(1);
    await checkPattern(page, dpr, k, { w, h });
    await page.context().close();
  });
}

/**
 * Compares the part of the desktop that shows inside the viewer's
 * scroll area, device pixel by device pixel, at dev device pixels per
 * desktop pixel.
 */
async function checkVisible(page: Page, dpr: number, dev: number, where: string): Promise<void> {
  const canvas = page.getByTestId("screen").locator("canvas");
  const box = (await canvas.boundingBox())!;
  // noVNC's scroll area: the canvas's parent, without its scroll bars.
  const area = await canvas.evaluate((c) => {
    const p = c.parentElement!;
    const r = p.getBoundingClientRect();
    return { x: r.x + p.clientLeft, y: r.y + p.clientTop, w: p.clientWidth, h: p.clientHeight };
  });
  const grid = pixelGrid(dpr);
  // The clip starts on a whole device pixel inside both and spans whole grid steps.
  const x0 = Math.ceil(Math.max(box.x, area.x) * dpr - 0.01) / dpr;
  const y0 = Math.ceil(Math.max(box.y, area.y) * dpr - 0.01) / dpr;
  const w = Math.floor((Math.min(box.x + box.width, area.x + area.w) - x0) / grid) * grid;
  const h = Math.floor((Math.min(box.y + box.height, area.y + area.h) - y0) / grid) * grid;
  expect(w > 100 && h > 100, `${where}: visible ${w}x${h}`).toBe(true);
  const shot = await page.screenshot({ clip: { x: x0, y: y0, width: w, height: h }, scale: "device", animations: "disabled" });
  const img = decodePNG(shot);
  const offX = Math.round((x0 - box.x) * dpr);
  const offY = Math.round((y0 - box.y) * dpr);
  let bad = 0;
  let first = "";
  for (let py = 0; py < img.height; py++) {
    for (let px = 0; px < img.width; px++) {
      const x = Math.floor((px + offX) / dev);
      const y = Math.floor((py + offY) / dev);
      const want = checkerPixel(x, y);
      const got = pixel(img, px, py);
      if (got.some((v, i) => Math.abs(v - (want[i] ?? 0)) > 2)) {
        if (bad === 0) first = `device (${px},${py}) desktop (${x},${y}): ${got} want ${want}`;
        bad++;
      }
    }
  }
  expect(bad, `${where}: ${bad} of ${img.width * img.height} pixels off at DPR ${dpr}, first ${first}`).toBe(0);
}

// 1:1 of a desktop larger than the viewer, which scrolls: the
// canvas keeps its exact size (a flex item would shrink), at its start
// and scrolled to its far corner.
for (const [w, h] of [
  [1600, 900],
  [1366, 768],
  [1920, 1080],
] as const) {
  for (const dpr of [1.25, 1.5, 1.75, 2.5, 3]) {
    test(`1:1 of a larger desktop is pixel exact: ${w}x${h} at ${dpr}`, async ({ browser, mock }) => {
      mock.update(name, { width: w, height: h });
      const page = await open(browser, mock, dpr, { w, h });
      await page.getByRole("radio", { name: "1:1" }).click();
      const dev = Math.max(1, Math.round(dpr));
      const canvas = page.getByTestId("screen").locator("canvas");
      await expect.poll(async () => Math.abs((await canvas.boundingBox())!.width * dpr - w * dev)).toBeLessThan(0.1);
      await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");
      const box = (await canvas.boundingBox())!;
      expect(Math.abs(box.height * dpr - h * dev)).toBeLessThan(0.1);
      await checkVisible(page, dpr, dev, "start");
      const overflows = await canvas.evaluate((c) => {
        const p = c.parentElement!;
        return p.scrollWidth > p.clientWidth || p.scrollHeight > p.clientHeight;
      });
      // 1366x768 at 1.25 is 1093x614 CSS pixels and fits.
      if (overflows) {
        await canvas.evaluate((c) => {
          const p = c.parentElement!;
          p.scrollTo(p.scrollWidth, p.scrollHeight);
        });
        await expect.poll(() => canvas.evaluate((c) => c.parentElement!.scrollLeft + c.parentElement!.scrollTop)).toBeGreaterThan(0);
        await checkVisible(page, dpr, dev, "scrolled");
      }
      await page.context().close();
    });
  }
}

// Resize desktop in a viewer area whose size isn't a whole number of
// device pixels per desktop pixel.
for (const dpr of [1.25, 1.75]) {
  for (const vp of [
    { width: 1111, height: 777 },
    { width: 1367, height: 803 },
  ]) {
    test(`Resize desktop is pixel exact at ${dpr} in ${vp.width}x${vp.height}`, async ({ browser, mock, problems }) => {
      problems.expect(/willReadFrequently/);
      mock.sessions.get(name)!.checker = true;
      const ctx = await browser.newContext({ viewport: vp, deviceScaleFactor: dpr });
      const page = await ctx.newPage();
      await page.goto(`${mock.url}/#/s/${name}`);
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
      await expect(page.locator(".stage-hint")).toBeHidden({ timeout: 6000 });
      await page.getByRole("radio", { name: "Resize desktop" }).click();
      await expect.poll(() => mock.inputOf(name, false).resizes.length).toBeGreaterThan(0);
      const k = Math.max(1, Math.round(dpr));
      const canvas = page.getByTestId("screen").locator("canvas");
      await expect
        .poll(async () => {
          const [w] = mock.inputOf(name, false).resizes.at(-1)!;
          return Math.abs((await canvas.boundingBox())!.width * dpr - w * k);
        })
        .toBeLessThan(0.1);
      await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");
      await checkVisible(page, dpr, k, "resize");
      await ctx.close();
    });
  }
}

test("data-crisp is off when the desktop is scaled down", async ({ browser, mock }) => {
  mock.update(name, { width: 2400, height: 1500 });
  const page = await open(browser, mock, 1.75, { w: 2400, h: 1500 });
  await page.getByRole("radio", { name: "Fit" }).click();
  await expect(page.getByTestId("screen")).not.toHaveAttribute("data-crisp", "");
  await page.getByRole("radio", { name: "1:1" }).click();
  await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");
  await page.context().close();
});

test("Fit scales a large desktop down to the stage", async ({ browser, mock }) => {
  mock.update(name, { width: 2400, height: 1500 });
  const page = await open(browser, mock, 1.25);
  const canvas = page.getByTestId("screen").locator("canvas");
  const stage = (await page.locator(".stage").boundingBox())!;
  await expect.poll(async () => (await canvas.boundingBox())!.width).toBeLessThanOrEqual(stage.width + 0.01);
  const box = (await canvas.boundingBox())!;
  expect(box.height).toBeLessThanOrEqual(stage.height + 0.01);
  expect(Math.max(stage.width - box.width, stage.height - box.height)).toBeGreaterThan(-0.01);
  expect(Math.min(Math.abs(stage.width - box.width), Math.abs(stage.height - box.height))).toBeLessThan(1);
  expect(whole(box.x * 1.25) && whole(box.y * 1.25)).toBe(true);
  await page.context().close();
});

// 1:1 scrolled to offsets that aren't whole device pixels at a
// fractional ratio (an odd CSS offset at 1.5 or 2.5 is half a device
// pixel): the viewer snaps the scroll position to the device pixel grid
// when scrolling ends, and data-crisp is checked again then.
for (const dpr of [1.5, 2.5]) {
  for (const vp of [
    { width: 1440, height: 900 },
    { width: 1441, height: 901 },
  ]) {
    test(`1:1 scrolled to odd offsets is pixel exact at ${dpr} in ${vp.width}x${vp.height}`, async ({ browser, mock }) => {
      const [w, h] = [1600, 900];
      mock.update(name, { width: w, height: h });
      const page = await open(browser, mock, dpr, { w, h }, vp);
      await page.getByRole("radio", { name: "1:1" }).click();
      const dev = Math.max(1, Math.round(dpr));
      const canvas = page.getByTestId("screen").locator("canvas");
      const screen = page.getByTestId("screen");
      await expect.poll(async () => Math.abs((await canvas.boundingBox())!.width * dpr - w * dev)).toBeLessThan(0.1);
      await expect(screen).toHaveAttribute("data-crisp", "");
      const scrollTo = (x: number, y: number) =>
        canvas.evaluate(
          (c, [x, y]) => {
            const p = c.parentElement!;
            p.scrollLeft = x!;
            p.scrollTop = y!;
          },
          [x, y],
        );
      const pos = () => canvas.evaluate((c) => [c.parentElement!.scrollLeft, c.parentElement!.scrollTop]);
      const max = await canvas.evaluate((c) => {
        const p = c.parentElement!;
        return [p.scrollWidth - p.clientWidth, p.scrollHeight - p.clientHeight];
      });
      const targets: [number, number, string][] = [
        [1, 1, "(1,1)"],
        [3, 7, "(3,7)"],
        [101, 51, "(101,51)"],
        [250, 133, "(250,133)"],
      ];
      // Without the margin on the far side, the largest offsets would be
      // odd in the 1441x901 window.
      const bare = await canvas.evaluate((c) => {
        const p = c.parentElement!;
        const m = getComputedStyle(c);
        return [p.scrollWidth - p.clientWidth - parseFloat(m.marginRight), p.scrollHeight - p.clientHeight - parseFloat(m.marginBottom)];
      });
      if (vp.width === 1441)
        expect(
          bare.some((v) => v % 2 === 1),
          `largest offsets without the far margin: ${bare}`,
        ).toBe(true);
      expect(
        max.every((v) => v % 2 === 0),
        `largest offsets: ${max}`,
      ).toBe(true);
      targets.push([max[0]!, max[1]!, `bottom right (${max[0]},${max[1]})`]);
      for (const [x, y, where] of targets) {
        await scrollTo(x, y);
        // Snapped to whole device pixels, within one grid step of the offset asked for.
        await expect.poll(async () => (await pos()).every((v) => whole(v * dpr)), { message: where }).toBe(true);
        const [sx, sy] = await pos();
        expect(Math.abs(sx! - Math.min(x, max[0]!)), where).toBeLessThanOrEqual(pixelGrid(dpr));
        expect(Math.abs(sy! - Math.min(y, max[1]!)), where).toBeLessThanOrEqual(pixelGrid(dpr));
        await expect(screen).toHaveAttribute("data-crisp", "");
        await checkVisible(page, dpr, dev, where);
      }
      // At the bottom right the desktop's far edges show whole.
      const end = await canvas.evaluate((c) => {
        const p = c.parentElement!;
        const r = c.getBoundingClientRect();
        const a = p.getBoundingClientRect();
        return [a.x + p.clientLeft + p.clientWidth - (r.x + r.width), a.y + p.clientTop + p.clientHeight - (r.y + r.height)];
      });
      expect(end[0]).toBeGreaterThanOrEqual(-0.01);
      expect(end[1]).toBeGreaterThanOrEqual(-0.01);
      await page.context().close();
    });
  }
}

/**
 * Compares the last columns and rows of the desktop, which must show
 * whole inside the scroll area, device pixel by device pixel.
 */
async function checkFarCorner(page: Page, dpr: number, dev: number, size: { w: number; h: number }, where: string): Promise<void> {
  const canvas = page.getByTestId("screen").locator("canvas");
  const box = (await canvas.boundingBox())!;
  const area = await canvas.evaluate((c) => {
    const p = c.parentElement!;
    const r = p.getBoundingClientRect();
    return { x: r.x + p.clientLeft, y: r.y + p.clientTop, w: p.clientWidth, h: p.clientHeight };
  });
  const endX = box.x + box.width;
  const endY = box.y + box.height;
  expect(endX, `${where}: canvas right edge ${endX} past the area's ${area.x + area.w}`).toBeLessThanOrEqual(area.x + area.w + 0.01);
  expect(endY, `${where}: canvas bottom edge ${endY} past the area's ${area.y + area.h}`).toBeLessThanOrEqual(area.y + area.h + 0.01);
  expect(whole(endX * dpr) && whole(endY * dpr), `${where}: canvas end ${endX},${endY}`).toBe(true);
  // The last 16 CSS pixels each way (a whole number of grid steps and
  // of desktop pixels at the ratios used), ending at the far corner.
  const span = 16;
  const n = Math.round((span * dpr) / dev);
  expect(n * dev, `${span} CSS pixels are whole desktop pixels at ${dpr}`).toBe(span * dpr);
  const shot = await page.screenshot({
    clip: { x: endX - span, y: endY - span, width: span, height: span },
    scale: "device",
    animations: "disabled",
  });
  const img = decodePNG(shot);
  expect([img.width, img.height]).toEqual([n * dev, n * dev]);
  let bad = 0;
  let first = "";
  for (let py = 0; py < img.height; py++) {
    for (let px = 0; px < img.width; px++) {
      const x = size.w - n + Math.floor(px / dev);
      const y = size.h - n + Math.floor(py / dev);
      const want = checkerPixel(x, y);
      const got = pixel(img, px, py);
      if (got.some((v, i) => Math.abs(v - (want[i] ?? 0)) > 2)) {
        if (bad === 0) first = `device (${px},${py}) desktop (${x},${y}): ${got} want ${want}`;
        bad++;
      }
    }
  }
  expect(bad, `${where}: ${bad} of ${img.width * img.height} far corner pixels off at DPR ${dpr}, first ${first}`).toBe(0);
}

/**
 * Samples the scroll position of the canvas's scroll area every frame
 * until the returned function is called, which takes a last sample and
 * returns them all. The caller stops it once the scroll has settled, so
 * the samples cover the whole scroll however slowly the page runs.
 */
async function track(page: Page): Promise<() => Promise<[number, number][]>> {
  await page
    .getByTestId("screen")
    .locator("canvas")
    .evaluate((c) => {
      const p = c.parentElement!;
      const t: { samples: [number, number][] | null } = { samples: [[p.scrollLeft, p.scrollTop]] };
      const f = () => {
        if (t.samples === null) return;
        t.samples.push([p.scrollLeft, p.scrollTop]);
        requestAnimationFrame(f);
      };
      requestAnimationFrame(f);
      (window as unknown as { __trackStop: () => [number, number][] }).__trackStop = () => {
        const out = t.samples!;
        out.push([p.scrollLeft, p.scrollTop]);
        t.samples = null;
        return out;
      };
    });
  return () => page.evaluate(() => (window as unknown as { __trackStop: () => [number, number][] }).__trackStop());
}

function reversals(xs: [number, number][]): string[] {
  const out: string[] = [];
  for (const k of [0, 1] as const) {
    let dir = 0;
    for (let j = 1; j < xs.length; j++) {
      const d = xs[j]![k] - xs[j - 1]![k];
      if (Math.abs(d) < 1e-6) continue;
      if (dir !== 0 && Math.sign(d) !== dir) out.push(`${"xy"[k]}: ${xs[j - 1]![k]} to ${xs[j]![k]}`);
      dir = Math.sign(d);
    }
  }
  return out;
}

// 1:1 at sizes where the drawn canvas is a fraction of a pixel wider
// than its layout box (1600 at 1.75 is 1828.57 CSS pixels): scrolled
// to the end by script, keyboard or a smooth scroll, the last column
// and row show whole and the scroll position stays at the end. The
// four window sizes put the scroll area's size at each offset from
// the grid (at most 4 pixels).
for (const [w, h, dpr] of [
  [1600, 900, 1.75],
  [1280, 800, 1.5],
  [1366, 768, 1.25],
] as const) {
  for (const d of [0, 1, 2, 3]) {
    test(`1:1 scrolled to the end shows the last pixels whole: ${w}x${h} at ${dpr} in ${1400 + d}x${900 + d}`, async ({
      browser,
      mock,
    }) => {
      mock.update(name, { width: w, height: h });
      const page = await open(browser, mock, dpr, { w, h }, { width: 1400 + d, height: 900 + d });
      await page.getByRole("radio", { name: "1:1" }).click();
      const dev = Math.max(1, Math.round(dpr));
      const canvas = page.getByTestId("screen").locator("canvas");
      const screen = page.getByTestId("screen");
      await expect.poll(async () => Math.abs((await canvas.boundingBox())!.width * dpr - w * dev)).toBeLessThan(0.1);
      await expect(screen).toHaveAttribute("data-crisp", "");
      const max = () =>
        canvas.evaluate((c) => {
          const p = c.parentElement!;
          return [p.scrollWidth - p.clientWidth, p.scrollHeight - p.clientHeight];
        });
      const pos = () => canvas.evaluate((c) => [c.parentElement!.scrollLeft, c.parentElement!.scrollTop]);
      const grid = pixelGrid(dpr);
      const [mx, my] = await max();
      expect(mx! > 0 || my! > 0, `scrolls: largest offsets ${mx},${my}`).toBe(true);
      expect(mx! % grid === 0 && my! % grid === 0, `largest offsets ${mx},${my} are whole grid steps of ${grid}`).toBe(true);

      // scrollTo, instant and smooth.
      for (const behavior of ["instant", "smooth"] as const) {
        await canvas.evaluate((c) => c.parentElement!.scrollTo(0, 0));
        await expect.poll(pos).toEqual([0, 0]);
        const stop = await track(page);
        await canvas.evaluate((c, behavior) => c.parentElement!.scrollTo({ left: 1e6, top: 1e6, behavior }), behavior);
        await expect.poll(pos, { message: `scrollTo ${behavior}` }).toEqual([mx, my]);
        await page.waitForTimeout(300);
        expect(await pos(), `scrollTo ${behavior} after it settles`).toEqual([mx, my]);
        expect(reversals(await stop()), `scrollTo ${behavior}`).toEqual([]);
        await expect(screen).toHaveAttribute("data-crisp", "");
        await checkFarCorner(page, dpr, dev, { w, h }, `scrollTo ${behavior}`);
      }

      // The keyboard, in View only so the keys scroll the page. View only
      // opens a new connection with a new scroll area and canvas, laid out
      // when its first update arrives; scrolling starts once that is done,
      // or the layout would land in the middle of the scroll.
      await canvas.evaluate((c) => (c.dataset.before = ""));
      await page.getByRole("radio", { name: "View only" }).click();
      await expect.poll(() => mock.openStreams(name).map((s) => s.viewOnly)).toEqual([true]);
      await expect(screen.locator("canvas:not([data-before])")).toHaveCount(1);
      await expect(screen.locator("canvas")).toHaveCount(1);
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
      await expect.poll(() => nonBlank(canvas)).toBeGreaterThan(1000);
      await expect(screen).toHaveAttribute("data-crisp", "");
      await expect.poll(max).toEqual([mx, my]);
      await canvas.evaluate((c) => {
        const p = c.parentElement!;
        p.scrollTo(0, 0);
        if (!p.hasAttribute("tabindex")) p.tabIndex = -1;
        p.focus();
      });
      await expect.poll(pos).toEqual([0, 0]);
      const stop = await track(page);
      await page.keyboard.press("End");
      for (let i = 0; i < Math.ceil(mx! / 40) + 4; i++) await page.keyboard.press("ArrowRight");
      await expect.poll(pos, { message: "keyboard" }).toEqual([mx, my]);
      await page.waitForTimeout(300);
      expect(await pos(), "keyboard after it settles").toEqual([mx, my]);
      expect(reversals(await stop()), "keyboard").toEqual([]);
      await checkFarCorner(page, dpr, dev, { w, h }, "keyboard");
      await page.context().close();
    });
  }
}

// A canvas a little smaller than the stage is centered on the grid
// (pixelGrid: 20 CSS pixels at 1.05). When that rounds to before the
// stage's start, it goes to the next grid step, never to the stage's
// start itself, which need not be on the grid.
test("a centered canvas starts on the device pixel grid at 1.05 for every stage size", async ({ browser, mock }) => {
  const dpr = 1.05;
  const page = await open(browser, mock, dpr);
  await page.getByRole("radio", { name: "1:1" }).click();
  // The stage starts off the grid, as it can in another layout.
  await page.getByTestId("screen").evaluate((el) => (el.style.transform = "translate(7px, 9px)"));
  const canvas = page.getByTestId("screen").locator("canvas");
  const off: string[] = [];
  let centered = 0;
  for (let d = 0; d <= 60; d++) {
    await page.setViewportSize({ width: 1070 + d, height: 470 + d });
    // The layout runs on the resize observer's callback.
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    const [box, area] = await Promise.all([canvas.boundingBox(), page.getByTestId("screen").boundingBox()]);
    if (box === null || area === null) continue;
    if (box.height < area.height || box.width < area.width) centered++;
    if (!whole(box.x * dpr) || !whole(box.y * dpr))
      off.push(`${d}: canvas at ${box.x},${box.y} in ${area.x},${area.y} ${area.width}x${area.height}`);
  }
  expect(centered).toBeGreaterThan(30);
  expect(off).toEqual([]);
});

// An ExtendedDesktopSize at the same size (a reconnect, or a server
// reporting its layout again) while a smooth scroll to the end is under
// way at 1:1: noVNC lays the canvas out again, and that must neither
// stop the scroll short nor move it back. Early in the scroll a write of
// the scroll position would stop it; late in it, a canvas laid out for a
// moment at noVNC's own smaller size (at 1.5 and 1.75) would clamp it.
for (const dpr of [1.25, 1.5, 1.75]) {
  for (const [from, to, when] of [
    [0, 0.5, "early"],
    [0.8, 0.97, "late"],
  ] as const) {
    test(`a same-size ExtendedDesktopSize does not stop a smooth scroll at ${dpr}, ${when}`, async ({ browser, mock }) => {
      const [w, h] = [1920, 1080];
      mock.update(name, { width: w, height: h });
      const page = await open(browser, mock, dpr, { w, h }, { width: 1200, height: 700 });
      await page.getByRole("radio", { name: "1:1" }).click();
      const dev = Math.max(1, Math.round(dpr));
      const canvas = page.getByTestId("screen").locator("canvas");
      const screen = page.getByTestId("screen");
      await expect.poll(async () => Math.abs((await canvas.boundingBox())!.width * dpr - w * dev)).toBeLessThan(0.1);
      await expect(screen).toHaveAttribute("data-crisp", "");
      const pos = () => canvas.evaluate((c) => [c.parentElement!.scrollLeft, c.parentElement!.scrollTop]);
      const [mx, my] = await canvas.evaluate((c) => {
        const p = c.parentElement!;
        return [p.scrollWidth - p.clientWidth, p.scrollHeight - p.clientHeight];
      });
      expect(mx! > 100 && my! > 100, `largest offsets ${mx},${my}`).toBe(true);
      await canvas.evaluate((c) => c.parentElement!.scrollTo(0, 0));
      await expect.poll(pos).toEqual([0, 0]);
      const stop = await track(page);
      // Starts the scroll and resolves once it is between the fractions
      // from and to of the way on the horizontal axis, or with nothing
      // when a frame skipped past them.
      const mid = await canvas.evaluate(
        (c, [mx, from, to]) =>
          new Promise<number[]>((resolve) => {
            const p = c.parentElement!;
            p.scrollTo({ left: 1e6, top: 1e6, behavior: "smooth" });
            const f = () => {
              const at = [p.scrollLeft, p.scrollTop];
              if (at[0]! >= mx! * to!) resolve([]);
              else if (at[0]! > mx! * from!) resolve(at);
              else requestAnimationFrame(f);
            };
            requestAnimationFrame(f);
          }),
        [mx, from, to],
      );
      expect(mid.length, "caught the scroll partway").toBe(2);
      mock.sameSize(name);
      await expect.poll(pos, { message: `from ${mid}` }).toEqual([mx, my]);
      await page.waitForTimeout(300);
      expect(await pos(), "after it settles").toEqual([mx, my]);
      expect(reversals(await stop())).toEqual([]);
      await expect(screen).toHaveAttribute("data-crisp", "");
      await checkFarCorner(page, dpr, dev, { w, h }, "after the same-size update");
      await page.context().close();
    });
  }
}
