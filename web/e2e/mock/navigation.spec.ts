// Routes that lead nowhere yet, or nowhere at all: a viewer opened
// before its session exists, a session restarted under the same name,
// and hash routes the page doesn't know.
import { expect, nonBlank, test, viewerCanvas } from "./fixtures.ts";

test("a viewer opened before its session exists connects when it appears", async ({ page, mock, problems }) => {
  problems.expect(/status of 404/);
  await page.goto(`${mock.url}/#/s/later`);
  const viewer = page.getByTestId("viewer");
  await expect(viewer).toHaveAttribute("data-state", "notfound");
  mock.addSession({ name: "later" });
  await expect(viewer).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
  await expect(page.getByRole("button", { name: "Stop session" })).toBeVisible();
});

test("a viewer whose session ended connects to a new session of the same name", async ({ page, mock }) => {
  await page.goto(`${mock.url}/#/s/scratch`);
  const viewer = page.getByTestId("viewer");
  await expect(viewer).toHaveAttribute("data-state", "connected");
  mock.remove("scratch");
  await expect(viewer).toHaveAttribute("data-state", "ended");
  // The viewer has said so and its stream is closed.
  await expect(page.getByTestId("overlay")).toContainText("scratch has ended");
  await expect.poll(() => mock.openStreams("scratch").length).toBe(0);
  mock.addSession({ name: "scratch", owner: { pid: 999, exe: "/usr/bin/zsh", cmdline: ["zsh"] }, started_at: new Date().toISOString() });
  await expect(viewer).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
  await expect(page.getByTestId("session-info")).toContainText("zsh 999");
  expect(mock.maxBySession.get("scratch")).toBe(1);
});

test("an unknown route says so and links to the grid", async ({ page, mock }) => {
  await page.goto(`${mock.url}/#/zzz`);
  const note = page.getByTestId("not-found");
  await expect(note).toBeVisible();
  await expect(note).toContainText("Page not found");
  await expect(note).toContainText("#/zzz");
  await expect(note.getByRole("link", { name: "Show all sessions" })).toBeFocused();
  await note.getByRole("link", { name: "Show all sessions" }).click();
  await expect(note).toBeHidden();
  await expect(page.getByTestId("tile")).toHaveCount(3);
  // The grid and viewer routes never show it.
  await page.goto(`${mock.url}/#/s/scratch`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect(page.getByTestId("not-found")).toHaveCount(0);
});

test("the favicon and the third-party licenses are served, and the help dialog links to the licenses", async ({ page, mock }) => {
  await page.goto(mock.url);
  await expect(page.locator('link[rel="icon"]')).toHaveAttribute("href", "/favicon.svg");
  const icon = await page.request.get(`${mock.url}/favicon.svg`);
  expect(icon.headers()["content-type"]).toBe("image/svg+xml");
  await expect(page.getByTestId("tile")).toHaveCount(3);
  await page.keyboard.press("?");
  const link = page.getByTestId("help").getByRole("link", { name: "Third-party licenses" });
  await expect(link).toHaveAttribute("href", "/THIRD-PARTY-LICENSES.txt");
  const text = await (await page.request.get(`${mock.url}/THIRD-PARTY-LICENSES.txt`)).text();
  expect(text).toContain("https://github.com/novnc/noVNC");
  expect(text).toContain("Mozilla Public License Version 2.0");
  expect(text).toContain("Vitaly Puzrin");
  expect(text).toContain("Jef Poskanzer");
});
