// One noVNC connection to a session's desktop, with reconnects.
//
//   - noVNC loads lazily as its own chunk, with its logging turned off
//     (it reports a plain HTTP origin as an error on every connection).
//   - A socket that is still connecting is never closed: Chromium logs
//     an error for that. stop() on a connecting socket disconnects once
//     it has opened.
//   - stop() resolves when the socket has closed, so a view that
//     reconnects (view only on or off) waits for it and never holds two
//     connections at once.
//   - A dropped connection retries after 1 s, doubling to 30 s; so does
//     one the dashboard had no room for (4004). Close codes 4000
//     (session stopped) and 4002 (not found) end it for good, and so
//     does 4003 (token refused) unless retryForbidden is set: then it
//     tries again every 5 s without leaving the forbidden state.
//
// hookResize, fbSize and requestSize read and replace private parts of
// noVNC's RFB object, as CrispLayout (layout.ts) does, so the exact
// @novnc/novnc version in package.json is load-bearing. On an upgrade,
// check that these still exist and mean the same: RFB.messages
// .setDesktopSize, RFB._requestRemoteResize (called on every size
// change in Resize desktop; skips a size the desktop already has),
// _resizeSession, _viewOnly, _supportsSetDesktopSize,
// _pendingRemoteResize, _lastResize, _resizeTimeout, _screenSize, _sock,
// _fbWidth, _fbHeight, _screenID and _screenFlags. Without them the
// hooks do nothing; the specs in e2e/mock/resize.spec.ts then fail.
import type RFB from "@novnc/novnc";
import { CloseForbidden, CloseSessionNotFound, CloseSessionStopped, WSSubprotocol, wsURL } from "./api";
import { CrispLayout, type ScaleMode } from "./layout";

/** How often a refused token is tried again with retryForbidden. */
const forbiddenRetryMs = 5000;

type RfbClass = typeof RFB;

let loading: Promise<RfbClass> | null = null;

function loadRfb(): Promise<RfbClass> {
  loading ??= Promise.all([import("@novnc/novnc"), import("novnc-logging")]).then(
    ([m, log]) => {
      log.initLogging("none");
      return m.default;
    },
    (e: unknown) => {
      // The chunk didn't load (the dashboard was down); the next
      // connection attempt tries again rather than reusing the failure.
      loading = null;
      throw e;
    },
  );
  return loading;
}

const minRetryMs = 1000;
const maxRetryMs = 30_000;

export type ConnState =
  | { kind: "connecting"; attempt: number }
  | { kind: "connected" }
  | { kind: "retrying"; at: number; attempt: number; code: number }
  | { kind: "ended" }
  | { kind: "notfound" }
  | { kind: "forbidden" };

export interface ConnOptions {
  name: string;
  viewOnly: boolean;
  scale: ScaleMode;
  /** Keys and pointer go to the desktop; a click focuses it. */
  interactive: boolean;
  /** A grid tile: always view only, and the dashboard doesn't count it as a viewer. */
  tile?: boolean;
  /**
   * After 4003 keep trying every forbiddenRetryMs (and on retryNow), so
   * a cookie set later by another tab brings the connection back.
   */
  retryForbidden?: boolean;
  onState?: (s: ConnState) => void;
  onClipboard?: (text: string) => void;
  /** Called on each successful connect with the RFB object. */
  onConnect?: (r: RFB) => void;
  /** Called when the socket closes on its own, while noVNC's canvas still holds the last frame. */
  onDrop?: () => void;
  /**
   * Lay the canvas out in whole device pixels (CrispLayout): the
   * interactive viewer. Grid tiles keep noVNC's own Fit, which fills
   * the tile.
   */
  crisp?: boolean;
}

/** The parts of noVNC's RFB object requestSize and fbSize read. */
interface RfbInternals {
  _sock: unknown;
  _fbWidth: number;
  _fbHeight: number;
  _screenID: number;
  _screenFlags: number;
  _supportsSetDesktopSize: boolean;
}

