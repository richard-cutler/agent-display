// A mock dashboard for the Playwright suite: the HTTP and WebSocket API
// of web/src/api.ts (internal/proto/api.go), the dashboard's request
// checks (Host, Origin, token cookie) and its CSP header, serving the
// built bundle from web/dist. The session WebSocket runs the mock RFB
// server, so noVNC paints real frames. Each test gets its own instance
// on a free port.
//
// Paths, header names, close codes and the keepalive interval come from
// web/src/api.ts, so the mock can't drift from what the page expects.
// GET /api/events (Server-Sent Events) is served as the dashboard serves
// it; the page doesn't use it and no spec reads it.
import { readFile } from "node:fs/promises";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { extname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";
import { type WebSocket, WebSocketServer } from "ws";
import {
  type Action,
  type APIAnswerRequest,
  type APIInfo,
  type APISession,
  type Ask,
  CloseForbidden,
  CloseSessionNotFound,
  CloseSessionStopped,
  CloseStarting,
  EventKeepaliveMs,
  HeaderInside,
  HeaderRestore,
  MaxActions,
  PathEvents,
  PathEventsWS,
  PathInfo,
  PathSessions,
  PathToken,
  PathWS,
  type RunInfo,
  ScreenshotHeaderHeight,
  ScreenshotHeaderWidth,
  SessionNamePattern,
  tokenCookieName,
  type Window,
  WSSubprotocol,
} from "../../src/api.ts";
import { type Color, newInput, png, RfbConn, type RfbInput } from "./rfb.ts";

// The dashboard's Content-Security-Policy (internal/dashboard/http.go
// CSP) as one string literal on one line: a Go test reads this file and
// compares the two.
// biome-ignore format: the literal stays on one line for that test
export const CSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

const dist = fileURLToPath(new URL("../../dist/", import.meta.url));

/** GET or POST /api/sessions/{name} and its sub-routes; the name as SessionNamePattern allows. */
const sessionRoute = new RegExp(`^${PathSessions}/(${SessionNamePattern.source.replace(/^\^|\$$/g, "")})(/[a-z]+)?$`);

const types: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".ico": "image/x-icon",
  ".txt": "text/plain; charset=utf-8",
};

export interface MockSession {
  s: APISession;
  windows: Window[];
  runs: RunInfo[];
  /** The action log, oldest first; addAction numbers new entries. */
  actions: Action[];
  color: Color;
  /** Draw the checker pattern (rfb.ts checkerPixel) on its desktop. */
  checker?: boolean;
  /**
   * The size the dashboard would put the desktop back to
   * (dashboard.HeaderRestore): set by the first resize from any
   * interactive stream, kept until the last of the streams that resized
   * closes or asks for this size (it left Resize desktop). Tests may set
   * it, for a restore still being tried.
   */
  restore?: { w: number; h: number } | null;
  /** The open streams in Resize desktop that resized the desktop. */
  resizedBy?: Set<Stream>;
  /** The sizes they asked for, as "WxH". */
  asked?: Set<string>;
}

export interface Stream {
  name: string;
  viewOnly: boolean;
  /** A grid tile's stream (tile=1): view only, not counted in viewers. */
  tile: boolean;
  input: RfbInput;
  ws: WebSocket;
  rfb: RfbConn | null;
  open: boolean;
}

export interface MockOptions {
  /** Hosts allowed besides 127.0.0.1, localhost and [::1] (with the port). */
  allowedHosts?: string[];
  token?: string;
  maxLiveTiles?: number;
  /** Seed sessions; defaults to three. */
  sessions?: Partial<APISession>[];
}

const palette: Color[] = [
  [58, 110, 165],
  [46, 139, 110],
  [158, 92, 60],
  [120, 84, 160],
  [170, 132, 46],
  [64, 128, 140],
  [150, 70, 100],
  [90, 120, 70],
];

let runIds = 1;

