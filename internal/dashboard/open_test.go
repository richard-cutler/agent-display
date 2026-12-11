package dashboard

import (
	"crypto/rand"
	"encoding/base64"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proto"
)

func newNonce(t *testing.T, dir string) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	n := base64.RawURLEncoding.EncodeToString(b)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return n
}

// noRedirect does a GET without following redirects and without Origin.
func noRedirect(t *testing.T, u string, opts ...reqOpt) *http.Response {
	t.Helper()
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opts {
		o(req)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res
}

func openURL(d *dash, n, to string) string {
	q := url.Values{}
	if n != "" {
		q.Set("n", n)
	}
	if to != "" {
		q.Set("to", to)
	}
	return d.url(PathOpen + "?" + q.Encode())
}

func TestOpenNonce(t *testing.T) {
	e := newEnv(t)
	e.cfg.Dashboard.Token = true
	d := e.start()
	tok, err := config.ReadToken(e.p.TokenFile())
	if err != nil {
		t.Fatal(err)
	}
	dir := NoncesDir(e.p.Runtime)

	// A fresh nonce: 303 to the route, with a browser session cookie
	// that is not the token.
	n := newNonce(t, dir)
	res := noRedirect(t, openURL(d, n, "/#/s/demo"))
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/#/s/demo" {
		t.Fatalf("open: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	cookie := openCookie(t, res, tok)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge <= 0 {
		t.Fatalf("cookie %+v", cookie)
	}
	if _, err := os.Lstat(filepath.Join(dir, n)); !os.IsNotExist(err) {
		t.Errorf("nonce file still there: %v", err)
	}
	// Replay.
	res = noRedirect(t, openURL(d, n, "/"))
	if res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Errorf("replay: %d, cookies %v", res.StatusCode, res.Cookies())
	}

	// Default target.
	n = newNonce(t, dir)
	res = noRedirect(t, openURL(d, n, ""))
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Errorf("open without to: %d %q", res.StatusCode, res.Header.Get("Location"))
	}

	// Expired.
	n = newNonce(t, dir)
	old := time.Now().Add(-config.NonceMaxAge - time.Second)
	if err := os.Chtimes(filepath.Join(dir, n), old, old); err != nil {
		t.Fatal(err)
	}
	if res := noRedirect(t, openURL(d, n, "/")); res.StatusCode != http.StatusForbidden {
		t.Errorf("expired: %d", res.StatusCode)
	}
	// From the future.
	n = newNonce(t, dir)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, n), future, future); err != nil {
		t.Fatal(err)
	}
	if res := noRedirect(t, openURL(d, n, "/")); res.StatusCode != http.StatusForbidden {
		t.Errorf("future mtime: %d", res.StatusCode)
	}

	// A symlink to a fresh file, with a valid name.
	target := newNonce(t, filepath.Join(e.dir, "elsewhere"))
	link := newNonce(t, dir)
	os.Remove(filepath.Join(dir, link))
	if err := os.Symlink(filepath.Join(e.dir, "elsewhere", target), filepath.Join(dir, link)); err != nil {
		t.Fatal(err)
	}
	if res := noRedirect(t, openURL(d, link, "/")); res.StatusCode != http.StatusForbidden {
		t.Errorf("symlink: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "elsewhere", target)); err != nil {
		t.Errorf("symlink target touched: %v", err)
	}
	// A directory with a valid name.
	dn := newNonce(t, dir)
	os.Remove(filepath.Join(dir, dn))
	if err := os.Mkdir(filepath.Join(dir, dn), 0o700); err != nil {
		t.Fatal(err)
	}
	if res := noRedirect(t, openURL(d, dn, "/")); res.StatusCode != http.StatusForbidden {
		t.Errorf("directory: %d", res.StatusCode)
	}

	// Names that aren't nonces, including traversal; the files exist, so
	// only the name check stops them.
	for _, f := range []string{"x", "token"} {
		_ = os.WriteFile(filepath.Join(dir, f), nil, 0o600)
	}
	bad := []string{
		"", "x", strings.Repeat("a", 42), strings.Repeat("a", 44),
		"../dashboard.lock", "..%2fdashboard.lock", strings.Repeat("a", 40) + "/..",
		strings.Repeat("a", 42) + ".", strings.Repeat("a", 42) + "=", strings.Repeat("a", 42) + "\x00",
		"../../config/agent-display/token",
	}
	for _, b := range bad {
		if res := noRedirect(t, openURL(d, b, "/")); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
			t.Errorf("nonce %q: %d", b, res.StatusCode)
		}
	}
	if _, err := os.Stat(filepath.Join(e.p.Runtime, "dashboard.lock")); err != nil {
		t.Errorf("dashboard.lock: %v", err)
	}

	// Open redirects: refused before the nonce is used.
	n = newNonce(t, dir)
	for _, to := range []string{
		"//evil.example/", "https://evil.example/", "/\\evil.example", "/x", "evil", "/#/\r\nSet-Cookie: a=b",
		"/%2f%2fevil.example", " /#/", "/#/ok\x7f", "javascript:alert(1)",
	} {
		res := noRedirect(t, openURL(d, n, to))
		if res.StatusCode != http.StatusBadRequest || res.Header.Get("Location") != "" || len(res.Cookies()) != 0 {
			t.Errorf("to %q: %d %q", to, res.StatusCode, res.Header.Get("Location"))
		}
	}
	// Two to parameters.
	res = noRedirect(t, d.url(PathOpen+"?n="+n+"&to=/&to=//evil.example"))
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("two to: %d", res.StatusCode)
	}
	// The nonce survived the refused requests.
	if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
		t.Errorf("nonce used by a refused request: %v", err)
	}

	// Other methods, and the Host check.
	r2, _ := do(t, "POST", openURL(d, n, "/"), "", withOrigin(d.origin()))
	if r2.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", r2.StatusCode)
	}
	if res := noRedirect(t, openURL(d, n, "/"), withHost("evil.example:80")); res.StatusCode != http.StatusForbidden {
		t.Errorf("bad host: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
		t.Errorf("nonce used by a refused request: %v", err)
	}
}

