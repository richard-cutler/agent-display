package proto

import "time"

// The dashboard's HTTP API. web/src/api.ts mirrors every type here
// field for field; change both together.
//
//	GET  /api/info                               APIInfo
//	POST /api/token                              APITokenRequest -> 204 and the cookie (token mode only)
//	GET  /api/sessions                           APISessionList
//	GET  /api/events                             text/event-stream, see the Event constants
//	GET  /api/sessions/{name}                    APISessionDetail
//	GET  /api/sessions/{name}/windows            APIWindows (through the session's control socket)
//	POST /api/sessions/{name}/focus              APIFocusRequest -> APIEmpty
//	POST /api/sessions/{name}/stop               APIEmpty -> 202 APIEmpty
//	POST /api/sessions/{name}/answer             APIAnswerRequest -> APIEmpty (409 when ID is not the open ask)
//	GET  /api/sessions/{name}/actions?limit=N    APIActions (through the session's control socket)
//	GET  /api/sessions/{name}/screenshot?max_width=N   image/png, with the ScreenshotHeader* headers
//	GET  /ws/sessions/{name}?view_only=1         WebSocket, subprotocol "binary", raw RFB bytes
//	GET  /ws/sessions/{name}?tile=1              the same for a grid tile: view only, and not
//	                                             counted in APISession.Viewers
//
// GET /api/sessions/{name} sets HeaderInside to "1" when the request
// comes from a process running inside that session (a browser on the
// desktop it shows), so the viewer can start in View only. POST
// /api/sessions/{name}/answer answers 403 to such a request, since the
// session logs an answer through the dashboard as a person's.
//
// Every error is a JSON APIError with a 4xx or 5xx status: 400 bad
// request, 401 token missing or wrong (token mode), 403 Host or Origin
// refused or (answer) a request from inside the session, 404 no such session or (focus) no such window, 409 (answer)
// the ask is no longer open, 413 body too large, 502 the session didn't answer, 503 with Retry-After: the
// session is still starting (windows, focus and screenshot, until its
// state is ready), too many screenshots or viewer streams at once, or
// the frontend isn't built (GET / only).
//
// POST bodies are JSON with Content-Type application/json, at most
// MaxAPIBody bytes. POSTs and WebSocket upgrades need an Origin header
// equal to the dashboard's own origin.

// API paths.
const (
	PathInfo     = "/api/info"
	PathToken    = "/api/token"
	PathSessions = "/api/sessions"
	PathEvents   = "/api/events"
	// PathWS is the WebSocket prefix; the session name follows.
	PathWS = "/ws/sessions/"
)

// MaxAPIBody bounds a POST body.
const MaxAPIBody = 64 << 10

// TokenCookie is the prefix of the cookie that carries the token in
// token mode: the cookie is named TokenCookie + "_" + the dashboard's
// HTTP port (agent_display_token_7390), HttpOnly, SameSite=Strict,
// Path=/. Browsers scope cookies by host, not port, so the port in the
// name keeps dashboards on different ports apart; the browser still
// sends the cookie to every other server on that host.
const TokenCookie = "agent_display_token"

// HeaderInside is the response header of GET /api/sessions/{name} that
// is "1" when the request came from inside that session.
const HeaderInside = "X-Agent-Display-Inside"

// Screenshot response headers: the framebuffer size the PNG was taken
// from, so a client can compute the scale.
const (
	ScreenshotHeaderWidth  = "X-Screen-Width"
	ScreenshotHeaderHeight = "X-Screen-Height"
)

// APIError is the body of every error response.
type APIError struct {
	Error string `json:"error"`
}

// APIEmpty is the body of responses without data: {}.
type APIEmpty struct{}

// APIInfo describes the dashboard.
type APIInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	NoVNC   string `json:"novnc"`
	// TokenRequired is true in token mode; without the cookie every other
	// API call answers 401.
	TokenRequired bool `json:"token_required"`
	// MaxLiveTiles is dashboard.max_live_tiles.
	MaxLiveTiles int `json:"max_live_tiles"`
	// HumanIdleMS is session.human_idle in milliseconds.
	HumanIdleMS int64 `json:"human_idle_ms"`
}

// APITokenRequest exchanges the token from the URL fragment for the
// cookie.
type APITokenRequest struct {
	Token string `json:"token"`
}

// APIOwner is a session's owner process.
type APIOwner struct {
	PID     int      `json:"pid"`
	Exe     string   `json:"exe"`
	Cmdline []string `json:"cmdline"`
}

