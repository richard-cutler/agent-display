// The viewer: one desktop, interactive by default, with a collapsible
// side panel. This file holds the connection's life cycle, the panel and
// the keyboard shortcuts; the panel's parts are in sendkeys.ts,
// windows.ts, activity.ts, record.ts, restore.ts and screenshot.ts.
import { ActivityList } from "./activity";
import { type APISession, CloseTooManyStreams, parseHash, sessionHash, stopSession } from "./api";
import { AskBanner, askBadgeText, askBadgeTitle, isAsking, pageTitle } from "./ask";
import { ClipboardSync } from "./clipboard";
import { h, icon, iconButton, setText, toggle } from "./dom";
import { errorText } from "./format";
import { actualDeviceScale, drawnCrisp, type ScaleMode } from "./layout";
import { type Leases, viewerRank } from "./leases";
import { type Prefs, savePrefs } from "./prefs";
import { SessionRecord } from "./record";
import { ResizeRestore } from "./restore";
import { type ConnState, RfbConn } from "./rfb";
import { takeScreenshot } from "./screenshot";
import { SendKeysMenu } from "./sendkeys";
import type { Store } from "./store";
import { drivingTitle, helpOpen, segmented, showHelp, toast, typingTarget } from "./ui";
import { WindowsList } from "./windows";

interface KeyboardLock {
  lock?: (keys?: string[]) => Promise<void>;
  unlock?: () => void;
}

function keyboardAPI(): KeyboardLock | undefined {
  return (navigator as Navigator & { keyboard?: KeyboardLock }).keyboard;
}

/** How long Escape must be held to leave full screen. */
const escapeHoldMs = 1000;
/** How long after a stop request the viewer waits for the session to end before saying so. */
const stopWaitMs = 30_000;

export interface ViewerOptions {
  /** The route named something that can't be a session; show "not found" without connecting. */
  invalidName?: boolean;
}

export class Viewer {
  readonly el: HTMLElement;
  readonly name: string;
  private stage: HTMLElement;
  private box: HTMLElement;
  private backdrop: HTMLCanvasElement;
  private overlay: HTMLElement;
  private hint: HTMLElement;
  private panel: HTMLElement;
  private handle: HTMLButtonElement;
  private statusDot: HTMLElement;
  private statusText: HTMLElement;
  /**
   * Says each change of the connection's state to a screen reader, once:
   * the status line counts down every second, and the overlay sits
   * inside the stage, whose role hides its text.
   */
  private announcer: HTMLElement;
  private chips: HTMLElement;
  private conn: RfbConn | null = null;
  private clip: ClipboardSync;
  private lease = Symbol("viewer");
  private viewOnly = false;
  private connState: ConnState = { kind: "connecting", attempt: 0 };
  private gone: "ended" | "notfound" | "forbidden" | null = null;
  private stopping = false;
  private stopTimer: ReturnType<typeof setTimeout> | null = null;
  /** The detail request that says whether this page runs inside the session has answered (or failed). */
  private checked = false;
  private checking = false;
  /** The person picked Interact or View only, so the inside-the-session default no longer applies. */
  private modeChosen = false;
  private restore: ResizeRestore;
  /** This viewer's scaling; starts from the saved Fit or 1:1, never Resize desktop. */
  private scale: ScaleMode;
  /** The session (pid and start) this viewer showed when it ended, so a new one of the same name can be told apart. */
  private endedID: string | null = null;
  /** The identity of the session as last listed while this viewer showed it. */
  private lastID: string | null = null;
  private readonly invalidName: boolean;
  private ticker: ReturnType<typeof setInterval>;
  private countdown: ReturnType<typeof setInterval> | null = null;
  private unsubs: (() => void)[] = [];
  private destroyed = false;
  private keyboardFocused = false;
  private escTimer: ReturnType<typeof setTimeout> | null = null;
  private panelBeforeFullscreen: boolean | null = null;
  private shownHint = false;
  /** Set once the session list has this session, so its details can be fetched. */
  private known = false;
  private wasReady: boolean | null = null;
  /** The event stream's state at the last store change. */
  private lastStream: string | null = null;
  private crispObs: ResizeObserver;
  private crispMut: MutationObserver;
  private watchedCanvas: HTMLCanvasElement | null = null;

  // Panel parts updated in place.
  private inputSeg: ReturnType<typeof segmented<"interact" | "view">>;
  private scaleSeg: ReturnType<typeof segmented<ScaleMode>>;
  private scaleNote: HTMLElement;
  private insideNote: HTMLElement;
  private keys: SendKeysMenu;
  private fsBtn: HTMLButtonElement;
  private prevBtn: HTMLButtonElement;
  private nextBtn: HTMLButtonElement;
  private windows: WindowsList;
  private activity: ActivityList;
  private activitySection: HTMLElement;
  private activityBtn: HTMLButtonElement;
  private record = new SessionRecord();
  private stopArea: HTMLElement;
  /** The open ask, above the desktop. */
  private askBanner: AskBanner;

