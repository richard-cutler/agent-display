package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// A run event for a register without argv carries [] rather than null.
func TestRunEventArgvNotNull(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	fs := e.newSession("demo")
	fs.register()
	sse := openSSE(t, d)
	sse.next(t) // snapshot
	fs.reg.Run(proto.RunInfo{ID: 3, PID: 9, StartedAt: time.Now()})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("no run event")
		default:
		}
		m := sse.next(t)
		if m.name != proto.EventRun {
			continue
		}
		if !strings.Contains(m.data, `"argv":[]`) {
			t.Errorf("run event %s", m.data)
		}
		var ev proto.APIRunEvent
		if err := json.Unmarshal([]byte(m.data), &ev); err != nil || ev.Run.ID != 3 {
			t.Errorf("run event %s %v", m.data, err)
		}
		return
	}
}

// The event stream starts with a retry field so browsers reconnect after
// 1 s rather than their default 3 s.
func TestSSERetryField(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	res, err := http.Get(d.url(proto.PathEvents))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || line != "retry: 1000\n" {
		t.Errorf("first line %q %v", line, err)
	}
}

// wsEvent is one message of the event WebSocket.
type wsEvent struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
}

// eventsConn is a client of the event WebSocket: a reader goroutine
// puts its events on ch.
type eventsConn struct {
	c  *websocket.Conn
	ch chan wsEvent
	// closed gets the close status once the stream ends.
	closed chan websocket.StatusCode
}

// dialEventsErr opens the event WebSocket and returns the dial's
// response and error to the caller.
func dialEventsErr(t *testing.T, d *dash, opts *websocket.DialOptions) (*eventsConn, *http.Response, error) {
	t.Helper()
	if opts == nil {
		opts = &websocket.DialOptions{}
	}
	if opts.HTTPHeader == nil {
		opts.HTTPHeader = http.Header{}
	}
	if _, ok := opts.HTTPHeader["Origin"]; !ok {
		opts.HTTPHeader.Set("Origin", d.origin())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, res, err := websocket.Dial(ctx, "ws://"+d.addr+PathEventsWS, opts)
	if err != nil {
		return nil, res, err
	}
	c.SetReadLimit(4 << 20)
	ec := &eventsConn{c: c, ch: make(chan wsEvent, 1000), closed: make(chan websocket.StatusCode, 1)}
	go func() {
		defer close(ec.ch)
		for {
			typ, b, err := c.Read(context.Background())
			if err != nil {
				ec.closed <- websocket.CloseStatus(err)
				return
			}
			if typ != websocket.MessageText {
				ec.closed <- -2
				return
			}
			var m wsEvent
			if err := json.Unmarshal(b, &m); err != nil {
				ec.closed <- -3
				return
			}
			ec.ch <- m
		}
	}()
	t.Cleanup(func() { c.CloseNow() })
	return ec, res, nil
}

// dialEvents is dialEventsErr for a dial that must succeed.
func dialEvents(t *testing.T, d *dash, opts *websocket.DialOptions) *eventsConn {
	t.Helper()
	ec, _, err := dialEventsErr(t, d, opts)
	if err != nil {
		t.Fatal(err)
	}
	return ec
}

// next returns the next event that isn't a keepalive.
func (ec *eventsConn) next(t *testing.T) wsEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-ec.ch:
			if !ok {
				t.Fatal("event stream ended")
			}
			if m.Event == "keepalive" {
				continue
			}
			return m
		case <-timeout:
			t.Fatal("no event")
		}
	}
}

func (ec *eventsConn) closeStatus(t *testing.T) websocket.StatusCode {
	t.Helper()
	select {
	case c := <-ec.closed:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("event stream still open")
		return 0
	}
}

