// Entry point: the token exchange, the hash router, the grid and the
// viewer.
import { type APIInfo, APIRequestError, getInfo, parseHash, postToken, sessionHash } from "./api";
import { h, icon, iconButton, setText } from "./dom";
import { GridView } from "./grid";
import { Leases } from "./leases";
import { loadPrefs } from "./prefs";
import { store } from "./store";
import { helpOpen, showHelp, typingTarget } from "./ui";
import { Viewer } from "./viewer";

const app = document.getElementById("app")!;
const prefs = loadPrefs();

let grid: GridView | null = null;
let viewer: Viewer | null = null;
let leases: Leases | null = null;
let notice: HTMLElement | null = null;
let notFound: HTMLElement | null = null;
let tokenRefused = false;

function streamDot(): HTMLElement {
  const dot = h("span", { class: "dot wait" });
  const text = h("span", { class: "small muted" });
  const el = h("span", { class: "stream-state", "data-testid": "stream" }, dot, text);
  const render = () => {
    const s = store.stream;
    dot.className = `dot ${s === "open" ? "ok" : s === "connecting" ? "wait" : "warn"}`;
    el.setAttribute("data-state", s);
    setText(
      text,
      s === "open"
        ? "Live"
        : s === "connecting"
          ? "Connecting"
          : s === "lost"
            ? "Reconnecting"
            : s === "full"
              ? "Dashboard full"
              : "Token needed",
    );
    el.title = s === "open" ? "Session list updates live" : "";
  };
  store.subscribe(render);
  render();
  return el;
}

function topbar(info: APIInfo): HTMLElement {
  const version = h("span", { class: "version", title: `commit ${info.commit}, noVNC ${info.novnc}` }, info.version);
  return h(
    "header",
    { class: "topbar" },
    h("div", { class: "topbar-title" }, h("span", { class: "mark", "aria-hidden": "true" }, icon("grid")), h("h1", null, "agent-display")),
    h("span", { class: "grow" }),
    streamDot(),
    version,
    iconButton("help", "Keyboard shortcuts (?)", () => showHelp(viewer !== null)),
  );
}

/** A full-page message for states where nothing else can show. */
function showNotice(title: string, body: (Node | string)[], kind = "info"): void {
  notice?.remove();
  notice = h(
    "div",
    { class: `notice ${kind}`, "data-testid": "notice" },
    h("div", { class: "notice-card" }, h("h2", null, title), h("p", null, ...body)),
  );
  app.append(notice);
}

function clearNotice(): void {
  notice?.remove();
  notice = null;
}

function tokenNotice(): void {
  showNotice(
    tokenRefused ? "The token in the link was refused" : "This dashboard needs a token",
    [
      "Run ",
      h("code", null, "agent-display open"),
      " on the machine the dashboard runs on and open the link it prints, or run ",
      h("code", null, "agent-display open --browser"),
      ". A page opened with ",
      h("code", null, "--browser"),
      " stays signed in until the dashboard exits, so after a dashboard restart it needs a new link. This page reconnects by itself once it has one.",
    ],
    "warn",
  );
}

async function exchangeToken(token: string): Promise<void> {
  try {
    await postToken(token);
    tokenRefused = false;
  } catch (e) {
    tokenRefused = e instanceof APIRequestError && (e.status === 401 || e.status === 400 || e.status === 403);
  }
}

/** Takes a token out of the address bar and exchanges it for the cookie. */
async function takeToken(): Promise<boolean> {
  const r = parseHash(location.hash);
  if (r.token === null) return false;
  const hash = r.badName !== null ? `#/s/${encodeURIComponent(r.badName)}` : sessionHash(r.session);
  history.replaceState(history.state, "", `${location.pathname}${location.search}${hash}`);
  await exchangeToken(r.token);
  return true;
}

let closing: Promise<void> = Promise.resolve();

/** The note over the grid for a route that leads nowhere. */
function showNotFound(path: string | null): void {
  notFound?.remove();
  notFound = null;
  if (path === null) return;
  const home = h("a", { class: "btn primary", href: sessionHash(null) }, "Show all sessions");
  notFound = h(
    "div",
    { class: "notice", "data-testid": "not-found" },
    h(
      "div",
      { class: "notice-card", role: "alert" },
      h("h2", null, "Page not found"),
      h("p", null, "There is no page at ", h("code", null, `#${path}`), ". Session viewers are at ", h("code", null, "#/s/<name>"), "."),
      h("div", { class: "row center" }, home),
    ),
  );
  app.append(notFound);
  home.focus();
}

async function route(): Promise<void> {
  if (await takeToken()) {
    store.connect();
    // A viewer refused with the old token starts over with the new one.
    if (viewer !== null) {
      closing = viewer.destroy();
      viewer = null;
    }
  }
  const r = parseHash(location.hash);
  // A name that can't be a session's opens the viewer's "no session
  // named" state rather than the grid.
  const name = r.session ?? r.badName;
  showNotFound(r.unknown);
  if (name === null) {
    document.body.setAttribute("data-view", "grid");
    if (viewer !== null) {
      void viewer.destroy();
      viewer = null;
    }
    grid?.setActive(true);
    // Keep focus somewhere useful for keyboard users coming back.
    if (r.unknown === null) (document.activeElement as HTMLElement | null)?.blur?.();
    return;
  }
  if (viewer !== null && viewer.name === name) return;
  document.body.setAttribute("data-view", "viewer");
  grid?.setActive(false);
  const before = viewer !== null ? viewer.destroy() : closing;
  viewer = new Viewer(store, leases!, name, prefs, before, { invalidName: r.session === null });
  app.append(viewer.el);
}

function onGridKey(e: KeyboardEvent): void {
  if (viewer !== null || e.defaultPrevented || helpOpen() || typingTarget(e)) return;
  if (e.key === "?") {
    e.preventDefault();
    showHelp(false);
  }
}

async function loadInfo(): Promise<APIInfo> {
  for (let delay = 1000; ; delay = Math.min(delay * 2, 10_000)) {
    try {
      const info = await getInfo();
      clearNotice();
      return info;
    } catch {
      showNotice("Can't reach the dashboard", ["It may have exited after its last session ended. Retrying…"], "warn");
      await new Promise((r) => setTimeout(r, delay));
    }
  }
}

async function boot(): Promise<void> {
  await takeToken();
  const info = await loadInfo();
  store.info = info;
  leases = new Leases(Math.max(1, info.max_live_tiles));
  const header = topbar(info);
  grid = new GridView(store, leases, header);
  app.replaceChildren(header, grid.el);
  store.subscribe(() => {
    if (store.stream === "unauthorized") tokenNotice();
    else if (notice !== null && store.stream === "open") clearNotice();
  });
  if (tokenRefused) tokenNotice();
  store.connect();
  document.addEventListener("keydown", onGridKey);
  window.addEventListener("hashchange", () => void route());
  await route();
}

void boot();
