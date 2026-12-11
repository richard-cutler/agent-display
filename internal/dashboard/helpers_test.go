// This file is the test harness: a private installation in a temp
// directory (env), an in-process dashboard (dash), fake sessions with a
// fake VNC server (fakeSession), and HTTP, SSE, WebSocket and RFB client
// helpers.

package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// childEnv makes the test binary act as `agent-display dashboard` when
// a test spawns it through Register.
const childEnv = "AGENT_DISPLAY_DASHBOARD_TEST_CHILD"

// fakeStart is the start time fake sessions claim; the test scan and
// liveness check treat this process with this start time as alive.
const fakeStart = 424242

func TestMain(m *testing.M) {
	pingInterval = 300 * time.Millisecond
	rescanInterval = 200 * time.Millisecond
	sseKeepalive = 200 * time.Millisecond
	wsPingInterval = 200 * time.Millisecond
	vncGoneWait = 500 * time.Millisecond
	controlTimeout = 2 * time.Second
	if os.Getenv(childEnv) == "1" && len(os.Args) > 1 && os.Args[len(os.Args)-1] == "dashboard" {
		os.Exit(childMain())
	}
	os.Exit(m.Run())
}

func childMain() int {
	p, err := paths.Default()
	if err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		return 1
	}
	cfg, err := config.Load(p.ConfigPath, nil)
	if err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err = Run(ctx, Options{Config: cfg, Paths: p, Log: os.Stderr, scan: func() ([]proto.SessionInfo, error) { return nil, nil }})
	if err != nil && err != ErrRunning {
		os.Stderr.WriteString("dashboard: " + err.Error() + "\n")
		return 1
	}
	if err == ErrRunning {
		os.Stderr.WriteString("dashboard: " + err.Error() + "\n")
	}
	return 0
}

// syncBuffer is a log sink that is safe after the test ends.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var testAssets = fstest.MapFS{
	"index.html":        {Data: []byte("<!doctype html><title>agent-display</title>")},
	"assets/app-abc.js": {Data: []byte("console.log(1)")},
}

// env is one private agent-display installation in a temp directory.
type env struct {
	t   *testing.T
	dir string
	p   paths.Paths
	cfg config.Config
	log *syncBuffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	// Under /tmp, not $TMPDIR: sessions/<name>/vnc.sock must fit in the
	// 107 bytes of a socket path.
	dir := testutil.ShortTempDir(t)
	vars := map[string]string{
		paths.EnvRuntimeDir: filepath.Join(dir, "run"),
		paths.EnvStateHome:  filepath.Join(dir, "state"),
		paths.EnvConfigHome: filepath.Join(dir, "config"),
		paths.EnvHome:       dir,
	}
	if err := os.MkdirAll(vars[paths.EnvRuntimeDir], 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := paths.FromEnv(func(k string) string { return vars[k] }, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Dashboard.Listen = "127.0.0.1:0"
	cfg.Dashboard.Grace.Duration = 300 * time.Millisecond
	cfg.Session.HumanIdle.Duration = time.Second
	e := &env{t: t, dir: dir, p: p, cfg: cfg, log: &syncBuffer{}}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("dashboard log:\n%s", e.log.String())
		}
	})
	return e
}

// setenv points the process environment at this installation, for a
// spawned dashboard: XDG directories, the config file and the listen
// address.
func (e *env) setenv(listen string) {
	e.t.Setenv(paths.EnvRuntimeDir, filepath.Join(e.dir, "run"))
	e.t.Setenv(paths.EnvStateHome, filepath.Join(e.dir, "state"))
	e.t.Setenv(paths.EnvConfigHome, filepath.Join(e.dir, "config"))
	e.t.Setenv(paths.EnvConfig, "")
	e.t.Setenv(config.EnvListen, listen)
	e.t.Setenv(childEnv, "1")
	e.cfg.Dashboard.Listen = listen
}

