package dashboard

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/png"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb"
)

func wantError(t *testing.T, res *http.Response, body []byte, status int) {
	t.Helper()
	if res.StatusCode != status {
		t.Fatalf("status %d, want %d: %s", res.StatusCode, status, body)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("error Content-Type %q", ct)
	}
	var e proto.APIError
	if err := json.Unmarshal(body, &e); err != nil || e.Error == "" {
		t.Errorf("error body %q", body)
	}
}

func TestCSPAndHeaders(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	const want = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	for _, p := range []string{"/", "/assets/app-abc.js", proto.PathInfo, proto.PathSessions, "/nope"} {
		res, _ := do(t, "GET", d.url(p), "")
		if got := res.Header.Get("Content-Security-Policy"); got != want {
			t.Errorf("%s: CSP %q", p, got)
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" || res.Header.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: headers %v", p, res.Header)
		}
	}
	// Refusals carry it too.
	res, _ := do(t, "GET", d.url("/"), "", withHost("evil.example"))
	if res.Header.Get("Content-Security-Policy") != want {
		t.Error("no CSP on a refused request")
	}
}

func TestStatic(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	res, b := do(t, "GET", d.url("/"), "")
	if res.StatusCode != 200 || !strings.Contains(string(b), "agent-display") || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /: %d %q %v", res.StatusCode, b, res.Header)
	}
	if res.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("index Cache-Control %q", res.Header.Get("Cache-Control"))
	}
	res, b = do(t, "GET", d.url("/assets/app-abc.js"), "")
	if res.StatusCode != 200 || string(b) != "console.log(1)" || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("asset: %d %q %v", res.StatusCode, b, res.Header)
	}
	for _, p := range []string{"/missing.js", "/assets/", "/assets", "/../etc/passwd", "/assets/../index.html"} {
		res, b := do(t, "GET", d.url(p), "")
		if res.StatusCode != 404 && res.StatusCode != 301 {
			t.Errorf("%s: %d %s", p, res.StatusCode, b)
		}
	}
	res, b = do(t, "POST", d.url("/"), "", withOrigin(d.origin()))
	wantError(t, res, b, 405)

	// Without a build, / is 503.
	e2 := newEnv(t)
	d2 := e2.start(func(o *Options) { o.assets = fstest.MapFS{} })
	res, b = do(t, "GET", d2.url("/"), "")
	wantError(t, res, b, 503)
}

// Top-level files of the embedded frontend other than index.html (the
// favicon, the license notices) are served with their content type, the
// security headers and no-cache, without a token, and under the Host
// check like every other response.
func TestStaticTopLevelFiles(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Token = true
	assets := fstest.MapFS{
		"index.html":               {Data: []byte("<!doctype html>")},
		"favicon.svg":              {Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)},
		"THIRD-PARTY-LICENSES.txt": {Data: []byte("licenses\n")},
	}
	d := e.start(func(o *Options) { o.assets = assets })
	for name, ctype := range map[string]string{"favicon.svg": "image/svg+xml", "THIRD-PARTY-LICENSES.txt": "text/plain; charset=utf-8"} {
		res, b := do(t, "GET", d.url("/"+name), "")
		if res.StatusCode != 200 || string(b) != string(assets[name].Data) {
			t.Errorf("%s: %d %q", name, res.StatusCode, b)
		}
		if got := res.Header.Get("Content-Type"); got != ctype {
			t.Errorf("%s: Content-Type %q, want %q", name, got, ctype)
		}
		if got := res.Header.Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s: Cache-Control %q", name, got)
		}
		if res.Header.Get("Content-Security-Policy") != CSP || res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", name, res.Header)
		}
		res, b = do(t, "GET", d.url("/"+name), "", withHost("evil.example"))
		wantError(t, res, b, 403)
	}
}