export class MockDashboard {
  server: Server;
  wss: WebSocketServer;
  port = 0;
  sessions = new Map<string, MockSession>();
  streams: Stream[] = [];
  /** The most WebSockets open at once, in all and per session. */
  maxSockets = 0;
  maxBySession = new Map<string, number>();
  screenshots = new Map<string, number>();
  focusCalls: { name: string; id: string }[] = [];
  answerCalls: (APIAnswerRequest & { name: string })[] = [];
  /** GET /api/sessions/{name}/actions requests, as name and limit. */
  actionsCalls: { name: string; limit: string | null }[] = [];
  /** While set, the actions route answers 502 with this message. */
  actionsFail: string | null = null;
  stopCalls: string[] = [];
  tokenPosts: string[] = [];
  /** Requests refused by the Host, Origin or token checks. */
  refused: string[] = [];
  /** While set, new WebSockets are accepted and closed at once with this code. */
  wsRefuse: number | null = null;
  /** While set, new event WebSockets are accepted and closed at once with this code (4004: too many). */
  eventsRefuse: number | null = null;
  /** While set, event WebSocket upgrades get no answer (a connection lost on the way). */
  eventsHang = false;
  /** Event WebSocket upgrade requests seen. */
  eventUpgrades = 0;
  private hung: import("node:stream").Duplex[] = [];
  /** Sessions whose detail says the page runs inside them (dashboard.HeaderInside). */
  inside = new Set<string>();
  /** When set, a stop request is accepted but the session never ends. */
  stopHangs = false;
  info: APIInfo;
  token: string | null;
  private sse = new Set<ServerResponse>();
  /** Open event WebSockets (GET /ws/events). */
  eventSockets = new Set<WebSocket>();
  /** Event WebSockets opened in all, and refused for the token. */
  eventOpens = 0;
  private ews: WebSocketServer;
  private allowedHosts: string[];
  private keepalive: ReturnType<typeof setInterval>;

  constructor(o: MockOptions = {}) {
    this.token = o.token ?? null;
    this.allowedHosts = o.allowedHosts ?? [];
    this.info = {
      version: "v0.1.0-mock",
      commit: "abc1234",
      novnc: "1.7.0",
      token_required: this.token !== null,
      max_live_tiles: o.maxLiveTiles ?? 6,
      human_idle_ms: 5000,
    };
    const seed = o.sessions ?? [
      {
        name: "billing-api",
        cwd: "/home/dev/src/billing-api",
        owner: { pid: 41233, exe: "/usr/local/bin/claude", cmdline: ["claude", "--resume"] },
      },
      {
        name: "agent-display",
        cwd: "/home/dev/src/agent-display",
        owner: { pid: 51002, exe: "/usr/bin/codex", cmdline: ["codex"] },
        viewers: 1,
      },
      { name: "scratch", cwd: "/tmp/scratch", owner: { pid: 7781, exe: "/usr/bin/zsh", cmdline: ["-zsh"] }, width: 1280, height: 720 },
    ];
    for (const s of seed) this.addSession(s, false);
    this.server = createServer((req, res) => void this.handle(req, res));
    this.wss = new WebSocketServer({
      noServer: true,
      maxPayload: 2 << 20,
      handleProtocols: (protocols) => (protocols.has(WSSubprotocol) ? WSSubprotocol : false),
    });
    this.ews = new WebSocketServer({ noServer: true, maxPayload: 1024 });
    this.server.on("upgrade", (req, socket, head) => {
      const url = new URL(req.url ?? "/", "http://x");
      if (!this.hostOK(req) || req.headers.origin !== this.origin(req)) {
        this.refused.push(`ws ${url.pathname}`);
        socket.end("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n");
        return;
      }
      if (url.pathname === PathEventsWS) {
        this.eventUpgrades++;
        if (this.eventsHang) {
          this.hung.push(socket);
          return;
        }
        this.ews.handleUpgrade(req, socket, head, (ws) => this.eventSocket(ws, req));
        return;
      }
      this.wss.handleUpgrade(req, socket, head, (ws) => this.stream(ws, req, url));
    });
    this.keepalive = setInterval(() => {
      for (const r of this.sse) r.write(": keepalive\n\n");
      for (const ws of this.eventSockets) ws.send(JSON.stringify({ event: "keepalive" }));
    }, EventKeepaliveMs);
  }

