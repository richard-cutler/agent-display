// Viewer streams: the WebSocket a browser opens for one session's
// desktop, relayed to the session's VNC socket.

package dashboard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb"
)

// WebSocket close statuses for the codes in proto.
const (
	statusSessionStopped  = websocket.StatusCode(proto.CloseSessionStopped)
	statusProtocolError   = websocket.StatusCode(proto.CloseProtocolError)
	statusSessionNotFound = websocket.StatusCode(proto.CloseSessionNotFound)
	statusForbidden       = websocket.StatusCode(proto.CloseForbidden)
	statusTooManyStreams  = websocket.StatusCode(proto.CloseTooManyStreams)
)

// maxStreams bounds open viewer streams across all sessions, and
// maxTileStreams the grid tiles' share of them, so tiles in many tabs
// can't leave no room for a viewer. A tile that is refused shows
// snapshots until it gets a stream.
const (
	maxStreams     = 64
	maxTileStreams = 48
)

// wsChunk bounds one message to the browser.
const wsChunk = 64 << 10

// Timing that tests shorten.
var (
	// wsPingInterval is proto.WSPingInterval.
	wsPingInterval = proto.WSPingInterval
	// wsPongTimeout is how long a ping waits for its pong before the
	// stream is closed.
	wsPongTimeout = 30 * time.Second
	// wsWriteTimeout bounds each write to the browser, so a browser that
	// stops reading can't pin the stream.
	wsWriteTimeout = 30 * time.Second
	// vncGoneWait is how long a stream whose desktop connection ended
	// waits for the session to report that it is stopping, to choose
	// between 4000 (stopped) and 1011 (reconnect).
	vncGoneWait = 2 * time.Second
)

// serveWS is GET /ws/sessions/{name}: the viewer stream. Host and Origin
// failures are refused with 403 before the upgrade. A refused token, an
// unknown session or no room for another stream is upgraded and then
// closed with 4003, 4002 or 4004, since a browser can't read the status
// of a refused upgrade.
func (s *server) serveWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		apiError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.originAllowed(r) {
		s.refused(r, "origin not allowed")
		apiError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	name := strings.TrimPrefix(r.URL.Path, proto.PathWS)
	query := r.URL.Query()
	viewOnly := flagSet(query.Get(queryViewOnly))
	// A grid tile is a thumbnail, not a person watching: it is always
	// view only and isn't counted in the session's viewers.
	tile := flagSet(query.Get(queryTile))
	viewOnly = viewOnly || tile

	// The server's timeouts don't apply to the hijacked connection, but
	// clear them in case a later change adds a WriteTimeout.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{proto.WSSubprotocol},
		// Origin was checked above against the request's own Host.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(proto.WSMaxMessage)

	if !s.tokenOK(r) {
		s.refused(r, "token missing or wrong")
		ws.Close(statusForbidden, "token missing or wrong")
		return
	}

	s.mu.Lock()
	shutting := s.shutting
	full := s.streams >= maxStreams || tile && s.tileStreams >= maxTileStreams
	if !shutting && !full {
		s.streams++
		if tile {
			s.tileStreams++
		}
	}
	s.mu.Unlock()
	if shutting {
		ws.Close(websocket.StatusGoingAway, "dashboard shutting down")
		return
	}
	if full {
		ws.Close(statusTooManyStreams, "too many viewer streams")
		return
	}
	defer func() {
		s.mu.Lock()
		s.streams--
		if tile {
			s.tileStreams--
		}
		s.mu.Unlock()
	}()

	e := s.entry(name)
	if e == nil {
		ws.Close(statusSessionNotFound, "no such session")
		return
	}
	if s.isStopping(name, e) {
		ws.Close(statusSessionStopped, "session stopped")
		return
	}
	if s.isStarting(name, e) {
		// No desktop yet. The frontend waits for the ready state before
		// it connects; anything else retries.
		ws.Close(websocket.StatusTryAgainLater, "the session is still starting")
		return
	}

	ctx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(nil)
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	vnc, err := rfb.DialSocket(dctx, s.p.VNCSock(name))
	dcancel()
	if err != nil {
		s.log.Warn("viewer: dialing the desktop", "name", name, "err", err)
		code, reason := s.vncGone(ctx, name, e)
		ws.Close(code, reason)
		return
	}
	st := &stream{cancel: cancel, tile: tile, viewOnly: viewOnly}
	if !s.addStream(name, e, st) {
		vnc.Close()
		ws.Close(statusSessionStopped, "session stopped")
		return
	}
	// Deferred calls run last first: the stream is uncounted, then the
	// desktop size is restored if it was the last one that resized it.
	defer s.streamClosed(name, e, st)
	defer s.removeStream(name, e, st)

	o := rfb.BridgeOptions{
		ViewOnly:  viewOnly,
		MaxWidth:  s.cfg.Session.MaxSize.W,
		MaxHeight: s.cfg.Session.MaxSize.H,
		MinWidth:  minDesktopWidth,
		MinHeight: minDesktopHeight,
	}
	if !viewOnly {
		o.Input = func() { s.noteInput(name, e) }
		o.Interacting = func() bool { return s.isHumanActive(name, e) }
		o.Resize = func(w, h int) { s.noteResize(name, e, st, w, h) }
	}
	code, reason := s.relay(ctx, ws, vnc, o, name, e)
	if code == 0 {
		ws.CloseNow()
		return
	}
	ws.Close(code, closeReason(reason))
}

