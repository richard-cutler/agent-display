// The dashboard's HTTP and WebSocket API. Every type mirrors
// internal/proto/api.go (and the parts of internal/proto it uses) field
// for field; change both together. The mock dashboard
// (e2e/mock/server.ts) takes its paths, header names and close codes
// from this file, so a constant here may have no other user in src/.
// The types are exported as the API's vocabulary, whether or not another
// file names each of them.
//
//   GET  /api/info                                  APIInfo
//   POST /api/token                                 APITokenRequest -> 204, sets the cookie
//   GET  /api/open?n=<nonce>&to=<route>             303 to the route, sets the cookie (token mode);
//                                  used by `agent-display open --browser`, not by this page
//   GET  /api/sessions                              APISessionList
//   GET  /api/events                                text/event-stream (EventMap), for other clients;
//                                  not used by this page
//   GET  /ws/events                                 WebSocket: the same events as text messages
//                                  {"event":NAME,"data":DATA}, snapshot first, {"event":"keepalive"}
//                                  every 15 s; closes 4003 (token), 4004 (too many), 1001 (shutdown),
//                                  1008 (fell behind). The page uses this one: browsers allow six
//                                  HTTP/1.1 connections per host, and an EventSource in every tab
//                                  would hold one each.
//   GET  /api/sessions/{name}                       APISessionDetail
//   GET  /api/sessions/{name}/windows               APIWindows
//   POST /api/sessions/{name}/focus                 APIFocusRequest -> APIEmpty
//   POST /api/sessions/{name}/stop                  -> 202 APIEmpty
//   POST /api/sessions/{name}/answer                APIAnswerRequest -> APIEmpty; 409 when the ask
//                                  is no longer open (answered elsewhere, or withdrawn)
//   GET  /api/sessions/{name}/actions?limit=N       APIActions (N 1 to 500, the default)
//   GET  /api/sessions/{name}/screenshot?max_width=N    image/png
//   GET  /ws/sessions/{name}?view_only=1            WebSocket, subprotocol "binary"
//                                  tile=1 marks a grid tile: view only, not counted in viewers
//
// GET /api/sessions/{name} sets HeaderInside to "1" when the request
// came from a process inside that session (a browser on its own desktop),
// and POST /api/sessions/{name}/answer refuses such a request with 403.
// Desktop routes (windows, focus, screenshot) answer 503 "the session is
// still starting" while its state is starting, and the WebSocket closes
// with 1013. A viewer WebSocket past the dashboard's stream limits (64 in
// all, 48 of them grid tiles) closes with 4004, as does an event
// WebSocket past 256.
//
// Errors are APIError with a 4xx/5xx status: 400 bad request, 401 token
// missing or wrong, 403 Host or Origin refused, 404 no such session or
// (focus) no such window, 409 (answer) the ask is no longer open, 413
// body too large, 502 the session didn't
// answer, 503 with Retry-After: still starting, too many screenshots or
// event streams (GET /api/events), or the frontend isn't built.

export const PathInfo = "/api/info";
export const PathToken = "/api/token";
export const PathSessions = "/api/sessions";
/** Server-Sent Events for other clients; the page uses PathEventsWS. */
export const PathEvents = "/api/events";
/** dashboard.PathEventsWS */
export const PathEventsWS = "/ws/events";
export const PathWS = "/ws/sessions/";

export const ScreenshotHeaderWidth = "X-Screen-Width";
export const ScreenshotHeaderHeight = "X-Screen-Height";

/** Set to "1" on a session's detail when the page runs inside that session (proto.HeaderInside). */
export const HeaderInside = "X-Agent-Display-Inside";

/**
 * Set on a session's detail while the dashboard will put the desktop
 * back to a size once the viewers that resized it have closed: that
 * size, as "1280x720" (dashboard.HeaderRestore).
 */
export const HeaderRestore = "X-Agent-Display-Restore-Size";