  get url(): string {
    return `http://127.0.0.1:${this.port}`;
  }

  async start(port = 0, host = "127.0.0.1"): Promise<this> {
    await new Promise<void>((resolve) => this.server.listen(port, host, resolve));
    this.port = (this.server.address() as AddressInfo).port;
    return this;
  }

  async close(): Promise<void> {
    clearInterval(this.keepalive);
    for (const s of this.hung) s.destroy();
    for (const r of this.sse) r.end();
    this.sse.clear();
    for (const s of this.streams) s.ws.terminate();
    for (const ws of this.eventSockets) ws.terminate();
    this.eventSockets.clear();
    this.wss.close();
    this.ews.close();
    this.server.closeAllConnections();
    await new Promise<void>((resolve) => this.server.close(() => resolve()));
  }

  // Test controls.

  addSession(p: Partial<APISession>, notify = true): MockSession {
    const i = this.sessions.size;
    const name = p.name ?? `session-${i + 1}`;
    const s: APISession = {
      name,
      display: `:${101 + i}`,
      width: 1600,
      height: 900,
      state: "ready",
      owner: { pid: 40000 + i, exe: "/usr/local/bin/claude", cmdline: ["claude"] },
      cwd: `/home/dev/src/${name}`,
      started_at: new Date(Date.now() - (i + 1) * 47 * 60_000).toISOString(),
      viewers: 0,
      human_active: false,
      registered: true,
      ask: null,
      ...p,
    };
    const m: MockSession = {
      s,
      color: palette[i % palette.length] ?? [80, 80, 80],
      windows: [
        { id: "0x00a00003", title: "Terminal", class: "xterm", pid: 90001, x: 0, y: 0, width: 800, height: 600, focused: true },
        {
          id: "0x00c00007",
          title: `${name} - Chromium`,
          class: "chromium",
          pid: 90002,
          x: 120,
          y: 40,
          width: 1280,
          height: 800,
          focused: false,
        },
      ],
      runs: [
        {
          id: runIds++,
          argv: ["xterm"],
          pid: 90001,
          detached: true,
          started_at: new Date(Date.now() - 30 * 60_000).toISOString(),
          log: "/run/user/1000/agent-display/x/run-1.log",
        },
        {
          id: runIds++,
          argv: ["pnpm", "test", "--", "--grep", "it's slow"],
          pid: 90010,
          detached: false,
          started_at: new Date(Date.now() - 20 * 60_000).toISOString(),
          ended_at: new Date(Date.now() - 19 * 60_000).toISOString(),
        },
        {
          id: runIds++,
          argv: ["false"],
          pid: 90011,
          detached: true,
          started_at: new Date(Date.now() - 10 * 60_000).toISOString(),
          ended_at: new Date(Date.now() - 10 * 60_000 + 40).toISOString(),
          exit_code: 1,
        },
      ],
      actions: [],
    };
    const t0 = Date.parse(s.started_at);
    m.actions = [
      {
        seq: 1,
        time: new Date(t0).toISOString(),
        duration_ms: 0,
        source: "session",
        event: "started",
        detail: `${s.width}x${s.height} on ${s.display}`,
        who: { pid: s.owner.pid, name: "claude" },
      },
      {
        seq: 2,
        time: new Date(t0 + 60_000).toISOString(),
        duration_ms: 14,
        source: "agent",
        command: "click",
        args: ["640", "400"],
        exit: 0,
        who: { pid: s.owner.pid, name: "claude" },
      },
      {
        seq: 3,
        time: new Date(t0 + 61_000).toISOString(),
        duration_ms: 230,
        source: "agent",
        command: "type",
        args: ["--secret", "(9 characters, hidden)"],
        exit: 3,
        error: "the human is using this desktop; wait a few seconds and retry (--force overrides)",
        who: { pid: s.owner.pid, name: "claude" },
      },
      { seq: 4, time: new Date(t0 + 62_000).toISOString(), duration_ms: 8000, source: "person", event: "desktop" },
    ];
    this.sessions.set(name, m);
    if (notify) this.event("session", s);
    return m;
  }

