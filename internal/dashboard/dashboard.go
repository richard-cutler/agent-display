// Package dashboard is the singleton dashboard process and the client
// side a session uses to reach it.
//
// Server side (Run): takes dashboard.lock, scans sessions/*/session.json,
// listens on dashboard.sock for registrations and on dashboard.listen for
// HTTP (the API in proto/api.go, the SSE stream, the embedded frontend
// from package web, and the WebSocket bridge to each session's vnc.sock
// through rfb.Bridge), and exits dashboard.grace after the last
// registration closes.
//
// How it reaches a session:
//
//   - windows and focus (API) go to the session's control.sock with
//     proto.Call (ops windows, focus).
//   - stop (API) sends a "stop" message on the session's registration
//     connection; if the session isn't registered (scan only), it falls
//     back to the control socket's stop op.
//   - human input seen by the bridge (rfb.BridgeOptions.Input) becomes an
//     "input" message on the registration connection, at most once per
//     proto.InputInterval per session. The dashboard also keeps the time
//     itself to compute APISession.HumanActive with session.human_idle.
//     While that is false the bridge drops hovers (rfb.BridgeOptions.
//     Interacting), so only a click, scroll or key starts it.
//   - viewer counts are sent to the session as "viewers" messages when
//     they change and right after a register.
//   - screenshots dial vnc.sock with rfb.DialSocket and use rfb.Shoot,
//     at most rfb.MaxConcurrentShots at once (rfb.Slots).
//
// Client side (Register, in client.go): connect-or-spawn and the held
// registration connection with reconnects.
package dashboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/rfb"
	"github.com/richard-cutler/agent-display/web"
)

// ErrRunning is returned by Run when another dashboard holds
// dashboard.lock; the `dashboard` command exits 0 for it.
var ErrRunning = errors.New("a dashboard is already running")

// Options configure the dashboard process.
type Options struct {
	Config config.Config
	Paths  paths.Paths
	// Log gets the dashboard's log (stderr, which the spawner points at
	// paths.DashboardLog()).
	Log io.Writer

	// Test hooks; nil means the real thing.

	// scan lists the live sessions at startup and on each rescan.
	scan func() ([]proto.SessionInfo, error)
	// alive reports whether a session whose registration closed is still
	// running.
	alive func(proto.SessionInfo) bool
	// assets is the frontend.
	assets fs.FS
	// ready is called with the HTTP address once both listeners are up.
	ready func(httpAddr string)
	// beforeExit runs after a grace exit has closed dashboard.sock and
	// the HTTP listener, before dashboard.lock is released.
	beforeExit func()
	// inputSent is called, with the server's lock held, for each input
	// message: the input time it carries and when it was sent.
	inputSent func(at, sent time.Time)
	// logLevel is the lowest level logged; zero is Info.
	logLevel slog.Level
	// now is the clock for open sessions; nil is time.Now.
	now func() time.Time
}

// Timing that tests shorten.
var (
	// lockWait is how long a new dashboard waits for dashboard.lock when
	// the holder doesn't answer on dashboard.sock (it is exiting). An
	// exiting dashboard holds the lock for up to about 10 s after
	// closing dashboard.sock (HTTP shutdown 2 s, registrations 3 s,
	// viewer streams 3 s, restore file writes 2 s, in run), so this is
	// longer.
	lockWait = 15 * time.Second
	// listenRetry is how long Run retries binding the HTTP port. It is
	// shorter than proto.SpawnWait, so a session that spawned this
	// dashboard sees a taken port as its exit status, not as a timeout.
	listenRetry = proto.SpawnWait / 2
	// rescanInterval is how often sessions known only from the scan are
	// checked again.
	rescanInterval = 2 * time.Second
	// registerTimeout bounds the wait for the first message on a new
	// registration connection.
	registerTimeout = 10 * time.Second
)