/** The parts of noVNC's RFB object hookResize reads and replaces. */
interface RfbResize extends RfbInternals {
  _resizeSession: boolean;
  _viewOnly: boolean;
  _pendingRemoteResize: boolean;
  _lastResize: number;
  _resizeTimeout: ReturnType<typeof setTimeout> | null;
  _requestRemoteResize?: () => void;
  _screenSize: () => { w: number; h: number };
}

interface RfbMessages {
  setDesktopSize: (sock: unknown, w: number, h: number, id: number, flags: number) => void;
}

export class RfbConn {
  private rfb: RFB | null = null;
  private socket: WebSocket | null = null;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private delay = minRetryMs;
  private attempt = 0;
  private stopped = false;
  private closedPromise: Promise<void> = Promise.resolve();
  state: ConnState = { kind: "connecting", attempt: 0 };
  private crisp: CrispLayout | null;

  constructor(
    private box: HTMLElement,
    private o: ConnOptions,
    /** Settles when the previous connection of the same view has closed. */
    private before: Promise<void> = Promise.resolve(),
  ) {
    this.crisp = o.crisp === true ? new CrispLayout(() => this.o.scale) : null;
  }

  /** Whether the canvas is laid out so that every desktop pixel covers whole device pixels. */
  get exact(): boolean {
    return this.crisp?.exact === true;
  }

  get viewOnly(): boolean {
    return this.o.viewOnly;
  }

  get current(): RFB | null {
    return this.state.kind === "connected" ? this.rfb : null;
  }

  start(): void {
    if (this.o.interactive) this.hookPointer();
    void this.connect();
  }

  /** Where the last pointer event was, in fractional CSS pixels. */
  private pointerAt: { x: number; y: number } | null = null;
  private unhookPointer: (() => void) | null = null;

  /**
   * Gives noVNC fractional pointer positions. Chromium reports mouse
   * events in whole CSS pixels (truncated), while pointer events, which
   * come just before them, carry the exact position. At a fractional
   * device pixel ratio a CSS pixel is 1.25 or 1.75 device pixels, so
   * whole CSS pixels miss some desktop columns and land half a pixel
   * off on others. A capture listener on the box (it runs before
   * noVNC's own listeners on the canvas, also for the events noVNC
   * forwards there during a drag) puts the last pointer event's
   * position on the mouse or wheel event when it is the same position
   * cut to whole pixels; noVNC then maps it through the display scale.
   */
  private hookPointer(): void {
    // Only a mouse's: touch and pen don't come with the mouse events
    // this corrects, and a stale position must not be applied later.
    const onPointer = (e: PointerEvent) => {
      this.pointerAt = e.pointerType === "mouse" ? { x: e.clientX, y: e.clientY } : null;
    };
    const onMouse = (e: MouseEvent) => {
      const p = this.pointerAt;
      if (p === null || e.clientX !== Math.trunc(p.x) || e.clientY !== Math.trunc(p.y)) return;
      if (p.x === e.clientX && p.y === e.clientY) return;
      try {
        Object.defineProperty(e, "clientX", { value: p.x, configurable: true });
        Object.defineProperty(e, "clientY", { value: p.y, configurable: true });
      } catch {
        // A browser that doesn't allow it keeps whole pixels.
      }
    };
    const pointerTypes = ["pointerdown", "pointermove", "pointerup"] as const;
    const mouseTypes = ["mousedown", "mousemove", "mouseup", "wheel"] as const;
    // Pointer events on the window: while noVNC captures the mouse for
    // a drag they go to its capture element, not the box.
    for (const t of pointerTypes) window.addEventListener(t, onPointer, true);
    for (const t of mouseTypes) this.box.addEventListener(t, onMouse, true);
    this.unhookPointer = () => {
      for (const t of pointerTypes) window.removeEventListener(t, onPointer, true);
      for (const t of mouseTypes) this.box.removeEventListener(t, onMouse, true);
      this.pointerAt = null;
    };
  }

