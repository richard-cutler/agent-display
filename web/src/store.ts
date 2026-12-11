// The page's model: dashboard info, the session list kept current by
// the event WebSocket, and recent runs per session.
import {
  type Action,
  type APIInfo,
  type APISession,
  CloseForbidden,
  CloseTooManyStreams,
  EventKeepaliveMs,
  type EventMessage,
  eventsURL,
  getSessionDetail,
  type RunInfo,
} from "./api";

/** full: the dashboard has no room for another event stream (4004); it retries with a backoff. */
export type StreamState = "connecting" | "open" | "lost" | "unauthorized" | "full";

type Listener = () => void;
/**
 * Called with a session's name and the entries added to its action log,
 * or with null when entries may have been missed (the event stream was
 * down) and the log should be fetched again.
 */
type ActionListener = (name: string, added: Action[] | null) => void;

const maxRuns = 50;

const retryMinMs = 500;
const retryMaxMs = 5000;
const unauthorizedRetryMs = 5000;
/** The longest wait between tries while the dashboard has no room (4004). */
const fullRetryMaxMs = 30_000;
/** A socket still connecting after this long is given up and opened again. */
const connectingMaxMs = 10_000;
const watchdogMs = 5000;
/** Three keepalives without a message. */
const deadMs = 3 * EventKeepaliveMs;

/**
 * Closes a WebSocket without the console error Chromium logs for
 * closing one that is still connecting: that one closes once it opens.
 */
function closeSocket(ws: WebSocket): void {
  if (ws.readyState === WebSocket.CONNECTING) ws.addEventListener("open", () => ws.close(), { once: true });
  else if (ws.readyState === WebSocket.OPEN) ws.close();
}

export class Store {
  info: APIInfo | null = null;
  sessions = new Map<string, APISession>();
  /** Sessions seen in this page's life, so a viewer can tell "ended" from "never existed". */
  seen = new Set<string>();
  /** Recent runs of sessions whose detail was fetched; kept current from run events. */
  runs = new Map<string, RunInfo[]>();
  stream: StreamState = "connecting";
  /** False until the first snapshot arrives. */
  loaded = false;
  private listeners = new Set<Listener>();
  private actionListeners = new Set<ActionListener>();
  private ws: WebSocket | null = null;
  /** Counts sockets; events of a replaced socket are ignored. */
  private gen = 0;
  private delay = retryMinMs;
  private retryTimer: ReturnType<typeof setTimeout> | null = null;
  private watchdog: ReturnType<typeof setInterval> | null = null;
  private lastMessage = 0;
  /** When the current socket was created. */
  private openedAt = 0;
  private fullDelay = retryMinMs;

  subscribe(l: Listener): () => void {
    this.listeners.add(l);
    return () => this.listeners.delete(l);
  }

  private emit(): void {
    for (const l of [...this.listeners]) l();
  }

  /**
   * Action log entries as they arrive, apart from subscribe so a busy
   * agent doesn't redraw the whole page. Every snapshot after the
   * first calls the listeners with null for each session, since entries
   * sent while the stream was down are lost.
   */
  subscribeActions(l: ActionListener): () => void {
    this.actionListeners.add(l);
    return () => this.actionListeners.delete(l);
  }

  /** Sessions in name order, as the API sorts them. */
  list(): APISession[] {
    return [...this.sessions.values()].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  }

  /**
   * (Re)opens the event stream: a WebSocket per page (the header of
   * api.ts says why not EventSource). It reconnects by itself after
   * a drop, with a backoff and some jitter so many tabs don't all
   * reconnect in the same moment after a dashboard restart; a stream
   * that has been silent for three keepalives is taken for dead. While
   * the token is refused it tries again every few seconds, so a cookie
   * set by another tab (agent-display open --browser) brings this one
   * back.
   */
  connect(): void {
    this.delay = retryMinMs;
    this.reopen();
    if (this.watchdog === null) {
      this.watchdog = setInterval(() => this.check(), watchdogMs);
      document.addEventListener("visibilitychange", this.wake);
      window.addEventListener("online", this.wake);
      window.addEventListener("pageshow", this.wake);
    }
  }

  private reopen(): void {
    if (this.retryTimer !== null) clearTimeout(this.retryTimer);
    this.retryTimer = null;
    const old = this.ws;
    this.ws = null;
    if (old !== null) closeSocket(old);
    const gen = ++this.gen;
    let ws: WebSocket;
    try {
      ws = new WebSocket(eventsURL());
    } catch {
      this.retryLater(false);
      return;
    }
    this.ws = ws;
    this.lastMessage = Date.now();
    this.openedAt = Date.now();
    ws.addEventListener("message", (e: MessageEvent) => {
      if (gen !== this.gen) return;
      this.lastMessage = Date.now();
      if (typeof e.data !== "string") return;
      let m: EventMessage;
      try {
        m = JSON.parse(e.data) as EventMessage;
      } catch {
        return;
      }
      this.handle(m);
    });
    ws.addEventListener("close", (e: CloseEvent) => {
      if (gen !== this.gen) return;
      this.ws = null;
      if (e.code === CloseForbidden) {
        this.stream = "unauthorized";
        this.emit();
        this.retryLater(true);
        return;
      }
      if (e.code === CloseTooManyStreams) {
        // Not an outage: wait longer each time, up to 30 s.
        this.stream = "full";
        this.emit();
        this.retryIn(this.fullDelay * (0.75 + Math.random() / 2));
        this.fullDelay = Math.min(fullRetryMaxMs, this.fullDelay * 2);
        return;
      }
      // A page whose token was refused stays in that state until a
      // stream opens.
      if (this.stream !== "unauthorized") {
        this.stream = "lost";
        this.emit();
      }
      this.retryLater(false);
    });
  }