func (e *env) writeConfig(toml string) {
	if err := os.MkdirAll(e.p.Config, 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.p.ConfigPath, []byte(toml), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// scan lists the session.json files whose session is "alive": this
// process with fakeStart.
func (e *env) scan() ([]proto.SessionInfo, error) {
	ents, err := os.ReadDir(e.p.SessionsDir())
	if err != nil {
		return nil, nil
	}
	var out []proto.SessionInfo
	for _, d := range ents {
		b, err := os.ReadFile(e.p.SessionJSON(d.Name()))
		if err != nil {
			continue
		}
		info, err := proto.ParseSessionInfo(b)
		if err != nil || !fakeAlive(info) {
			continue
		}
		out = append(out, info)
	}
	return out, nil
}

func fakeAlive(info proto.SessionInfo) bool {
	return info.PID == os.Getpid() && info.Start == fakeStart
}

func (e *env) alive(info proto.SessionInfo) bool {
	b, err := os.ReadFile(e.p.SessionJSON(info.Name))
	if err != nil {
		return false
	}
	cur, err := proto.ParseSessionInfo(b)
	return err == nil && cur.ID() == info.ID() && fakeAlive(cur)
}

func (e *env) options() Options {
	return Options{Config: e.cfg, Paths: e.p, Log: e.log, scan: e.scan, alive: e.alive, assets: testAssets}
}

// dash is an in-process dashboard.
type dash struct {
	addr   string
	cancel context.CancelFunc
	errc   chan error
}

func (d *dash) url(path string) string { return "http://" + d.addr + path }
func (d *dash) origin() string         { return "http://" + d.addr }

// start runs a dashboard in this process and waits until it listens.
func (e *env) start(mod ...func(*Options)) *dash {
	e.t.Helper()
	o := e.options()
	for _, f := range mod {
		f(&o)
	}
	ready := make(chan string, 1)
	o.ready = func(a string) { ready <- a }
	ctx, cancel := context.WithCancel(context.Background())
	d := &dash{cancel: cancel, errc: make(chan error, 1)}
	go func() { d.errc <- Run(ctx, o) }()
	select {
	case d.addr = <-ready:
	case err := <-d.errc:
		cancel()
		e.t.Fatalf("dashboard: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		e.t.Fatal("dashboard did not start")
	}
	e.t.Cleanup(func() {
		cancel()
		select {
		case <-d.errc:
		case <-time.After(10 * time.Second):
			e.t.Error("dashboard did not stop")
		}
	})
	return d
}

// wait waits for the dashboard to return.
func (d *dash) wait(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-d.errc:
		d.errc <- err
		return err
	case <-time.After(timeout):
		t.Fatal("dashboard still running")
		return nil
	}
}

// fakeSession is a session process in miniature: session.json, a fake
// VNC server on vnc.sock, a control socket and (optionally) a
// registration.
type fakeSession struct {
	e    *env
	name string
	info proto.SessionInfo
	vnc  *rfbtest.Server
	reg  *Registration

	mu      sync.Mutex
	windows []proto.Window
	calls   []proto.Request
	// actions are what the actions op answers, as the session would.
	actions []proto.Action

	// liveSize, when set, is the size the info op reports instead of
	// the fake VNC server's.
	liveSize *[2]int
	resizes  chan [2]int // resize ops received
	// resizeHooks run in turn, one per resize op; the op answers with
	// the hook's error.
	resizeHooks []func() error

	inputs  chan [2]time.Time // the input time and when it arrived
	viewers chan int
	stops   chan struct{}
	cancel  context.CancelFunc
}

func (e *env) sessionInfo(name string) proto.SessionInfo {
	return proto.SessionInfo{
		Schema: proto.SessionSchema, Name: name, PID: os.Getpid(), Start: fakeStart,
		Owner: proto.Owner{PID: 1, Start: 1, Exe: "/usr/bin/agent", Cmdline: []string{"agent", "--task"}},
		Cwd:   "/home/user/project", Backend: proto.BackendX11, Display: ":101",
		Width: 640, Height: 480, State: proto.StateReady,
		StartedAt: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC), Version: "test",
	}
}

// newSession creates the session's files and sockets, without
// registering.
func (e *env) newSession(name string) *fakeSession {
	e.t.Helper()
	if err := paths.MkdirPrivate(e.p.SessionDir(name)); err != nil {
		e.t.Fatal(err)
	}
	fs := &fakeSession{e: e, name: name, info: e.sessionInfo(name),
		inputs: make(chan [2]time.Time, 100), resizes: make(chan [2]int, 100), viewers: make(chan int, 100), stops: make(chan struct{}, 10)}
	fs.writeInfo()
	vnc, err := rfbtest.Listen(e.p.VNCSock(name), 64, 48)
	if err != nil {
		e.t.Fatal(err)
	}
	fs.vnc = vnc
	l, err := net.Listen("unix", e.p.ControlSock(name))
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	fs.cancel = cancel
	go proto.Serve(ctx, l, fs.handle, nil)
	e.t.Cleanup(fs.cleanup)
	return fs
}

func (fs *fakeSession) cleanup() {
	if fs.reg != nil {
		fs.reg.Close()
	}
	fs.cancel()
	fs.vnc.Close()
	os.RemoveAll(fs.e.p.SessionDir(fs.name))
}

func (fs *fakeSession) writeInfo() {
	b, _ := json.Marshal(fs.info)
	if err := paths.WriteFileAtomic(fs.e.p.SessionJSON(fs.name), b, 0o600); err != nil {
		fs.e.t.Fatal(err)
	}
}

func (fs *fakeSession) handle(ctx context.Context, req proto.Request) (any, error) {
	fs.mu.Lock()
	fs.calls = append(fs.calls, req)
	w := fs.windows
	acts := fs.actions
	fs.mu.Unlock()
	switch req.Op {
	case proto.OpWindows:
		return proto.WindowsReply{Windows: w}, nil
	case proto.OpActions:
		if req.Limit > 0 && len(acts) > req.Limit {
			acts = acts[len(acts)-req.Limit:]
		}
		return proto.ActionsReply{Actions: acts}, nil
	case proto.OpFocus:
		switch req.ID {
		case "0xdead":
			return nil, &proto.RemoteError{Code: proto.CodeFailed, Message: "wmctrl: X Error of failed request\n  Major opcode: 20"}
		case "0xbad":
			return nil, &proto.RemoteError{Code: proto.CodeNoWindow, Message: "no window 0xbad"}
		}
		return proto.Empty{}, nil
	case proto.OpInfo:
		info := fs.info
		info.Width, info.Height = fs.vnc.Size()
		fs.mu.Lock()
		if fs.liveSize != nil {
			info.Width, info.Height = fs.liveSize[0], fs.liveSize[1]
		}
		fs.mu.Unlock()
		return proto.InfoReply{SessionInfo: info}, nil
	case proto.OpResize:
		fs.mu.Lock()
		var hook func() error
		if len(fs.resizeHooks) > 0 {
			hook, fs.resizeHooks = fs.resizeHooks[0], fs.resizeHooks[1:]
		}
		fs.mu.Unlock()
		select {
		case fs.resizes <- [2]int{req.Width, req.Height}:
		default:
		}
		if hook != nil {
			if err := hook(); err != nil {
				return nil, err
			}
		}
		return proto.Empty{}, nil
	case proto.OpAnswer:
		switch {
		case req.ID != "q1":
			return nil, &proto.RemoteError{Code: proto.CodeNoAsk, Message: "ask " + req.ID + " is no longer open"}
		case req.Choice == "Maybe":
			return nil, &proto.RemoteError{Code: proto.CodeBadRequest, Message: `"Maybe" is not one of the ask's choices`}
		}
		return proto.Empty{}, nil
	case proto.OpStop:
		select {
		case fs.stops <- struct{}{}:
		default:
		}
		return proto.Empty{}, nil
	}
	return nil, &proto.RemoteError{Code: proto.CodeUnknownOp, Message: "unsupported"}
}

func (fs *fakeSession) callOps() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var ops []string
	for _, c := range fs.calls {
		ops = append(ops, c.Op)
	}
	return ops
}

