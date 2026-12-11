// The same behavior as the mock suite, against a real dashboard and
// real sessions (see setup.ts). Run with AGENT_DISPLAY_E2E=real pnpm e2e.
// The specs run in order in one worker: the restart spec replaces the
// dashboard, and the stop spec ends the second session.
import { spawn } from "node:child_process";
import { readFileSync, rmSync } from "node:fs";
import { test as base, expect, type Page } from "@playwright/test";
import { decodePNG, pixel } from "../png.ts";
import { nonBlank, type Problems, problemsFixture } from "../shared.ts";
import {
  alive,
  bin,
  cli,
  dashboardPid,
  humanIdleMs,
  mainInstall,
  makeInstall,
  sessions,
  startSession,
  typedFile,
  waitGone,
} from "./setup.ts";

const test = base.extend<{ problems: Problems }>({ problems: [problemsFixture, { auto: true }] });
const inst = mainInstall();
const url = process.env.AGENT_DISPLAY_URL ?? `http://${inst.listen}`;
const [a, b] = sessions as [string, string];

async function openViewer(page: Page, name: string): Promise<void> {
  await page.goto(`${url}/#/s/${name}`);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await expect.poll(() => nonBlank(page.getByTestId("screen").locator("canvas"))).toBeGreaterThan(1000);
}

interface Win {
  title: string;
  x: number;
  y: number;
  width: number;
  height: number;
}

/** Clicks the viewer's canvas at a desktop coordinate. */
async function clickDesktop(page: Page, x: number, y: number): Promise<void> {
  const canvas = page.getByTestId("screen").locator("canvas");
  const box = (await canvas.boundingBox())!;
  const scale = box.width / (await canvas.evaluate((c: HTMLCanvasElement) => c.width));
  await canvas.click({ position: { x: x * scale, y: y * scale } });
}

function xterm(): Win {
  const ws = JSON.parse(cli(inst, "windows", "-s", a, "--json", "--raw")) as Win[] | { windows: Win[] };
  const list = Array.isArray(ws) ? ws : ws.windows;
  const w = list.find((x) => x.title.includes("e2e xterm"));
  if (w === undefined) throw new Error(`no e2e xterm in ${JSON.stringify(list)}`);
  return w;
}

const typed = () => readFileSync(typedFile(inst), "utf8");
const driving = (page: Page) => page.getByTestId("panel").locator(".chips");

test("the grid shows both sessions live under the CSP, and tiles aren't viewers", async ({ page }) => {
  const res = await page.goto(url);
  expect(res?.headers()["content-security-policy"]).toContain("default-src 'none'");
  for (const n of [a, b]) {
    const t = page.locator(`.tile[data-name="${n}"]`);
    await expect(t).toHaveAttribute("data-live", "");
    await expect.poll(() => nonBlank(t.locator(".tile-live canvas"))).toBeGreaterThan(1000);
    await expect(t.locator(".badge.viewers")).toBeHidden();
  }
  const list = JSON.parse(cli(inst, "list", "--json")) as
    | { sessions?: { name: string; viewers: number }[] }
    | { name: string; viewers: number }[];
  const rows = Array.isArray(list) ? list : (list.sessions ?? []);
  for (const n of [a, b]) expect(rows.find((r) => r.name === n)?.viewers).toBe(0);
});