  update(name: string, patch: Partial<APISession>): void {
    const m = this.sessions.get(name);
    if (m === undefined) return;
    const was = `${m.s.width}x${m.s.height}`;
    m.s = { ...m.s, ...patch };
    // As the dashboard does: a restore waiting with no stream in Resize
    // desktop ends when the session reports its own size or one no
    // viewer asked for (the agent resized the desktop).
    const now = `${m.s.width}x${m.s.height}`;
    const r = m.restore;
    if (r && now !== was && (m.resizedBy?.size ?? 0) === 0 && (now === `${r.w}x${r.h}` || m.asked?.has(now) !== true)) {
      m.restore = null;
      m.asked = new Set();
    }
    this.event("session", m.s);
  }

  /** Opens an ask on a session, as `agent-display ask` would, and returns it. */
  ask(name: string, a: Partial<Ask> = {}): Ask {
    const ask: Ask = {
      id: `ask-${runIds++}`,
      message: "Log in to the test account, then press Done",
      choices: ["Done"],
      since: new Date().toISOString(),
      asker: { pid: 41233, name: "claude" },
      ...a,
    };
    this.update(name, { ask });
    return ask;
  }

  remove(name: string, code = CloseSessionStopped): void {
    if (!this.sessions.delete(name)) return;
    this.event("removed", { name });
    for (const st of this.streams) if (st.name === name && st.open) st.ws.close(code, "session stopped");
  }

  addRun(name: string, run: Partial<RunInfo>): RunInfo {
    const m = this.sessions.get(name);
    const r: RunInfo = { id: runIds++, argv: ["true"], pid: 99000 + runIds, detached: true, started_at: new Date().toISOString(), ...run };
    if (m !== undefined) {
      const i = m.runs.findIndex((x) => x.id === r.id);
      if (i >= 0) m.runs[i] = r;
      else m.runs.push(r);
    }
    this.event("run", { name, run: r });
    return r;
  }

  /** Adds an entry to a session's action log and sends the action event, as the session and dashboard do. */
  addAction(name: string, a: Partial<Action>): Action {
    const m = this.sessions.get(name);
    const last = m?.actions[m.actions.length - 1]?.seq ?? 0;
    // Agent command entries default to a finished key press; other entries carry only what they set.
    const agent = (a.source === undefined || a.source === "agent") && a.event === undefined;
    const e: Action = {
      seq: last + 1,
      time: new Date().toISOString(),
      duration_ms: 5,
      source: "agent",
      ...(agent ? { command: "key", args: ["Return"], exit: 0 } : {}),
      ...a,
    };
    // An agent entry for a command that became its program has no exit status.
    if (e.exec === true) delete e.exit;
    if (m !== undefined) {
      m.actions.push(e);
      if (m.actions.length > MaxActions) m.actions.splice(0, m.actions.length - MaxActions);
    }
    this.event("action", { name, action: e });
    return e;
  }

  /** The desktop's clipboard changed: ServerCutText on every stream. */
  clipboard(name: string, text: string): void {
    for (const st of this.streams) if (st.name === name && st.open) st.rfb?.cutText(text);
  }

  /** Drops every stream of a session with a close code, as a bridge failure would. */
  drop(name: string, code = 1011): void {
    for (const st of this.streams) if (st.name === name && st.open) st.ws.close(code, "dropped");
  }

  /** An ExtendedDesktopSize at the desktop's current size on every stream of a session. */
  sameSize(name: string): void {
    for (const st of this.streams) if (st.name === name && st.open) st.rfb?.sameSize();
  }

  openStreams(name?: string): Stream[] {
    return this.streams.filter((s) => s.open && (name === undefined || s.name === name));
  }

  get sockets(): number {
    return this.openStreams().length;
  }

  /** Input that arrived on a session's streams; view-only ones separately. */
  inputOf(name: string, viewOnly: boolean): RfbInput {
    const sum = newInput();
    for (const st of this.streams) {
      if (st.name !== name || st.viewOnly !== viewOnly) continue;
      sum.keys += st.input.keys;
      sum.keysyms.push(...st.input.keysyms);
      sum.keyEvents.push(...st.input.keyEvents);
      sum.pointers += st.input.pointers;
      sum.pointerAt.push(...st.input.pointerAt);
      sum.cuts.push(...st.input.cuts);
      sum.resizes.push(...st.input.resizes);
      sum.bad += st.input.bad;
    }
    return sum;
  }