  private retryLater(unauthorized: boolean): void {
    const wait = unauthorized ? unauthorizedRetryMs : this.delay * (0.75 + Math.random() / 2);
    if (!unauthorized) this.delay = Math.min(retryMaxMs, this.delay * 2);
    this.retryIn(wait);
  }

  private retryIn(wait: number): void {
    if (this.retryTimer !== null) clearTimeout(this.retryTimer);
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      this.reopen();
    }, wait);
  }

  /**
   * The watchdog: a stream silent for three keepalives is dead, whatever
   * the socket says, and so is one that has been connecting for 10 s
   * (a connection the network dropped without telling).
   */
  private check(): void {
    if (this.ws === null) return;
    if (this.ws.readyState === WebSocket.CONNECTING) {
      if (Date.now() - this.openedAt > connectingMaxMs) {
        // Closed outright, though Chromium logs an error for it: the
        // browser opens one WebSocket to a host at a time, so a new one
        // would wait behind this one.
        const ws = this.ws;
        this.ws = null;
        ws.close();
        if (this.stream === "open") this.stream = "lost";
        this.emit();
        this.reopen();
      }
      return;
    }
    if (this.ws.readyState !== WebSocket.OPEN) return;
    if (Date.now() - this.lastMessage > deadMs) {
      this.stream = "lost";
      this.emit();
      this.reopen();
    }
  }

  /** The page came back (tab shown, network back, restored from the back-forward cache): retry now. */
  private wake = () => {
    if (document.visibilityState === "hidden") return;
    if (this.ws === null) {
      this.delay = retryMinMs;
      this.reopen();
    } else {
      this.check();
    }
  };

  private handle(m: EventMessage): void {
    switch (m.event) {
      case "keepalive":
        return;
      case "snapshot": {
        const d = m.data;
        this.sessions = new Map(d.sessions.map((s) => [s.name, s]));
        for (const s of d.sessions) this.seen.add(s.name);
        for (const name of [...this.runs.keys()]) {
          if (!this.sessions.has(name)) this.runs.delete(name);
          // Run events sent while the stream was down are lost; fetch the
          // runs again. On the first snapshot there are none cached.
          else void this.loadDetail(name).catch(() => undefined);
        }
        if (this.loaded) {
          for (const s of d.sessions) for (const l of [...this.actionListeners]) l(s.name, null);
        }
        this.loaded = true;
        this.stream = "open";
        this.delay = retryMinMs;
        this.fullDelay = retryMinMs;
        break;
      }
      case "session":
        this.sessions.set(m.data.name, m.data);
        this.seen.add(m.data.name);
        break;
      case "removed":
        this.sessions.delete(m.data.name);
        this.runs.delete(m.data.name);
        break;
      case "action":
        for (const l of [...this.actionListeners]) l(m.data.name, [m.data.action]);
        return;
      case "run": {
        const d = m.data;
        const list = this.runs.get(d.name);
        if (list === undefined) break;
        const i = list.findIndex((r) => r.id === d.run.id);
        if (i >= 0) list[i] = d.run;
        else list.push(d.run);
        if (list.length > maxRuns) list.splice(0, list.length - maxRuns);
        break;
      }
      default:
        return;
    }
    this.emit();
  }

  /**
   * Loads a session's recent runs; later run events keep them current.
   * Resolves to whether this page runs inside that session.
   */
  async loadDetail(name: string): Promise<boolean> {
    const { detail: d, inside } = await getSessionDetail(name);
    this.runs.set(name, d.runs.slice(-maxRuns));
    // The event stream is newer than this answer for everything but runs.
    if (!this.sessions.has(name) && !this.loaded) {
      const { runs: _runs, ...s } = d;
      void _runs;
      this.sessions.set(name, s);
    }
    this.seen.add(name);
    this.emit();
    return inside;
  }

  /** The next or previous session name after name, wrapping around. */
  neighbor(name: string, step: 1 | -1): string | null {
    const names = this.list().map((s) => s.name);
    if (names.length === 0) return null;
    const i = names.indexOf(name);
    if (i < 0) return names[0] ?? null;
    if (names.length === 1) return null;
    return names[(i + step + names.length) % names.length] ?? null;
  }
}

export const store = new Store();