func (s *server) entry(name string) *entry {
	if !proto.ValidName(name) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[name]
}

// Query parameters of GET /ws/sessions/{name}; web/src/api.ts (wsURL)
// uses the same names.
const (
	// queryViewOnly=1 opens a view-only stream.
	queryViewOnly = "view_only"
	// queryTile=1 marks a grid tile's stream: view only, and not counted
	// in APISession.Viewers.
	queryTile = "tile"
)

func flagSet(v string) bool { return v == "1" || v == "true" }

func (s *server) isStarting(name string, e *entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[name] == e && e.info.State == proto.StateStarting
}

func (s *server) isStopping(name string, e *entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[name] != e || e.stopping
}

// vncGone picks the close code for a stream whose desktop connection
// failed or ended: 4000 when the session is stopping or gone (it may take
// a moment to say so), else 1011 so the viewer reconnects.
func (s *server) vncGone(ctx context.Context, name string, e *entry) (websocket.StatusCode, string) {
	t := time.NewTimer(vncGoneWait)
	defer t.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if s.isStopping(name, e) || errors.Is(context.Cause(ctx), errSessionStopped) {
			return statusSessionStopped, "session stopped"
		}
		if errors.Is(context.Cause(ctx), errShutdown) {
			return websocket.StatusGoingAway, "dashboard shutting down"
		}
		if ctx.Err() != nil {
			return websocket.StatusInternalError, "desktop connection lost"
		}
		select {
		case <-t.C:
			return websocket.StatusInternalError, "desktop connection lost"
		case <-tick.C:
		case <-ctx.Done():
		}
	}
}

// relay runs rfb.Bridge between the WebSocket and the desktop until the
// stream ends, and returns the close code to send (0 when the browser
// side already ended).
//
// The bridge gets one end of a net.Pipe rather than websocket.NetConn,
// because NetConn's Close sends 1000 and so would hide the close code.
// Two goroutines copy between the pipe and the WebSocket: binary
// messages in, chunks of at most wsChunk out.
func (s *server) relay(ctx context.Context, ws *websocket.Conn, vnc net.Conn, o rfb.BridgeOptions, name string, e *entry) (websocket.StatusCode, string) {
	bridgeEnd, relayEnd := net.Pipe()
	// Writes and pings must not use ctx: the websocket package drops the
	// connection without a close frame when a write's or ping's context
	// ends mid-call, and ctx ends exactly when the stream should be
	// closed with 4000 or 1001. They get their own timeouts instead.
	wsCtx := context.WithoutCancel(ctx)
	var clientGone atomic.Bool
	outDone := make(chan struct{})

	// Browser to bridge. After the bridge ends this keeps reading and
	// discarding, so the close handshake's reply is seen.
	go func() {
		pipeOpen := true
		for {
			typ, rd, err := ws.Reader(context.Background())
			if err != nil {
				clientGone.Store(true)
				relayEnd.Close()
				return
			}
			if typ != websocket.MessageBinary {
				clientGone.Store(true)
				relayEnd.Close()
				ws.Close(websocket.StatusUnsupportedData, "binary messages only")
				return
			}
			if pipeOpen {
				if _, err := io.Copy(relayEnd, rd); err != nil {
					pipeOpen = false
				}
			}
			if !pipeOpen {
				_, _ = io.Copy(io.Discard, rd)
			}
		}
	}()

	// Bridge to browser.
	go func() {
		defer close(outDone)
		buf := make([]byte, wsChunk)
		for {
			n, err := relayEnd.Read(buf)
			if n > 0 {
				wctx, cancel := context.WithTimeout(wsCtx, wsWriteTimeout)
				werr := ws.Write(wctx, websocket.MessageBinary, buf[:n])
				cancel()
				if werr != nil {
					clientGone.Store(true)
					relayEnd.Close()
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Pings, so idle streams survive proxies and dead browsers are
	// noticed.
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		t := time.NewTicker(wsPingInterval)
		defer t.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(wsCtx, wsPongTimeout)
				err := ws.Ping(pctx)
				cancel()
				if err != nil {
					select {
					case <-pingDone:
					default:
						clientGone.Store(true)
						relayEnd.Close()
					}
					return
				}
			}
		}
	}()

	err := rfb.Bridge(ctx, bridgeEnd, nil, vnc, o)
	// net.Pipe is unbuffered, so every byte the bridge wrote has been
	// read by the outgoing copy; wait for its last WebSocket write before
	// the close frame. The incoming copy ends when the WebSocket closes.
	relayEnd.Close()
	<-outDone

	cause := context.Cause(ctx)
	var pe *rfb.ProtocolError
	switch {
	case clientGone.Load():
		return 0, ""
	case errors.Is(cause, errSessionStopped):
		return statusSessionStopped, "session stopped"
	case errors.Is(cause, errShutdown):
		return websocket.StatusGoingAway, "dashboard shutting down"
	case errors.As(err, &pe):
		s.log.Info("viewer: refused a message", "name", name, "err", err)
		return statusProtocolError, pe.Error()
	}
	return s.vncGone(ctx, name, e)
}

// closeReason fits text into a close frame's 123 bytes, cut on a UTF-8
// boundary.
func closeReason(s string) string {
	if len(s) <= 123 {
		return s
	}
	s = s[:123]
	for len(s) > 0 && s[len(s)-1]&0xc0 == 0x80 {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] >= 0xc0 {
		s = s[:len(s)-1]
	}
	return s
}