  private set(s: ConnState): void {
    this.state = s;
    if (!this.stopped) this.o.onState?.(s);
  }

  /** quiet: a retry after 4003, which stays in the forbidden state until it connects. */
  private async connect(quiet = false): Promise<void> {
    this.timer = null;
    this.attempt++;
    if (!quiet) this.set({ kind: "connecting", attempt: this.attempt });
    let Rfb: RfbClass;
    try {
      await this.before;
      Rfb = await loadRfb();
    } catch {
      if (quiet) this.retryForbiddenLater();
      else this.retry(1006);
      return;
    }
    if (this.stopped) return;
    const ws = new WebSocket(wsURL(this.o.name, this.o.viewOnly, this.o.tile === true), [WSSubprotocol]);
    this.socket = ws;
    let resolveClosed: () => void = () => {};
    this.closedPromise = new Promise((r) => (resolveClosed = r));
    // Registered before noVNC attaches its own handlers, so the close
    // code is known before noVNC reports the disconnect.
    ws.addEventListener("close", (e) => {
      if (this.socket === ws) this.socket = null;
      resolveClosed();
      if (this.stopped) return;
      this.o.onDrop?.();
      if (this.rfb !== null) this.rfb = null;
      switch (e.code) {
        case CloseSessionStopped:
          this.set({ kind: "ended" });
          return;
        case CloseSessionNotFound:
          this.set({ kind: "notfound" });
          return;
        case CloseForbidden:
          if (!quiet || this.state.kind !== "forbidden") this.set({ kind: "forbidden" });
          if (this.o.retryForbidden === true) this.retryForbiddenLater();
          return;
      }
      this.retry(e.code);
    });
    const r = new Rfb(this.box, ws, { shared: true });
    r.viewOnly = this.o.viewOnly;
    r.focusOnClick = this.o.interactive && !this.o.viewOnly;
    r.background = "transparent";
    this.crisp?.hook(r);
    this.hookResize(r);
    this.applyScale(r);
    r.addEventListener("connect", () => {
      if (this.stopped) return;
      this.delay = minRetryMs;
      this.set({ kind: "connected" });
      this.o.onConnect?.(r);
    });
    r.addEventListener("clipboard", (e) => {
      const text = (e as CustomEvent<{ text: string }>).detail.text;
      if (!this.stopped) this.o.onClipboard?.(text);
    });
    this.rfb = r;
  }

  private retryForbiddenLater(): void {
    if (this.stopped) return;
    this.timer = setTimeout(() => void this.connect(true), forbiddenRetryMs);
  }

  private retry(code: number): void {
    if (this.stopped) return;
    const at = Date.now() + this.delay;
    this.set({ kind: "retrying", at, attempt: this.attempt, code });
    this.timer = setTimeout(() => void this.connect(), this.delay);
    this.delay = Math.min(maxRetryMs, this.delay * 2);
  }

  /** Skips the rest of a retry wait. */
  retryNow(): void {
    if (this.stopped || (this.state.kind !== "retrying" && this.state.kind !== "forbidden") || this.timer === null) return;
    clearTimeout(this.timer);
    void this.connect(this.state.kind === "forbidden");
  }

  setScale(scale: ScaleMode): void {
    this.o.scale = scale;
    if (this.rfb !== null) this.applyScale(this.rfb);
  }

  private applyScale(r: RFB): void {
    const s = this.o.scale;
    const resize = s === "resize" && !this.o.viewOnly;
    if (resize !== r.resizeSession) this.announce = resize;
    r.scaleViewport = s === "fit";
    r.resizeSession = resize;
    r.clipViewport = false;
  }

  /** Set on entering Resize desktop, on each connection in it too, until this stream has sent a SetDesktopSize. */
  private announce = false;

