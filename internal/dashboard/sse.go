// The event stream: subscribers, the SSE endpoint GET /api/events, and
// the formats it shares with the event WebSocket.

package dashboard

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// sseKeepalive is proto.SSEKeepalive; tests shorten it.
var sseKeepalive = proto.SSEKeepalive

// sseQueue is how many events may wait for one subscriber. A subscriber
// that falls further behind is dropped; its browser reconnects and gets
// a fresh snapshot.
const sseQueue = 256

// sseRetry asks EventSource to reconnect 1 s after the stream drops.
const sseRetry = "retry: 1000\n\n"

// sseWriteTimeout bounds one write to an SSE client.
const sseWriteTimeout = 30 * time.Second

// maxSubscribers bounds the open event streams (SSE and WebSocket)
// across all browsers. A page holds one.
const maxSubscribers = 256

// event is one event for the subscribers: its name and its data as one
// line of JSON. SSE and the event WebSocket format it differently.
type event struct {
	name string
	data []byte
}

type subscriber struct {
	ch      chan event
	dropped chan struct{}
	once    sync.Once
}

func (sub *subscriber) drop() { sub.once.Do(func() { close(sub.dropped) }) }

func newEvent(name string, v any) (event, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return event{}, false
	}
	return event{name: name, data: b}, true
}

// sse formats an event for the SSE stream. The data is JSON on a single
// line: json.Marshal escapes newlines inside strings, so program-written
// text can't end the data field or start a new event.
func (ev event) sse() []byte {
	out := make([]byte, 0, len(ev.data)+len(ev.name)+16)
	out = append(out, "event: "...)
	out = append(out, ev.name...)
	out = append(out, "\ndata: "...)
	out = append(out, ev.data...)
	return append(out, "\n\n"...)
}

// wsMessage formats an event as one text message of the event
// WebSocket: {"event":NAME,"data":DATA}. A keepalive has no data.
func (ev event) wsMessage() []byte {
	name, _ := json.Marshal(ev.name)
	out := make([]byte, 0, len(ev.data)+len(name)+20)
	out = append(out, `{"event":`...)
	out = append(out, name...)
	if ev.data != nil {
		out = append(out, `,"data":`...)
		out = append(out, ev.data...)
	}
	return append(out, '}')
}

// broadcast sends an event to every subscriber. s.mu must be held.
func (s *server) broadcast(name string, v any) {
	if len(s.subs) == 0 {
		return
	}
	ev, ok := newEvent(name, v)
	if !ok {
		return
	}
	for sub := range s.subs {
		select {
		case sub.ch <- ev:
		default:
			delete(s.subs, sub)
			sub.drop()
		}
	}
}

// subscribe adds a subscriber and returns it with the snapshot event
// that must be sent first, or false when there are maxSubscribers
// already or the dashboard is shutting down.
func (s *server) subscribe() (*subscriber, event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.subs) >= maxSubscribers || s.shutting {
		return nil, event{}, false
	}
	snap, ok := newEvent(proto.EventSnapshot, s.list())
	if !ok {
		return nil, event{}, false
	}
	sub := &subscriber{ch: make(chan event, sseQueue), dropped: make(chan struct{})}
	s.subs[sub] = struct{}{}
	return sub, snap, true
}

func (s *server) unsubscribe(sub *subscriber) {
	s.mu.Lock()
	delete(s.subs, sub)
	s.mu.Unlock()
}

// broadcastSession sends a session event for e. s.mu must be held.
func (s *server) broadcastSession(e *entry) { s.broadcast(proto.EventSession, e.api()) }

func (s *server) serveEvents(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	sub, snap, ok := s.subscribe()
	if !ok {
		w.Header().Set("Retry-After", "5")
		apiError(w, http.StatusServiceUnavailable, "too many event streams")
		return
	}
	defer s.unsubscribe(sub)
	rc := http.NewResponseController(w)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	write := func(b []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		if _, err := w.Write(b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	// The retry field shortens the browser's reconnect delay (3 s in
	// Chromium) after the dashboard restarts.
	if !write(append([]byte(sseRetry), snap.sse()...)) {
		return
	}
	t := time.NewTicker(sseKeepalive)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-sub.dropped:
			return
		case ev := <-sub.ch:
			if !write(ev.sse()) {
				return
			}
		case <-t.C:
			if !write([]byte(": keepalive\n\n")) {
				return
			}
		}
	}
}