  constructor(
    private store: Store,
    private leases: Leases,
    name: string,
    private prefs: Prefs,
    /** Settles when the previous viewer's socket has closed. */
    private before: Promise<void>,
    opts: ViewerOptions = {},
  ) {
    this.name = name;
    this.scale = prefs.scale;
    this.invalidName = opts.invalidName === true;
    if (this.invalidName) this.gone = "notfound";
    this.box = h("div", { class: "screen-box", "data-testid": "screen" });
    this.backdrop = h("canvas", { class: "backdrop", "aria-hidden": "true" });
    this.backdrop.width = 0;
    this.backdrop.height = 0;
    this.overlay = h("div", { class: "overlay", "data-testid": "overlay" });
    this.hint = h("div", { class: "stage-hint", hidden: true }, "Click the desktop or press Enter to type into it");
    this.handle = h(
      "button",
      { type: "button", class: "panel-handle", "aria-label": "Show side panel", title: "Show side panel (p)" },
      icon("prev"),
    );
    this.handle.addEventListener("click", () => this.setPanel(true));
    this.stage = h("div", { class: "stage" }, this.backdrop, this.box, this.overlay, this.hint, this.handle);

    this.restore = new ResizeRestore({
      name,
      conn: () => this.conn,
      scale: () => this.scale,
      destroyed: () => this.destroyed,
      changed: () => this.applyScaleNote(),
    });

    this.clip = new ClipboardSync({
      send: (text) => {
        const r = this.conn?.current;
        if (r === null || r === undefined || this.viewOnly) return false;
        r.clipboardPasteFrom(text);
        return true;
      },
    });

    // Panel head.
    this.statusDot = h("span", { class: "dot" });
    this.statusText = h("span", { "data-testid": "conn-status" });
    this.chips = h("div", { class: "chips live-only" });
    this.prevBtn = iconButton("prev", "Previous session ([)", () => this.go(-1));
    this.nextBtn = iconButton("next", "Next session (])", () => this.go(1));
    const head = h(
      "header",
      { class: "panel-head" },
      h(
        "div",
        { class: "row" },
        h("a", { class: "icon-btn", href: sessionHash(null), "aria-label": "All sessions (g)", title: "All sessions (g)" }, icon("grid")),
        h("h1", { class: "viewer-name", title: name }, name),
        this.prevBtn,
        this.nextBtn,
        iconButton("panelOpen", "Hide side panel (p)", () => this.setPanel(false)),
      ),
      h("div", { class: "status-line" }, this.statusDot, this.statusText),
      this.chips,
    );

    // Toolbar.
    this.fsBtn = iconButton("fullscreen", "Full screen (f)", () => void this.toggleFullscreen(), { class: "icon-btn live-only" });
    this.keys = new SendKeysMenu((press) => {
      const r = this.conn?.current;
      if (r === null || r === undefined || this.viewOnly) return;
      press(r);
      this.conn?.focus();
    });
    this.activityBtn = iconButton("activity", "Activity", () => this.setActivity(!this.prefs.activity), {
      title: "Show or hide what agents, people and the session did on this desktop",
      "aria-pressed": prefs.activity ? "true" : "false",
      "data-testid": "activity-toggle",
    });
    const toolbar = h(
      "div",
      { class: "toolbar live-only" },
      this.keys.el,
      h("span", { class: "grow" }),
      this.activityBtn,
      iconButton("download", "Download screenshot", () => void takeScreenshot(this.name, "download"), {
        class: "icon-btn live-only",
        title: "Download a screenshot as PNG; it goes to this browser's download folder, on the machine you view it from",
      }),
      iconButton("camera", "Copy screenshot to the clipboard", () => void takeScreenshot(this.name, "copy"), {
        class: "icon-btn live-only",
      }),
      this.fsBtn,
      iconButton("help", "Keyboard shortcuts (?)", () => showHelp(true)),
    );

    // Input and scaling.
    this.inputSeg = segmented<"interact" | "view">(
      "Input",
      [
        { value: "interact", label: "Interact", title: "Keyboard and mouse go to the desktop" },
        { value: "view", label: "View only", title: "Watch without sending input, so the agent is never blocked" },
      ],
      "interact",
      (v) => {
        this.modeChosen = true;
        this.setViewOnly(v === "view");
      },
    );
    this.insideNote = h(
      "p",
      { class: "note", hidden: true, "data-testid": "inside-note" },
      "This page runs on the desktop it shows, so it starts in View only. In Interact, the agent's own clicks on this page would count as a person using the desktop.",
    );
    this.scaleNote = h("p", { class: "note warn", hidden: true, "data-testid": "resize-note" });
    this.scaleSeg = segmented<ScaleMode>(
      "Scaling",
      [
        { value: "fit", label: "Fit", title: "Scale the desktop to the window" },
        { value: "actual", label: "1:1", title: "One desktop pixel per screen pixel, sharp, with scrolling" },
        { value: "resize", label: "Resize desktop", title: "Change the desktop's size to match the window" },
      ],
      this.scale,
      (v) => this.setScale(v),
    );

    // Windows.
    this.windows = new WindowsList({
      name,
      live: () => !this.destroyed && this.gone === null,
      ready: () => this.known && !this.starting(),
      visible: () => this.prefs.panel && document.visibilityState === "visible",
      viewOnly: () => this.viewOnly,
    });
    const refreshWin = iconButton("refresh", "Refresh windows", () => void this.windows.load());
    refreshWin.classList.add("small");

    // Activity.
    this.activity = new ActivityList(
      {
        name,
        live: () => !this.destroyed && this.gone === null,
        ready: () => this.known && !this.starting(),
        visible: () => this.prefs.activity,
      },
      store,
    );
    this.activitySection = h(
      "section",
      { class: "panel-section record", "data-testid": "activity-section", hidden: !prefs.activity },
      h("h2", { class: "label" }, "Activity"),
      this.activity.list,
      this.activity.empty,
    );

    // Stop.
    this.stopArea = h("div", { class: "stop-area" });
    this.renderStop("idle");

    const section = (title: string, ...children: (Node | null)[]) =>
      h("section", { class: "panel-section live-only" }, h("h2", { class: "label" }, title), ...children);
    const body = h(
      "div",
      { class: "panel-body" },
      section("Input", this.inputSeg.el, this.insideNote),
      section("Scaling", this.scaleSeg.el, this.scaleNote),
      section("Clipboard", this.clip.el),
      h(
        "section",
        { class: "panel-section live-only" },
        h("div", { class: "row between" }, h("h2", { class: "label" }, "Windows"), refreshWin),
        this.windows.list,
        this.windows.empty,
      ),
      this.activitySection,
      h("section", { class: "panel-section record" }, h("h2", { class: "label" }, "Session"), this.record.info),
      h(
        "section",
        { class: "panel-section record" },
        h("h2", { class: "label" }, "Recent runs"),
        this.record.runsList,
        this.record.runsEmpty,
      ),
    );
    this.panel = h("aside", { class: "panel", "aria-label": "Session panel", "data-testid": "panel" }, head, toolbar, body, this.stopArea);
    this.announcer = h("p", { class: "sr-only", role: "status", "aria-live": "polite", "data-testid": "conn-announce" });
    // The ask banner sits above the desktop, so the desktop stays usable
    // while the person does what the agent asked.
    this.askBanner = new AskBanner(name);
    const main = h("div", { class: "viewer-main" }, this.askBanner.el, this.stage);
    this.el = h("div", { class: "viewer", "data-testid": "viewer", "data-name": name }, main, this.panel, this.announcer);

    // In a narrow window the panel covers the desktop, so it starts closed.
    this.setPanel(prefs.panel && innerWidth > 760, false);
    this.applyScaleNote();

    // Crisp pixels: nearest-neighbor scaling whenever a desktop pixel
    // maps to a whole number of device pixels.
    this.crispObs = new ResizeObserver(() => this.updateCrisp());
    // The canvas's size is the desktop's, which the Resize note shows.
    this.crispMut = new MutationObserver(() => {
      this.updateCrisp();
      this.applyScaleNote();
      this.restore.check();
    });
    this.crispMut.observe(this.box, { childList: true, subtree: true, attributes: true, attributeFilter: ["width", "height", "style"] });
    // Scrolling moves the canvas; RfbConn snaps the position when the
    // scroll ends, which ends another scroll.
    this.box.addEventListener("scrollend", () => this.updateCrisp(), { capture: true, passive: true });
    this.crispObs.observe(this.box);
    this.watchDpr();

    this.box.addEventListener("focusin", this.onBoxFocus);
    this.box.addEventListener("pointerdown", this.onBoxPointer, { capture: true });
    this.box.addEventListener("focusout", this.onBoxBlur);
    this.el.addEventListener("paste", this.onPaste);
    window.addEventListener("focus", this.onWindowFocus);
    window.addEventListener("keydown", this.onKeyCapture, true);
    window.addEventListener("keyup", this.onKeyUpCapture, true);
    document.addEventListener("keydown", this.onKey);
    document.addEventListener("fullscreenchange", this.onFullscreen);
    document.addEventListener("visibilitychange", this.onVisibility);

    this.ticker = setInterval(() => this.tick(), 1000);
    this.unsubs.push(store.subscribe(() => this.renderSession()));
    this.unsubs.push(leases.subscribe(() => this.maybeConnect()));
    this.renderSession();
    this.renderConn();
    if (this.gone !== null) {
      this.renderStop("gone");
      return;
    }
    leases.want(this.lease, viewerRank);
    this.check();
  }