// Run is the `dashboard` command. It returns nil after a grace-period
// exit or when ctx ends (SIGTERM), ErrRunning when another dashboard
// holds the lock, or an error if it can't listen (after retrying the
// HTTP port for up to 5 s, for the handover from an exiting dashboard).
func Run(ctx context.Context, o Options) error {
	s, err := newServer(o)
	if err != nil {
		return err
	}
	return s.run(ctx)
}

// server is one dashboard process.
type server struct {
	o      Options
	cfg    config.Config
	p      paths.Paths
	log    *slog.Logger
	assets fs.FS
	scan   func() ([]proto.SessionInfo, error)
	alive  func(proto.SessionInfo) bool
	shots  *rfb.Slots

	// token is the dashboard token in token mode, "" otherwise.
	token string
	// browsers are the sessions /api/open handed out (open.go).
	browsers *browserSessions
	// refusals rate-limits the log lines of refused requests.
	refusals refusalLimiter
	// restores writes pending size restores to disk (restore.go).
	restores *restoreFiles
	// restoreSeq orders restore file writes; s.mu guards it.
	restoreSeq uint64
	// port is the HTTP port actually bound, for the Host check.
	port string

	// ctx ends when the dashboard shuts down; streams and SSE handlers
	// derive from it.
	ctx    context.Context
	cancel context.CancelCauseFunc

	mu       sync.Mutex
	sessions map[string]*entry
	// removed is when each name was last removed, for rescan.
	removed map[string]time.Time
	subs    map[*subscriber]struct{}
	streams int
	// tileStreams counts the grid tiles among streams.
	tileStreams int
	// eventStreams counts open event WebSockets, for the shutdown wait.
	eventStreams int
	shutting     bool
	grace        *time.Timer
	graceGen     int
	exit         chan struct{}

	wg sync.WaitGroup
}

var errShutdown = errors.New("the dashboard is shutting down")

func newServer(o Options) (*server, error) {
	host, _, err := net.SplitHostPort(o.Config.Dashboard.Listen)
	if err != nil {
		return nil, fmt.Errorf("dashboard.listen %q: %w", o.Config.Dashboard.Listen, err)
	}
	if !config.IsLoopback(host) && !o.Config.Dashboard.Token {
		return nil, fmt.Errorf("dashboard.listen %q is not a loopback address; set dashboard.token = true to listen there", o.Config.Dashboard.Listen)
	}
	var w io.Writer = io.Discard
	if o.Log != nil {
		w = newCappedWriter(o.Log)
	}
	now := o.now
	if now == nil {
		now = time.Now
	}
	s := &server{
		o:        o,
		cfg:      o.Config,
		p:        o.Paths,
		log:      slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: o.logLevel})),
		browsers: newBrowserSessions(now),
		restores: newRestoreFiles(o.Paths.Runtime),
		assets:   o.assets,
		scan:     o.scan,
		alive:    o.alive,
		shots:    rfb.NewSlots(rfb.MaxConcurrentShots),
		sessions: map[string]*entry{},
		removed:  map[string]time.Time{},
		subs:     map[*subscriber]struct{}{},
		exit:     make(chan struct{}),
	}
	if s.assets == nil {
		s.assets = web.FS()
	}
	if s.scan == nil {
		s.scan = func() ([]proto.SessionInfo, error) { return resolve.Live(proc.Host, s.p) }
	}
	if s.alive == nil {
		s.alive = s.aliveOnHost
	}
	return s, nil
}

// aliveOnHost reports whether info's session.json still names the same
// process and that process runs.
func (s *server) aliveOnHost(info proto.SessionInfo) bool {
	b, err := paths.ReadFileNoFollow(s.p.SessionJSON(info.Name), proto.MaxSessionJSON)
	if err != nil {
		return false
	}
	cur, err := proto.ParseSessionInfo(b)
	if err != nil || cur.ID() != info.ID() {
		return false
	}
	return proc.Alive(proc.Host, cur.ID())
}