/** A "1280x720" size, or null for anything else. */
function parseSize(v: string | null): { w: number; h: number } | null {
  const m = v === null ? null : /^([1-9][0-9]{0,5})x([1-9][0-9]{0,5})$/.exec(v);
  return m === null ? null : { w: Number(m[1]), h: Number(m[2]) };
}

export interface APIError {
  error: string;
}

export type APIEmpty = Record<string, never>;

export interface APIInfo {
  version: string;
  commit: string;
  novnc: string;
  token_required: boolean;
  max_live_tiles: number;
  human_idle_ms: number;
}

export interface APITokenRequest {
  token: string;
}

export interface APIOwner {
  pid: number;
  exe: string;
  cmdline: string[];
}

export type SessionState = "starting" | "ready" | "stopping";

export interface APISession {
  name: string;
  /** ":<n>" */
  display: string;
  width: number;
  height: number;
  state: SessionState;
  owner: APIOwner;
  cwd: string;
  /** RFC 3339; uptime is computed from it. */
  started_at: string;
  viewers: number;
  human_active: boolean;
  /** False for a session seen by the dashboard's startup scan whose registration hasn't arrived. */
  registered: boolean;
  /** The open ask, null when there is none. */
  ask: Ask | null;
}

/** proto.Asker: the agent behind an ask (the asking command's owner). */
export interface Asker {
  pid: number;
  /** The basename of its argv[0]; may be empty. */
  name: string;
}

/**
 * proto.Ask: an agent's question to the person. message and choices are
 * the agent's text, rendered as text; message may hold newlines.
 */
export interface Ask {
  id: string;
  message: string;
  /** At least one; "Done" when the agent named none. */
  choices: string[];
  /** The ask has a text field for a reply. */
  input?: boolean;
  /** RFC 3339. */
  since: string;
  asker: Asker;
}

/** proto.MaxAskReply: the longest reply text, in bytes of UTF-8. */
export const MaxAskReply = 4096;

export interface APISessionList {
  sessions: APISession[];
}

/** proto.RunInfo */
export interface RunInfo {
  id: number;
  argv: string[];
  cwd?: string;
  pid: number;
  detached: boolean;
  log?: string;
  started_at: string;
  /** Absent while running. */
  ended_at?: string;
  /** Set for a detached program that exited normally; absent for foreground runs. */
  exit_code?: number;
  /** "SIGTERM" etc. for a detached program killed by a signal. */
  signal?: string;
}

export interface APISessionDetail extends APISession {
  /** Oldest first, at most 50. */
  runs: RunInfo[];
}

/** proto.Window. title and class are program-written: render as text only. */
export interface Window {
  id: string;
  title: string;
  class: string;
  pid: number;
  x: number;
  y: number;
  width: number;
  height: number;
  focused: boolean;
}

export interface APIWindows {
  windows: Window[];
}

export interface APIFocusRequest {
  id: string;
}

/** POST /api/sessions/{name}/answer: one of the ask's choices, or decline; text is the reply. */
export interface APIAnswerRequest {
  id: string;
  choice?: string;
  text?: string;
  decline?: boolean;
}

/** Who wrote an action log entry (proto.ActionSource). */
export type ActionSource = "agent" | "person" | "session";

/**
 * What a person or session entry records (proto.ActionEvent*):
 * desktop, a person used the desktop; answered and declined, a person
 * closed an ask in the dashboard (detail is the label; time and
 * duration_ms span the ask), or, as an agent entry with who set,
 * another process did with the answer command; withdrawn, a session
 * entry for an ask that closed unanswered
 * (detail says why, who is the asker); started (who is the owner);
 * stopping (detail is the reason); exited, a detached program exited.
 */
export type ActionEvent = "desktop" | "answered" | "declined" | "withdrawn" | "started" | "stopping" | "exited";

/** proto.ActionWho */
export interface ActionWho {
  pid: number;
  name: string;
}

/**
 * proto.Action: one entry of a session's action log. args, error,
 * detail and who.name are written by agents, people or programs: render
 * as text only.
 */
