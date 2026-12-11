package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// fixture is a proxy serving the fake browser on loopback TCP.
type fixture struct {
	p    *Proxy
	a    *Attachment
	b    *Browser
	addr string // 127.0.0.1:port
}

// base is the HTTP base URL with the token.
func (f *fixture) base() string { return "http://" + f.addr + "/" + f.p.Token() }

// wsURL is the browser endpoint.
func (f *fixture) wsURL() string { return "ws://" + f.addr + "/" + f.p.Token() + "/devtools/browser" }

func startFake(t *testing.T) *Browser {
	t.Helper()
	b, err := NewBrowser(BrowserOptions{Path: os.Args[0], ProfileDir: t.TempDir(),
		Env: append(os.Environ(), fakeEnv+"=1")})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.Cmd.Process.Kill()
		b.Cmd.Wait()
	})
	return b
}

func newFixture(t *testing.T, o Options) *fixture {
	t.Helper()
	p, err := NewProxy(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	b := startFake(t)
	r, w := b.Pipe()
	a, err := p.Attach(context.Background(), r, w)
	if err != nil {
		t.Fatal(err)
	}
	l, err := ListenLoopback(0)
	if err != nil {
		t.Fatal(err)
	}
	go p.Serve(l)
	return &fixture{p: p, a: a, b: b, addr: l.Addr().String()}
}

func get(t *testing.T, url string, hdr http.Header) (int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(req.Header, hdr)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func dial(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	c.SetReadLimit(-1)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

// dialStatus dials and returns the HTTP status of a refused handshake.
func dialStatus(t *testing.T, url string, hdr http.Header) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: hdr})
	if err == nil {
		c.CloseNow()
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	return resp.StatusCode
}

type msg struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	SessionID *string         `json:"sessionId"`
	Result    json.RawMessage `json:"result"`
	Params    json.RawMessage `json:"params"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func send(t *testing.T, c *websocket.Conn, id int64, method string, params any, session string) {
	t.Helper()
	m := map[string]any{"id": id, "method": method}
	if params != nil {
		m["params"] = params
	}
	if session != "" {
		m["sessionId"] = session
	}
	b := marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func recv(t *testing.T, c *websocket.Conn) msg {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m msg
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return m
}

// recvReply skips events until the reply with id.
func recvReply(t *testing.T, c *websocket.Conn, id int64) msg {
	t.Helper()
	for {
		m := recv(t, c)
		if m.Method == "" && m.ID == id {
			return m
		}
		if m.Method == "" {
			t.Fatalf("reply %d while waiting for %d", m.ID, id)
		}
	}
}

// closeStatus reads until the connection closes and returns the code.
func closeStatus(t *testing.T, c *websocket.Conn) (websocket.StatusCode, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, _, err := c.Read(ctx)
		if err != nil {
			ce, _ := errors.AsType[websocket.CloseError](err)
			return websocket.CloseStatus(err), ce.Reason
		}
	}
}

// echoSession sends Test.echo and returns the browser session it ran on.
func echoSession(t *testing.T, c *websocket.Conn, id int64, session string) string {
	t.Helper()
	send(t, c, id, "Test.echo", map[string]int{"x": 1}, session)
	m := recvReply(t, c, id)
	if m.Error != nil {
		t.Fatalf("echo: %s", m.Error.Message)
	}
	var r struct {
		SessionID string `json:"sessionId"`
	}
	json.Unmarshal(m.Result, &r)
	return r.SessionID
}

func TestTokenRequired(t *testing.T) {
	f := newFixture(t, Options{})
	wrong := strings.Repeat("0", 32)
	for _, path := range []string{"/", "/json/version", "/json/list", "/devtools/browser", "/devtools/page/T1",
		"/" + wrong + "/json/version", "/" + wrong + "/devtools/browser", "/" + f.p.Token(),
		"/" + f.p.Token() + "x/json/version", "/" + f.p.Token()[:31] + "/json/version",
		"/" + f.p.Token() + "/", "/" + f.p.Token() + "/json/new", "/" + f.p.Token() + "/devtools/page/a.b"} {
		if code, _ := get(t, "http://"+f.addr+path, nil); code != http.StatusNotFound {
			t.Errorf("GET %s: %d", path, code)
		}
	}
	for _, path := range []string{"/devtools/browser", "/" + wrong + "/devtools/browser", "/" + wrong + "/devtools/page/T1"} {
		if code := dialStatus(t, "ws://"+f.addr+path, nil); code != http.StatusNotFound {
			t.Errorf("dial %s: %d", path, code)
		}
	}
	if code, _ := get(t, f.base()+"/json/version", nil); code != http.StatusOK {
		t.Errorf("with the token: %d", code)
	}
	if code, _ := get(t, f.base()+"/devtools/browser", nil); code != http.StatusBadRequest {
		t.Errorf("plain GET of the WebSocket endpoint: %d", code)
	}
}

func TestOriginRefused(t *testing.T) {
	f := newFixture(t, Options{})
	for _, origin := range []string{"http://" + f.addr, "http://evil.example", "null"} {
		hdr := http.Header{"Origin": {origin}}
		if code, _ := get(t, f.base()+"/json/version", hdr); code != http.StatusForbidden {
			t.Errorf("json/version with Origin %s: %d", origin, code)
		}
		if code := dialStatus(t, f.wsURL(), hdr); code != http.StatusForbidden {
			t.Errorf("WebSocket with Origin %s: %d", origin, code)
		}
	}
	// Refused before the token is looked at.
	if code, _ := get(t, "http://"+f.addr+"/nope", http.Header{"Origin": {"x"}}); code != http.StatusForbidden {
		t.Errorf("no token, with Origin: %d", code)
	}
}

func TestVersion(t *testing.T) {
	f := newFixture(t, Options{})
	for _, path := range []string{"/json/version", "/json/version/"} {
		code, body := get(t, f.base()+path, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		var v map[string]string
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"Browser": "FakeChrome/1.0", "Protocol-Version": "1.3", "webSocketDebuggerUrl": f.wsURL()}
		if len(v) != len(want) {
			t.Errorf("fields %v", v)
		}
		for k, w := range want {
			if v[k] != w {
				t.Errorf("%s = %q, want %q", k, v[k], w)
			}
		}
	}
	if f.a.Browser() != "FakeChrome/1.0" {
		t.Errorf("Browser() %q", f.a.Browser())
	}
	if s := f.p.Status(); !s.Attached || s.Browser != "FakeChrome/1.0" || s.Clients != 0 {
		t.Errorf("status %+v", s)
	}
	// The URL works.
	c := dial(t, f.wsURL())
	echoSession(t, c, 1, "")
	if s := f.p.Status(); s.Clients != 1 {
		t.Errorf("clients %d", s.Clients)
	}
}

func TestUnixSocket(t *testing.T) {
	f := newFixture(t, Options{})
	sock := filepath.Join(testutil.ShortTempDir(t), "cdp.sock")
	l, err := ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	go f.p.Serve(l)
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode: %v %v", fi.Mode(), err)
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	resp, err := hc.Get("http://cdp/" + f.p.Token() + "/json/version")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]string
	json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if want := "ws://cdp/" + f.p.Token() + "/devtools/browser"; v["webSocketDebuggerUrl"] != want {
		t.Errorf("url %q, want %q", v["webSocketDebuggerUrl"], want)
	}
	resp, err = hc.Get("http://cdp/json/version")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no token over the socket: %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://cdp/"+f.p.Token()+"/devtools/browser", &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	echoSession(t, c, 1, "")
}

func TestListenUnixRefusesOtherFiles(t *testing.T) {
	dir := testutil.ShortTempDir(t)
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := ListenUnix(file); err == nil {
		t.Error("replaced a regular file")
	}
	// A stale socket is replaced.
	sock := filepath.Join(dir, "s")
	l, err := ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	l.(*peerListener).Listener.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	l, err = ListenUnix(sock)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	l.Close()
}

func TestRoundTrip(t *testing.T) {
	f := newFixture(t, Options{})
	c := dial(t, f.wsURL())
	send(t, c, 7, "Test.echo", map[string]string{"a": "<b>&"}, "")
	m := recv(t, c)
	if m.ID != 7 || m.SessionID != nil || m.Error != nil {
		t.Fatalf("reply %+v", m)
	}
	var r struct {
		SessionID string          `json:"sessionId"`
		Params    json.RawMessage `json:"params"`
	}
	json.Unmarshal(m.Result, &r)
	if !strings.HasPrefix(r.SessionID, "browser-") || string(r.Params) != `{"a":"<b>&"}` {
		t.Errorf("result %s", m.Result)
	}
	// An error reply keeps the client's id.
	send(t, c, 8, "No.such", nil, "")
	if m := recv(t, c); m.ID != 8 || m.Error == nil || m.Error.Code != -32601 {
		t.Errorf("error reply %+v", m)
	}
	// A large message crosses the pipe in both directions.
	big := strings.Repeat("x", 3<<20)
	send(t, c, 9, "Test.echo", map[string]string{"big": big}, "")
	m = recv(t, c)
	json.Unmarshal(m.Result, &r)
	if m.ID != 9 || len(r.Params) != len(big)+len(`{"big":""}`) {
		t.Errorf("big echo: id %d, %d bytes", m.ID, len(r.Params))
	}
}

func TestMultiplex(t *testing.T) {
	f := newFixture(t, Options{})
	a := dial(t, f.wsURL())
	b := dial(t, f.wsURL())
	// Both use id 1 and get their own replies on their own sessions.
	send(t, a, 1, "Test.echo", nil, "")
	send(t, b, 1, "Test.echo", nil, "")
	sa, sb := echoSessionOf(t, recvReply(t, a, 1)), echoSessionOf(t, recvReply(t, b, 1))
	if sa == sb || sa == "" || sb == "" {
		t.Fatalf("sessions %q and %q", sa, sb)
	}

	// A attaches to the page and owns the child session.
	send(t, a, 2, "Target.attachToTarget", map[string]any{"targetId": "T1", "flatten": true}, "")
	ev := recv(t, a)
	if ev.Method != "Target.attachedToTarget" || ev.SessionID != nil {
		t.Fatalf("event %+v", ev)
	}
	m := recvReply(t, a, 2)
	var res struct {
		SessionID string `json:"sessionId"`
	}
	json.Unmarshal(m.Result, &res)
	page := res.SessionID
	if page == "" {
		t.Fatalf("attach reply %s", m.Result)
	}
	send(t, a, 3, "Test.echo", nil, page)
	if m := recvReply(t, a, 3); m.SessionID == nil || *m.SessionID != page || echoSessionOf(t, m) != page {
		t.Errorf("echo on the page session: %+v", m)
	}

	// B is refused A's session, in the envelope and in params.
	send(t, b, 2, "Test.echo", nil, page)
	if m := recvReply(t, b, 2); m.Error == nil || m.Error.Code != -32001 || m.Error.Message != "Session with given id not found." {
		t.Errorf("B on A's session: %+v", m)
	}
	send(t, b, 3, "Target.detachFromTarget", map[string]string{"sessionId": page}, "")
	if m := recvReply(t, b, 3); m.Error == nil || m.Error.Code != -32001 {
		t.Errorf("B detaching A's session: %+v", m)
	}
	send(t, b, 4, "Target.sendMessageToTarget", map[string]string{"sessionId": sa, "message": "{}"}, "")
	if m := recvReply(t, b, 4); m.Error == nil || m.Error.Code != -32001 {
		t.Errorf("B sending to A's root session: %+v", m)
	}

	// Events on A's child session go to A only, with the session; events on
	// a root session arrive without it; events on no session are dropped.
	send(t, a, 4, "Test.emit", map[string]string{"method": "Page.loadEventFired"}, page)
	if ev := recv(t, a); ev.Method != "Page.loadEventFired" || ev.SessionID == nil || *ev.SessionID != page {
		t.Errorf("child event %+v", ev)
	}
	recvReply(t, a, 4)
	send(t, b, 5, "Test.emit", map[string]any{"method": "Target.targetCreated"}, "")
	if ev := recv(t, b); ev.Method != "Target.targetCreated" || ev.SessionID != nil {
		t.Errorf("root event %+v", ev)
	}
	recvReply(t, b, 5)
	send(t, b, 6, "Test.emit", map[string]any{"method": "Lost.event", "noSession": true}, "")
	send(t, b, 7, "Test.emit", map[string]any{"method": "Other.event", "sessionId": "unknown-session"}, "")
	// B's next messages are its own replies: nothing of A's, nothing lost.
	recvReply(t, b, 6)
	recvReply(t, b, 7)
	if s := echoSessionOf(t, func() msg { send(t, b, 8, "Test.echo", nil, ""); return recvReply(t, b, 8) }()); s != sb {
		t.Errorf("B's session changed to %q", s)
	}

	// Closing A detaches its sessions, child first, and forgets them.
	a.Close(websocket.StatusNormalClosure, "")
	testutil.Eventually(t, 5*time.Second, 20*time.Millisecond, "A's sessions detached", func() bool {
		send(t, b, 9, "Test.detached", nil, "")
		m := recvReply(t, b, 9)
		var r struct {
			Sessions []string `json:"sessions"`
		}
		json.Unmarshal(m.Result, &r)
		return slices.Equal(r.Sessions, []string{page, sa})
	})
	f.p.mu.Lock()
	_, pageKnown := f.p.sessions[page]
	_, rootKnown := f.p.sessions[sa]
	f.p.mu.Unlock()
	if pageKnown || rootKnown {
		t.Error("A's sessions are still routed")
	}
}

func echoSessionOf(t *testing.T, m msg) string {
	t.Helper()
	var r struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(m.Result, &r); err != nil {
		t.Fatalf("echo result %s", m.Result)
	}
	return r.SessionID
}

func TestPageEndpoint(t *testing.T) {
	f := newFixture(t, Options{})
	code, body := get(t, f.base()+"/json/list", nil)
	if code != http.StatusOK {
		t.Fatalf("json/list: %d %s", code, body)
	}
	var list []map[string]string
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	want := "ws://" + f.addr + "/" + f.p.Token() + "/devtools/page/T1"
	if len(list) != 1 || list[0]["id"] != "T1" || list[0]["type"] != "page" || list[0]["webSocketDebuggerUrl"] != want {
		t.Fatalf("list %v", list)
	}
	c := dial(t, want)
	page := echoSession(t, c, 1, "")
	if !strings.HasPrefix(page, "page-") {
		t.Errorf("page client's session %q", page)
	}
	if code := dialStatus(t, "ws://"+f.addr+"/"+f.p.Token()+"/devtools/page/NOPE", nil); code != http.StatusNotFound {
		t.Errorf("unknown target: %d", code)
	}
	// The tab closing ends the page client.
	b := dial(t, f.wsURL())
	send(t, b, 1, "Test.closeTarget", map[string]string{"sessionId": page}, "")
	recvReply(t, b, 1)
	if code, _ := closeStatus(t, c); code != websocket.StatusGoingAway {
		t.Errorf("page client closed with %d", code)
	}
}

func TestClientLimit(t *testing.T) {
	f := newFixture(t, Options{MaxClients: 2})
	c1 := dial(t, f.wsURL())
	dial(t, f.wsURL())
	if code := dialStatus(t, f.wsURL(), nil); code != http.StatusConflict {
		t.Errorf("third client: %d", code)
	}
	c1.Close(websocket.StatusNormalClosure, "")
	testutil.Eventually(t, 5*time.Second, 20*time.Millisecond, "a free slot", func() bool {
		return dialStatus(t, f.wsURL(), nil) == http.StatusSwitchingProtocols
	})
	if _, err := NewProxy(Options{MaxClients: -1}); err == nil {
		t.Error("negative limit accepted")
	}
	if _, err := NewProxy(Options{Token: "short"}); err == nil {
		t.Error("bad token accepted")
	}
	if p, err := NewProxy(Options{Token: strings.Repeat("ab", 16)}); err != nil || p.Token() != strings.Repeat("ab", 16) {
		t.Errorf("given token: %v", err)
	}
	if p, _ := NewProxy(Options{}); p.maxClients != DefaultMaxClients || !validToken(p.Token()) {
		t.Errorf("defaults: %d %q", p.maxClients, p.Token())
	}
}

func TestMalformedClientMessages(t *testing.T) {
	f := newFixture(t, Options{})
	for _, tc := range []struct{ msg, reason string }{
		{`not json`, "a CDP message must be a JSON object"},
		{`[1,2]`, "a CDP message must be a JSON object"},
		{`null`, "a CDP message must be a JSON object"},
		{`{"method":"Test.echo"}`, "a CDP command needs an integer id"},
		{`{"id":"1","method":"Test.echo"}`, "a CDP command needs an integer id"},
		{`{"id":1.5,"method":"Test.echo"}`, "a CDP command needs an integer id"},
		{`{"id":1}`, "a CDP command needs a method"},
		{`{"id":1,"method":""}`, "a CDP command needs a method"},
		{`{"id":1,"method":"Test.echo","sessionId":5}`, "sessionId must be a string"},
		{`{"id":1,"method":"Target.detachFromTarget","params":{"sessionId":1}}`, "params must be an object with a string sessionId"},
	} {
		c := dial(t, f.wsURL())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c.Write(ctx, websocket.MessageText, []byte(tc.msg))
		cancel()
		code, reason := closeStatus(t, c)
		if code != websocket.StatusProtocolError || reason != tc.reason {
			t.Errorf("%s: closed with %d %q", tc.msg, code, reason)
		}
	}
	// The proxy still works.
	echoSession(t, dial(t, f.wsURL()), 1, "")
}

func TestMalformedBrowserFrame(t *testing.T) {
	f := newFixture(t, Options{})
	c := dial(t, f.wsURL())
	send(t, c, 1, "Test.garbage", nil, "")
	if m := recv(t, c); m.ID != 1 {
		t.Errorf("after a bad frame: %+v", m)
	}
	echoSession(t, c, 2, "")
}

func TestBrowserExit(t *testing.T) {
	f := newFixture(t, Options{})
	c1 := dial(t, f.wsURL())
	c2 := dial(t, f.wsURL())
	send(t, c1, 1, "Test.exit", nil, "")
	for _, c := range []*websocket.Conn{c1, c2} {
		if code, reason := closeStatus(t, c); code != websocket.StatusGoingAway || reason != "the browser exited" {
			t.Errorf("closed with %d %q", code, reason)
		}
	}
	select {
	case <-f.a.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("attachment not done")
	}
	if err := f.a.Err(); err != nil {
		t.Errorf("Err %v", err)
	}
	if code, body := get(t, f.base()+"/json/version", nil); code != http.StatusServiceUnavailable || !strings.Contains(body, noBrowser) {
		t.Errorf("json/version without a browser: %d %s", code, body)
	}
	if code := dialStatus(t, f.wsURL(), nil); code != http.StatusServiceUnavailable {
		t.Errorf("dial without a browser: %d", code)
	}
	if s := f.p.Status(); s.Attached {
		t.Errorf("status %+v", s)
	}

	// Another browser can be attached, on the same endpoint and token.
	b := startFake(t)
	r, w := b.Pipe()
	a, err := f.p.Attach(context.Background(), r, w)
	if err != nil {
		t.Fatal(err)
	}
	echoSession(t, dial(t, f.wsURL()), 1, "")
	// But not a third while that one runs.
	b3 := startFake(t)
	r3, w3 := b3.Pipe()
	if _, err := f.p.Attach(context.Background(), r3, w3); err == nil {
		t.Error("second browser attached")
	}
	b3.Close()
	a.Detach()
	<-a.Done()
}

func TestAttachFailures(t *testing.T) {
	p, err := NewProxy(Options{})
	if err != nil {
		t.Fatal(err)
	}
	// A pipe that ends before Browser.getVersion is answered.
	r, w := io.Pipe()
	r2, w2 := io.Pipe()
	go func(r *io.PipeReader, w2 *io.PipeWriter) {
		io.Copy(io.Discard, r)
		w2.Close()
	}(r, w2)
	w.CloseWithError(nil)
	if _, err := p.Attach(context.Background(), r2, w); err == nil {
		t.Error("attached a dead pipe")
	}
	// A browser that doesn't answer in time.
	r, w = io.Pipe()
	r2, w2 = io.Pipe()
	go io.Copy(io.Discard, r)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.Attach(ctx, r2, w); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Errorf("silent browser: %v", err)
	}
	w2.Close()
	p.Close()
	if _, err := p.Attach(context.Background(), r2, w); err == nil {
		t.Error("attached to a closed proxy")
	}
}

func TestInfo(t *testing.T) {
	tok := strings.Repeat("0f", 16)
	info := NewInfo(tok, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9223}, "/run/x/cdp.sock")
	want := Info{Port: 9223, Token: tok, URL: "ws://127.0.0.1:9223/" + tok + "/devtools/browser",
		HTTP: "http://127.0.0.1:9223/" + tok, Socket: "/run/x/cdp.sock"}
	if info != want {
		t.Errorf("info %+v", info)
	}
	if info := NewInfo(tok, nil, "/s"); info.URL != "" || info.Port != 0 || info.Socket != "/s" {
		t.Errorf("socket only %+v", info)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, InfoFile)
	os.WriteFile(path, []byte("old"), 0o644)
	if err := WriteInfo(path, info); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if got, err := ReadInfo(path); err != nil || got != info {
		t.Errorf("read %+v %v", got, err)
	}
	link := filepath.Join(dir, "link")
	os.Symlink(path, link)
	if err := WriteInfo(link, info); err == nil {
		t.Error("wrote through a symlink")
	}
	if _, err := ReadInfo(link); err == nil {
		t.Error("read through a symlink")
	}
	os.WriteFile(path, []byte(`{"token":"x"}`), 0o600)
	if _, err := ReadInfo(path); err == nil {
		t.Error("bad token read")
	}
	os.WriteFile(path, make([]byte, maxInfoFile+1), 0o600)
	if _, err := ReadInfo(path); err == nil {
		t.Error("oversized file read")
	}
}