  /**
   * Loads the session's detail before the first connection: it says
   * whether this page runs inside the session, and then the viewer
   * starts in View only (see dashboard.HeaderInside). It waits for the
   * first session list; a session that isn't listed connects without it
   * (the stream's close code says it doesn't exist), and a failed
   * request doesn't hold the connection back.
   */
  private check(): void {
    if (this.checked || this.checking) return;
    // Without the token there is no list; the stream reports the refusal.
    if (!this.store.loaded && this.store.stream !== "unauthorized") return;
    if (this.session === undefined) {
      this.checked = true;
      this.maybeConnect();
      return;
    }
    this.checking = true;
    void this.checkInside();
  }

  private async checkInside(): Promise<void> {
    try {
      const inside = await this.store.loadDetail(this.name);
      this.known = true;
      if (inside && !this.modeChosen && !this.destroyed) {
        this.insideNote.hidden = false;
        this.setViewOnly(true);
      }
    } catch {
      // A 404 is reported by the stream's close code.
    }
    this.checked = true;
    this.maybeConnect();
  }

  /** Once a second: uptime and the running time of running programs. */
  private tick(): void {
    const s = this.session;
    if (s === undefined || this.destroyed) return;
    this.record.tick(s);
    this.askBanner.tick();
  }

  private get session(): APISession | undefined {
    return this.store.sessions.get(this.name);
  }

