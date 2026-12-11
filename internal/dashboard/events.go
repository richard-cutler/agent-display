package dashboard

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// PathEventsWS is GET /ws/events: the events of GET /api/events over a
// WebSocket. The frontend uses it instead of SSE, because a browser
// allows only six HTTP/1.1 connections per host, and with one SSE
// stream per tab six tabs would leave no connection for anything else.
// WebSockets don't count against that limit.
//
// Each event is one text message, {"event":NAME,"data":DATA}, with the
// names and data of the SSE events (snapshot first). Every
// sseKeepalive the dashboard sends {"event":"keepalive"}, so a page can
// tell a dead connection from a quiet one. The page sends nothing; a
// data message from it closes the stream with 1008.
//
// Close codes: 4003 token missing or wrong, 4004 too many event
// streams (proto.CloseTooManyStreams), 1001 the dashboard is shutting
// down, 1008 the page fell too far behind (it reconnects and gets a new
// snapshot).
const PathEventsWS = "/ws/events"

func (s *server) serveEventsWS(w http.ResponseWriter, r *http.Request) {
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
	s.mu.Lock()
	if s.shutting {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "1")
		apiError(w, http.StatusServiceUnavailable, "the dashboard is shutting down")
		return
	}
	s.eventStreams++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.eventStreams--
		s.mu.Unlock()
	}()

	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Origin was checked above against the request's own Host.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1024)

	if !s.tokenOK(r) {
		s.refused(r, "token missing or wrong")
		ws.Close(statusForbidden, "token missing or wrong")
		return
	}
	sub, snap, ok := s.subscribe()
	if !ok {
		ws.Close(statusTooManyStreams, "too many event streams")
		return
	}
	defer s.unsubscribe(sub)

	// CloseRead answers pings and the close handshake; its context ends
	// when the page goes away or sends a data message. It doesn't derive
	// from s.ctx: CloseRead drops the connection without a close frame
	// when its context ends, and a shutdown should send 1001.
	ctx := ws.CloseRead(context.Background())
	write := func(b []byte) bool {
		wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
		defer cancel()
		return ws.Write(wctx, websocket.MessageText, b) == nil
	}
	if !write(snap.wsMessage()) {
		return
	}

	// Pings find a page that went away without closing (a crashed tab,
	// a suspended laptop).
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		t := time.NewTicker(wsPingInterval)
		defer t.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(ctx, wsPongTimeout)
				err := ws.Ping(pctx)
				cancel()
				if err != nil {
					ws.CloseNow()
					return
				}
			}
		}
	}()

	keep := time.NewTicker(sseKeepalive)
	defer keep.Stop()
	keepalive := event{name: "keepalive"}.wsMessage()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.ctx.Done():
			ws.Close(websocket.StatusGoingAway, "dashboard shutting down")
			return
		case <-sub.dropped:
			if s.ctx.Err() != nil {
				ws.Close(websocket.StatusGoingAway, "dashboard shutting down")
			} else {
				ws.Close(websocket.StatusPolicyViolation, "fell behind; reconnect")
			}
			return
		case ev := <-sub.ch:
			if !write(ev.wsMessage()) {
				return
			}
		case <-keep.C:
			if !write(keepalive) {
				return
			}
		}
	}
}
