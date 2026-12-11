import { expect, openViewer, test } from "./fixtures.ts";
import { CSP } from "./server.ts";

// Every spec fails on a CSP violation (fixtures.ts); this one checks the
// header is really there and that the violation listener works.
test("pages are served with the dashboard's CSP and the viewer runs under it", async ({ page, mock, problems }) => {
  const res = await page.goto(mock.url);
  expect(res?.headers()["content-security-policy"]).toBe(CSP);
  await openViewer(page, mock, "scratch");
  // Something the CSP refuses is caught by the fixture's listener.
  problems.expect(/CSP violation: style-src-attr/);
  problems.expect(/Applying inline style violates/);
  const caught = page.waitForEvent("console", (m) => m.text().startsWith("CSP violation"));
  await page.evaluate(() => document.body.setAttribute("style", "color: red"));
  await caught;
});

test("the built bundle has no inline scripts or styles", async ({ page, mock }) => {
  await page.goto(mock.url);
  expect(await page.locator("script:not([src])").count()).toBe(0);
  expect(await page.locator("style").count()).toBe(0);
  const html = await (await page.request.get(mock.url)).text();
  expect(html).not.toMatch(/style=/);
});

for (const scheme of ["light", "dark"] as const) {
  test.describe(`${scheme} theme`, () => {
    test.use({ colorScheme: scheme });
    test(`follows the system: ${scheme}`, async ({ page, mock }) => {
      await page.goto(mock.url);
      await expect(page.getByTestId("tile")).toHaveCount(3);
      const bg = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
      const [r, g, b] = (bg.match(/\d+/g) ?? []).map(Number);
      const light = (r ?? 0) + (g ?? 0) + (b ?? 0) > 600;
      expect(light).toBe(scheme === "light");
    });
  });
}