  private maybeConnect(): void {
    if (this.destroyed || this.conn !== null || this.gone !== null || !this.checked) return;
    // A starting session has no desktop yet; renderSession calls this
    // again when it becomes ready.
    if (this.starting()) return;
    if (!this.leases.held(this.lease)) return;
    this.connect(this.before);
  }

  private starting(): boolean {
    return this.session?.state === "starting";
  }

  private connect(before: Promise<void>): void {
    const conn = new RfbConn(
      this.box,
      {
        name: this.name,
        viewOnly: this.viewOnly,
        scale: this.scale,
        interactive: true,
        crisp: true,
        retryForbidden: true,
        onState: (s) => {
          if (this.conn === conn) this.onConnState(s);
        },
        onClipboard: (text) => {
          if (this.conn === conn && !conn.viewOnly) void this.clip.fromDesktop(text);
        },
        onConnect: () => {
          if (this.conn !== conn) return;
          this.backdrop.hidden = true;
          // Opened in Resize desktop: remember the size noVNC is about to change.
          if (this.scale === "resize" && !conn.viewOnly && this.restore.from === null) this.restore.from = conn.fbSize();
          if (!conn.viewOnly) {
            void this.clip.pull();
            if (!this.shownHint) {
              this.shownHint = true;
              this.flashHint();
            }
          }
          void this.windows.load();
          void this.activity.load();
        },
        onDrop: () => this.keepFrame(),
      },
      before,
    );
    this.conn = conn;
    conn.start();
  }

  private keepFrame(): void {
    const c = this.box.querySelector("canvas");
    if (c === null || c.width === 0) return;
    this.backdrop.width = c.width;
    this.backdrop.height = c.height;
    this.backdrop.getContext("2d")?.drawImage(c, 0, 0);
    this.backdrop.hidden = false;
  }

  private onConnState(s: ConnState): void {
    this.connState = s;
    // A refused token keeps its connection, which tries again by itself
    // (retryForbidden) and at once when the event stream comes back.
    if (s.kind === "forbidden") this.gone = "forbidden";
    else if (this.gone === "forbidden" && s.kind !== "connecting") this.gone = null;
    if (s.kind === "ended" || s.kind === "notfound") {
      this.gone = s.kind;
      this.endedID = this.lastID;
      this.clearStopTimer();
      const conn = this.conn;
      this.conn = null;
      if (conn !== null) {
        const closed = conn.stop().then(() => this.leases.release(this.lease));
        this.before = closed;
      }
      this.leases.drop(this.lease);
    }
    this.renderConn();
  }

  /**
   * A session appeared under this viewer's name after the viewer said
   * it doesn't exist or has ended (a deep link opened before the session
   * started, or a session restarted with the same name): start over and
   * connect to it.
   */
  private revive(): void {
    this.gone = null;
    this.endedID = null;
    this.stopping = false;
    this.clearStopTimer();
    this.connState = { kind: "connecting", attempt: 0 };
    this.checked = false;
    this.checking = false;
    this.known = false;
    this.wasReady = null;
    this.restore.from = null;
    this.restore.clear();
    this.activity.reset();
    if (this.scale === "resize") this.setScale(this.prefs.scale);
    this.renderStop("idle");
    this.leases.want(this.lease, viewerRank);
    this.renderConn();
    this.check();
  }

  private setViewOnly(on: boolean): void {
    if (on === this.viewOnly) return;
    this.viewOnly = on;
    this.inputSeg.set(on ? "view" : "interact");
    this.scaleSeg.setDisabled("resize", on);
    // Leaving Resize desktop puts the size back while the interactive
    // stream is still open (the dashboard also does when it closes).
    if (on && this.scale === "resize") this.setScale(this.prefs.scale);
    this.applyScaleNote();
    void this.windows.load();
    if (this.gone !== null) return;
    const old = this.conn;
    this.conn = null;
    if (old !== null) {
      this.keepFrame();
      // The new stream opens only after the old one closed.
      this.connect(old.stop());
    } else {
      this.maybeConnect();
    }
    this.renderConn();
  }

  private setScale(v: ScaleMode): void {
    const was = this.scale;
    if (was !== "resize" && v === "resize") {
      this.restore.from = this.conn?.fbSize() ?? null;
    } else if (was === "resize" && v !== "resize") {
      this.restore.restore(true);
    }
    this.scale = v;
    if (v === "resize") this.restore.check(true);
    this.scaleSeg.set(v);
    if (v !== "resize" && v !== this.prefs.scale) {
      this.prefs.scale = v;
      savePrefs(this.prefs);
    }
    this.conn?.setScale(v);
    this.applyScaleNote();
    requestAnimationFrame(() => this.updateCrisp());
  }