func (fs *fakeSession) clientOptions() ClientOptions {
	return ClientOptions{
		Config: fs.e.cfg, Paths: fs.e.p, Exe: "/bin/false",
		OnInput: func(at time.Time) { fs.inputs <- [2]time.Time{at, time.Now()} },
		OnViewers: func(n int) {
			select {
			case fs.viewers <- n:
			default:
			}
		},
		OnStop: func() { fs.stops <- struct{}{} },
	}
}

// register registers the session and waits for it to show up.
func (fs *fakeSession) register(runs ...proto.RunInfo) {
	fs.e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := Register(ctx, fs.info, runs, fs.clientOptions())
	if err != nil {
		r.Close()
		fs.e.t.Fatalf("register %s: %v", fs.name, err)
	}
	fs.reg = r
}

// end is a session's teardown: stopping, remove the directory, close.
func (fs *fakeSession) end() {
	if fs.reg != nil {
		fs.reg.Stopping()
	}
	fs.vnc.Close()
	fs.cancel()
	os.RemoveAll(fs.e.p.SessionDir(fs.name))
	if fs.reg != nil {
		fs.reg.Close()
		fs.reg = nil
	}
}

type reqOpt func(*http.Request)

func withOrigin(o string) reqOpt { return func(r *http.Request) { r.Header.Set("Origin", o) } }
func withHost(h string) reqOpt   { return func(r *http.Request) { r.Host = h } }