// web/e2e/mock/server.ts sends a hand copy of the CSP, so the browser
// tests run under the policy the dashboard sends. This fails when the
// two differ.
func TestCSPMatchesE2EMock(t *testing.T) {
	const mock = "../../web/e2e/mock/server.ts"
	b, err := os.ReadFile(mock)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("%s is missing, so its copy of the CSP can't be compared", mock)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"`+CSP+`"`) {
		t.Errorf("%s does not contain the CSP as one string literal:\n%q", mock, CSP)
	}
}

func TestInfo(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.MaxLiveTiles = 4
	d := e.start()
	var info proto.APIInfo
	getJSON(t, d.url(proto.PathInfo), &info)
	if info.TokenRequired || info.MaxLiveTiles != 4 || info.HumanIdleMS != 1000 || info.Version == "" {
		t.Errorf("info %+v", info)
	}
	res, b := do(t, "POST", d.url(proto.PathInfo), "{}", withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 405)
	res, b = do(t, "POST", d.url(proto.PathToken), `{"token":"x"}`, withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 404)
}

func TestHostCheck(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.AllowedHosts = []string{"desk.lan"}
	d := e.start()
	_, port, _ := net.SplitHostPort(d.addr)
	for host, ok := range map[string]bool{
		"127.0.0.1:" + port:      true,
		"localhost:" + port:      true,
		"LOCALHOST:" + port:      true,
		"[::1]:" + port:          true,
		"desk.lan:" + port:       true,
		"desk.lan":               true,
		"127.0.0.1":              false,
		"localhost:1":            false,
		"evil.example:" + port:   false,
		"evil.example":           false,
		"localhost.evil:" + port: false,
		"127.0.0.2:" + port:      false,
		"[::1]":                  false,
	} {
		for _, p := range []string{"/", proto.PathSessions, proto.PathWS + "x"} {
			res, b := do(t, "GET", d.url(p), "", withHost(host))
			if ok && strings.Contains(string(b), "unknown host") {
				t.Errorf("host %q %s refused: %s", host, p, b)
			}
			if !ok && (res.StatusCode != 403 || !strings.Contains(string(b), "unknown host")) {
				t.Errorf("host %q %s: %d %s", host, p, res.StatusCode, b)
			}
		}
	}
}

func TestOriginOnPost(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	u := d.url(proto.PathSessions + "/demo/focus")
	body := `{"id":"0x1"}`
	_, port, _ := net.SplitHostPort(d.addr)
	for _, o := range []string{"", "null", "http://evil.example", "http://127.0.0.1:1", "http://localhost:" + port,
		d.origin() + "/path", d.origin() + "?q", "ftp://" + d.addr, "http://user@" + d.addr} {
		opts := []reqOpt{withJSON()}
		if o != "" {
			opts = append(opts, withOrigin(o))
		}
		res, b := do(t, "POST", u, body, opts...)
		wantError(t, res, b, 403)
	}
	// Two Origin headers.
	res, b := do(t, "POST", u, body, withJSON(), func(r *http.Request) {
		r.Header.Add("Origin", d.origin())
		r.Header.Add("Origin", d.origin())
	})
	wantError(t, res, b, 403)
	// The dashboard's own origin, also with a trailing slash.
	for _, o := range []string{d.origin(), d.origin() + "/"} {
		res, b = do(t, "POST", u, body, withJSON(), withOrigin(o))
		if res.StatusCode != 200 {
			t.Errorf("origin %q: %d %s", o, res.StatusCode, b)
		}
	}
	// localhost:<port> is fine when that is the Host the page used.
	res, b = do(t, "POST", u, body, withJSON(), withOrigin("http://localhost:"+port), withHost("localhost:"+port))
	if res.StatusCode != 200 {
		t.Errorf("localhost origin: %d %s", res.StatusCode, b)
	}
	if res, b := do(t, "POST", d.url(proto.PathSessions+"/demo/stop"), "{}", withJSON()); res.StatusCode != 403 {
		t.Errorf("stop without Origin: %d %s", res.StatusCode, b)
	}
	select {
	case <-fs.stops:
		t.Error("a refused stop reached the session")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSessionRoutes(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.windows = []proto.Window{{ID: "0x1", Title: "Terminal", Class: "xterm", PID: 5, Width: 100, Height: 50, Focused: true}}
	d := e.start()
	start := time.Now().UTC().Truncate(time.Second)
	fs.register(proto.RunInfo{ID: 1, Argv: []string{"xterm"}, PID: 7, Detached: true, StartedAt: start})

	var l proto.APISessionList
	getJSON(t, d.url(proto.PathSessions), &l)
	if len(l.Sessions) != 1 {
		t.Fatalf("sessions %+v", l)
	}
	s := l.Sessions[0]
	if s.Name != "demo" || !s.Registered || s.Owner.Exe != "/usr/bin/agent" || s.Width != 640 || s.State != proto.StateReady || s.Cwd != "/home/user/project" {
		t.Errorf("session %+v", s)
	}

	var det proto.APISessionDetail
	getJSON(t, d.url(proto.PathSessions+"/demo"), &det)
	if det.Name != "demo" || len(det.Runs) != 1 || det.Runs[0].Argv[0] != "xterm" || len(det.Owner.Cmdline) != 2 {
		t.Errorf("detail %+v", det)
	}

	var ws proto.APIWindows
	getJSON(t, d.url(proto.PathSessions+"/demo/windows"), &ws)
	if len(ws.Windows) != 1 || ws.Windows[0].Title != "Terminal" {
		t.Errorf("windows %+v", ws)
	}

	post := func(path, body string, opts ...reqOpt) (*http.Response, []byte) {
		return do(t, "POST", d.url(proto.PathSessions+"/demo/"+path), body, append([]reqOpt{withOrigin(d.origin()), withJSON()}, opts...)...)
	}
	res, b := post("focus", `{"id":"0x1"}`)
	if res.StatusCode != 200 || strings.TrimSpace(string(b)) != "{}" {
		t.Errorf("focus: %d %s", res.StatusCode, b)
	}
	res, b = post("focus", `{"id":"nope"}`)
	wantError(t, res, b, 400)
	res, b = post("focus", `{"id":"0x1","extra":1}`)
	wantError(t, res, b, 400)
	res, b = post("focus", `{"id":"0x1"}`, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") })
	wantError(t, res, b, 400)
	res, b = post("focus", `{"id":"0xdead"}`)
	wantError(t, res, b, 502)
	if strings.Contains(strings.TrimSpace(string(b)), `\n`) {
		t.Errorf("focus error has several lines: %s", b)
	}
	res, b = post("focus", `{"id":"0xbad"}`)
	wantError(t, res, b, 404)
	if !strings.Contains(string(b), "no window with id 0xbad") {
		t.Errorf("focus on a missing window: %s", b)
	}
	res, b = post("focus", `{"id":"`+strings.Repeat("1", proto.MaxAPIBody)+`"}`)
	wantError(t, res, b, 413)

	// Stop goes over the registration.
	res, b = post("stop", `{}`)
	if res.StatusCode != 202 {
		t.Fatalf("stop: %d %s", res.StatusCode, b)
	}
	select {
	case <-fs.stops:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not reach the session")
	}
	for _, op := range fs.callOps() {
		if op == proto.OpStop {
			t.Error("stop went to the control socket although the session is registered")
		}
	}

	// Wrong methods.
	for _, c := range []struct{ method, path string }{
		{"POST", proto.PathSessions}, {"POST", proto.PathSessions + "/demo"}, {"POST", proto.PathSessions + "/demo/windows"},
		{"GET", proto.PathSessions + "/demo/focus"}, {"GET", proto.PathSessions + "/demo/stop"},
		{"POST", proto.PathSessions + "/demo/screenshot"}, {"POST", proto.PathEvents},
	} {
		res, b := do(t, c.method, d.url(c.path), "{}", withOrigin(d.origin()), withJSON())
		wantError(t, res, b, 405)
		if res.Header.Get("Allow") == "" {
			t.Errorf("%s %s: no Allow", c.method, c.path)
		}
	}

	// Unknown sessions and paths.
	for _, p := range []string{"/nope", "/NOPE", "/-bad", "/demo/nope", "/" + strings.Repeat("a", 40)} {
		res, b := do(t, "GET", d.url(proto.PathSessions+p), "")
		wantError(t, res, b, 404)
	}
	res, b = do(t, "POST", d.url(proto.PathSessions+"/nope/stop"), "{}", withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 404)
	res, b = do(t, "GET", d.url("/api/nope"), "")
	wantError(t, res, b, 404)
}

// A session the dashboard knows only from the scan is stopped over its
// control socket; when the session doesn't answer, windows is 502.
func TestRoutesUnregistered(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("scanned")
	d := e.start()
	s := sessionsOf(t, d)["scanned"]
	if s.Name == "" || s.Registered {
		t.Fatalf("scanned session %+v", s)
	}
	res, b := do(t, "POST", d.url(proto.PathSessions+"/scanned/stop"), "", withOrigin(d.origin()))
	if res.StatusCode != 202 {
		t.Fatalf("stop: %d %s", res.StatusCode, b)
	}
	select {
	case <-fs.stops:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not reach the control socket")
	}
	fs.cancel() // the control socket closes
	eventually(t, 5*time.Second, "control socket gone", func() bool {
		_, err := net.Dial("unix", e.p.ControlSock("scanned"))
		return err != nil
	})
	res, b = do(t, "GET", d.url(proto.PathSessions+"/scanned/windows"), "")
	wantError(t, res, b, 502)
	res, b = do(t, "POST", d.url(proto.PathSessions+"/scanned/stop"), "", withOrigin(d.origin()))
	wantError(t, res, b, 502)
}

func TestScreenshot(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.vnc.SetColour(10, 200, 30)
	d := e.start()
	fs.register()
	res, b := do(t, "GET", d.url(proto.PathSessions+"/demo/screenshot"), "")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("screenshot: %d %v %s", res.StatusCode, res.Header, b)
	}
	if res.Header.Get(proto.ScreenshotHeaderWidth) != "64" || res.Header.Get(proto.ScreenshotHeaderHeight) != "48" {
		t.Errorf("size headers %v", res.Header)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 64 {
		t.Errorf("width %d", img.Bounds().Dx())
	}
	if r, g, bl, _ := img.At(3, 3).RGBA(); r>>8 != 10 || g>>8 != 200 || bl>>8 != 30 {
		t.Errorf("pixel %d %d %d", r>>8, g>>8, bl>>8)
	}
	res, b = do(t, "GET", d.url(proto.PathSessions+"/demo/screenshot?max_width=32"), "")
	if res.StatusCode != 200 {
		t.Fatalf("scaled: %d %s", res.StatusCode, b)
	}
	if img, err := png.Decode(bytes.NewReader(b)); err != nil || img.Bounds().Dx() != 32 {
		t.Errorf("scaled image %v %v", err, img)
	}
	if res.Header.Get(proto.ScreenshotHeaderWidth) != "64" {
		t.Errorf("scaled screen width %q", res.Header.Get(proto.ScreenshotHeaderWidth))
	}
	for _, q := range []string{"0", "-1", "x", strconv.Itoa(rfb.MaxScreen + 1)} {
		res, b := do(t, "GET", d.url(proto.PathSessions+"/demo/screenshot?max_width="+q), "")
		wantError(t, res, b, 400)
	}
	fs.vnc.Close()
	res, b = do(t, "GET", d.url(proto.PathSessions+"/demo/screenshot"), "")
	wantError(t, res, b, 502)
}

// At most two screenshots run at once: with two stuck on a desktop that
// never answers, a third waits for a slot.
func TestScreenshotLimit(t *testing.T) {
	e := newEnv(t)
	slow := e.newSession("slow")
	fast := e.newSession("fast")
	d := e.start()
	slow.register()
	fast.register()
	// Replace slow's VNC server with one that accepts and never speaks.
	slow.vnc.Close()
	l, err := net.Listen("unix", e.p.VNCSock("slow"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 10)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	type result struct {
		status int
		at     time.Time
	}
	stuck := make(chan result, 2)
	for range 2 {
		go func() {
			res, _ := do(t, "GET", d.url(proto.PathSessions+"/slow/screenshot"), "")
			stuck <- result{res.StatusCode, time.Now()}
		}()
	}
	var conns []net.Conn
	for range 2 {
		select {
		case c := <-accepted:
			conns = append(conns, c)
		case <-time.After(5 * time.Second):
			t.Fatal("slow screenshots did not connect")
		}
	}
	third := make(chan result, 1)
	go func() {
		res, _ := do(t, "GET", d.url(proto.PathSessions+"/fast/screenshot"), "")
		third <- result{res.StatusCode, time.Now()}
	}()
	select {
	case r := <-third:
		t.Fatalf("third screenshot ran beside two others: %d", r.status)
	case <-time.After(500 * time.Millisecond):
	}
	if fast.vnc.Accepted() != 0 {
		t.Fatal("third screenshot reached its desktop")
	}
	released := time.Now()
	for _, c := range conns {
		c.Close()
	}
	select {
	case r := <-third:
		if r.status != 200 || r.at.Before(released) {
			t.Errorf("third: %d", r.status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("third screenshot never ran")
	}
	for range 2 {
		if r := <-stuck; r.status != 502 {
			t.Errorf("stuck screenshot: %d", r.status)
		}
	}
}

func TestTokenMode(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Token = true
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	tok, err := config.ReadToken(e.p.TokenFile())
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if u := fs.reg.URL(); !strings.Contains(u, "#/s/demo?token=") {
		t.Errorf("URL %q", u)
	}

	var info proto.APIInfo
	getJSON(t, d.url(proto.PathInfo), &info)
	if !info.TokenRequired {
		t.Error("info: token not required")
	}
	res, b := do(t, "GET", d.url("/"), "")
	if res.StatusCode != 200 {
		t.Errorf("index without token: %d %s", res.StatusCode, b)
	}
	for _, p := range []string{proto.PathSessions, proto.PathSessions + "/demo", proto.PathSessions + "/demo/windows", proto.PathEvents, proto.PathSessions + "/demo/screenshot"} {
		res, b = do(t, "GET", d.url(p), "")
		wantError(t, res, b, 401)
		res, b = do(t, "GET", d.url(p), "", withCookie("wrong"))
		wantError(t, res, b, 401)
	}
	res, b = do(t, "POST", d.url(proto.PathSessions+"/demo/stop"), "{}", withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 401)

	// The exchange: wrong token, no Origin, then right.
	res, b = do(t, "POST", d.url(proto.PathToken), `{"token":"wrong"}`, withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 401)
	res, b = do(t, "POST", d.url(proto.PathToken), `{"token":"`+tok+`"}`, withJSON())
	wantError(t, res, b, 403)
	res, b = do(t, "POST", d.url(proto.PathToken), `{"token":"`+tok+`"}`, withOrigin(d.origin()), withJSON())
	if res.StatusCode != 204 {
		t.Fatalf("token exchange: %d %s", res.StatusCode, b)
	}
	port := res.Request.URL.Port()
	var cookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == cookieName(port) {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" {
		t.Fatalf("cookie %+v", cookie)
	}
	var l proto.APISessionList
	getJSON(t, d.url(proto.PathSessions), &l, withCookie(cookie.Value))
	if len(l.Sessions) != 1 {
		t.Errorf("sessions with cookie %+v", l)
	}
	// A second cookie of the same name, set by another site on
	// localhost, doesn't lock the user out.
	getJSON(t, d.url(proto.PathSessions), &l, withCookie("planted"), withCookie(cookie.Value))
	// The cookie of a dashboard on another port is not this one's.
	res, b = do(t, "GET", d.url(proto.PathSessions), "", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: proto.TokenCookie, Value: cookie.Value})
		r.AddCookie(&http.Cookie{Name: cookieName("1"), Value: cookie.Value})
	})
	wantError(t, res, b, 401)

	// WebSocket: refused token is 4003 after the upgrade, the cookie
	// works.
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(t, c); code != statusForbidden {
		t.Errorf("ws without cookie: %v", code)
	}
	// Unknown session with a bad token: still 4003, so the token gates
	// what can be learned.
	c, _, err = dialWS(t, d, "nope", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(t, c); code != statusForbidden {
		t.Errorf("ws unknown session without cookie: %v", code)
	}
	hdr := http.Header{}
	hdr.Set("Origin", d.origin())
	hdr.Set("Cookie", cookieName(port)+"="+cookie.Value)
	c, _, err = dialWS(t, d, "demo", "", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, c)
	if len(rc.frame()) != 64*48*4 {
		t.Error("short frame")
	}
}

// A non-loopback listen address needs token mode.
func TestNonLoopbackNeedsToken(t *testing.T) {
	e := newEnv(t)
	for _, listen := range []string{"0.0.0.0:0", ":0", "192.0.2.1:7390", "[::]:0"} {
		o := e.options()
		o.Config.Dashboard.Listen = listen
		err := Run(t.Context(), o)
		if err == nil || !strings.Contains(err.Error(), "token") {
			t.Errorf("listen %s: %v", listen, err)
		}
	}
	// With the token it starts.
	e.cfg.Dashboard.Listen = "0.0.0.0:0"
	e.cfg.Dashboard.Token = true
	d := e.start()
	_, port, _ := net.SplitHostPort(d.addr)
	res, _ := do(t, "GET", "http://127.0.0.1:"+port+proto.PathSessions, "")
	if res.StatusCode != 401 {
		t.Errorf("token mode on 0.0.0.0: %d", res.StatusCode)
	}
}

// Program-written text (window titles, run argv, owner command lines)
// leaves the dashboard only inside JSON.
func TestAgentTextOnlyAsJSON(t *testing.T) {
	e := newEnv(t)
	const evil = "<script>alert(1)</script>\n event: removed\r\ndata: {}"
	fs := e.newSession("demo")
	fs.info.Owner.Cmdline = []string{evil}
	fs.windows = []proto.Window{{ID: "0x1", Title: evil, Class: evil}}
	d := e.start()
	sse := openSSE(t, d)
	sse.next(t) // snapshot
	fs.register(proto.RunInfo{ID: 1, Argv: []string{evil}, StartedAt: time.Now()})
	fs.reg.Run(proto.RunInfo{ID: 2, Argv: []string{"sh", "-c", evil}, StartedAt: time.Now()})

	check := func(what string, res *http.Response, b []byte) {
		t.Helper()
		if strings.Contains(string(b), "<script>") {
			t.Errorf("%s: raw markup in the body", what)
		}
		if ct := res.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type %q", what, ct)
		}
	}
	for _, p := range []string{proto.PathSessions, proto.PathSessions + "/demo", proto.PathSessions + "/demo/windows"} {
		res, b := do(t, "GET", d.url(p), "")
		check(p, res, b)
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	var w proto.APIWindows
	getJSON(t, d.url(proto.PathSessions+"/demo/windows"), &w)
	if w.Windows[0].Title != evil {
		t.Errorf("title changed in transit: %q", w.Windows[0].Title)
	}
	// SSE: every event is one data line of JSON; nothing the program
	// wrote starts a new event.
	got := 0
	for got < 2 {
		m := sse.next(t)
		if m.name == proto.EventRemoved {
			t.Fatal("program text injected an event")
		}
		if strings.Contains(m.data, "\n") || strings.Contains(m.data, "<script>") {
			t.Errorf("event %s data %q", m.name, m.data)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(m.data), &v); err != nil {
			t.Errorf("event %s: %v", m.name, err)
		}
		got++
	}
	if ct := sse.res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("events Content-Type %q", ct)
	}
}

// A session that is still starting has no desktop: viewer streams close
// with 1013 and the desktop routes answer 503, never 502.
func TestStartingSession(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.info.State = proto.StateStarting
	fs.info.Display = ""
	fs.writeInfo()
	d := e.start()
	fs.register()
	eventually(t, 5*time.Second, "registered", func() bool { return sessionsOf(t, d)["demo"].Registered })

	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(t, c); code != websocket.StatusTryAgainLater {
		t.Errorf("ws on a starting session: %v", code)
	}
	for _, p := range []string{"/demo/screenshot", "/demo/windows"} {
		res, b := do(t, "GET", d.url(proto.PathSessions+p), "")
		wantError(t, res, b, 503)
		if !strings.Contains(string(b), "still starting") || res.Header.Get("Retry-After") == "" {
			t.Errorf("%s: %s %v", p, b, res.Header)
		}
	}
	res, b := do(t, "POST", d.url(proto.PathSessions+"/demo/focus"), `{"id":"0x1"}`, withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 503)
	// The detail still answers.
	var det proto.APISessionDetail
	getJSON(t, d.url(proto.PathSessions+"/demo"), &det)
	if det.State != proto.StateStarting {
		t.Errorf("detail state %q", det.State)
	}

	// Ready: the stream works.
	fs.info.State = proto.StateReady
	fs.info.Display = ":101"
	fs.reg.Update(fs.info)
	eventually(t, 5*time.Second, "ready", func() bool { return sessionsOf(t, d)["demo"].State == proto.StateReady })
	c, _, err = dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	newRFBClient(t, c).frame()
	res, b = do(t, "GET", d.url(proto.PathSessions+"/demo/screenshot"), "")
	if res.StatusCode != 200 {
		t.Errorf("screenshot when ready: %d %s", res.StatusCode, b)
	}
}

// Refused requests are logged at debug level only, at most
// refusalBurst per window.
func TestRefusalsRateLimited(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Grace.Duration = time.Minute
	e.cfg.Dashboard.Token = true
	d := e.start(func(o *Options) { o.logLevel = slog.LevelDebug })
	for range 200 {
		noRedirect(t, openURL(d, strings.Repeat("a", 43), "/"))
		do(t, "GET", d.url(proto.PathSessions), "")
	}
	if n := strings.Count(e.log.String(), "request refused"); n != refusalBurst {
		t.Errorf("%d refusal lines, want %d\n%s", n, refusalBurst, e.log.String())
	}
	if strings.Contains(e.log.String(), "level=INFO msg=\"open link") {
		t.Error("open refusals logged at info")
	}

	// At the default level nothing is logged for them.
	e2 := newEnv(t)
	e2.cfg.Dashboard.Grace.Duration = time.Minute
	e2.cfg.Dashboard.Token = true
	d2 := e2.start()
	for range 50 {
		noRedirect(t, openURL(d2, strings.Repeat("a", 43), "/"))
	}
	if strings.Contains(e2.log.String(), "refused") {
		t.Errorf("refusals logged at info:\n%s", e2.log.String())
	}
}

func TestRefusalLimiterWindow(t *testing.T) {
	var l refusalLimiter
	now := time.Now()
	for range refusalBurst {
		if ok, _ := l.allow(now); !ok {
			t.Fatal("refused within the burst")
		}
	}
	for range 5 {
		if ok, _ := l.allow(now); ok {
			t.Fatal("allowed past the burst")
		}
	}
	ok, dropped := l.allow(now.Add(refusalWindow))
	if !ok || dropped != 5 {
		t.Errorf("next window: %v %d", ok, dropped)
	}
}
