import { expect, openViewer, test, tile, viewerCanvas } from "./fixtures.ts";

const name = "billing-api";

test.describe("with clipboard permission", () => {
  test.use({ permissions: ["clipboard-read", "clipboard-write"] });

  // The browser's clipboard outlives a test in the same worker, and a
  // viewer sends what it finds there when it connects. Each test starts
  // with it empty, from a page of the same origin that isn't the app.
  test.beforeEach(async ({ page, mock }) => {
    await page.goto(`${mock.url}/THIRD-PARTY-LICENSES.txt`);
    await page.evaluate(() => navigator.clipboard.writeText(""));
  });

  test("the desktop's clipboard reaches the browser's while the viewer is interactive", async ({ page, mock }) => {
    await openViewer(page, mock, name);
    const status = page.getByTestId("clipboard-status");
    await expect(status).toHaveText("Syncs both ways while this tab has focus");
    mock.clipboard(name, "copied on the desktop");
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe("copied on the desktop");
    await expect(page.getByTestId("desktop-clipboard")).toHaveValue("copied on the desktop");
  });

  test("the browser's clipboard goes to the desktop when the viewer gets focus or a paste", async ({ page, mock }) => {
    await openViewer(page, mock, name);
    await page.evaluate(() => navigator.clipboard.writeText("from the browser"));
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    await expect.poll(() => mock.inputOf(name, false).cuts).toEqual(["from the browser"]);
    // The same text isn't sent twice.
    await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
    await viewerCanvas(page).click({ position: { x: 60, y: 60 } });
    await page.waitForTimeout(200);
    expect(mock.inputOf(name, false).cuts).toEqual(["from the browser"]);
    // What came from the desktop doesn't echo back.
    mock.clipboard(name, "desktop text");
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe("desktop text");
    await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
    await viewerCanvas(page).click({ position: { x: 70, y: 70 } });
    await page.waitForTimeout(200);
    expect(mock.inputOf(name, false).cuts).toEqual(["from the browser"]);
    // A paste event on the viewer outside the desktop sends its text.
    await page.evaluate(() => {
      const dt = new DataTransfer();
      dt.setData("text/plain", "pasted text");
      document.querySelector(".stage")!.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true }));
    });
    await expect.poll(() => mock.inputOf(name, false).cuts).toEqual(["from the browser", "pasted text"]);
  });

  test("grid tiles and view-only streams never write the browser's clipboard", async ({ page, mock }) => {
    await page.goto(mock.url);
    await expect(tile(page, name)).toHaveAttribute("data-live", "");
    await page.evaluate(() => navigator.clipboard.writeText("mine"));
    mock.clipboard(name, "from a tile");
    await page.waitForTimeout(300);
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe("mine");

    await openViewer(page, mock, name);
    await page.getByRole("radio", { name: "View only" }).click();
    await expect.poll(() => mock.openStreams(name).map((s) => s.viewOnly)).toEqual([true]);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    await expect(page.getByTestId("clipboard-status")).toHaveText("Off while view only");
    mock.clipboard(name, "from a view-only stream");
    await page.waitForTimeout(300);
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe("mine");
    // Nor does a view-only viewer send the browser's clipboard.
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    await page.waitForTimeout(200);
    expect(mock.inputOf(name, true).cuts).toEqual([]);
  });

  test("text over the limit isn't sent, and the status says so", async ({ page, mock }) => {
    await openViewer(page, mock, name);
    // proto.MaxClipText is 1048575 bytes: 1 MiB exactly is one too many.
    await page.evaluate(() => navigator.clipboard.writeText("x".repeat(1 << 20)));
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    await expect(page.getByTestId("clipboard-status")).toHaveText(
      "Clipboard too large to send (1048576 bytes; the limit is just under 1 MiB)",
    );
    await expect(page.locator(".clipboard")).toHaveAttribute("data-status", "toolarge");
    expect(mock.inputOf(name, false).cuts).toEqual([]);
    // Smaller text afterwards goes and the status says it syncs again.
    await page.evaluate(() => navigator.clipboard.writeText("small again"));
    await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    await expect.poll(() => mock.inputOf(name, false).cuts).toEqual(["small again"]);
    await expect(page.getByTestId("clipboard-status")).toHaveText("Syncs both ways while this tab has focus");
    // Exactly the limit goes.
    await page.evaluate(() => navigator.clipboard.writeText("y".repeat((1 << 20) - 1)));
    await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    await expect.poll(() => mock.inputOf(name, false).cuts.at(-1)?.length).toBe((1 << 20) - 1);
  });
});