  private applyScaleNote(): void {
    const resize = this.scale === "resize";
    const dpr = devicePixelRatio || 1;
    const dev = actualDeviceScale(dpr);
    // At a fractional device pixel ratio, 1:1 draws whole device pixels,
    // so the desktop is not the size of CSS pixels; say so.
    const actualNote = this.scale === "actual" && Math.abs(dev - dpr) > 0.01;
    this.scaleNote.hidden = !resize && !this.viewOnly && !actualNote;
    if (actualNote && !this.viewOnly) {
      this.scaleNote.classList.remove("warn");
      setText(
        this.scaleNote,
        `This screen scales pages by ${Math.round(dpr * 100)}%. To stay sharp, 1:1 draws each desktop pixel as ${dev === 1 ? "one screen pixel" : `${dev}×${dev} screen pixels`}, so the desktop looks ${dev < dpr ? "smaller" : "larger"} than the page around it.`,
      );
    } else if (this.viewOnly) {
      setText(this.scaleNote, "Resize desktop needs Interact.");
      this.scaleNote.classList.remove("warn");
    } else {
      this.scaleNote.classList.add("warn");
      // The canvas is the desktop's current size; the session list can be
      // a second behind.
      const c = this.box.querySelector("canvas");
      const s = this.session;
      const now = c !== null && c.width > 0 ? `${c.width}×${c.height}` : s !== undefined ? `${s.width}×${s.height}` : "";
      const from = this.restore.target;
      const back = this.restore.pending
        ? " Checking which size leaving Resize desktop puts it back to."
        : from !== null
          ? ` Leaving Resize desktop puts it back to ${from.w}×${from.h}.`
          : "";
      setText(
        this.scaleNote,
        `The desktop follows this window's size${now !== "" ? ` (now ${now})` : ""}. That changes the screen coordinates the agent works with, so its next screenshot will differ.` +
          back,
      );
    }
    this.el.setAttribute("data-scale", this.scale);
  }

  /** Lays the canvas out again whenever the device pixel ratio changes (zoom, another monitor). */
  private watchDpr(): void {
    this.unwatchDpr();
    if (this.destroyed) return;
    const q = matchMedia(`(resolution: ${devicePixelRatio}dppx)`);
    const on = () => {
      this.conn?.relayout();
      this.updateCrisp();
      this.applyScaleNote();
      this.watchDpr();
    };
    q.addEventListener("change", on);
    this.unwatchDpr = () => q.removeEventListener("change", on);
  }

  /** Removes the current device pixel ratio listener; watchDpr keeps one at a time. */
  private unwatchDpr: () => void = () => {};

  private updateCrisp(): void {
    const c = this.box.querySelector("canvas");
    if (c !== this.watchedCanvas) {
      if (this.watchedCanvas !== null) this.crispObs.unobserve(this.watchedCanvas);
      this.watchedCanvas = c;
      if (c !== null) this.crispObs.observe(c);
    }
    // Crisp only when the layout is exact (RfbConn.exact) and the canvas is drawn that way.
    toggle(this.box, "data-crisp", c !== null && this.conn?.exact === true && drawnCrisp(c));
  }