func withJSON() reqOpt {
	return func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }
}

// withCookie adds a token cookie under the name for the request's port.
func withCookie(v string) reqOpt {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: cookieName(r.URL.Port()), Value: v}) }
}

// cookieName is the token cookie's name for a dashboard on port.
func cookieName(port string) string { return proto.TokenCookie + "_" + port }

func do(t *testing.T, method, url, body string, opts ...reqOpt) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func getJSON(t *testing.T, url string, v any, opts ...reqOpt) {
	t.Helper()
	res, b := do(t, "GET", url, "", opts...)
	if res.StatusCode != 200 {
		t.Fatalf("GET %s: %d %s", url, res.StatusCode, b)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("GET %s: Content-Type %q", url, ct)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("GET %s: %v in %s", url, err, b)
	}
}

func sessionsOf(t *testing.T, d *dash) map[string]proto.APISession {
	t.Helper()
	var l proto.APISessionList
	getJSON(t, d.url(proto.PathSessions), &l)
	m := map[string]proto.APISession{}
	for _, s := range l.Sessions {
		m[s.Name] = s
	}
	return m
}

// eventually polls f until it returns true.
func eventually(t *testing.T, timeout time.Duration, what string, f func() bool) {
	t.Helper()
	testutil.Eventually(t, timeout, 20*time.Millisecond, what, f)
}

type sseMsg struct {
	name string
	data string
}

type sseStream struct {
	ch   chan sseMsg
	res  *http.Response
	stop context.CancelFunc
}

func openSSE(t *testing.T, d *dash, opts ...reqOpt) *sseStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", d.url(proto.PathEvents), nil)
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		cancel()
		t.Fatalf("events: %d", res.StatusCode)
	}
	s := &sseStream{ch: make(chan sseMsg, 1000), res: res, stop: cancel}
	go func() {
		defer close(s.ch)
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var cur sseMsg
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.name != "" {
					s.ch <- cur
				}
				cur = sseMsg{}
			case strings.HasPrefix(line, ":"):
				s.ch <- sseMsg{name: ":"}
			case strings.HasPrefix(line, "event: "):
				cur.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if cur.data != "" {
					cur.data += "\n"
				}
				cur.data += strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	t.Cleanup(func() { cancel(); res.Body.Close() })
	return s
}