test.describe("without clipboard permission", () => {
  test("the paste box and the desktop clipboard pane take over, and the status says why", async ({ page, mock, context }) => {
    await context.clearPermissions();
    await page.addInitScript(() => {
      // Headless Chromium leaves the permission at "prompt" and has no
      // one to ask; the user saying no looks like this.
      const deny = () => Promise.reject(new DOMException("Read permission denied.", "NotAllowedError"));
      Object.defineProperty(navigator.clipboard, "readText", { value: deny });
      Object.defineProperty(navigator.clipboard, "writeText", { value: deny });
      const perm = Object.assign(new EventTarget(), { name: "clipboard_read", state: "denied", onchange: null });
      const query = navigator.permissions.query.bind(navigator.permissions);
      Object.defineProperty(navigator.permissions, "query", {
        value: (d: PermissionDescriptor) => (d.name === ("clipboard-read" as PermissionName) ? Promise.resolve(perm) : query(d)),
      });
    });
    await openViewer(page, mock, name);
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    const status = page.getByTestId("clipboard-status");
    await expect(status).toHaveText("Clipboard permission denied; use the box below");
    const box = page.getByRole("textbox", { name: "Text to send to the desktop" });
    await box.fill("typed into the box");
    await page.getByRole("button", { name: "Send to desktop" }).click();
    await expect.poll(() => mock.inputOf(name, false).cuts).toEqual(["typed into the box"]);
    await expect(box).toHaveValue("");
    mock.clipboard(name, "desktop says hi");
    await expect(page.getByTestId("desktop-clipboard")).toHaveValue("desktop says hi");
    await expect(page.getByRole("button", { name: "Copy", exact: true })).toBeVisible();
  });
});

test.describe("while the clipboard permission is asked for", () => {
  test("the status changes as soon as the person allows it", async ({ page, mock, context }) => {
    await context.clearPermissions();
    await page.addInitScript(() => {
      // The browser asks; the read finishes when the person clicks
      // Allow. Headless Chromium keeps the permission at "prompt" and
      // sends no change event, as a real Chromium was seen to do.
      let allow: (t: string) => void = () => {};
      const asked = new Promise<string>((r) => (allow = r));
      (window as unknown as { allowClipboard: () => void }).allowClipboard = () => allow("");
      Object.defineProperty(navigator.clipboard, "readText", { value: () => asked });
    });
    await openViewer(page, mock, name);
    const status = page.getByTestId("clipboard-status");
    await expect(status).toHaveText("Waiting for clipboard permission");
    // No focus change after this.
    await page.evaluate(() => (window as unknown as { allowClipboard: () => void }).allowClipboard());
    await expect(status).toHaveText("Syncs both ways while this tab has focus", { timeout: 2000 });
  });
});