test("twenty tabs in one browser each load, get events within a second and keep the API usable", async ({ page, browser }) => {
  test.setTimeout(180_000);
  const errors: string[] = [];
  const pages: Page[] = [page];
  for (let i = 1; i < 20; i++) {
    const p = await page.context().newPage();
    p.on("console", (m) => {
      if (m.type() === "error") errors.push(m.text());
    });
    pages.push(p);
  }
  for (const p of pages) await p.goto(url, { waitUntil: "commit" });
  for (const p of pages) {
    await expect(p.getByTestId("stream")).toHaveAttribute("data-state", "open", { timeout: 20_000 });
    await expect(p.getByTestId("tile")).toHaveCount(2);
  }
  const apiTimes = () =>
    Promise.all(
      pages
        .filter((p) => !p.isClosed())
        .map((p) =>
          p.evaluate(async () => {
            const t = performance.now();
            for (const u of ["/api/sessions", "/api/info"]) {
              const r = await fetch(u);
              if (!r.ok) throw new Error(`${u}: ${r.status}`);
              await r.json();
            }
            return performance.now() - t;
          }),
        ),
    );
  for (const t of await apiTimes()) expect(t).toBeLessThan(3000);
  // A viewer in another browser profile changes the session's viewer
  // count: a session event for every tab.
  const other = await browser.newContext();
  const viewer = await other.newPage();
  await viewer.goto(`${url}/#/s/${b}`);
  await expect(viewer.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
  await Promise.all(pages.map((p) => expect(p.locator(`.tile[data-name="${b}"] .badge.viewers`)).toBeVisible({ timeout: 1000 })));
  // The first tab goes; the others keep getting events.
  await pages[0]!.close();
  const rest = pages.slice(1);
  await viewer.close();
  await Promise.all(rest.map((p) => expect(p.locator(`.tile[data-name="${b}"] .badge.viewers`)).toBeHidden({ timeout: 1000 })));
  for (const t of await apiTimes()) expect(t).toBeLessThan(3000);
  await other.close();
  for (const p of rest) await p.close();
  expect(errors).toEqual([]);
});

test("the viewer's input reaches the desktop", async ({ page }) => {
  await openViewer(page, a);
  const w = xterm();
  await clickDesktop(page, w.x + w.width / 2, w.y + w.height / 2);
  await page.keyboard.type("typed in the browser");
  await page.keyboard.press("Enter");
  await expect.poll(typed).toContain("typed in the browser\n");
  await expect(driving(page)).toContainText("Person driving");
});

test("view only sends nothing to the desktop and never blocks the agent", async ({ page }) => {
  await openViewer(page, a);
  await page.getByRole("radio", { name: "View only" }).click();
  await expect(page.getByTestId("conn-status")).toHaveText("Connected, view only");
  // Earlier input from this page has aged out.
  await expect(driving(page)).not.toContainText("Person driving", { timeout: humanIdleMs + 10_000 });
  const before = typed();
  const w = xterm();
  await clickDesktop(page, w.x + w.width / 2, w.y + w.height / 2);
  await page.keyboard.type("sent while view only");
  await page.keyboard.press("Enter");
  await page.mouse.move(50, 50);
  await page.waitForTimeout(500);
  // Had the view-only input counted as a person's, the session would
  // refuse this click without --force (exit 3) for human_idle.
  cli(inst, "click", "-s", a, String(w.x + 5), String(w.y + 5));
  await page.waitForTimeout(500);
  expect(typed()).toBe(before);
  await expect(driving(page)).not.toContainText("Person driving");
});

test("hovering an interactive viewer doesn't block the agent until the person clicks", async ({ page }) => {
  await openViewer(page, a);
  await expect(page.getByTestId("conn-status")).toHaveText("Connected, interactive");
  await expect(driving(page)).not.toContainText("Person driving", { timeout: humanIdleMs + 10_000 });
  const box = (await page.getByTestId("screen").locator("canvas").boundingBox())!;
  const hover = async () => {
    await page.mouse.move(box.x + 10, box.y + 10);
    await page.mouse.move(box.x + box.width - 10, box.y + box.height - 10, { steps: 20 });
    await page.waitForTimeout(500);
  };
  const w = xterm();
  await hover();
  // A hover counted as a person's would make this exit 3.
  cli(inst, "click", "-s", a, String(w.x + 5), String(w.y + 5));
  await expect(driving(page)).not.toContainText("Person driving");

  // A click takes control: the agent is refused until human_idle passes.
  await clickDesktop(page, w.x + w.width / 2, w.y + w.height / 2);
  await expect(driving(page)).toContainText("Person driving");
  expect(() => cli(inst, "click", "-s", a, String(w.x + 5), String(w.y + 5))).toThrow();

  // Idle again, the viewer is static: hovering doesn't block the agent.
  await expect(driving(page)).not.toContainText("Person driving", { timeout: humanIdleMs + 10_000 });
  await hover();
  cli(inst, "click", "-s", a, String(w.x + 5), String(w.y + 5));
  await expect(driving(page)).not.toContainText("Person driving");
});

test("windows list and focus", async ({ page }) => {
  await openViewer(page, a);
  const w = page.getByTestId("windows").getByRole("button", { name: /e2e xterm/ });
  await expect(w).toBeVisible();
  await w.click();
  await expect(w).toHaveAttribute("aria-current", "true");
});

interface Asked {
  proc: ReturnType<typeof spawn>;
  done: Promise<{ code: number | null; out: string; err: string }>;
}

/** Starts `ask` on a session; done settles when the command exits. */
function startAsk(name: string, ...args: string[]): Asked {
  const proc = spawn(bin, ["ask", "-s", name, ...args], { env: inst.env, stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  let err = "";
  proc.stdout!.on("data", (d) => {
    out += d;
  });
  proc.stderr!.on("data", (d) => {
    err += d;
  });
  const done = new Promise<{ code: number | null; out: string; err: string }>((r) => proc.on("exit", (code) => r({ code, out, err })));
  return { proc, done };
}

function stopAsk(a: Asked): void {
  if (a.proc.exitCode === null && a.proc.signalCode === null) a.proc.kill("SIGTERM");
}

test("a real ask shows in the grid and the viewer, and the choice made there reaches the asking command", async ({ page }) => {
  const asked = startAsk(b, "--input", "--choice", "Approve", "--choice", "Hold", "Approve the deploy?\nIt takes a minute.");
  try {
    await page.goto(url);
    await expect(page.locator(`.tile[data-name="${b}"]`).getByTestId("ask-badge")).toBeVisible();
    await expect(page.locator(`.tile[data-name="${a}"]`).getByTestId("ask-badge")).toBeHidden();
    await expect(page).toHaveTitle(/^Needs you: /);
    await openViewer(page, b);
    const banner = page.getByTestId("ask");
    await expect(banner.getByTestId("ask-message")).toHaveText("Approve the deploy?\nIt takes a minute.");
    await expect(banner.getByRole("button")).toHaveText(["Approve", "Hold", "Decline"]);
    // The banner takes no focus, and the agent's input waits for the answer.
    expect(await page.evaluate(() => document.activeElement?.closest("[data-testid=ask]") ?? null)).toBeNull();
    expect(() => cli(inst, "click", "-s", b, "5", "5")).toThrow(/waiting for a person to answer "Approve the deploy\?/);
    await banner.getByTestId("ask-input").fill("after lunch");
    await banner.getByRole("button", { name: "Hold" }).click();
    const r = await asked.done;
    expect(r.code).toBe(0);
    expect(r.out).toBe("Hold\nafter lunch\n");
    await expect(banner).toBeHidden();
    await expect(page).not.toHaveTitle(/^Needs you: /);
    cli(inst, "click", "-s", b, "5", "5");
  } finally {
    stopAsk(asked);
  }
});

test("the Activity panel shows real entries as they happen", async ({ page }) => {
  await openViewer(page, b);
  const list = page.getByTestId("activity");
  const items = list.locator("li.action");
  await expect(items.first()).toBeVisible();
  cli(inst, "click", "-s", b, "7", "7");
  await expect(items.first()).toContainText(`click -s ${b} 7 7`);
  await expect(items.first()).toHaveAttribute("data-source", "agent");
  await expect(items.first()).not.toHaveAttribute("data-failed", "true");
  expect(() => cli(inst, "focus", "-s", b, "0xdeadbeef")).toThrow();
  await expect(items.first()).toContainText(`focus -s ${b} 0xdeadbeef`);
  await expect(items.first()).toHaveAttribute("data-failed", "true");
  await expect(items.first().locator(".action-error")).toContainText("no window with id 0xdeadbeef");

  // An ask answered in the banner: the person's entry, then the command's.
  const asked = startAsk(b, "Press Done when ready");
  try {
    await page.getByTestId("ask").getByRole("button", { name: "Done" }).click();
    expect((await asked.done).code).toBe(0);
  } finally {
    stopAsk(asked);
  }
  await expect(items.first()).toContainText(`ask -s ${b} "Press Done when ready"`);
  await expect(items.nth(1)).toHaveAttribute("data-source", "person");
  await expect(items.nth(1)).toContainText('Answered "Done" after');

  // A declined ask, and one that times out.
  const declined = startAsk(b, "Shall I go on?");
  try {
    await page.getByTestId("ask").getByRole("button", { name: "Decline" }).click();
    expect((await declined.done).code).toBe(7);
  } finally {
    stopAsk(declined);
  }
  await expect(items.first()).toHaveAttribute("data-failed", "true");
  await expect(items.first().locator(".pill")).toHaveText("exit 7");
  await expect(items.nth(1)).toContainText("Declined after");
  const timedOut = await startAsk(b, "--timeout", "1s", "Anyone there?").done;
  expect(timedOut.code).toBe(6);
  await expect(items.first().locator(".pill")).toHaveText("exit 6");
  await expect(items.nth(1)).toContainText("Question withdrawn after");

  // A detached program that exits.
  cli(inst, "run", "--detach", "-s", b, "--", "sh", "-c", "exit 3");
  await expect(list.locator('li.action[data-source="session"]').first()).toContainText(/exited with status 3 after .*: sh -c "exit 3"/);
});

interface WinID {
  id: string;
  title: string;
  focused: boolean;
}

function windowsOf(name: string): WinID[] {
  const ws = JSON.parse(cli(inst, "windows", "-s", name, "--json", "--raw")) as WinID[] | { windows: WinID[] };
  return Array.isArray(ws) ? ws : ws.windows;
}

/** Desktop pixels in openbox's window switcher color, sampled every 4 pixels. */
function switcherPixels(name: string, file: string): number {
  cli(inst, "shot", "-s", name, "-o", file);
  const img = decodePNG(readFileSync(file));
  let n = 0;
  for (let y = 0; y < img.height; y += 4) {
    for (let x = 0; x < img.width; x += 4) {
      const [r, g, b] = pixel(img, x, y);
      if (r === 233 && g === 234 && b === 235) n++;
    }
  }
  return n;
}

// Send keys, Alt+Tab: openbox switches windows and closes its switcher,
// which needs the Alt release to come a moment after the Tab release.
test("Send keys Alt+Tab switches windows under openbox", async ({ page }) => {
  cli(inst, "run", "--detach", "-s", a, "--", "xterm", "-title", "second window", "-xrm", "XTerm*allowTitleOps: false", "-e", "sh");
  await expect.poll(() => windowsOf(a).some((w) => w.title === "second window"), { timeout: 15_000 }).toBe(true);
  const second = windowsOf(a).find((w) => w.title === "second window")!;
  const first = windowsOf(a).find((w) => w.title.includes("e2e xterm"))!;
  try {
    cli(inst, "focus", "-s", a, "--force", first.id);
    await expect.poll(() => windowsOf(a).find((w) => w.focused)?.id).toBe(first.id);
    await openViewer(page, a);
    const shot = `${inst.root}/alttab.png`;
    const before = switcherPixels(a, shot);
    const menu = page.getByRole("menu", { name: "Send keys" });
    for (const want of [second.id, first.id]) {
      await page.getByRole("button", { name: "Send keys" }).click();
      await menu.getByRole("menuitem", { name: /Alt\+Tab/ }).click();
      await expect.poll(() => windowsOf(a).find((w) => w.focused)?.id, { timeout: 5000 }).toBe(want);
      // The switcher closed: nothing on screen in its color, and keys
      // reach the window again rather than openbox.
      await page.waitForTimeout(500);
      expect(switcherPixels(a, shot)).toBeLessThanOrEqual(before);
    }
    await page.keyboard.type("after alt tab");
    await page.keyboard.press("Enter");
    await expect.poll(typed).toContain("after alt tab\n");
  } finally {
    // Close the second window again: the other specs click the first.
    cli(inst, "focus", "-s", a, "--force", second.id);
    cli(inst, "key", "-s", a, "--force", "ctrl+d");
    await expect.poll(() => windowsOf(a).some((w) => w.title === "second window"), { timeout: 15_000 }).toBe(false);
  }
});

test("scaling: Fit, 1:1, and Resize desktop puts the size back when left", async ({ page, problems }) => {
  problems.expect(/willReadFrequently/);
  await openViewer(page, b);
  const canvas = page.getByTestId("screen").locator("canvas");
  const info = page.getByTestId("session-info");
  const stage = (await page.locator(".stage").boundingBox())!;
  await page.getByRole("radio", { name: "Fit" }).click();
  // Fit: the whole desktop in the stage, touching two of its sides.
  await expect
    .poll(async () => {
      const c = (await canvas.boundingBox())!;
      return (
        c.width <= stage.width + 1 &&
        c.height <= stage.height + 1 &&
        (Math.abs(c.width - stage.width) < 2 || Math.abs(c.height - stage.height) < 2)
      );
    })
    .toBe(true);
  await page.getByRole("radio", { name: "1:1" }).click();
  await expect.poll(async () => Math.round((await canvas.boundingBox())!.width)).toBe(1280);
  await expect(page.getByTestId("screen")).toHaveAttribute("data-crisp", "");

  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect(info).toContainText(`${Math.floor(stage.width)} × ${Math.floor(stage.height)}`, { timeout: 10_000 });
  await expect(page.getByTestId("resize-note")).toContainText("puts it back to 1280×720");
  await page.getByRole("radio", { name: "Fit" }).click();
  await expect(info).toContainText("1280 × 720", { timeout: 10_000 });
  const shot = JSON.parse(cli(inst, "list", "--json")) as
    | { sessions?: { name: string; width: number; height: number }[] }
    | { name: string; width: number; height: number }[];
  const rows = Array.isArray(shot) ? shot : (shot.sessions ?? []);
  expect(rows.find((r) => r.name === b)).toMatchObject({ width: 1280, height: 720 });
});

function sizeOf(name: string): string {
  const out = JSON.parse(cli(inst, "list", "--json")) as
    | { sessions?: { name: string; width: number; height: number }[] }
    | { name: string; width: number; height: number }[];
  const rows = Array.isArray(out) ? out : (out.sessions ?? []);
  const r = rows.find((x) => x.name === name);
  return r === undefined ? "" : `${r.width}x${r.height}`;
}

/** Opens a viewer, picks Resize desktop and waits until the desktop follows the stage. */
async function enterResize(page: Page, name: string): Promise<void> {
  await openViewer(page, name);
  await page.getByRole("radio", { name: "Resize desktop" }).click();
  await expect.poll(() => sizeOf(name), { timeout: 10_000 }).not.toBe("1280x720");
}

test.describe("the dashboard puts the size back after Resize desktop", () => {
  test.beforeEach(({ problems }) => {
    problems.expect(/willReadFrequently/);
  });

  test("when the page is closed", async ({ browser }) => {
    const page = await browser.newPage();
    await enterResize(page, b);
    await page.close();
    await expect.poll(() => sizeOf(b), { timeout: 10_000 }).toBe("1280x720");
  });

  test("when the page is reloaded, which comes back in Fit", async ({ page }) => {
    await enterResize(page, b);
    await page.reload();
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    await expect(page.getByRole("radio", { name: "Fit" })).toHaveAttribute("aria-checked", "true");
    await expect.poll(() => sizeOf(b), { timeout: 10_000 }).toBe("1280x720");
    // And stays there.
    await page.waitForTimeout(1500);
    expect(sizeOf(b)).toBe("1280x720");
  });

  // An input command holds the desktop's input lock longer than the
  // session waits for it (3 s) as the viewer closes; the session answers
  // busy, and the dashboard tries again until the restore goes through.
  test("when the page is closed while an agent types", async ({ browser }) => {
    test.setTimeout(120_000);
    const page = await browser.newPage();
    await enterResize(page, b);
    const resized = sizeOf(b);
    // 3000 characters: well over the session's 3 s wait for the lock.
    const typing = spawn(bin, ["-s", b, "type", "--force", "x".repeat(3000)], { env: inst.env, stdio: "ignore" });
    const typed = new Promise<number | null>((r) => typing.on("exit", (code) => r(code)));
    await new Promise((r) => setTimeout(r, 700));
    await page.close();
    // Still resized while the agent types.
    await new Promise((r) => setTimeout(r, 2000));
    expect(sizeOf(b)).toBe(resized);
    expect(await typed).toBe(0);
    await expect.poll(() => sizeOf(b), { timeout: 40_000 }).toBe("1280x720");
    // The session did answer busy at least once.
    expect(readFileSync(`${inst.root}/state/agent-display/dashboard.log`, "utf8")).toContain("restoring the desktop size later");
  });

  // A viewer that enters Resize desktop at the size the desktop already
  // has, while the restore for a closed viewer is still being retried,
  // keeps the desktop: the frontend sends its size although nothing
  // changes, so the dashboard counts the stream as one in Resize desktop.
  test("and a viewer that enters it again at the same size meanwhile keeps it", async ({ browser }) => {
    test.setTimeout(150_000);
    const log = () => readFileSync(`${inst.root}/state/agent-display/dashboard.log`, "utf8");
    const count = (text: string) => log().split(text).length - 1;
    const restored = () => count("restored the desktop size");
    const later = count("restoring the desktop size later");
    const first = await browser.newPage();
    await enterResize(first, b);
    const resized = sizeOf(b);
    const typing = spawn(bin, ["-s", b, "type", "--force", "y".repeat(2500)], { env: inst.env, stdio: "ignore" });
    let typingDone = false;
    const typedExit = new Promise<number | null>((r) =>
      typing.on("exit", (code) => {
        typingDone = true;
        r(code);
      }),
    );
    await new Promise((r) => setTimeout(r, 700));
    await first.close();
    // The restore found the desktop busy and waits to be tried again.
    await expect.poll(() => count("restoring the desktop size later"), { timeout: 10_000 }).toBeGreaterThan(later);
    const restoredBefore = restored();
    const second = await browser.newPage();
    await openViewer(second, b);
    await second.getByRole("radio", { name: "Resize desktop" }).click();
    expect(typingDone).toBe(false);
    const [w, h] = resized.split("x");
    const note = second.getByTestId("resize-note");
    await expect(note).toContainText(`now ${w}×${h}`);
    // The dashboard still puts the desktop back to the size from before
    // the first viewer resized it (HeaderRestore), and the note says so.
    await expect(note).toContainText("puts it back to 1280×720");
    expect(await typedExit).toBe(0);
    // Past the next retry: the desktop stays as the viewer has it.
    for (const end = Date.now() + 20_000; Date.now() < end; await new Promise((r) => setTimeout(r, 500))) {
      expect(sizeOf(b)).toBe(resized);
    }
    expect(restored()).toBe(restoredBefore);
    await expect(note).toContainText(`now ${w}×${h}`);
    await expect(second.getByTestId("screen").locator("canvas")).toHaveJSProperty("width", Number(w));
    // The window still drives the desktop's size: the request at the
    // same size was answered.
    await second.setViewportSize({ width: 1300, height: 820 });
    await expect.poll(() => sizeOf(b), { timeout: 10_000 }).not.toBe(resized);
    await second.close();
    await expect.poll(() => sizeOf(b), { timeout: 30_000 }).toBe("1280x720");
  });

  // A viewer that leaves Resize desktop 150 ms after entering it, before
  // the dashboard has said which size it restores, while the restore for
  // a closed viewer waits for an agent's typing: it asks for 1280x720,
  // not for the size the closed viewer left, and the restore ends there.
  test("and a viewer that leaves it at once meanwhile asks for the size the dashboard restores", async ({ browser }) => {
    test.setTimeout(150_000);
    const log = () => readFileSync(`${inst.root}/state/agent-display/dashboard.log`, "utf8");
    const count = (text: string) => log().split(text).length - 1;
    const later = count("restoring the desktop size later");
    const first = await browser.newPage();
    await enterResize(first, b);
    const resized = sizeOf(b);
    const typing = spawn(bin, ["-s", b, "type", "--force", "z".repeat(2500)], { env: inst.env, stdio: "ignore" });
    const typedExit = new Promise<number | null>((r) => typing.on("exit", (code) => r(code)));
    await new Promise((r) => setTimeout(r, 700));
    await first.close();
    await expect.poll(() => count("restoring the desktop size later"), { timeout: 10_000 }).toBeGreaterThan(later);
    expect(sizeOf(b)).toBe(resized);
    const second = await browser.newPage({ viewport: { width: 1200, height: 800 } });
    await openViewer(second, b);
    await second.getByRole("radio", { name: "Resize desktop" }).click();
    await second.waitForTimeout(150);
    await second.getByRole("radio", { name: "Fit" }).click();
    await expect.poll(() => sizeOf(b), { timeout: 10_000 }).toBe("1280x720");
    // The restore is done: no header, and it stays so after the typing.
    const header = () => second.evaluate(async (n) => (await fetch(`/api/sessions/${n}`)).headers.get("X-Agent-Display-Restore-Size"), b);
    await expect.poll(header, { timeout: 10_000 }).toBeNull();
    expect(await typedExit).toBe(0);
    await second.waitForTimeout(3000);
    expect(sizeOf(b)).toBe("1280x720");
    expect(await header()).toBeNull();
    await second.close();
    await new Promise((r) => setTimeout(r, 1500));
    expect(sizeOf(b)).toBe("1280x720");
  });

  test("and another session opened afterwards is left alone", async ({ page }) => {
    await enterResize(page, b);
    await page.goto(`${url}/#/s/${a}`);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    await expect(page.getByRole("radio", { name: "Resize desktop" })).toHaveAttribute("aria-checked", "false");
    await expect.poll(() => sizeOf(b), { timeout: 10_000 }).toBe("1280x720");
    await page.waitForTimeout(1500);
    expect(sizeOf(a)).toBe("1280x720");
  });
});

test.describe("clipboard", () => {
  test.use({ permissions: ["clipboard-read", "clipboard-write"] });

  test("both ways", async ({ page }) => {
    await openViewer(page, a);
    cli(inst, "clip", "-s", a, "--set", "from the desktop");
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe("from the desktop");
    await page.evaluate(() => navigator.clipboard.writeText("from the browser"));
    await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
    await page
      .getByTestId("screen")
      .locator("canvas")
      .click({ position: { x: 300, y: 300 } });
    await expect.poll(() => cli(inst, "clip", "-s", a, "--raw")).toContain("from the browser");
  });
});

test("the viewer and grid reconnect after the dashboard restarts", async ({ page, browser, problems }) => {
  // The browser logs the refused connections while the dashboard is down.
  problems.expect(/ERR_CONNECTION_REFUSED|ERR_CONNECTION_RESET|ERR_EMPTY_RESPONSE|net::ERR|WebSocket connection to .* failed/);
  await openViewer(page, a);
  const grid = await browser.newPage();
  await grid.goto(url);
  await expect(grid.getByTestId("stream")).toHaveAttribute("data-state", "open");
  const old = dashboardPid(inst);
  expect(old).not.toBeNull();
  // Only the dashboard of this installation, checked against /proc.
  process.kill(old!, "SIGKILL");
  expect(await waitGone(old!, 5000)).toBe(true);
  await expect(page.getByTestId("viewer")).not.toHaveAttribute("data-state", "connected");
  await expect(grid.getByTestId("stream")).not.toHaveAttribute("data-state", "open");
  // The sessions reconnect (1 s backoff) and one of them spawns a new
  // dashboard; the pages find it.
  await expect.poll(() => dashboardPid(inst), { timeout: 30_000 }).not.toBe(old);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected", { timeout: 40_000 });
  await expect.poll(() => nonBlank(page.getByTestId("screen").locator("canvas"))).toBeGreaterThan(1000);
  await expect(grid.getByTestId("stream")).toHaveAttribute("data-state", "open", { timeout: 20_000 });
  for (const n of [a, b]) await expect(grid.locator(`.tile[data-name="${n}"]`)).toHaveAttribute("data-live", "", { timeout: 20_000 });
  await grid.close();
});

test("a desktop resized by a viewer is put back after the dashboard was killed", async ({ page, problems }) => {
  problems.expect(
    /ERR_CONNECTION_REFUSED|ERR_CONNECTION_RESET|ERR_EMPTY_RESPONSE|net::ERR|WebSocket connection to .* failed|willReadFrequently/,
  );
  await enterResize(page, b);
  const resized = sizeOf(b);
  const old = dashboardPid(inst);
  expect(old).not.toBeNull();
  // Only the dashboard of this installation, checked against /proc.
  process.kill(old!, "SIGKILL");
  expect(await waitGone(old!, 5000)).toBe(true);
  await expect.poll(() => dashboardPid(inst), { timeout: 30_000 }).not.toBe(old);
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected", { timeout: 40_000 });
  // The viewer came back in Resize desktop: the size stays while it is open.
  await page.waitForTimeout(1500);
  expect(sizeOf(b)).toBe(resized);
  await page.close();
  // The new dashboard found the restore the killed one left.
  await expect.poll(() => sizeOf(b), { timeout: 30_000 }).toBe("1280x720");
});

test("stop ends the session and the viewer says so", async ({ page }) => {
  await openViewer(page, b);
  await page.getByRole("button", { name: "Stop session" }).click();
  await page.getByTestId("stop-confirm").getByRole("button", { name: "Stop session" }).click();
  await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "ended", { timeout: 30_000 });
  await page.getByRole("link", { name: "Back to all sessions" }).click();
  await expect(page.locator(`.tile[data-name="${b}"]`)).toHaveCount(0);
});

test("the dashboard exits after the grace period once its last session ends", async ({ page, problems }) => {
  problems.expect(/ERR_CONNECTION_REFUSED|net::ERR|Failed to load resource/);
  const [host, port] = inst.listen.split(/:(?=\d+$)/) as [string, string];
  const g = makeInstall(`${host}:${Number(port) + 1}`, `[dashboard]\ngrace = "2s"\n`);
  const gurl = `http://${g.listen}`;
  const session = await startSession(g, "e2e-grace");
  try {
    await expect.poll(() => dashboardPid(g), { timeout: 10_000 }).not.toBeNull();
    const pid = dashboardPid(g)!;
    await page.goto(gurl);
    await expect(page.locator('.tile[data-name="e2e-grace"]')).toHaveCount(1);
    cli(g, "stop", "e2e-grace");
    if (session.exitCode === null) await new Promise((r) => session.once("exit", r));
    const ended = Date.now();
    await expect(page.getByTestId("empty")).toBeVisible();
    // Still there during the grace period...
    await page.waitForTimeout(1000);
    expect(alive(pid)).toBe(true);
    // ...and gone after it.
    expect(await waitGone(pid, 15_000)).toBe(true);
    expect(Date.now() - ended).toBeGreaterThanOrEqual(1500);
    await expect(fetch(`${gurl}/api/info`)).rejects.toThrow();
  } finally {
    if (session.exitCode === null) {
      session.kill("SIGTERM");
      await new Promise((r) => session.once("exit", r));
    }
    const pid = dashboardPid(g);
    if (pid !== null) await waitGone(pid, 15_000);
    rmSync(g.root, { recursive: true, force: true });
  }
});
