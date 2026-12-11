// Package cdp runs Chromium with its DevTools protocol on a pipe and
// serves that pipe as a tokenized WebSocket endpoint that several
// clients can share.
//
// Chromium started with --remote-debugging-pipe listens on nothing: it
// reads CDP commands from fd 3 and writes replies and events to fd 4,
// each a JSON object followed by a NUL byte. NewBrowser builds that
// command, and refuses flags that would open a debugging port next to
// the pipe.
//
// A Proxy attaches to the pipe and serves it over HTTP on any number of
// listeners (loopback TCP, a 0600 Unix socket, or both):
//
//	/<token>/json/version        Browser, Protocol-Version, webSocketDebuggerUrl
//	/<token>/json/list           the targets, each with a page WebSocket URL
//	/<token>/devtools/browser    WebSocket on a browser session
//	/<token>/devtools/page/<id>  WebSocket on a session attached to target <id>
//
// Every path starts with a 128-bit random token, and any request with an
// Origin header is refused: CDP clients send none and browsers always
// do, so a web page can't reach the endpoint even if it learns the port.
// Over TCP the token is the guard; on Linux, UIDListener can also close
// TCP connections from other users, and ListenUnix checks the peer's uid
// on accept.
//
// Up to Options.MaxClients WebSocket clients share the one pipe. Each
// gets its own session from Target.attachToBrowserTarget (or
// Target.attachToTarget for a page endpoint), and what it sends without
// a sessionId goes on that session. The proxy gives every command its
// own id, restores the client's id on the reply, and routes events by
// the session they carry. Events on a client's own session reach it with
// the sessionId removed, so it sees what it would see on a dedicated
// connection; events on sessions it attached reach only it. Events that
// carry no session belong to the proxy's own browser-level commands and
// are dropped. A client is refused any session it didn't attach. This
// keeps cooperating tools from colliding; it is not isolation between
// hostile clients, since every browser session can still close any tab.
//
// The package has no session or CLI dependencies: the native X11 session
// and the helper inside the Docker container both use it.
package cdp