  private renderConn(): void {
    if (this.countdown !== null) {
      clearInterval(this.countdown);
      this.countdown = null;
    }
    const s = this.connState;
    // The dashboard closes the stream as soon as the session starts
    // stopping; it has ended once the list drops it.
    const listed = this.session;
    const endedStopping =
      this.gone === "ended" && listed !== undefined && listed.state === "stopping" && sessionID(listed) === this.endedID;
    const kind = endedStopping
      ? "stopping"
      : (this.gone ?? (this.stopping ? "stopping" : this.conn === null && this.starting() ? "starting" : s.kind));
    this.el.setAttribute("data-state", kind);
    this.stage.setAttribute("role", this.viewOnly ? "img" : "application");
    this.stage.setAttribute("aria-label", `Desktop of ${this.name}${this.viewOnly ? ", view only" : ""}`);
    this.clip.setConnection(s.kind === "connected" && this.gone === null, !this.viewOnly);
    this.keys.setDisabled(this.viewOnly || s.kind !== "connected");
    const mode = this.viewOnly ? "view only" : "interactive";
    let text = "";
    /** What the announcer says when it differs from the status line. */
    let said: string | null = null;
    let dot = "off";
    if (kind !== "connected") this.hint.classList.remove("in");
    this.overlay.replaceChildren();
    this.overlay.hidden = false;
    this.overlay.className = "overlay";
    this.overlay.removeAttribute("data-reason");
    switch (kind) {
      case "connecting": {
        text = s.kind === "connecting" && s.attempt > 1 ? "Reconnecting…" : "Connecting…";
        dot = "wait";
        this.overlay.classList.add("quiet");
        this.overlay.append(h("div", { class: "spinner", "aria-hidden": "true" }), h("p", null, text));
        break;
      }
      case "connected":
        text = `Connected, ${mode}`;
        dot = "ok";
        this.overlay.hidden = true;
        break;
      case "retrying": {
        dot = "warn";
        const full = s.kind === "retrying" && s.code === CloseTooManyStreams;
        const secs = h("span", { "data-testid": "countdown" });
        const tick = () => {
          const left = s.kind === "retrying" ? Math.max(0, Math.ceil((s.at - Date.now()) / 1000)) : 0;
          setText(secs, String(left));
          setText(this.statusText, full ? `Too many open streams; trying again in ${left} s` : `Reconnecting in ${left} s`);
        };
        const retry = h("button", { type: "button", class: "btn" }, full ? "Try now" : "Reconnect now");
        retry.addEventListener("click", () => this.conn?.retryNow());
        if (full) {
          this.overlay.setAttribute("data-reason", "full");
          this.overlay.append(
            h("h2", null, "Too many open streams"),
            h("p", null, "The dashboard is showing as many desktops as it can. Close other viewers or dashboard tabs."),
            h("p", null, "Trying again in ", secs, " s"),
            h("div", { class: "row center" }, retry),
          );
        } else {
          this.overlay.append(
            h("h2", null, "Connection lost"),
            h("p", null, "Reconnecting in ", secs, " s"),
            h("div", { class: "row center" }, retry),
          );
        }
        tick();
        this.countdown = setInterval(tick, 250);
        this.setStatus("warn", null);
        setText(
          this.announcer,
          full ? "Too many open streams. The dashboard will try this desktop again." : "Connection lost. Reconnecting.",
        );
        return;
      }
      case "starting":
        text = "Starting…";
        dot = "wait";
        this.overlay.classList.add("quiet");
        this.overlay.append(
          h("div", { class: "spinner", "aria-hidden": "true" }),
          h("p", null, `${this.name} is starting. The desktop shows here when it's ready.`),
        );
        said = `${this.name} is starting.`;
        break;
      case "stopping":
        text = "Stopping…";
        dot = "wait";
        this.overlay.append(h("div", { class: "spinner", "aria-hidden": "true" }), h("p", null, `Stopping ${this.name}…`));
        said = `Stopping ${this.name}.`;
        break;
      case "ended":
        text = "Session ended";
        this.overlay.classList.add("final");
        this.overlay.append(
          h("h2", null, `${this.name} has ended`),
          h("p", null, "The session stopped and its desktop is gone."),
          backToSessions(),
        );
        said = `${this.name} has ended. The session stopped and its desktop is gone.`;
        break;
      case "notfound":
        text = "Not found";
        this.overlay.classList.add("final");
        this.overlay.append(
          h("h2", null, `No session named ${this.name}`),
          h("p", null, "It may have ended before the page loaded."),
          backToSessions(),
        );
        said = `No session named ${this.name}.`;
        break;
      case "forbidden":
        text = "Token refused";
        this.overlay.classList.add("final");
        this.overlay.append(
          h("h2", null, "The dashboard refused this page's token"),
          h(
            "p",
            null,
            "Run ",
            h("code", null, "agent-display open"),
            " again and open the link it prints. This page reconnects by itself once it has one.",
          ),
        );
        break;
    }
    this.setStatus(dot, text);
    setText(this.announcer, said ?? (kind === "forbidden" ? "The dashboard refused this page's token." : text));
    if (kind === "ended" || kind === "notfound") this.renderStop("gone");
    else if (endedStopping) this.renderStop("busy");
  }

  private setStatus(dot: string, text: string | null): void {
    this.statusDot.className = `dot ${dot}`;
    if (text !== null) setText(this.statusText, text);
  }

  private renderSession(): void {
    // The event stream got in again (a new link set the cookie): so
    // may a stream whose token was refused, without waiting.
    const stream = this.store.stream;
    if (stream === "open" && this.lastStream !== null && this.lastStream !== "open" && this.gone === "forbidden") this.conn?.retryNow();
    this.lastStream = stream;
    const s = this.session;
    const n = this.store.list().length;
    this.prevBtn.disabled = n < 2;
    this.nextBtn.disabled = n < 2;
    // Removed from the list while open: the session ended, even if the
    // socket hasn't said so yet.
    if (s === undefined && this.store.loaded && this.store.seen.has(this.name) && this.gone === null) {
      this.keepFrame();
      this.onConnState({ kind: "ended" });
    }
    if (!this.destroyed) pageTitle(this.store, `${this.name} · agent-display`);
    if (
      s !== undefined &&
      !this.destroyed &&
      !this.invalidName &&
      (this.gone === "notfound" || this.gone === "ended") &&
      s.state !== "stopping" &&
      sessionID(s) !== this.endedID
    ) {
      this.revive();
    }
    if (this.gone === null) this.check();
    this.askBanner.render(this.gone === null || this.gone === "forbidden" ? s : undefined);
    if (s === undefined) {
      // A stopping session whose stream closed has now ended.
      if (this.gone === "ended") this.renderConn();
      return;
    }
    if (this.gone === null) this.lastID = sessionID(s);
    // A session that just became ready needn't wait out the backoff.
    const ready = s.state === "ready" && s.registered;
    if (ready && this.wasReady === false && this.conn?.state.kind === "retrying") this.conn.retryNow();
    if (ready && this.wasReady === false) void this.windows.load();
    if (ready) void this.activity.load();
    this.wasReady = ready;
    // A starting session that became ready connects now.
    if (this.conn === null) {
      this.maybeConnect();
      this.renderConn();
    }
    if (!this.known && this.checked) {
      // The first detail request failed (the session wasn't listed yet).
      this.known = true;
      void this.store.loadDetail(this.name).catch(() => undefined);
      void this.windows.load();
    }
    this.chips.replaceChildren();
    if (isAsking(s)) {
      this.chips.append(h("span", { class: "badge asking", title: askBadgeTitle }, icon("ask"), askBadgeText));
    }
    if (s.human_active) this.chips.append(h("span", { class: "badge driving", title: drivingTitle }, icon("pointer"), "Person driving"));
    this.chips.append(
      h(
        "span",
        { class: "badge viewers", title: "Open viewer streams, this one included" },
        icon("eye"),
        s.viewers === 1 ? "1 viewer" : `${s.viewers} viewers`,
      ),
    );
    if (s.state !== "ready") this.chips.append(h("span", { class: "badge state" }, s.state === "starting" ? "Starting" : "Stopping"));

    this.record.render(s, this.store.runs.get(this.name));
    this.applyScaleNote();
  }