// Chromium rejects the read that raises its permission prompt, even
// when the person then clicks Allow; it may or may not send the
// permission's change event after that.
for (const event of [true, false]) {
  test(`a read rejected while the prompt is up is tried again once allowed, ${event ? "with" : "without"} a change event`, async ({
    page,
    mock,
    context,
  }) => {
    await context.clearPermissions();
    await page.addInitScript(() => {
      let state: PermissionState = "prompt";
      const perm = new EventTarget() as EventTarget & { name: string; state: PermissionState; onchange: null };
      Object.defineProperty(perm, "state", { get: () => state });
      Object.assign(perm, { name: "clipboard_read", onchange: null });
      const query = navigator.permissions.query.bind(navigator.permissions);
      Object.defineProperty(navigator.permissions, "query", {
        value: (d: PermissionDescriptor) => (d.name === ("clipboard-read" as PermissionName) ? Promise.resolve(perm) : query(d)),
      });
      let clip = "on the browser before";
      let reads = 0;
      const deny = () => Promise.reject(new DOMException("Read permission denied.", "NotAllowedError"));
      Object.defineProperty(navigator.clipboard, "readText", {
        value: () => {
          reads++;
          return reads > 1 && state === "granted" ? Promise.resolve(clip) : deny();
        },
      });
      Object.defineProperty(navigator.clipboard, "writeText", {
        value: (t: string) => {
          if (state !== "granted") return deny();
          clip = t;
          return Promise.resolve();
        },
      });
      const w = window as unknown as { allow: (fire: boolean) => void; clip: () => string; reads: () => number };
      w.allow = (fire) => {
        state = "granted";
        if (fire) perm.dispatchEvent(new Event("change"));
      };
      w.clip = () => clip;
      w.reads = () => reads;
    });
    type W = { allow: (fire: boolean) => void; clip: () => string; reads: () => number };
    await openViewer(page, mock, name);
    const status = page.getByTestId("clipboard-status");
    await expect.poll(() => page.evaluate(() => (window as unknown as W).reads())).toBeGreaterThan(0);
    await expect(status).toHaveText("Waiting for clipboard permission");
    // Copied on the desktop while the prompt is up.
    mock.clipboard(name, "desktop while waiting");
    await expect(page.getByTestId("desktop-clipboard")).toHaveValue("desktop while waiting");
    await page.waitForTimeout(1200);
    await expect(status).toHaveText("Waiting for clipboard permission");
    await page.evaluate((fire) => (window as unknown as W).allow(fire), event);
    await expect(status).toHaveText("Syncs both ways while this tab has focus", { timeout: 3000 });
    await expect.poll(() => page.evaluate(() => (window as unknown as W).clip())).toBe("desktop while waiting");
    // The older browser text didn't overwrite the desktop's.
    expect(mock.inputOf(name, false).cuts).toEqual([]);
    // And sync works both ways from now on.
    mock.clipboard(name, "desktop later");
    await expect.poll(() => page.evaluate(() => (window as unknown as W).clip())).toBe("desktop later");
    await page.evaluate(() => navigator.clipboard.writeText("browser later"));
    await page.getByTestId("panel").click({ position: { x: 5, y: 400 } });
    await viewerCanvas(page).click({ position: { x: 50, y: 50 } });
    await expect.poll(() => mock.inputOf(name, false).cuts).toEqual(["browser later"]);
  });
}

test("a rejected read shows denied once the permission is denied", async ({ page, mock, context }) => {
  await context.clearPermissions();
  await page.addInitScript(() => {
    let state: PermissionState = "prompt";
    const perm = new EventTarget() as EventTarget & { name: string; state: PermissionState; onchange: null };
    Object.defineProperty(perm, "state", { get: () => state });
    Object.assign(perm, { name: "clipboard_read", onchange: null });
    const query = navigator.permissions.query.bind(navigator.permissions);
    Object.defineProperty(navigator.permissions, "query", {
      value: (d: PermissionDescriptor) => (d.name === ("clipboard-read" as PermissionName) ? Promise.resolve(perm) : query(d)),
    });
    const deny = () => Promise.reject(new DOMException("Read permission denied.", "NotAllowedError"));
    Object.defineProperty(navigator.clipboard, "readText", { value: deny });
    (window as unknown as { block: () => void }).block = () => {
      state = "denied";
    };
  });
  await openViewer(page, mock, name);
  const status = page.getByTestId("clipboard-status");
  await expect(status).toHaveText("Waiting for clipboard permission");
  // Blocked without a change event: the next look at the permission sees it.
  await page.evaluate(() => (window as unknown as { block: () => void }).block());
  await expect(status).toHaveText("Clipboard permission denied; use the box below", { timeout: 3000 });
});

