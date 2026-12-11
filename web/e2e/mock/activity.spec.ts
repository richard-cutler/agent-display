import { expect, openViewer, test } from "./fixtures.ts";

const name = "billing-api";

test("the activity list shows the session's log newest first and updates live", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const list = page.getByTestId("activity");
  const items = list.locator("li.action");
  await expect(items).toHaveCount(4);
  expect(mock.actionsCalls).toEqual([{ name, limit: "500" }]);
  // Newest first: the person's span, the refused type, the click, the start.
  await expect(items.nth(0)).toHaveAttribute("data-source", "person");
  await expect(items.nth(0)).toContainText("Used the desktop for 8.0s");
  const failed = items.nth(1);
  await expect(failed).toHaveAttribute("data-failed", "true");
  await expect(failed).toContainText("type --secret");
  await expect(failed).toContainText("exit 3");
  await expect(failed.locator(".action-error")).toHaveText(/^the human is using this desktop/);
  await expect(items.nth(2)).toContainText("click 640 400");
  await expect(items.nth(2)).toContainText("14ms");
  await expect(items.nth(2)).toContainText("claude 41233");
  await expect(items.nth(2)).not.toHaveAttribute("data-failed", "true");
  await expect(items.nth(3)).toContainText("Session started, 1600x900 on :101");

  // New entries arrive with the action event, at the top.
  mock.addAction(name, { command: "key", args: ["ctrl+s"], duration_ms: 31 });
  await expect(items).toHaveCount(5);
  await expect(items.first()).toContainText("key ctrl+s");
  mock.addAction(name, { source: "session", event: "exited", pid: 4300, signal: "SIGTERM", args: ["xterm"], duration_ms: 65_000 });
  await expect(items.first()).toContainText("pid 4300 killed by SIGTERM after 1m 5s: xterm");
  await expect(items.first()).toHaveAttribute("data-failed", "true");
  mock.addAction(name, { source: "agent", command: "exec", args: ["--", "make"], exec: true });
  await expect(items.first().locator(".pill")).toHaveText("exec");
  // Another session's entries stay out.
  mock.addAction("scratch", { command: "move", args: ["1", "1"] });
  await page.waitForTimeout(200);
  await expect(items).toHaveCount(7);
  expect(mock.actionsCalls).toHaveLength(1);
});

test("an ask's entries read naturally", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const items = page.getByTestId("activity").locator("li.action");
  await expect(items).toHaveCount(4);
  // Answering in the banner logs the person's answer, without the reply text.
  mock.ask(name, { choices: ["Done"], input: true, since: new Date(Date.now() - 130_000).toISOString() });
  await page.getByTestId("ask-input").fill("123456");
  await page.getByTestId("ask").getByRole("button", { name: "Done" }).click();
  await expect(items).toHaveCount(5);
  await expect(items.first()).toHaveAttribute("data-source", "person");
  await expect(items.first()).toContainText(/Answered "Done" after 2m 1\ds/);
  await expect(items.first()).not.toContainText("123456");
  await expect(page.getByTestId("ask")).toBeHidden();

  mock.ask(name, { since: new Date(Date.now() - 5_000).toISOString() });
  await page.getByTestId("ask").getByRole("button", { name: "Decline" }).click();
  await expect(items.first()).toContainText(/Declined after \d\.\ds/);

  mock.addAction(name, {
    source: "session",
    event: "withdrawn",
    detail: "the asker stopped waiting",
    duration_ms: 30_000,
    who: { pid: 41233, name: "claude" },
  });
  await expect(items.first()).toContainText("Question withdrawn after 30s: the asker stopped waiting");
  await expect(items.first()).toContainText("claude 41233");
  await expect(items.first()).not.toHaveAttribute("data-failed", "true");
  mock.addAction(name, {
    source: "agent",
    command: "ask",
    args: ["--timeout", "30s", "Log in"],
    exit: 6,
    error: "ask: no answer after 30s; the question was withdrawn",
  });
  await expect(items.first()).toContainText("ask --timeout 30s");
  await expect(items.first()).toHaveAttribute("data-failed", "true");

  // An answer sent with the answer command names the process that sent it.
  mock.addAction(name, {
    source: "agent",
    event: "answered",
    detail: "Approve",
    duration_ms: 4_000,
    who: { pid: 41300, name: "bash" },
  });
  await expect(items.first()).toHaveAttribute("data-source", "agent");
  await expect(items.first().locator(".action-text")).toHaveText('Answered "Approve" for the person');
  await expect(items.first()).toContainText("bash 41300");
  await expect(items.first()).not.toHaveAttribute("data-failed", "true");
});

test("text in entries is shown as text", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const evil = `<img src=x onerror="document.title='pwned'">‮txt`;
  mock.addAction(name, { command: "type", args: [evil], exit: 1, error: `window <b>${evil}</b> not found` });
  const first = page.getByTestId("activity").locator("li.action").first();
  await expect(first).toContainText("<img src=x");
  await expect(first.locator(".action-error")).toContainText("<b><img");
  expect(await first.locator("img, b").count()).toBe(0);
  expect(await first.textContent()).not.toContain("‮");
  expect(await page.title()).not.toBe("pwned");
});

test("the Activity button hides the section and the choice is remembered", async ({ page, mock }) => {
  await openViewer(page, mock, name);
  const toggle = page.getByTestId("activity-toggle");
  const section = page.getByTestId("activity-section");
  await expect(toggle).toHaveAttribute("aria-pressed", "true");
  await expect(section).toBeVisible();
  await toggle.click();
  await expect(section).toBeHidden();
  await expect(toggle).toHaveAttribute("aria-pressed", "false");
  await page.reload();
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect(page.getByTestId("activity-section")).toBeHidden();
  // Hidden from the start, the log isn't fetched until it is shown.
  mock.actionsCalls.length = 0;
  await page.waitForTimeout(300);
  expect(mock.actionsCalls).toHaveLength(0);
  await page.getByTestId("activity-toggle").click();
  await expect(page.getByTestId("activity").locator("li.action")).toHaveCount(4);
  expect(mock.actionsCalls).toHaveLength(1);
});

test("the list keeps at most 500 entries", async ({ page, mock }) => {
  const m = mock.sessions.get(name)!;
  const t0 = Date.now() - 600_000;
  m.actions = Array.from({ length: 500 }, (_, i) => ({
    seq: i + 1,
    time: new Date(t0 + i * 1000).toISOString(),
    duration_ms: 3,
    source: "agent" as const,
    command: "move",
    args: [String(i), "0"],
    exit: 0,
  }));
  await openViewer(page, mock, name);
  const items = page.getByTestId("activity").locator("li.action");
  await expect(items).toHaveCount(500);
  for (let i = 0; i < 5; i++) mock.addAction(name, { command: "click", args: [String(i), "9"] });
  await expect(items.first()).toContainText("click 4 9");
  await expect(items).toHaveCount(500);
  await expect(items.last()).toContainText("move 5 0");
});

test("a failed load says so, and a reconnect fetches the log again", async ({ page, mock, problems }) => {
  problems.expect(/status of 502/);
  mock.actionsFail = "the session did not answer actions";
  await openViewer(page, mock, name);
  await expect(page.getByTestId("activity-empty")).toHaveText("Couldn't load the activity: the session did not answer actions");
  mock.actionsFail = null;
  // Entries sent while the event stream is down are fetched after it comes back.
  for (const ws of mock.eventSockets) ws.terminate();
  await expect(page.getByTestId("activity").locator("li.action")).toHaveCount(4);
  await expect(page.getByTestId("activity-empty")).toBeHidden();
});