// Events over a WebSocket: snapshot first, then the same events
// as SSE, with keepalives.
func TestEventsWebSocket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	fs := e.newSession("alpha")
	d := e.start()
	fs.register()

	ec := dialEvents(t, d, nil)
	m := ec.next(t)
	var snap proto.APISessionList
	if m.Event != proto.EventSnapshot || json.Unmarshal(m.Data, &snap) != nil || len(snap.Sessions) != 1 || snap.Sessions[0].Name != "alpha" {
		t.Fatalf("first message %s %s", m.Event, m.Data)
	}
	keepalive := false
	deadline := time.After(3 * time.Second)
	for !keepalive {
		select {
		case m, ok := <-ec.ch:
			if !ok {
				t.Fatal("stream ended")
			}
			keepalive = m.Event == "keepalive" && m.Data == nil
		case <-deadline:
			t.Fatal("no keepalive")
		}
	}

	fs2 := e.newSession("beta")
	fs2.register()
	for {
		m := ec.next(t)
		var s proto.APISession
		if m.Event == proto.EventSession && json.Unmarshal(m.Data, &s) == nil && s.Name == "beta" {
			break
		}
	}
	fs2.end()
	for {
		m := ec.next(t)
		var r proto.APIRemoved
		if m.Event == proto.EventRemoved && json.Unmarshal(m.Data, &r) == nil && r.Name == "beta" {
			break
		}
	}

	// A data message from the page ends the stream with 1008.
	if err := ec.c.Write(context.Background(), websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if c := ec.closeStatus(t); c != websocket.StatusPolicyViolation {
		t.Errorf("after a data message: %v", c)
	}

	// The dashboard going away closes with 1001.
	ec2 := dialEvents(t, d, nil)
	ec2.next(t)
	d.cancel()
	if c := ec2.closeStatus(t); c != websocket.StatusGoingAway {
		t.Errorf("shutdown: %v", c)
	}
}

// Many pages at once each get every event, and a page that goes away
// takes nothing from the others.
func TestEventsWebSocketMany(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Grace.Duration = time.Minute
	d := e.start()
	const n = 30
	var conns []*eventsConn
	for range n {
		ec := dialEvents(t, d, nil)
		ec.next(t)
		conns = append(conns, ec)
	}
	conns[0].c.CloseNow()
	fs := e.newSession("alpha")
	fs.register()
	var wg sync.WaitGroup
	for _, ec := range conns[1:] {
		wg.Add(1)
		go func(ec *eventsConn) {
			defer wg.Done()
			for {
				select {
				case m, ok := <-ec.ch:
					if !ok {
						t.Error("stream ended")
						return
					}
					if m.Event == proto.EventSession {
						return
					}
				case <-time.After(5 * time.Second):
					t.Error("no session event")
					return
				}
			}
		}(ec)
	}
	wg.Wait()
	// Plain API requests still answer while the streams are open.
	if r, _ := do(t, "GET", d.url(proto.PathSessions), ""); r.StatusCode != 200 {
		t.Errorf("sessions: %d", r.StatusCode)
	}
}

func TestEventsWebSocketChecks(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Grace.Duration = time.Minute
	e.cfg.Dashboard.Token = true
	d := e.start()
	tok, err := e.tokenOf()
	if err != nil {
		t.Fatal(err)
	}
	// No cookie: upgraded, then 4003.
	ec := dialEvents(t, d, nil)
	if c := ec.closeStatus(t); c != statusForbidden {
		t.Errorf("without a token: %v", c)
	}
	// The token cookie.
	hdr := http.Header{}
	hdr.Set("Cookie", cookieName(urlPort(t, d))+"="+tok)
	ec = dialEvents(t, d, &websocket.DialOptions{HTTPHeader: hdr})
	if m := ec.next(t); m.Event != proto.EventSnapshot {
		t.Errorf("with the token: %s", m.Event)
	}
	// Another origin, or none: 403 before the upgrade.
	for _, o := range []string{"http://evil.example", ""} {
		h := http.Header{}
		h.Set("Origin", o)
		if o == "" {
			h["Origin"] = nil
		}
		_, res, err := dialEventsErr(t, d, &websocket.DialOptions{HTTPHeader: h})
		if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
			t.Errorf("origin %q: %v %v", o, err, res)
		}
	}
	// POST is refused.
	if r, _ := do(t, "POST", d.url(PathEventsWS), "", withOrigin(d.origin())); r.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", r.StatusCode)
	}
}