func (s *server) run(ctx context.Context) error {
	if err := s.p.EnsureRuntime(); err != nil {
		return err
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	removePID := s.writePIDFile()
	defer removePID()

	if s.cfg.Dashboard.Token {
		if s.token, err = config.EnsureToken(s.p.TokenFile()); err != nil {
			return fmt.Errorf("dashboard token: %w", err)
		}
	}
	hl, err := listenHTTP(ctx, s.cfg.Dashboard.Listen)
	if err != nil {
		return err
	}
	_, s.port, _ = net.SplitHostPort(hl.Addr().String())
	sock := s.p.DashboardSock()
	rl, err := listenUnix(sock)
	if err != nil {
		hl.Close()
		return err
	}

	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	defer s.cancel(errShutdown)

	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
	}
	s.log.Info("dashboard running", "pid", os.Getpid(), "http", hl.Addr().String(), "sock", sock, "token", s.token != "")

	s.rescan()
	s.loadRestores()
	s.mu.Lock()
	s.updateGrace()
	s.mu.Unlock()

	httpDone := make(chan error, 1)
	go func() { httpDone <- srv.Serve(hl) }()
	acceptDone := make(chan struct{})
	go func() { defer close(acceptDone); s.acceptLoop(rl) }()
	go s.rescanLoop()

	if s.o.ready != nil {
		s.o.ready(hl.Addr().String())
	}

	var result error
	select {
	case <-ctx.Done():
		s.log.Info("dashboard stopping", "reason", context.Cause(ctx))
	case <-s.exit:
		s.log.Info("dashboard exiting: no sessions registered for the grace period", "grace", s.cfg.Dashboard.Grace.Duration)
	case err := <-httpDone:
		result = fmt.Errorf("http server: %w", err)
		s.log.Error("http server failed", "err", err)
	}

	s.mu.Lock()
	s.shutting = true
	s.stopGrace()
	s.mu.Unlock()
	rl.Close()
	os.Remove(sock)
	<-acceptDone
	s.cancel(errShutdown)
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = srv.Shutdown(sctx)
	cancel()
	srv.Close()
	s.closeAll()
	waitTimeout(&s.wg, 3*time.Second)
	// Viewer streams are hijacked, so Shutdown doesn't wait for them;
	// give their close handshakes (1001) a moment.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		n := s.streams + s.eventStreams
		s.mu.Unlock()
		if n == 0 {
			break
		}
	}
	s.restores.finish(2 * time.Second)
	if s.o.beforeExit != nil {
		s.o.beforeExit()
	}
	return result
}