export interface Action {
  /** Counts the session's entries from 1. */
  seq: number;
  /** RFC 3339: when the command or event started. */
  time: string;
  duration_ms: number;
  source: ActionSource;
  /** The CLI command (agent entries). */
  command?: string;
  /** The command's arguments with secrets replaced, or an exited program's command line. At most 4 KiB. */
  args?: string[];
  /** Exit status; absent when exec is set and for a program killed by a signal. */
  exit?: number;
  /** The command became the program it runs (foreground run, exec, shell), so its exit status is not known. */
  exec?: boolean;
  /** First line of the error message, at most 200 characters. */
  error?: string;
  /** Person and session entries, and agent entries for answered and declined; a newer session may send others. */
  event?: ActionEvent | string;
  /** exited: the program's pid and the signal that killed it. */
  pid?: number;
  signal?: string;
  /** stopping: the reason; answered: the label; withdrawn: why. At most 200 characters. */
  detail?: string;
  /** Agent entries: the process behind the command or the answer; started: the owner; withdrawn: the asker. */
  who?: ActionWho;
}

/** The most entries a session keeps and the API returns (proto.MaxActions). */
export const MaxActions = 500;

export interface APIActions {
  /** Oldest first. */
  actions: Action[];
}

export interface APIActionEvent {
  name: string;
  action: Action;
}

export interface APIRemoved {
  name: string;
}

export interface APIRunEvent {
  name: string;
  run: RunInfo;
}

/**
 * The dashboard's events, on /ws/events and /api/events: event name to
 * data type. The first event is always a snapshot; viewer counts and
 * human-active changes arrive as session events.
 */
export interface EventMap {
  snapshot: APISessionList;
  session: APISession;
  removed: APIRemoved;
  run: APIRunEvent;
  action: APIActionEvent;
}

export type EventName = keyof EventMap;

/** One message of the event WebSocket. keepalive has no data. */
export type EventMessage = { [K in EventName]: { event: K; data: EventMap[K] } }[EventName] | { event: "keepalive" };

/** How often the dashboard sends a keepalive on either event stream (proto.SSEKeepalive). */
export const EventKeepaliveMs = 15_000;

export const WSSubprotocol = "binary";

/**
 * WebSocket close codes besides the standard ones (1000, 1001, 1003,
 * 1008, 1009, 1011). The dashboard also closes with 4001 when the RFB
 * bridge refuses a message; the page treats that like any other drop.
 */
export const CloseStarting = 1013; // the session is still starting; try again later
export const CloseSessionStopped = 4000; // the session ended; don't reconnect
export const CloseSessionNotFound = 4002; // no such session; don't reconnect
export const CloseForbidden = 4003; // token refused
export const CloseTooManyStreams = 4004; // no room for another viewer, tile or event stream; try again later

/**
 * The token cookie's name prefix (HttpOnly, so not readable here). The
 * cookie is named per port, tokenCookieName(port), so dashboards on
 * different ports of one host keep separate cookies; the browser still
 * sends it to every server on that host.
 */
const TokenCookie = "agent_display_token";

export function tokenCookieName(port: string | number): string {
  return `${TokenCookie}_${port}`;
}

/** Session names: [a-z0-9][a-z0-9-]{0,31}. */
export const SessionNamePattern = /^[a-z0-9][a-z0-9-]{0,31}$/;

/**
 * The route in location.hash: "#/" (grid) or "#/s/<name>" (viewer),
 * optionally followed by "?token=<t>" from `agent-display open` in token
 * mode. The page posts the token to /api/token and then drops it from
 * the address bar with history.replaceState.
 */
export interface Route {
  session: string | null;
  token: string | null;
  /** A "#/s/<name>" route whose name can't be a session name; the page says no such session. */
  badName: string | null;
  /** A route that is neither the grid nor a viewer, such as "#/zzz"; the page says there is nothing there. */
  unknown: string | null;
}

