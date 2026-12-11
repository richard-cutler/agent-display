// Pointer precision: at fractional device pixel ratios, in 1:1 and
// Fit, every desktop column and row can be pointed at, and a pointer at
// a desktop pixel's center lands on that pixel.
import type { Page } from "@playwright/test";
import { expect, nonBlank, test } from "./fixtures.ts";
import type { MockDashboard } from "./server.ts";

const name = "pointer";
const fbW = 640;
const fbH = 400;

test.use({ mockOptions: { sessions: [{ name, width: fbW, height: fbH }] } });

async function sweep(page: Page, mock: MockDashboard, axis: "x" | "y", from: number, n: number): Promise<number[]> {
  const canvas = page.getByTestId("screen").locator("canvas");
  const box = (await canvas.boundingBox())!;
  const s = box.width / fbW;
  const got: number[] = [];
  for (let i = from; i < from + n; i++) {
    const before = mock.inputOf(name, false).pointerAt.length;
    // The center of desktop pixel i, and the middle of the other axis
    // (off a pixel boundary too).
    const c = (i + 0.5) * s;
    const o = (37 + 0.5) * s;
    await page.mouse.move(box.x + (axis === "x" ? c : o), box.y + (axis === "x" ? o : c));
    await expect.poll(() => mock.inputOf(name, false).pointerAt.length).toBeGreaterThan(before);
    const at = mock.inputOf(name, false).pointerAt.at(-1)!;
    got.push(axis === "x" ? at[0] : at[1]);
    // noVNC sends at most one move every 17 ms.
    await page.waitForTimeout(25);
  }
  return got;
}

for (const dpr of [1.25, 1.5, 1.75]) {
  for (const mode of ["1:1", "Fit"] as const) {
    test(`a pointer at a pixel center lands on that pixel at ${dpr} in ${mode}`, async ({ browser, mock }) => {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: dpr });
      const page = await ctx.newPage();
      await page.goto(`${mock.url}/#/s/${name}`);
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
      const canvas = page.getByTestId("screen").locator("canvas");
      await expect.poll(() => nonBlank(canvas)).toBeGreaterThan(1000);
      await page.getByRole("radio", { name: mode }).click();
      // The canvas has the mode's size (the viewer opens in Fit) and is laid out on whole device pixels.
      const dev = Math.max(1, Math.round(dpr));
      if (mode === "1:1") await expect.poll(async () => Math.abs((await canvas.boundingBox())!.width * dpr - fbW * dev)).toBeLessThan(0.1);
      await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");
      const xs = await sweep(page, mock, "x", 100, 24);
      expect(xs).toEqual(Array.from({ length: 24 }, (_, i) => 100 + i));
      const ys = await sweep(page, mock, "y", 50, 24);
      expect(ys).toEqual(Array.from({ length: 24 }, (_, i) => 50 + i));
      // A click lands where the pointer is.
      const box = (await canvas.boundingBox())!;
      const s = box.width / fbW;
      await page.mouse.click(box.x + 211.5 * s, box.y + 123.5 * s);
      await expect.poll(() => mock.inputOf(name, false).pointerAt.at(-1)).toEqual([211, 123]);
      await ctx.close();
    });
  }
}

// 1:1 of a desktop larger than the viewer, scrolled to its far corner,
// at sizes where the drawn canvas is a fraction of a pixel wider than
// its layout box: a click at the center of the last pixel lands on it,
// with the scroll area at each offset from the device pixel grid.
for (const [w, h, dpr] of [
  [1600, 900, 1.75],
  [1280, 800, 1.5],
  [1366, 768, 1.25],
] as const) {
  for (const d of [0, 1, 2, 3]) {
    test(`a click at the center of the last pixel lands on it: ${w}x${h} at ${dpr} in ${1400 + d}x${900 + d}`, async ({
      browser,
      mock,
    }) => {
      mock.update(name, { width: w, height: h });
      const ctx = await browser.newContext({ viewport: { width: 1400 + d, height: 900 + d }, deviceScaleFactor: dpr });
      const page = await ctx.newPage();
      await page.goto(`${mock.url}/#/s/${name}`);
      await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
      await expect.poll(() => nonBlank(page.getByTestId("screen").locator("canvas"))).toBeGreaterThan(1000);
      await page.getByRole("radio", { name: "1:1" }).click();
      const canvas = page.getByTestId("screen").locator("canvas");
      const dev = Math.max(1, Math.round(dpr));
      await expect.poll(async () => Math.abs((await canvas.boundingBox())!.width * dpr - w * dev)).toBeLessThan(0.1);
      // Until the scroll has ended, which is when the viewer snaps it to the grid.
      await canvas.evaluate(
        (c) =>
          new Promise<void>((done) => {
            const p = c.parentElement!;
            p.addEventListener("scrollend", () => done(), { once: true });
            p.scrollTo(1e6, 1e6);
          }),
      );
      const box = (await canvas.boundingBox())!;
      const s = box.width / w;
      for (const [x, y] of [
        [w - 1, h - 1],
        [w - 2, h - 2],
        [w - 1, h - 300],
        [w - 300, h - 1],
      ] as const) {
        await page.mouse.click(box.x + (x + 0.5) * s, box.y + (y + 0.5) * s);
        await expect.poll(() => mock.inputOf(name, false).pointerAt.at(-1), { message: `${x},${y}` }).toEqual([x, y]);
        await page.waitForTimeout(25);
      }
      await ctx.close();
    });
  }
}
