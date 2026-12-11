// An agent's question (agent-display ask): the banner above the desktop,
// the grid badge, the title prefix, and answering from the page.
import { expect, nonBlank, openViewer, test, tile, viewerCanvas } from "./fixtures.ts";

const name = "billing-api";

test("an open ask shows in the grid and the title, and the viewer's banner answers it", async ({ page, mock }) => {
  await page.goto(mock.url);
  await expect(tile(page, name)).toBeVisible();
  await expect(page).toHaveTitle("agent-display (3)");
  await expect(tile(page, name).getByTestId("ask-badge")).toBeHidden();

  const ask = mock.ask(name, {
    message: "Log in to the staging account.\nThe password is in 1Password.",
    choices: ["Done", "Can't log in"],
    asker: { pid: 41233, name: "claude" },
  });
  await expect(tile(page, name).getByTestId("ask-badge")).toHaveText("Needs you");
  await expect(tile(page, name)).toHaveAttribute("data-asking", "");
  await expect(tile(page, "scratch").getByTestId("ask-badge")).toBeHidden();
  await expect(page).toHaveTitle("Needs you: agent-display (3)");
  mock.ask("scratch", { message: "Approve?" });
  await expect(page).toHaveTitle("Needs you (2): agent-display (3)");
  mock.update("scratch", { ask: null });
  await expect(page).toHaveTitle("Needs you: agent-display (3)");

  await tile(page, name).locator(".tile-link").click();
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  const banner = page.getByTestId("ask");
  await expect(banner).toBeVisible();
  await expect(page).toHaveTitle(`Needs you: ${name} · agent-display`);
  // The message keeps its newlines and is text, not markup.
  expect(await page.getByTestId("ask-message").evaluate((e) => e.textContent)).toBe(ask.message);
  await expect(banner).toContainText("claude (pid 41233) asks");
  await expect(banner).toContainText(/asked \d+s ago/);
  await expect(banner.getByRole("button")).toHaveText(["Done", "Can't log in", "Decline"]);
  await expect(page.getByTestId("ask-input")).toHaveCount(0);
  await expect(page.locator(".chips .badge.asking")).toHaveText("Needs you");

  // The desktop under the banner still works.
  await expect.poll(() => nonBlank(viewerCanvas(page))).toBeGreaterThan(1000);
  const bannerBox = await banner.boundingBox();
  const stageBox = await page.locator(".stage").boundingBox();
  expect(stageBox!.y).toBeGreaterThanOrEqual(bannerBox!.y + bannerBox!.height - 1);
  await viewerCanvas(page).click({ position: { x: 60, y: 60 } });
  await expect.poll(() => mock.inputOf(name, false).pointers).toBeGreaterThan(0);

  await banner.getByRole("button", { name: "Can't log in" }).click();
  await expect.poll(() => mock.answerCalls).toEqual([{ name, id: ask.id, choice: "Can't log in" }]);
  await expect(banner).toBeHidden();
  await expect(page.locator(".chips .badge.asking")).toHaveCount(0);
  await expect(page).toHaveTitle(`${name} · agent-display`);
});

test("a text field: Enter sends the first choice with the reply, and keys stay out of the desktop", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const ask = mock.ask(name, { message: "What is the 2FA code?", choices: ["Send", "Skip"], input: true });
  const field = page.getByTestId("ask-input");
  await expect(field).toBeVisible();
  await field.click();
  const keysBefore = mock.inputOf(name, false).keys;
  // Page shortcuts (g: grid, f: full screen) don't fire while typing.
  await page.keyboard.type("gf 123 456");
  await expect(field).toHaveValue("gf 123 456");
  await expect(page).toHaveURL(new RegExp(`#/s/${name}$`));
  expect(await page.evaluate(() => document.fullscreenElement)).toBeNull();
  await page.keyboard.press("Enter");
  await expect.poll(() => mock.answerCalls).toEqual([{ name, id: ask.id, choice: "Send", text: "gf 123 456" }]);
  await expect(page.getByTestId("ask")).toBeHidden();
  expect(mock.inputOf(name, false).keys).toBe(keysBefore);
});

test("decline sends the reply too", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const ask = mock.ask(name, { message: "Delete the staging database?", choices: ["Delete it"], input: true });
  await page.getByTestId("ask-input").fill("not on a Friday");
  await page.getByTestId("ask-decline").click();
  await expect.poll(() => mock.answerCalls).toEqual([{ name, id: ask.id, decline: true, text: "not on a Friday" }]);
  await expect(page.getByTestId("ask")).toBeHidden();
});

test("a reply typed into the field survives session updates", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  mock.ask(name, { message: "Name the branch", input: true });
  await page.getByTestId("ask-input").fill("feature/x");
  mock.update(name, { viewers: 3 });
  await expect(page.locator(".chips")).toContainText("3 viewers");
  await expect(page.getByTestId("ask-input")).toHaveValue("feature/x");
});

test("an answer that comes too late says so in the banner", async ({ page, mock, problems }) => {
  problems.expect(/409/);
  await openViewer(page, mock, name);
  mock.ask(name, { message: "Ready?" });
  await expect(page.getByTestId("ask")).toBeVisible();
  // Another viewer answered first: the mock's ask is gone, and this
  // page hasn't heard yet.
  const m = mock.sessions.get(name)!;
  m.s = { ...m.s, ask: null };
  await page.getByTestId("ask").getByRole("button", { name: "Done" }).click();
  await expect(page.getByTestId("ask-error")).toContainText("This question is no longer open");
  await expect(page.getByTestId("ask").getByRole("button", { name: "Done" })).toBeEnabled();
  // The session event that follows takes the banner away.
  mock.update(name, { ask: null });
  await expect(page.getByTestId("ask")).toBeHidden();
});

test("a new ask replaces the banner, and an ended session takes it away", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  mock.ask(name, { message: "first question" });
  await expect(page.getByTestId("ask-message")).toHaveText("first question");
  mock.update(name, { ask: null });
  await expect(page.getByTestId("ask")).toBeHidden();
  mock.ask(name, { message: "<b>second</b> question", choices: ["Yes", "No"] });
  await expect(page.getByTestId("ask-message")).toHaveText("<b>second</b> question");
  await expect(page.getByTestId("ask").getByRole("button")).toHaveText(["Yes", "No", "Decline"]);
  mock.remove(name);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "ended");
  await expect(page.getByTestId("ask")).toBeHidden();
  await expect(page).toHaveTitle(`${name} · agent-display`);
});
