// Helpers shared by the mock and real suites.
import { expect, type Locator, type Page, type TestInfo } from "@playwright/test";

export interface Problems {
  list: string[];
  expect: (re: RegExp) => void;
}

/**
 * Collects console errors and warnings, page errors and CSP violations;
 * the test fails on any it didn't announce with problems.expect.
 */
export async function problemsFixture({ page }: { page: Page }, use: (p: Problems) => Promise<void>, _info: TestInfo): Promise<void> {
  const expected: RegExp[] = [];
  const p: Problems = { list: [], expect: (re) => expected.push(re) };
  const add = (s: string) => {
    if (!expected.some((re) => re.test(s))) p.list.push(s);
  };
  page.on("console", (m) => {
    if (m.type() === "error" || m.type() === "warning") add(`console ${m.type()}: ${m.text()} (${m.location().url})`);
  });
  page.on("pageerror", (e) => add(`page error: ${e.message}`));
  // Init scripts come from the browser, not the page, so the CSP doesn't
  // apply to them.
  await page.addInitScript(() => {
    document.addEventListener("securitypolicyviolation", (e) => {
      console.error(`CSP violation: ${e.violatedDirective} ${e.blockedURI}`);
    });
  });
  await use(p);
  expect(p.list, "console errors, page errors and CSP violations").toEqual([]);
}

/** Pixels of a canvas brighter than the empty background, read from a copy. */
export async function nonBlank(canvas: Locator): Promise<number> {
  return canvas.evaluate((c: HTMLCanvasElement) => {
    if (c.width === 0 || c.height === 0) return 0;
    const copy = document.createElement("canvas");
    copy.width = c.width;
    copy.height = c.height;
    const ctx = copy.getContext("2d", { willReadFrequently: true });
    if (ctx === null) return 0;
    ctx.drawImage(c, 0, 0);
    const d = ctx.getImageData(0, 0, c.width, c.height).data;
    let n = 0;
    for (let i = 0; i < d.length; i += 4) if ((d[i] ?? 0) + (d[i + 1] ?? 0) + (d[i + 2] ?? 0) > 60) n++;
    return n;
  });
}