// lock takes dashboard.lock. When another process holds it and answers
// on dashboard.sock, that is a running dashboard and lock returns
// ErrRunning at once. When the holder doesn't answer, it is starting or
// shutting down after its grace period; lock waits up to lockWait for it.
func (s *server) lock(ctx context.Context) (*paths.Lock, error) {
	deadline := time.Now().Add(lockWait)
	for {
		l, err := paths.TryLock(s.p.DashboardLock())
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, paths.ErrLocked) {
			return nil, err
		}
		if c, err := net.DialTimeout("unix", s.p.DashboardSock(), time.Second); err == nil {
			c.Close()
			return nil, ErrRunning
		}
		if time.Now().After(deadline) {
			return nil, ErrRunning
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// PIDFile is <runtime>/dashboard.pid: "<pid> <start time>\n" of the
// dashboard that holds dashboard.lock, written after the lock is taken
// and removed before it is released. Sessions use it to recognise the
// dashboard in teardown.
func PIDFile(runtime string) string { return filepath.Join(runtime, "dashboard.pid") }

// writePIDFile writes PIDFile and returns a function that removes it if
// it still names this process.
func (s *server) writePIDFile() func() {
	self, err := proc.Self()
	if err != nil {
		s.log.Warn("dashboard.pid: reading this process's start time", "err", err)
		return func() {}
	}
	path := PIDFile(s.p.Runtime)
	content := fmt.Sprintf("%d %d\n", self.PID, self.Start)
	if err := paths.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		s.log.Warn("writing dashboard.pid", "err", err)
		return func() {}
	}
	return func() {
		if b, err := paths.ReadFileNoFollow(path, 256); err == nil && string(b) == content {
			os.Remove(path)
		}
	}
}

// listenHTTP binds addr, retrying for listenRetry while the address is
// in use.
func listenHTTP(ctx context.Context, addr string) (net.Listener, error) {
	deadline := time.Now().Add(listenRetry)
	for {
		l, err := net.Listen("tcp", addr)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) || time.Now().After(deadline) {
			return nil, fmt.Errorf("listening on %s: %w", addr, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// listenUnix replaces any stale socket at path (the caller holds
// dashboard.lock) and listens there with mode 0600.
func listenUnix(path string) (net.Listener, error) {
	if err := paths.CheckSocketPath(path); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (s *server) acceptLoop(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		s.wg.Go(func() {
			s.serveReg(c)
		})
	}
}

// updateGrace starts the grace timer when no session is known and stops
// it when one is. s.mu must be held.
func (s *server) updateGrace() {
	if s.shutting {
		return
	}
	if len(s.sessions) > 0 {
		s.stopGrace()
		return
	}
	if s.grace != nil {
		return
	}
	s.graceGen++
	gen := s.graceGen
	s.grace = time.AfterFunc(s.cfg.Dashboard.Grace.Duration, func() { s.graceFired(gen) })
}

func (s *server) stopGrace() {
	if s.grace != nil {
		s.grace.Stop()
		s.grace = nil
	}
	s.graceGen++
}

func (s *server) graceFired(gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.graceGen || s.shutting || len(s.sessions) > 0 {
		return
	}
	// From here on new registrations are refused, so a session that
	// connects now reconnects and spawns the next dashboard.
	s.shutting = true
	s.grace = nil
	close(s.exit)
}

// rescan merges the live sessions from the scan: unknown ones are added
// as unregistered, unregistered ones no longer live are removed. The
// scan reads files without s.mu, so changes made while it ran win: a
// session removed meanwhile is not added back, and one that lost its
// registration meanwhile is not removed.
func (s *server) rescan() {
	began := time.Now()
	live, err := s.scan()
	if err != nil {
		s.log.Warn("scanning sessions", "err", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutting {
		return
	}
	seen := map[string]bool{}
	for _, info := range live {
		if !proto.ValidName(info.Name) {
			continue
		}
		seen[info.Name] = true
		e := s.sessions[info.Name]
		switch {
		case e == nil:
			if s.removed[info.Name].After(began) {
				continue
			}
			e = newEntry(info)
			s.sessions[info.Name] = e
			s.broadcastSession(e)
		case e.reg == nil && !reflect.DeepEqual(e.info, info):
			old := size{e.info.Width, e.info.Height}
			e.info = info
			s.sizeReported(info.Name, e, old)
			if info.State == proto.StateStopping {
				s.markStopping(e)
			}
			s.broadcastSession(e)
		}
	}
	for name, e := range s.sessions {
		if e.reg == nil && !seen[name] && !e.unregAt.After(began) {
			s.remove(name, e)
		}
	}
	s.updateGrace()
}

func (s *server) rescanLoop() {
	t := time.NewTicker(rescanInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.rescan()
		}
	}
}

// closeAll ends every registration connection and SSE subscriber.
func (s *server) closeAll() {
	s.mu.Lock()
	var regs []*regConn
	for _, e := range s.sessions {
		if e.reg != nil {
			regs = append(regs, e.reg)
		}
		s.stopTimers(e)
	}
	for sub := range s.subs {
		sub.drop()
	}
	s.mu.Unlock()
	for _, r := range regs {
		r.close()
	}
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}