// APISession is one session as the dashboard shows it.
type APISession struct {
	Name    string   `json:"name"`
	Display string   `json:"display"`
	Width   int      `json:"width"`
	Height  int      `json:"height"`
	State   string   `json:"state"`
	Owner   APIOwner `json:"owner"`
	Cwd     string   `json:"cwd"`
	// StartedAt is RFC 3339; the frontend computes uptime from it.
	StartedAt time.Time `json:"started_at"`
	// Viewers counts open viewer streams on this dashboard, view-only
	// ones included.
	Viewers int `json:"viewers"`
	// HumanActive is true while less than session.human_idle has passed
	// since the last human input the dashboard relayed.
	HumanActive bool `json:"human_active"`
	// Registered is false for a session found by the startup scan whose
	// registration hasn't arrived yet.
	Registered bool `json:"registered"`
	// Ask is the session's open ask, null when there is none. The
	// message and choices are the agent's text: render them as text.
	Ask *Ask `json:"ask"`
}

// APISessionList is GET /api/sessions, sorted by name.
type APISessionList struct {
	Sessions []APISession `json:"sessions"`
}

// APISessionDetail is GET /api/sessions/{name}.
type APISessionDetail struct {
	APISession
	// Runs are the most recent runs, oldest first, at most MaxRuns.
	Runs []RunInfo `json:"runs"`
}

// APIWindows is GET /api/sessions/{name}/windows.
type APIWindows struct {
	Windows []Window `json:"windows"`
}

// APIFocusRequest is POST /api/sessions/{name}/focus.
type APIFocusRequest struct {
	ID string `json:"id"`
}

// APIAnswerRequest is POST /api/sessions/{name}/answer: the person's
// answer to the open ask. ID is Ask.ID; Choice is one of its choices,
// or empty with Decline set. Text is the reply (at most MaxAskReply
// bytes), allowed with a choice only when the ask has Input.
type APIAnswerRequest struct {
	ID      string `json:"id"`
	Choice  string `json:"choice,omitempty"`
	Text    string `json:"text,omitempty"`
	Decline bool   `json:"decline,omitempty"`
}

// Server-Sent Events on GET /api/events. Each event's data is one JSON
// object on one line. The first event on every connection is a snapshot;
// after that, changes. Viewer counts and human-active changes arrive as
// session events with the updated APISession. The server sends a comment
// line every SSEKeepalive.
const (
	// EventSnapshot: APISessionList, the full current list.
	EventSnapshot = "snapshot"
	// EventSession: APISession, a session added or changed.
	EventSession = "session"
	// EventRemoved: APIRemoved, a session gone.
	EventRemoved = "removed"
	// EventRun: APIRunEvent, a run started or ended.
	EventRun = "run"
	// EventAction: APIActionEvent, an entry added to a session's action
	// log.
	EventAction = "action"
)

// SSEKeepalive is the interval of SSE comment lines.
const SSEKeepalive = 15 * time.Second

// APIRemoved is the data of a removed event.
type APIRemoved struct {
	Name string `json:"name"`
}

// APIRunEvent is the data of a run event.
type APIRunEvent struct {
	Name string  `json:"name"`
	Run  RunInfo `json:"run"`
}

// APIActions is GET /api/sessions/{name}/actions: the newest entries of
// the session's action log, oldest first, at most limit (default and
// maximum MaxActions).
type APIActions struct {
	Actions []Action `json:"actions"`
}

// APIActionEvent is the data of an action event.
type APIActionEvent struct {
	Name   string `json:"name"`
	Action Action `json:"action"`
}

// WebSocket.
const (
	// WSSubprotocol is chosen when the client offers it.
	WSSubprotocol = "binary"
	// WSPingInterval is how often the dashboard pings each stream.
	WSPingInterval = 30 * time.Second
	// WSMaxMessage bounds a client message (the bridge's cut text limit
	// plus framing).
	WSMaxMessage = 2 << 20
)

// WebSocket close codes the dashboard uses, besides the standard ones
// (1000 normal, 1001 going away when the dashboard shuts down, 1003
// text message, 1009 message too big, 1011 internal error, 1013 try
// again later: the session is still starting and has no desktop yet). A
// browser can't read the status of a refused upgrade, so for an unknown
// session, a refused token or a stream it has no room for the dashboard
// completes the upgrade and then closes with the code. A bad Origin or
// Host is refused with HTTP 403 before the upgrade, since accepting
// would hand a socket to another site.
const (
	// CloseSessionStopped: the session ended; don't reconnect.
	CloseSessionStopped = 4000
	// CloseProtocolError: the RFB bridge refused a message.
	CloseProtocolError = 4001
	// CloseSessionNotFound: no such session; don't reconnect.
	CloseSessionNotFound = 4002
	// CloseForbidden: Origin, Host or token refused.
	CloseForbidden = 4003
	// CloseTooManyStreams: the dashboard has no room for another viewer,
	// grid tile or event stream; try again later.
	CloseTooManyStreams = 4004
)