// next returns the next event that isn't a keepalive.
func (s *sseStream) next(t *testing.T) sseMsg {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-s.ch:
			if !ok {
				t.Fatal("event stream ended")
			}
			if m.name == ":" {
				continue
			}
			return m
		case <-timeout:
			t.Fatal("no event")
		}
	}
}

// nextSession skips to the next session event for name matching f.
func (s *sseStream) nextSession(t *testing.T, name string, f func(proto.APISession) bool) proto.APISession {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m := s.next(t)
		if m.name != proto.EventSession {
			continue
		}
		var a proto.APISession
		if err := json.Unmarshal([]byte(m.data), &a); err != nil {
			t.Fatal(err)
		}
		if a.Name == name && f(a) {
			return a
		}
	}
	t.Fatalf("no matching session event for %s", name)
	return proto.APISession{}
}

func dialWS(t *testing.T, d *dash, name, query string, opts *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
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
	if opts.Subprotocols == nil {
		opts.Subprotocols = []string{proto.WSSubprotocol}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, res, err := websocket.Dial(ctx, "ws://"+d.addr+proto.PathWS+name+query, opts)
	if err == nil {
		t.Cleanup(func() { c.CloseNow() })
	}
	return c, res, err
}

// closeCode reads until the server closes and returns the status.
func closeCode(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, _, err := c.Read(ctx)
		if err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

// rfbClient speaks the viewer side of RFB over a WebSocket.
type rfbClient struct {
	t  *testing.T
	ws *websocket.Conn
	nc net.Conn
	w  int
	h  int
	// extDesktop is set once SetEncodings with ExtendedDesktopSize was sent.
	extDesktop bool
}

func newRFBClient(t *testing.T, ws *websocket.Conn) *rfbClient {
	t.Helper()
	nc := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	_ = nc.SetDeadline(time.Now().Add(10 * time.Second))
	c := &rfbClient{t: t, ws: ws, nc: nc}
	c.read(12)
	c.write([]byte("RFB 003.008\n"))
	c.read(2)
	c.write([]byte{1})
	c.read(4)
	c.write([]byte{1})
	init := c.read(24)
	c.w, c.h = int(binary.BigEndian.Uint16(init[0:])), int(binary.BigEndian.Uint16(init[2:]))
	c.read(int(binary.BigEndian.Uint32(init[20:])))
	return c
}

func (c *rfbClient) read(n int) []byte {
	c.t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(c.nc, b); err != nil {
		c.t.Fatalf("rfb read: %v", err)
	}
	return b
}

func (c *rfbClient) write(b []byte) {
	c.t.Helper()
	if _, err := c.nc.Write(b); err != nil {
		c.t.Fatalf("rfb write: %v", err)
	}
}

// frame requests a full update and reads it (one Raw rectangle at 32
// bits per pixel, as the fake sends).
func (c *rfbClient) frame() []byte {
	c.t.Helper()
	req := []byte{rfbtest.MsgFBUpdateRequest, 0, 0, 0, 0, 0}
	req = binary.BigEndian.AppendUint16(req, uint16(c.w))
	req = binary.BigEndian.AppendUint16(req, uint16(c.h))
	c.write(req)
	hdr := c.read(16)
	w, h := int(binary.BigEndian.Uint16(hdr[8:])), int(binary.BigEndian.Uint16(hdr[10:]))
	return c.read(4 * w * h)
}

// pointer sends a pointer event with no buttons: a hover.
func (c *rfbClient) pointer(x, y int) { c.pointerMask(0, x, y) }

// click presses and releases the left button at x, y.
func (c *rfbClient) click(x, y int) {
	c.pointerMask(1, x, y)
	c.pointerMask(0, x, y)
}

// pointerMask sends a pointer event with the button and wheel mask.
func (c *rfbClient) pointerMask(mask byte, x, y int) {
	b := []byte{rfbtest.MsgPointerEvent, mask}
	b = binary.BigEndian.AppendUint16(b, uint16(x))
	b = binary.BigEndian.AppendUint16(b, uint16(y))
	c.write(b)
}

func (c *rfbClient) key(sym uint32) {
	b := []byte{rfbtest.MsgKeyEvent, 1, 0, 0}
	b = binary.BigEndian.AppendUint32(b, sym)
	c.write(b)
}

// setDesktopSize sends SetDesktopSize, after a SetEncodings that lists
// ExtendedDesktopSize (-308) the first time: the bridge drops
// SetDesktopSize from a client that hasn't.
func (c *rfbClient) setDesktopSize(w, h int) {
	c.t.Helper()
	if !c.extDesktop {
		c.extDesktop = true
		enc := []byte{2, 0, 0, 1}
		enc = binary.BigEndian.AppendUint32(enc, uint32(0xffffffff-308+1))
		c.write(enc)
	}
	b := []byte{rfbtest.MsgSetDesktopSize, 0}
	b = binary.BigEndian.AppendUint16(b, uint16(w))
	b = binary.BigEndian.AppendUint16(b, uint16(h))
	b = append(b, 1, 0)
	b = append(b, make([]byte, 16)...)
	c.write(b)
}

// viewer opens an interactive (or view-only) stream and completes the
// RFB handshake.
func viewer(t *testing.T, d *dash, name, query string) (*websocket.Conn, *rfbClient) {
	t.Helper()
	c, _, err := dialWS(t, d, name, query, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, newRFBClient(t, c)
}

func waitFakeSize(t *testing.T, fs *fakeSession, w, h int) {
	t.Helper()
	eventually(t, 5*time.Second, fmt.Sprintf("fake desktop at %dx%d", w, h), func() bool {
		cw, ch := fs.vnc.Size()
		return cw == w && ch == h
	})
}

func noResizeOp(t *testing.T, fs *fakeSession, wait time.Duration) {
	t.Helper()
	select {
	case r := <-fs.resizes:
		t.Errorf("unexpected resize op %v", r)
	case <-time.After(wait):
	}
}

func wantResizeOp(t *testing.T, fs *fakeSession, w, h int) {
	t.Helper()
	select {
	case r := <-fs.resizes:
		if r != [2]int{w, h} {
			t.Errorf("resize op %v, want %dx%d", r, w, h)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("no resize op to %dx%d", w, h)
	}
}

func writeRestoreFile(t *testing.T, e *env, rec restoreRecord) string {
	t.Helper()
	dir := RestoreDir(e.p.Runtime)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rec)
	path := filepath.Join(dir, rec.Name+".json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func shortRetries(t *testing.T) {
	t.Helper()
	first, maxWait, timeout := restoreRetryFirst, restoreRetryMax, restoreTimeout
	restoreRetryFirst, restoreRetryMax, restoreTimeout = 100*time.Millisecond, 400*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { restoreRetryFirst, restoreRetryMax, restoreTimeout = first, maxWait, timeout })
}

// restoreHeader is the HeaderRestore of GET /api/sessions/{name}.
func restoreHeader(t *testing.T, d *dash, name string) string {
	t.Helper()
	resp, _ := do(t, http.MethodGet, d.url(proto.PathSessions+"/"+name), "")
	return resp.Header.Get(HeaderRestore)
}

func restoreFileGone(t *testing.T, path string) {
	t.Helper()
	eventually(t, 5*time.Second, "the restore file removed", func() bool {
		_, err := os.Lstat(path)
		return os.IsNotExist(err)
	})
}