function decode(s: string): string {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

export function parseHash(hash: string): Route {
  const h = hash.startsWith("#") ? hash.slice(1) : hash;
  const q = h.indexOf("?");
  const path = q < 0 ? h : h.slice(0, q);
  const params = new URLSearchParams(q < 0 ? "" : h.slice(q + 1));
  const m = /^\/s\/([^?]+)$/.exec(path);
  const name = m?.[1] !== undefined ? decode(m[1]) : null;
  const valid = name !== null && SessionNamePattern.test(name);
  const known = name !== null || path === "" || path === "/";
  return {
    session: valid ? name : null,
    token: params.get("token"),
    badName: name !== null && !valid ? name : null,
    unknown: known ? null : decode(path),
  };
}

export function sessionHash(name: string | null): string {
  return name === null ? "#/" : `#/s/${name}`;
}

/** The page's own origin for WebSockets: wss for an HTTPS page, else ws. */
function wsOrigin(): string {
  return `${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}`;
}

/** The event WebSocket's URL on the page's own origin. */
export function eventsURL(): string {
  return `${wsOrigin()}${PathEventsWS}`;
}

/** The WebSocket URL for a session on the page's own origin. A tile stream is always view only. */
export function wsURL(name: string, viewOnly: boolean, tile = false): string {
  const q = tile ? "?tile=1" : viewOnly ? "?view_only=1" : "";
  return `${wsOrigin()}${PathWS}${encodeURIComponent(name)}${q}`;
}

export class APIRequestError extends Error {
  // A plain field rather than a parameter property, so node can load
  // this file with type stripping (the mock server imports it).
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

async function request<T>(method: "GET" | "POST", path: string, body?: unknown): Promise<T> {
  return (await requestFull<T>(method, path, body)).body;
}

async function requestFull<T>(method: "GET" | "POST", path: string, body?: unknown): Promise<{ body: T; headers: Headers }> {
  const init: RequestInit = { method, credentials: "same-origin" };
  if (body !== undefined) {
    init.headers = { "Content-Type": "application/json" };
    init.body = JSON.stringify(body);
  }
  const r = await fetch(path, init);
  if (!r.ok) {
    let msg = r.statusText;
    try {
      msg = ((await r.json()) as APIError).error;
    } catch {
      // not JSON
    }
    throw new APIRequestError(r.status, msg);
  }
  if (r.status === 204) {
    return { body: {} as T, headers: r.headers };
  }
  return { body: (await r.json()) as T, headers: r.headers };
}

const sessionPath = (name: string) => `${PathSessions}/${encodeURIComponent(name)}`;

export const getInfo = () => request<APIInfo>("GET", PathInfo);
export const postToken = (token: string) => request<APIEmpty>("POST", PathToken, { token } satisfies APITokenRequest);
/**
 * A session's detail, whether this page runs inside that session, and
 * the size the dashboard will put its desktop back to (HeaderRestore).
 */
export async function getSessionDetail(
  name: string,
): Promise<{ detail: APISessionDetail; inside: boolean; restore: { w: number; h: number } | null }> {
  const r = await requestFull<APISessionDetail>("GET", sessionPath(name));
  return { detail: r.body, inside: r.headers.get(HeaderInside) === "1", restore: parseSize(r.headers.get(HeaderRestore)) };
}
export const getWindows = (name: string) => request<APIWindows>("GET", `${sessionPath(name)}/windows`);
export const focusWindow = (name: string, id: string) =>
  request<APIEmpty>("POST", `${sessionPath(name)}/focus`, { id } satisfies APIFocusRequest);
export const getActions = (name: string, limit = MaxActions) => request<APIActions>("GET", `${sessionPath(name)}/actions?limit=${limit}`);
export const stopSession = (name: string) => request<APIEmpty>("POST", `${sessionPath(name)}/stop`, {});
export const answerAsk = (name: string, a: APIAnswerRequest) => request<APIEmpty>("POST", `${sessionPath(name)}/answer`, a);
export const screenshotURL = (name: string, maxWidth?: number) =>
  `${sessionPath(name)}/screenshot${maxWidth ? `?max_width=${maxWidth}` : ""}`;