  private renderStop(mode: "idle" | "confirm" | "busy" | "gone", error?: string): void {
    this.stopArea.replaceChildren();
    if (mode === "gone") return;
    if (mode === "idle") {
      const b = h("button", { type: "button", class: "btn danger-ghost wide" }, icon("stop"), "Stop session");
      b.addEventListener("click", () => this.renderStop("confirm"));
      this.stopArea.append(b);
      if (error !== undefined) this.stopArea.append(h("p", { class: "note error" }, error));
      return;
    }
    if (mode === "busy") {
      this.stopArea.append(h("p", { class: "muted small" }, "Stopping…"));
      return;
    }
    const yes = h("button", { type: "button", class: "btn danger" }, "Stop session");
    const no = h("button", { type: "button", class: "btn" }, "Cancel");
    yes.addEventListener("click", () => void this.stop());
    no.addEventListener("click", () => this.renderStop("idle"));
    const box = h(
      "div",
      {
        class: "confirm",
        role: "alertdialog",
        "aria-label": "Confirm stop",
        "aria-describedby": "stop-confirm-text",
        "data-testid": "stop-confirm",
      },
      h(
        "p",
        { id: "stop-confirm-text" },
        h("strong", null, `Stop ${this.name}?`),
        " Every program on this desktop is closed and the desktop goes away.",
      ),
      h("div", { class: "row end" }, no, yes),
    );
    box.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        this.renderStop("idle");
      }
    });
    this.stopArea.append(box);
    no.focus();
  }

  private async stop(): Promise<void> {
    this.renderStop("busy");
    try {
      await stopSession(this.name);
      this.stopping = true;
      this.renderConn();
      // A session that never ends would leave "Stopping…" up for good.
      this.clearStopTimer();
      this.stopTimer = setTimeout(() => {
        this.stopTimer = null;
        if (this.destroyed || this.gone !== null) return;
        this.stopping = false;
        this.renderConn();
        this.renderStop(
          "idle",
          `${this.name} hasn't ended ${stopWaitMs / 1000} s after the stop request. It may still be closing its programs; you can ask again.`,
        );
      }, stopWaitMs);
    } catch (e) {
      this.renderStop("idle", `Couldn't stop: ${errorText(e)}`);
    }
  }

  private clearStopTimer(): void {
    if (this.stopTimer !== null) clearTimeout(this.stopTimer);
    this.stopTimer = null;
  }

  /** Shows or hides the Activity section, remembered in prefs. */
  private setActivity(on: boolean): void {
    this.prefs.activity = on;
    savePrefs(this.prefs);
    this.activitySection.hidden = !on;
    this.activityBtn.setAttribute("aria-pressed", on ? "true" : "false");
    if (on) void this.activity.load();
  }

  private setPanel(open: boolean, save = true): void {
    this.prefs.panel = open;
    if (save && document.fullscreenElement === null) savePrefs(this.prefs);
    this.el.setAttribute("data-panel", open ? "open" : "closed");
    this.handle.hidden = open;
    this.panel.inert = !open;
    if (open) void this.windows.load();
  }

  private async toggleFullscreen(): Promise<void> {
    if (document.fullscreenElement !== null) {
      await document.exitFullscreen().catch(() => undefined);
      return;
    }
    try {
      await this.el.requestFullscreen({ navigationUI: "hide" });
    } catch (e) {
      toast(`Full screen was refused: ${errorText(e)}`, "error");
      return;
    }
    // Keyboard Lock sends Escape, ctrl+w, alt+tab and the like to the
    // desktop while in full screen.
    try {
      await keyboardAPI()?.lock?.();
    } catch {
      // Not supported; the browser keeps those keys.
    }
  }

  private onFullscreen = () => {
    const fs = document.fullscreenElement === this.el;
    this.fsBtn.replaceChildren(icon(fs ? "exitFullscreen" : "fullscreen"));
    const label = fs ? "Leave full screen (hold Esc)" : "Full screen (f)";
    this.fsBtn.setAttribute("aria-label", label);
    this.fsBtn.title = label;
    toggle(this.el, "data-fullscreen", fs);
    if (fs) {
      this.panelBeforeFullscreen = this.prefs.panel;
      this.setPanel(false, false);
      this.conn?.focus();
    } else {
      keyboardAPI()?.unlock?.();
      if (this.panelBeforeFullscreen !== null) this.setPanel(this.panelBeforeFullscreen, false);
      this.panelBeforeFullscreen = null;
    }
  };

  private flashHint(): void {
    if (this.keyboardFocused) return;
    this.hint.hidden = false;
    requestAnimationFrame(() => this.hint.classList.add("in"));
    setTimeout(() => {
      this.hint.classList.remove("in");
      setTimeout(() => (this.hint.hidden = true), 300);
    }, 3500);
  }

  private onBoxFocus = () => {
    this.keyboardFocused = true;
    toggle(this.el, "data-keyboard", true);
    this.hint.classList.remove("in");
    void this.clip.pull();
  };

  /** A press in the viewer retries a clipboard read that waited for permission. */
  private onBoxPointer = () => {
    this.clip.retry();
  };

  private onBoxBlur = () => {
    this.keyboardFocused = false;
    toggle(this.el, "data-keyboard", false);
  };

  private onWindowFocus = () => {
    void this.clip.pull();
  };

  private onVisibility = () => {
    if (document.visibilityState === "visible") void this.clip.pull();
  };

  private onPaste = (e: ClipboardEvent) => {
    const t = e.target;
    if (t instanceof Element && t.closest("textarea, input")) return;
    const text = e.clipboardData?.getData("text/plain") ?? "";
    if (text === "" || this.viewOnly) return;
    e.preventDefault();
    this.clip.paste(text);
  };

  // Holding Escape leaves full screen. With Keyboard Lock the browser
  // passes Escape to the page, which sends it on to the desktop.
  private onKeyCapture = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || document.fullscreenElement === null) return;
    if (this.escTimer === null) {
      this.escTimer = setTimeout(() => {
        this.escTimer = null;
        void document.exitFullscreen().catch(() => undefined);
      }, escapeHoldMs);
    }
  };

  private onKeyUpCapture = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || this.escTimer === null) return;
    clearTimeout(this.escTimer);
    this.escTimer = null;
  };

  private onKey = (e: KeyboardEvent) => {
    if (this.destroyed || e.defaultPrevented || helpOpen()) return;
    if (e.key === "Escape" && this.keys.isOpen) {
      this.keys.close(true);
      return;
    }
    if (typingTarget(e)) return;
    let handled = true;
    switch (e.key) {
      case "g":
        location.hash = sessionHash(null);
        break;
      case "[":
        this.go(-1);
        break;
      case "]":
        this.go(1);
        break;
      case "f":
        void this.toggleFullscreen();
        break;
      case "v":
        if (this.gone === null) {
          this.modeChosen = true;
          this.setViewOnly(!this.viewOnly);
        }
        break;
      case "p":
        this.setPanel(!this.prefs.panel);
        break;
      case "1":
        this.setScale("fit");
        break;
      case "2":
        this.setScale("actual");
        break;
      case "3":
        if (!this.viewOnly && this.gone === null) this.setScale("resize");
        break;
      case "?":
        showHelp(true);
        break;
      case "Enter":
        if (e.target instanceof Element && e.target.closest("button, a")) {
          handled = false;
          break;
        }
        if (!this.viewOnly) this.conn?.focus();
        break;
      default:
        handled = false;
    }
    if (handled) e.preventDefault();
  };

  private go(step: 1 | -1): void {
    // From the address bar, which may be ahead of this viewer: hashchange
    // arrives as a separate task after a quick second press.
    const from = parseHash(location.hash).session ?? this.name;
    const n = this.store.neighbor(from, step);
    if (n !== null && n !== from) location.hash = sessionHash(n);
  }

  /** Tears the viewer down; resolves once its socket has closed. */
  destroy(): Promise<void> {
    // Closing the viewer leaves Resize desktop too.
    if (this.scale === "resize") this.restore.restore(false);
    this.destroyed = true;
    this.clip.destroy();
    clearInterval(this.ticker);
    this.clearStopTimer();
    if (this.countdown !== null) clearInterval(this.countdown);
    if (this.escTimer !== null) clearTimeout(this.escTimer);
    this.windows.destroy();
    this.activity.destroy();
    this.restore.stop();
    this.keys.destroy();
    for (const u of this.unsubs) u();
    this.unwatchDpr();
    this.crispObs.disconnect();
    this.crispMut.disconnect();
    window.removeEventListener("focus", this.onWindowFocus);
    window.removeEventListener("keydown", this.onKeyCapture, true);
    window.removeEventListener("keyup", this.onKeyUpCapture, true);
    document.removeEventListener("keydown", this.onKey);
    document.removeEventListener("fullscreenchange", this.onFullscreen);
    document.removeEventListener("visibilitychange", this.onVisibility);
    if (document.fullscreenElement === this.el) void document.exitFullscreen().catch(() => undefined);
    this.leases.drop(this.lease);
    const conn = this.conn;
    this.conn = null;
    this.el.remove();
    if (conn === null) {
      this.leases.release(this.lease);
      return Promise.resolve();
    }
    return conn.stop().then(() => this.leases.release(this.lease));
  }
}

/** The button that leaves an overlay for the grid. */
function backToSessions(): HTMLElement {
  return h("div", { class: "row center" }, h("a", { class: "btn primary", href: sessionHash(null) }, "Back to all sessions"));
}

/** A session's identity: a new session of the same name has another pid or start time. */
function sessionID(s: APISession): string {
  return `${s.owner.pid}/${s.started_at}`;
}