// openCookie returns the one cookie an /api/open answer set, and fails
// the test if it holds the token anywhere or is the token cookie.
func openCookie(t *testing.T, res *http.Response, tok string) *http.Cookie {
	t.Helper()
	if raw := strings.Join(res.Header.Values("Set-Cookie"), "\n"); strings.Contains(raw, tok) {
		t.Fatalf("Set-Cookie carries the token: %s", raw)
	}
	cs := res.Cookies()
	if len(cs) != 1 || !strings.HasPrefix(cs[0].Name, SessionCookiePrefix+"_") || cs[0].Value == "" || cs[0].Value == tok {
		t.Fatalf("cookies %+v", cs)
	}
	return cs[0]
}

// withSession adds a browser session cookie under the name for the
// request's port.
func withSession(v string) reqOpt {
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: SessionCookiePrefix + "_" + r.URL.Port(), Value: v})
	}
}

// The browser session from /api/open works on the API, the event
// stream and the viewer WebSocket, expires, and dies with the
// dashboard; the token cookie keeps working.
func TestOpenSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.cfg.Dashboard.Token = true
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	d := e.start(func(o *Options) { o.now = clock })
	tok, err := config.ReadToken(e.p.TokenFile())
	if err != nil {
		t.Fatal(err)
	}
	fs := e.newSession("alpha")
	fs.register()
	dir := NoncesDir(e.p.Runtime)

	res := noRedirect(t, openURL(d, newNonce(t, dir), "/"))
	v := openCookie(t, res, tok).Value

	// The API.
	if r, b := do(t, "GET", d.url(proto.PathSessions), "", withSession(v)); r.StatusCode != 200 {
		t.Fatalf("API with the session: %d %s", r.StatusCode, b)
	}
	// The last character changed (to one it isn't: a fixed "A" would match
	// one session in 64).
	wrong := v[:42] + "A"
	if v[42] == 'A' {
		wrong = v[:42] + "B"
	}
	if r, _ := do(t, "GET", d.url(proto.PathSessions), "", withSession(wrong)); r.StatusCode != 401 {
		t.Errorf("API with a wrong session: %d", r.StatusCode)
	}
	if r, _ := do(t, "GET", d.url(proto.PathSessions), "", withSession(tok)); r.StatusCode != 401 {
		t.Errorf("the token in the session cookie: %d", r.StatusCode)
	}
	// The event WebSocket and a viewer stream.
	hdr := http.Header{}
	hdr.Set("Cookie", SessionCookiePrefix+"_"+urlPort(t, d)+"="+v)
	ev := dialEvents(t, d, &websocket.DialOptions{HTTPHeader: hdr})
	if m := ev.next(t); m.Event != proto.EventSnapshot {
		t.Errorf("first event %q", m.Event)
	}
	ws, _, err := dialWS(t, d, "alpha", "", &websocket.DialOptions{HTTPHeader: hdr.Clone()})
	if err != nil {
		t.Fatal(err)
	}
	newRFBClient(t, ws).frame()
	// Without a cookie the viewer stream is refused with 4003.
	ws2, _, err := dialWS(t, d, "alpha", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c := closeCode(t, ws2); c != statusForbidden {
		t.Errorf("viewer without a cookie: %v", c)
	}

	// Expiry.
	mu.Lock()
	now = now.Add(browserSessionTTL + time.Second)
	mu.Unlock()
	if r, _ := do(t, "GET", d.url(proto.PathSessions), "", withSession(v)); r.StatusCode != 401 {
		t.Errorf("expired session: %d", r.StatusCode)
	}
	mu.Lock()
	now = time.Now()
	mu.Unlock()

	// A new session, then a restart: refused by the new dashboard; the
	// token cookie still works there.
	res = noRedirect(t, openURL(d, newNonce(t, dir), "/"))
	v = openCookie(t, res, tok).Value
	if r, _ := do(t, "GET", d.url(proto.PathSessions), "", withSession(v)); r.StatusCode != 200 {
		t.Fatalf("second session: %d", r.StatusCode)
	}
	d.cancel()
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	e.cfg.Dashboard.Listen = d.addr
	d2 := e.start()
	if r, _ := do(t, "GET", d2.url(proto.PathSessions), "", withSession(v)); r.StatusCode != 401 {
		t.Errorf("session after a restart: %d", r.StatusCode)
	}
	ws3, _, err := dialWS(t, d2, "alpha", "", &websocket.DialOptions{HTTPHeader: hdr.Clone()})
	if err == nil {
		if c := closeCode(t, ws3); c != statusForbidden {
			t.Errorf("viewer with a session from before the restart: %v", c)
		}
	}
	if r, _ := do(t, "GET", d2.url(proto.PathSessions), "", withCookie(tok)); r.StatusCode != 200 {
		t.Errorf("token cookie after a restart: %d", r.StatusCode)
	}
}