// tokenOf reads the dashboard token from its file.
func (e *env) tokenOf() (string, error) {
	b, err := os.ReadFile(e.p.TokenFile())
	return strings.TrimSpace(string(b)), err
}

// The subscriber bound: past it, SSE answers 503 and the WebSocket
// closes with 4004; a freed slot is usable again.
func TestEventsBound(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Grace.Duration = time.Minute
	d := e.start()
	var conns []*eventsConn
	for range maxSubscribers {
		ec := dialEvents(t, d, nil)
		conns = append(conns, ec)
	}
	for _, ec := range conns {
		ec.next(t)
	}
	ec := dialEvents(t, d, nil)
	if c := ec.closeStatus(t); c != statusTooManyStreams {
		t.Errorf("past the bound: %v", c)
	}
	if r, _ := do(t, "GET", d.url(proto.PathEvents), ""); r.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("SSE past the bound: %d", r.StatusCode)
	}
	conns[0].c.Close(websocket.StatusNormalClosure, "")
	conns[0].closeStatus(t)
	eventually(t, 5*time.Second, "a free slot", func() bool {
		ec, _, err := dialEventsErr(t, d, nil)
		if err != nil {
			return false
		}
		select {
		case m := <-ec.ch:
			return m.Event == proto.EventSnapshot
		case <-time.After(2 * time.Second):
			return false
		}
	})
}

func TestSSESequence(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	sse := openSSE(t, d)
	m := sse.next(t)
	var snap proto.APISessionList
	if m.name != proto.EventSnapshot || json.Unmarshal([]byte(m.data), &snap) != nil || len(snap.Sessions) != 0 {
		t.Fatalf("first event %+v", m)
	}

	fs := e.newSession("demo")
	fs.register()
	a := sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Registered })
	if a.State != proto.StateReady || a.Width != 640 {
		t.Errorf("added %+v", a)
	}

	info := fs.info
	info.Width, info.Height = 800, 600
	fs.reg.Update(info)
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Width == 800 && s.Height == 600 })

	run := proto.RunInfo{ID: 1, Argv: []string{"xterm"}, PID: 9, StartedAt: time.Now()}
	fs.reg.Run(run)
	m = sse.next(t)
	var re proto.APIRunEvent
	if m.name != proto.EventRun || json.Unmarshal([]byte(m.data), &re) != nil || re.Name != "demo" || re.Run.ID != 1 {
		t.Fatalf("run event %+v", m)
	}
	code := 0
	ended := time.Now()
	run.EndedAt, run.ExitCode = &ended, &code
	fs.reg.Run(run)
	m = sse.next(t)
	if m.name != proto.EventRun || !strings.Contains(m.data, `"exit_code":0`) {
		t.Fatalf("run end event %+v", m)
	}
	var det proto.APISessionDetail
	getJSON(t, d.url(proto.PathSessions+"/demo"), &det)
	if len(det.Runs) != 1 || det.Runs[0].ExitCode == nil {
		t.Errorf("runs %+v", det.Runs)
	}

	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, c)
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Viewers == 1 })
	rc.click(1, 1)
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.HumanActive })
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return !s.HumanActive })
	c.CloseNow()
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Viewers == 0 })

	fs.end()
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.State == proto.StateStopping })
	for {
		m := sse.next(t)
		if m.name == proto.EventRemoved {
			var r proto.APIRemoved
			if json.Unmarshal([]byte(m.data), &r) != nil || r.Name != "demo" {
				t.Fatalf("removed %+v", m)
			}
			break
		}
	}
	// Keepalive comments (every 200 ms in these tests).
	deadline := time.After(2 * time.Second)
	for {
		select {
		case m := <-sse.ch:
			if m.name == ":" {
				return
			}
		case <-deadline:
			t.Fatal("no keepalive")
		}
	}
}