  private origin(req: IncomingMessage): string {
    return `http://${req.headers.host ?? ""}`;
  }

  private hostOK(req: IncomingMessage): boolean {
    const host = req.headers.host ?? "";
    const p = this.port;
    return [`127.0.0.1:${p}`, `localhost:${p}`, `[::1]:${p}`, ...this.allowedHosts.map((h) => `${h}:${p}`)].includes(host);
  }

  private authed(req: IncomingMessage): boolean {
    if (this.token === null) return true;
    const cookies = (req.headers.cookie ?? "").split(/;\s*/);
    return cookies.includes(`${tokenCookieName(this.port)}=${this.token}`);
  }

  private json(res: ServerResponse, status: number, body: unknown): void {
    const b = JSON.stringify(body);
    res.writeHead(status, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(b), "Cache-Control": "no-store" });
    res.end(b);
  }

  private async body(req: IncomingMessage): Promise<unknown> {
    const chunks: Buffer[] = [];
    let n = 0;
    for await (const c of req) {
      n += (c as Buffer).length;
      if (n > 64 << 10) throw new Error("too large");
      chunks.push(c as Buffer);
    }
    const s = Buffer.concat(chunks).toString("utf8");
    return s === "" ? {} : JSON.parse(s);
  }

  private async handle(req: IncomingMessage, res: ServerResponse): Promise<void> {
    res.setHeader("Content-Security-Policy", CSP);
    res.setHeader("X-Content-Type-Options", "nosniff");
    res.setHeader("Referrer-Policy", "no-referrer");
    const url = new URL(req.url ?? "/", "http://x");
    const path = url.pathname;
    if (!this.hostOK(req)) {
      this.refused.push(`host ${req.headers.host}`);
      return this.json(res, 403, { error: "host not allowed" });
    }
    if (req.method === "POST" && req.headers.origin !== this.origin(req)) {
      this.refused.push(`origin ${path}`);
      return this.json(res, 403, { error: "origin not allowed" });
    }
    if (!path.startsWith("/api/")) return this.static(path, res);
    if (path === PathInfo && req.method === "GET") return this.json(res, 200, this.info);
    if (path === PathToken && req.method === "POST") {
      const b = (await this.body(req).catch(() => ({}))) as { token?: string };
      this.tokenPosts.push(b.token ?? "");
      if (this.token === null || b.token !== this.token) return this.json(res, 401, { error: "token refused" });
      res.writeHead(204, { "Set-Cookie": `${tokenCookieName(this.port)}=${this.token}; Path=/; HttpOnly; SameSite=Strict` });
      res.end();
      return;
    }
    if (!this.authed(req)) {
      this.refused.push(`token ${path}`);
      return this.json(res, 401, { error: "token missing or wrong" });
    }
    if (path === PathSessions && req.method === "GET") return this.json(res, 200, { sessions: this.list() });
    if (path === PathEvents && req.method === "GET") return this.events(res);
    const m = sessionRoute.exec(path);
    if (m === null) return this.json(res, 404, { error: "not found" });
    const name = m[1] ?? "";
    const sub = m[2] ?? "";
    const sess = this.sessions.get(name);
    if (sess === undefined) return this.json(res, 404, { error: `no session named ${name}` });
    if (sub === "" && req.method === "GET") {
      if (this.inside.has(name)) res.setHeader(HeaderInside, "1");
      if (sess.restore) res.setHeader(HeaderRestore, `${sess.restore.w}x${sess.restore.h}`);
      return this.json(res, 200, { ...sess.s, runs: sess.runs.slice(-50) });
    }
    if (sess.s.state === "starting" && (sub === "/windows" || sub === "/focus" || sub === "/screenshot")) {
      res.setHeader("Retry-After", "1");
      return this.json(res, 503, { error: "the session is still starting" });
    }
    if (sub === "/windows" && req.method === "GET") return this.json(res, 200, { windows: sess.windows });
    if (sub === "/actions" && req.method === "GET") {
      const limit = url.searchParams.get("limit");
      this.actionsCalls.push({ name, limit });
      const n = limit === null ? MaxActions : Number(limit);
      if (!Number.isInteger(n) || n < 1 || n > MaxActions) return this.json(res, 400, { error: `limit must be 1 to ${MaxActions}` });
      if (this.actionsFail !== null) return this.json(res, 502, { error: this.actionsFail });
      if (sess.s.state === "starting") return this.json(res, 200, { actions: [] });
      return this.json(res, 200, { actions: sess.actions.slice(-n) });
    }
    if (sub === "/focus" && req.method === "POST") {
      const b = (await this.body(req)) as { id?: string };
      const id = b.id ?? "";
      this.focusCalls.push({ name, id });
      if (!sess.windows.some((w) => w.id === id)) return this.json(res, 404, { error: `no window with id ${id}` });
      for (const w of sess.windows) w.focused = w.id === id;
      return this.json(res, 200, {});
    }
    if (sub === "/answer" && req.method === "POST") {
      const b = (await this.body(req)) as APIAnswerRequest;
      this.answerCalls.push({ name, ...b });
      const a = sess.s.ask;
      if (a === null || a.id !== b.id)
        return this.json(res, 409, { error: "this question is no longer open; it was answered or withdrawn" });
      if (b.decline !== true && !a.choices.includes(b.choice ?? "")) {
        return this.json(res, 400, { error: `"${b.choice}" is not one of the ask's choices` });
      }
      this.json(res, 200, {});
      // The session drops the ask, logs the answer without the reply text, and sends the update.
      const declined = b.decline === true;
      this.addAction(name, {
        source: "person",
        event: declined ? "declined" : "answered",
        time: a.since,
        duration_ms: Math.max(0, Date.now() - Date.parse(a.since)),
        ...(declined ? {} : { detail: b.choice ?? "" }),
      });
      setTimeout(() => this.update(name, { ask: null }), 50);
      return;
    }
    if (sub === "/stop" && req.method === "POST") {
      this.stopCalls.push(name);
      this.json(res, 202, {});
      setTimeout(() => this.update(name, { state: "stopping" }), 100);
      if (!this.stopHangs) setTimeout(() => this.remove(name), 400);
      return;
    }
    if (sub === "/screenshot" && req.method === "GET") {
      this.screenshots.set(name, (this.screenshots.get(name) ?? 0) + 1);
      const max = Number(url.searchParams.get("max_width") ?? "0");
      let w = sess.s.width;
      let h = sess.s.height;
      if (max > 0 && max < w) {
        h = Math.round((h * max) / w);
        w = max;
      }
      const b = png(w, h, sess.color);
      res.writeHead(200, {
        "Content-Type": "image/png",
        "Content-Length": b.length,
        "Cache-Control": "no-store",
        [ScreenshotHeaderWidth]: String(sess.s.width),
        [ScreenshotHeaderHeight]: String(sess.s.height),
      });
      res.end(b);
      return;
    }
    return this.json(res, 405, { error: "method not allowed" });
  }

  private async static(path: string, res: ServerResponse): Promise<void> {
    const rel =
      path === "/"
        ? "index.html"
        : normalize(path)
            .replace(/^(\.\.[/\\])+/, "")
            .replace(/^\/+/, "");
    try {
      const b = await readFile(join(dist, rel));
      res.writeHead(200, { "Content-Type": types[extname(rel)] ?? "application/octet-stream", "Content-Length": b.length });
      res.end(b);
    } catch {
      this.json(res, 404, { error: "not found" });
    }
  }

  private list(): APISession[] {
    return [...this.sessions.values()].map((m) => m.s).sort((a, b) => (a.name < b.name ? -1 : 1));
  }

  private events(res: ServerResponse): void {
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store", Connection: "keep-alive" });
    res.write(`retry: 1000\n\nevent: snapshot\ndata: ${JSON.stringify({ sessions: this.list() })}\n\n`);
    this.sse.add(res);
    res.on("close", () => this.sse.delete(res));
  }

  private event(name: string, data: unknown): void {
    for (const r of this.sse) if (!r.writableEnded) r.write(`event: ${name}\ndata: ${JSON.stringify(data)}\n\n`);
    const msg = JSON.stringify({ event: name, data });
    for (const ws of this.eventSockets) ws.send(msg);
  }

  /** Ends the event streams, as a dashboard restart would. */
  dropEvents(): void {
    for (const r of this.sse) r.end();
    this.sse.clear();
    for (const ws of this.eventSockets) ws.close(1001, "dashboard shutting down");
    this.eventSockets.clear();
  }

  /** GET /ws/events: snapshot first, then every event (dashboard.PathEventsWS). */
  private eventSocket(ws: WebSocket, req: IncomingMessage): void {
    this.eventOpens++;
    if (!this.authed(req)) {
      this.refused.push(`token ${PathEventsWS}`);
      ws.close(CloseForbidden, "token missing or wrong");
      return;
    }
    if (this.eventsRefuse !== null) {
      ws.close(this.eventsRefuse, "too many event streams");
      return;
    }
    this.eventSockets.add(ws);
    ws.on("close", () => this.eventSockets.delete(ws));
    ws.on("message", () => ws.close(1008, "the page sends nothing"));
    ws.send(JSON.stringify({ event: "snapshot", data: { sessions: this.list() } }));
  }

  private stream(ws: WebSocket, req: IncomingMessage, url: URL): void {
    const name = decodeURIComponent(url.pathname.slice(PathWS.length));
    const tile = url.searchParams.get("tile") === "1";
    const viewOnly = tile || url.searchParams.get("view_only") === "1";
    const st: Stream = { name, viewOnly, tile, input: newInput(), ws, rfb: null, open: true };
    this.streams.push(st);
    this.maxSockets = Math.max(this.maxSockets, this.sockets);
    this.maxBySession.set(name, Math.max(this.maxBySession.get(name) ?? 0, this.openStreams(name).length));
    ws.on("close", () => {
      st.open = false;
      const m = this.sessions.get(name);
      if (m?.resizedBy?.delete(st) === true && m.resizedBy.size === 0) {
        m.restore = null;
        m.asked = new Set();
      }
      this.viewers(name);
    });
    if (!this.authed(req)) {
      ws.close(CloseForbidden, "token refused");
      return;
    }
    const sess = this.sessions.get(name);
    if (sess === undefined) {
      ws.close(CloseSessionNotFound, "no such session");
      return;
    }
    if (this.wsRefuse !== null) {
      ws.close(this.wsRefuse, "unavailable");
      return;
    }
    if (sess.s.state === "starting") {
      ws.close(CloseStarting, "the session is still starting");
      return;
    }
    st.rfb = new RfbConn(ws, {
      width: sess.s.width,
      height: sess.s.height,
      name,
      color: sess.color,
      checker: sess.checker === true,
      input: st.input,
      onResize: (w, h) => {
        if (viewOnly) return;
        const from = sess.restore ?? { w: sess.s.width, h: sess.s.height };
        if (w === from.w && h === from.h) {
          // The viewer left Resize desktop in the page.
          sess.resizedBy?.delete(st);
          if ((sess.resizedBy?.size ?? 0) === 0) {
            sess.restore = null;
            sess.asked = new Set();
          }
        } else {
          sess.restore ??= from;
          sess.resizedBy ??= new Set();
          sess.resizedBy.add(st);
          sess.asked ??= new Set();
          sess.asked.add(`${w}x${h}`);
        }
        this.update(name, { width: w, height: h });
        for (const o of this.openStreams(name)) if (o !== st) o.rfb?.serverResize(w, h);
      },
    });
    this.viewers(name);
  }

  private viewers(name: string): void {
    const m = this.sessions.get(name);
    if (m === undefined) return;
    const n = this.openStreams(name).filter((s) => !s.tile).length;
    if (m.s.viewers !== n) this.update(name, { viewers: n });
  }
}