func urlPort(t *testing.T, d *dash) string {
	t.Helper()
	_, port, err := net.SplitHostPort(d.addr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestBrowserSessionsBound(t *testing.T) {
	now := time.Now()
	b := newBrowserSessions(func() time.Time { return now })
	first, err := b.mint()
	if err != nil {
		t.Fatal(err)
	}
	for range maxBrowserSessions {
		now = now.Add(time.Millisecond)
		if _, err := b.mint(); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.m) != maxBrowserSessions {
		t.Errorf("%d sessions kept", len(b.m))
	}
	if b.valid(first) {
		t.Error("the oldest session survived past the bound")
	}
	for _, v := range []string{"", "x", strings.Repeat("A", browserSessionLen)} {
		if b.valid(v) {
			t.Errorf("%q valid", v)
		}
	}
}

func TestConsumeNonceDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "nonces")
	n := newNonce(t, dir)
	if err := consumeNonce(dir, n, time.Now(), config.NonceMaxAge); err != nil {
		t.Fatalf("fresh nonce: %v", err)
	}
	if err := consumeNonce(dir, n, time.Now(), config.NonceMaxAge); err == nil {
		t.Error("replay accepted")
	}
	// A group-writable nonces directory is refused.
	n = newNonce(t, dir)
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := consumeNonce(dir, n, time.Now(), config.NonceMaxAge); err == nil {
		t.Error("group-writable directory accepted")
	}
	// A symlinked nonces directory is refused.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if err := consumeNonce(filepath.Join(base, "link"), n, time.Now(), config.NonceMaxAge); err == nil {
		t.Error("symlinked directory accepted")
	}
}

func TestOpenWithoutToken(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	res := noRedirect(t, openURL(d, "", "/#/s/demo"))
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/#/s/demo" || len(res.Cookies()) != 0 {
		t.Errorf("open without token mode: %d %q %v", res.StatusCode, res.Header.Get("Location"), res.Cookies())
	}
	if res := noRedirect(t, openURL(d, "", "//evil.example")); res.StatusCode != http.StatusBadRequest {
		t.Errorf("open redirect without token mode: %d", res.StatusCode)
	}
}