  /**
   * Wraps noVNC's _requestRemoteResize so that entering Resize desktop
   * always sends a SetDesktopSize, even when the desktop already has the
   * size asked for (noVNC skips that one). The dashboard counts a stream
   * as one that resized the desktop only once it has sent one: without
   * it, a restore the dashboard is still retrying for a viewer that
   * closed would put the desktop back underneath this one.
   */
  private hookResize(r: RFB): void {
    const ri = r as unknown as RfbResize;
    const orig = ri._requestRemoteResize;
    const msgs = (r.constructor as unknown as { messages?: RfbMessages }).messages;
    if (typeof orig !== "function" || typeof msgs?.setDesktopSize !== "function") return;
    ri._requestRemoteResize = () => {
      orig.call(ri);
      if (!this.announce || !ri._resizeSession || ri._viewOnly || ri._supportsSetDesktopSize !== true) return;
      // noVNC sent one now, or one is still unanswered.
      if (ri._pendingRemoteResize) {
        this.announce = false;
        return;
      }
      // Rate limited: noVNC calls this again shortly.
      if (ri._resizeTimeout !== null) return;
      const z = ri._screenSize();
      const w = Math.floor(z.w);
      const h = Math.floor(z.h);
      if (!(w > 0 && h > 0)) return;
      this.announce = false;
      ri._pendingRemoteResize = true;
      ri._lastResize = Date.now();
      msgs.setDesktopSize(ri._sock, w, h, ri._screenID, ri._screenFlags);
    };
  }

  /**
   * Lays the canvas out again, for a change noVNC doesn't see (the
   * device pixel ratio), and in Resize desktop asks for the size that
   * ratio needs (the _screenSize of CrispLayout.hook).
   */
  relayout(): void {
    if (this.rfb !== null) this.crisp?.relayout(this.rfb);
    const r = this.current as unknown as { _requestRemoteResize?: () => void } | null;
    if (this.o.scale === "resize" && !this.o.viewOnly && typeof r?._requestRemoteResize === "function") r._requestRemoteResize();
  }

  /** The desktop's size as this connection last saw it. */
  fbSize(): { w: number; h: number } | null {
    const r = this.current as unknown as RfbInternals | null;
    if (r === null || !(r._fbWidth > 0) || !(r._fbHeight > 0)) return null;
    return { w: r._fbWidth, h: r._fbHeight };
  }

  /**
   * Asks the desktop to take the given size (SetDesktopSize), as
   * resizeSession does for the window's size. noVNC has no public call
   * for an arbitrary size, so this uses its internals and does nothing
   * when they aren't there. Returns whether the request was sent.
   */
  requestSize(w: number, h: number): boolean {
    const r = this.current as unknown as RfbInternals | null;
    if (r === null || this.o.viewOnly || r._supportsSetDesktopSize !== true) return false;
    const msgs = (r.constructor as unknown as { messages?: RfbMessages }).messages;
    if (typeof msgs?.setDesktopSize !== "function") return false;
    const size = this.fbSize();
    if (size !== null && size.w === w && size.h === h) return true;
    msgs.setDesktopSize(r._sock, Math.floor(w), Math.floor(h), r._screenID, r._screenFlags);
    return true;
  }

  focus(): void {
    this.current?.focus({ preventScroll: true });
  }

  blur(): void {
    this.rfb?.blur();
  }

  /**
   * Ends the connection for good. The promise settles once the socket
   * has closed (at most 5 s).
   */
  stop(): Promise<void> {
    if (!this.stopped) {
      this.stopped = true;
      this.unhookPointer?.();
      this.unhookPointer = null;
      if (this.timer !== null) clearTimeout(this.timer);
      this.timer = null;
      const r = this.rfb;
      const ws = this.socket;
      this.rfb = null;
      if (r !== null && ws !== null && ws.readyState === WebSocket.CONNECTING) {
        ws.addEventListener("open", () => r.disconnect(), { once: true });
      } else if (r !== null) {
        try {
          r.disconnect();
        } catch {
          // already disconnected
        }
      }
      if (ws === null) this.closedPromise = Promise.resolve();
    }
    return Promise.race([this.closedPromise, new Promise<void>((r) => setTimeout(r, 5000))]);
  }
}