// The once-a-second look at the permission pauses while the tab is
// hidden, and a closed viewer stops it and drops its change listener.
test("the permission check pauses while hidden and stops with the viewer", async ({ page, mock, context }) => {
  await context.clearPermissions();
  await page.addInitScript(() => {
    const perm = new EventTarget() as EventTarget & { name: string; state: PermissionState; onchange: null };
    Object.assign(perm, { name: "clipboard_read", state: "prompt", onchange: null });
    let listeners = 0;
    const add = perm.addEventListener.bind(perm);
    const remove = perm.removeEventListener.bind(perm);
    perm.addEventListener = (...a: Parameters<typeof add>) => {
      listeners++;
      add(...a);
    };
    perm.removeEventListener = (...a: Parameters<typeof remove>) => {
      listeners--;
      remove(...a);
    };
    let queries = 0;
    const query = navigator.permissions.query.bind(navigator.permissions);
    Object.defineProperty(navigator.permissions, "query", {
      value: (d: PermissionDescriptor) => {
        if (d.name !== ("clipboard-read" as PermissionName)) return query(d);
        queries++;
        return Promise.resolve(perm);
      },
    });
    const deny = () => Promise.reject(new DOMException("Read permission denied.", "NotAllowedError"));
    Object.defineProperty(navigator.clipboard, "readText", { value: deny });
    let hidden = false;
    Object.defineProperty(document, "hidden", { get: () => hidden });
    Object.defineProperty(document, "visibilityState", { get: () => (hidden ? "hidden" : "visible") });
    const w = window as unknown as { queries: () => number; listeners: () => number; setHidden: (h: boolean) => void };
    w.queries = () => queries;
    w.listeners = () => listeners;
    w.setHidden = (h) => {
      hidden = h;
      document.dispatchEvent(new Event("visibilitychange"));
    };
  });
  type W = { queries: () => number; listeners: () => number; setHidden: (h: boolean) => void };
  const queries = () => page.evaluate(() => (window as unknown as W).queries());
  await openViewer(page, mock, name);
  await expect(page.getByTestId("clipboard-status")).toHaveText("Waiting for clipboard permission");
  // Checking once a second.
  const q0 = await queries();
  await expect.poll(queries, { timeout: 3000 }).toBeGreaterThan(q0 + 1);
  await page.evaluate(() => (window as unknown as W).setHidden(true));
  await page.waitForTimeout(1200);
  const q1 = await queries();
  await page.waitForTimeout(2500);
  expect(await queries()).toBe(q1);
  await page.evaluate(() => (window as unknown as W).setHidden(false));
  await expect.poll(queries, { timeout: 3000 }).toBeGreaterThan(q1);
  expect(await page.evaluate(() => (window as unknown as W).listeners())).toBe(1);
  // Back to the grid: the viewer is gone.
  await page.evaluate(() => (location.hash = "#/"));
  await expect(page.getByTestId("viewer")).toHaveCount(0);
  await page.waitForTimeout(1200);
  const q2 = await queries();
  await page.waitForTimeout(2500);
  expect(await queries()).toBe(q2);
  expect(await page.evaluate(() => (window as unknown as W).listeners())).toBe(0);
});

test.describe("on a plain HTTP origin that isn't loopback", () => {
  test.use({ mockOptions: { allowedHosts: ["agent-display.test"] } });

  test("there is no Clipboard API, so the fallback shows and copying still works", async ({ page, mock }) => {
    await page.goto(`http://agent-display.test:${mock.port}/#/s/${name}`);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    expect(await page.evaluate(() => window.isSecureContext)).toBe(false);
    await expect(page.getByTestId("clipboard-status")).toHaveText("Sync needs localhost or HTTPS; use the box below");
    await page.getByRole("textbox", { name: "Text to send to the desktop" }).fill("over plain http");
    await page.keyboard.press("Control+Enter");
    await expect.poll(() => mock.inputOf(name, false).cuts).toEqual(["over plain http"]);
    mock.clipboard(name, "copy me");
    await expect(page.getByTestId("desktop-clipboard")).toHaveValue("copy me");
    await page.getByRole("button", { name: "Copy", exact: true }).click();
    await expect(page.locator(".clip-desktop .btn")).toHaveText("Copied");
  });
});
