// Package session is the `agent-display session` process: startup, the
// control socket, the run registry, owner watching, the dashboard
// registration and teardown.
//
// Who calls what:
//
//   - internal/cli's `session` command parses flags, loads config and
//     paths, and calls Run with a context that ends on SIGTERM or SIGINT.
//     Run returns the exit status; the CLI exits with it.
//   - Run computes the owner with package resolve (or uses OwnerPID),
//     watches it with a proc.Pidfd, becomes a subreaper (Linux only),
//     allocates the name under alloc.lock (proto.DefaultName,
//     proto.NameCandidate), starts the display through the
//     backend.Backend that session.backend names (newBackend),
//     serves control.sock with proto.Serve and the handlers in
//     control.go, writes session.json, registers with the dashboard
//     through dashboard.Register, and prints the ready line.
//   - The control handlers call package ctl for windows, focus and
//     clip_set, and Display.Command for run.
//   - The attach op (owners.go) holds its connection for the life of an
//     `attach` process. The session stays up while its owner or any
//     attach process runs, and records the agents above the attach
//     processes as co-owners in session.json for the lookup.
//   - human_input_at lives here: dashboard.Registration delivers "input"
//     messages to the OnInput callback, which records the time; the info
//     handler computes human_active from it and session.human_idle.
//     Viewer counts arrive the same way (OnViewers) and are reported by
//     info.
//   - The action log (actions.go) holds the CLI's entries from the
//     action op and the session's own: spans of a person's input (from
//     OnInput), detached programs exiting, the start and the stop.
//   - Resize from a viewer: the session polls Display.Size every
//     SizePoll and, on a change, rewrites session.json and sends an
//     update on the registration. Nothing else reports size changes.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/dashboard"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/version"
	"golang.org/x/sys/unix"
)

const (
	// SizePoll is how often the session checks the desktop size.
	SizePoll = time.Second
	// KillGrace is how long tracked programs get between SIGTERM and
	// SIGKILL at shutdown.
	KillGrace = 5 * time.Second
)

// The smallest desktop a session starts with. Smaller desktops can't
// show a dialog, and openbox and the toolkits misbehave below a few
// hundred pixels.
const (
	MinWidth  = 320
	MinHeight = 200
)

// Options configure one session.
type Options struct {
	// Name is --name; "" derives it from Cwd (proto.DefaultName). A given
	// name that is taken is an error, not suffixed.
	Name string
	// Width and Height are --size; 0 takes session.size from Config.
	Width, Height int
	// OwnerPID is --owner-pid; 0 computes the owner from the process
	// tree.
	OwnerPID int
	// JSON prints the ready line as JSON (--json).
	JSON bool
	// Cwd is the working directory recorded in session.json and used for
	// the default name. Absolute.
	Cwd string
	// Env is the session process's environment. The window manager and
	// bus start from it; it is not the base for `run` programs (each run
	// request carries its caller's environment).
	Env []string

	Config config.Config
	Paths  paths.Paths
	// Backend starts the display; nil means the one session.backend
	// names (newBackend).
	Backend backend.Backend
	// Exe is the agent-display binary, for spawning the dashboard; ""
	// means os.Executable().
	Exe string

	// Stdout gets the ready line and nothing else. Stderr gets the log,
	// which the session also appends to paths.SessionLog(name).
	Stdout, Stderr io.Writer
}

// Run runs a session until it ends and returns the process exit status:
// proto.ExitOK for a normal stop (ctx done, the stop op, the owner and
// every attach process gone, the dashboard's stop), proto.ExitDesktopDied when Xvnc exited, and
// proto.ExitFailure when startup failed (after printing why to Stderr
// and undoing what it started) or the window manager kept crashing.
// deps.Check runs first for the x11 backend, so a missing package fails
// with the same apt line `doctor` prints.
//
// Run takes SIGPIPE for the process (os/signal.Notify, so programs it
// starts still get the default action): when whoever reads the session's
// stdout or stderr goes away, writes there fail with EPIPE instead of
// killing the session without a teardown. The log then goes on to
// session.log only.
//
// Whatever cancels ctx (the CLI cancels it on SIGTERM, SIGINT, SIGHUP
// and SIGQUIT) ends the session with the full teardown, during startup
// too.
func Run(ctx context.Context, o Options) int {
	pipeOnce.Do(func() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) })
	s := newServer(o)
	if code, err := s.start(ctx); err != nil {
		s.log.Error("the session did not start", "err", err)
		s.undoStart()
		return code
	}
	code := s.wait(ctx)
	s.teardown()
	return code
}

// pipeOnce takes SIGPIPE once per process; the channel is never read and
// only has to exist.
var pipeOnce sync.Once

// server holds a running session's state. Run creates one and passes
// server.handle to proto.Serve on control.sock.
type server struct {
	o   Options
	sys sysOps
	ctl controlOps
	// withEnv finds the processes that carry a run token in their
	// environment. It is proc.WithEnvValues outside tests.
	withEnv func(key string, values map[string]bool, timeout time.Duration) ([]proc.EnvMatch, bool)
	// trackTimeout bounds the scan of one track.
	trackTimeout time.Duration
	logw         *logWriter
	log          *slog.Logger

	self  proc.Identity
	owner proc.Process
	// ancestors are the session's ancestors at start and at teardown;
	// teardown never signals them (see protected). Guarded by mu.
	ancestors []proc.Identity
	// exe is this binary, to recognise dashboards among the descendants.
	exe string
	// logMarker is this session's marker in its log directory (see
	// openLog).
	logMarker string
	ownerFd   pidWaiter
	name      string
	disp      backend.Display
	ctlSock   string
	logFile   *capFile

	// life ends when the session has torn down; background work (owner
	// watch, registered pids, the registration) runs under it.
	life       context.Context
	endLife    context.CancelFunc
	serveStop  context.CancelFunc
	serveDone  chan struct{}
	regCancel  context.CancelFunc
	dirCreated bool

	stopCh   chan struct{}
	stopOnce sync.Once
	stopWhy  string

	writeMu sync.Mutex // session.json writes, in order
	sizeMu  sync.Mutex // refreshSize and resize, one at a time
	trackMu sync.Mutex // track, one at a time

	// pidsMu orders writes of the pids file (savePIDs); pidsClosed,
	// set under it before the session directory goes, stops them.
	pidsMu     sync.Mutex
	pidsClosed bool

	// logsEnded is set at teardown; detached programs' logs drop output
	// from then on (capFile.ended).
	logsEnded atomic.Bool

	// shimsMade is set once the shim root exists, so a failed start
	// removes it.
	shimsMade bool

	scanMu  sync.Mutex // guards scanCur
	scanCur *scanCall  // the scan in flight (scanWithin), or nil

	// startMu is held for reading while a run or register request adds
	// a program, and for writing when teardown sets stopping, so that
	// teardown sees every program a request started.
	startMu sync.RWMutex

	mu       sync.Mutex
	info     proto.SessionInfo
	reg      registrar
	runs     []*runEntry
	nextRun  int
	nextLog  int
	stopping bool
	humanAt  *time.Time
	viewers  int
	zombies  map[int]time.Time
	// tracked are the programs and descendants seen by the last track.
	tracked map[proc.Identity]bool
	// tokens are the sessenv.EnvRun values given to runs: the session's
	// own for detached programs and each registered foreground process's.
	tokens map[string]bool
	// tokensChanged makes the next track rewrite the pids file.
	tokensChanged bool
	// tokenMiss counts, per token of an ended run, the complete scans in
	// a row that found no process carrying it (pruneTokensLocked).
	tokenMiss map[string]int
	// tokensFull is set once a token could not be recorded.
	tokensFull bool
	// endedLogs are the logs of ended detached runs, oldest first
	// (pruneRunLogsLocked).
	endedLogs []string
	// br is the managed browser (browser.go).
	br browserState
	// owners are the owner and the attach processes (owners.go).
	owners ownerSet
	// attachWG counts the attach connections being held.
	attachWG sync.WaitGroup
	// asks is the open ask (ask.go).
	asks askState
	// acts is the action log (actions.go).
	acts actionLog
	// endWhy is why wait returned, for the stopping entry.
	endWhy string
}

func newServer(o Options) *server {
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	if o.Stdout == nil {
		o.Stdout = io.Discard
	}
	if o.Env == nil {
		o.Env = os.Environ()
	}
	// A session started from a program on another session's desktop
	// inherits that program's run token. Nothing the session starts may
	// carry it (its helpers, the bus and the dashboard would count as
	// the outer session's programs and be killed by its teardown ahead
	// of this session), so it is dropped here, before anything starts.
	// The session process itself still shows it in /proc/<pid>/environ,
	// which can't change; the outer teardown then signals this process
	// only (isNestedSession) and leaves the rest to its teardown.
	o.Env = withoutEnv(o.Env, sessenv.EnvRun)
	os.Unsetenv(sessenv.EnvRun)
	s := &server{o: o, sys: defaultSys, ctl: defaultCtl, withEnv: proc.WithEnvValues, trackTimeout: trackTimeout, stopCh: make(chan struct{}), zombies: map[int]time.Time{}}
	s.logw = &logWriter{ws: []io.Writer{o.Stderr}}
	s.log = slog.New(slog.NewTextHandler(s.logw, nil))
	s.life, s.endLife = context.WithCancel(context.Background())
	return s
}

// withoutEnv returns env without the entries for key.
func withoutEnv(env []string, key string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k != key {
			out = append(out, e)
		}
	}
	return out
}

// requestStop begins shutdown, once; why goes to the log.
func (s *server) requestStop(why string) {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopWhy = why
		s.mu.Unlock()
		close(s.stopCh)
	})
}

func (s *server) registration() registrar {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reg == nil {
		return nopRegistrar{}
	}
	return s.reg
}

// start runs the startup sequence described in the package comment, up
// to the ready line. On error it returns the exit status, and Run calls
// undoStart to clean up.
func (s *server) start(ctx context.Context) (int, error) {
	o := &s.o
	cfg := o.Config.Session
	if o.Backend == nil {
		b, err := newBackend(o.Config, o.Paths)
		if err != nil {
			return proto.ExitFailure, err
		}
		o.Backend = b
	}
	if o.Width == 0 || o.Height == 0 {
		o.Width, o.Height = cfg.Size.W, cfg.Size.H
	}
	// A bad --size is a usage error.
	if err := s.checkSize(o.Width, o.Height); err != nil {
		return proto.ExitUsage, err
	}
	if o.Name != "" && !proto.ValidName(o.Name) {
		return proto.ExitFailure, fmt.Errorf("bad session name %q: it must match [a-z0-9][a-z0-9-]{0,31}", o.Name)
	}
	if !filepath.IsAbs(o.Cwd) {
		return proto.ExitFailure, fmt.Errorf("working directory %q is not absolute", o.Cwd)
	}

	var err error
	if s.self, err = s.sys.Self(); err != nil {
		return proto.ExitFailure, fmt.Errorf("reading this process: %w", err)
	}
	s.addAncestors()
	if s.exe = o.Exe; s.exe == "" {
		s.exe, _ = os.Executable()
	}
	switch {
	case o.OwnerPID < 0 || o.OwnerPID == 1:
		return proto.ExitUsage, fmt.Errorf("--owner-pid %d: the owner must be a process other than init", o.OwnerPID)
	case o.OwnerPID == s.self.PID:
		return proto.ExitUsage, fmt.Errorf("--owner-pid %d is the session itself", o.OwnerPID)
	case o.OwnerPID != 0:
		s.owner, err = s.sys.OwnerByPID(o.OwnerPID)
	default:
		s.owner, err = s.sys.Owner(s.self.PID, resolve.RulesFrom(o.Config.Owner))
	}
	if err != nil {
		return proto.ExitFailure, fmt.Errorf("finding the owner: %w", err)
	}
	if w := ownerWarning(s.owner, o.OwnerPID != 0); w != "" {
		s.log.Warn(w, "owner_pid", s.owner.PID, "owner", ownerExe(s.owner))
	}
	if s.ownerFd, err = s.sys.OpenPidfd(s.owner.Identity); err != nil {
		return proto.ExitFailure, fmt.Errorf("the owner (pid %d) is gone: %w", s.owner.PID, err)
	}
	s.mu.Lock()
	s.owners.owner = s.owner.Identity
	s.mu.Unlock()
	go s.watchOwner()

	unix.Umask(0o077)
	// On macOS this does nothing: there is no subreaper, and orphans of
	// the session's programs reparent to launchd. Teardown still finds
	// them through the descendants that track remembers, the run tokens
	// in their environment, and the process groups of detached programs
	// (see scan); what it can miss is a process that starts and leaves
	// its parent within one track interval without the run token.
	if err := s.sys.SetChildSubreaper(); err != nil {
		return proto.ExitFailure, fmt.Errorf("becoming a subreaper: %w", err)
	}

	if err := o.Paths.EnsureRuntime(); err != nil {
		return proto.ExitFailure, err
	}
	s.info = proto.SessionInfo{
		Schema: proto.SessionSchema, PID: s.self.PID, Start: s.self.Start,
		Owner: proto.Owner{PID: s.owner.PID, Start: s.owner.Start, Exe: ownerExe(s.owner), Cmdline: proto.CapArgv(s.owner.Argv, proto.MaxStoredArgv)},
		Cwd:   o.Cwd, Backend: proto.BackendX11, Width: o.Width, Height: o.Height,
		State: proto.StateStarting, StartedAt: now(), Version: version.Version,
		BootID: proto.BootID(), PIDNS: proto.PIDNamespace(),
	}
	if s.name, err = s.allocName(); err != nil {
		return proto.ExitFailure, err
	}
	if err := s.openLog(); err != nil {
		return proto.ExitFailure, err
	}
	// The URL opener shims exist before anything runs on the desktop
	// (openbox and the bus get the same PATH as programs). Without them
	// a link opened on the desktop would reach the real desktop's
	// browser, so a failure here fails the start.
	if err := s.writeShims(); err != nil {
		return proto.ExitFailure, fmt.Errorf("writing the URL opener shims: %w", err)
	}
	s.log.Info("starting", "name", s.name, "owner_pid", s.owner.PID, "owner", s.info.Owner.Exe)

	// A stop request (the owner exiting) aborts the wait for the desktop.
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-s.stopCh:
			cancel()
		case <-sctx.Done():
		}
	}()
	dir := o.Paths.SessionDir(s.name)
	disp, err := o.Backend.Start(sctx, backend.StartOptions{
		Name: s.name, Dir: dir, Width: o.Width, Height: o.Height,
		DisplayBase: cfg.DisplayBase, AllocLock: o.Paths.AllocLock(), Bus: true,
		Shims: s.shimDir(), Data: s.shimData(),
		Env: o.Env, Log: s.logw,
	})
	if err != nil {
		code := proto.ExitFailure
		if errors.Is(err, backend.ErrDisplayDied) {
			code = proto.ExitDesktopDied
		}
		if sctx.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("%s during startup", s.stopReason())
		}
		return code, fmt.Errorf("starting the desktop: %w", err)
	}
	s.disp = disp
	di := disp.Info()

	s.ctlSock = o.Paths.ControlSock(s.name)
	if err := paths.CheckSocketPath(s.ctlSock); err != nil {
		return proto.ExitFailure, err
	}
	os.Remove(s.ctlSock)
	l, err := net.Listen("unix", s.ctlSock)
	if err != nil {
		return proto.ExitFailure, fmt.Errorf("listening on %s: %w", s.ctlSock, err)
	}
	if err := os.Chmod(s.ctlSock, 0o600); err != nil {
		l.Close()
		return proto.ExitFailure, err
	}
	// session.json says ready before control.sock accepts anything, and
	// control.sock is bound (connections wait in its backlog) before
	// session.json says ready. So a reader that sees state ready can use
	// control.sock at once, and one that sees starting gets no answer
	// until the session is ready (or EOF if startup fails).
	beforeReady()
	s.mu.Lock()
	s.info.Display = di.Display
	s.info.Bus = di.Bus != ""
	if dd, ok := disp.(backend.Describer); ok {
		dd.Describe(&s.info)
	}
	s.info.State = proto.StateReady
	info := s.info
	runs := s.runInfosLocked()
	s.mu.Unlock()
	if err := s.saveInfo(); err != nil {
		l.Close()
		return proto.ExitFailure, fmt.Errorf("writing session.json: %w", err)
	}
	sctl, stopServe := context.WithCancel(context.Background())
	s.serveStop = stopServe
	s.serveDone = make(chan struct{})
	go func() {
		defer close(s.serveDone)
		if err := s.serve(sctl, l); err != nil {
			s.log.Error("control socket", "err", err)
		}
	}()

	// The first registration attempt ends early when the session is told
	// to stop.
	rctx, rcancel := context.WithCancel(ctx)
	s.regCancel = rcancel
	go func() {
		select {
		case <-s.stopCh:
			rcancel()
		case <-rctx.Done():
		}
	}()
	reg, regErr := register(rctx, info, runs, dashboard.ClientOptions{
		Config: o.Config, Paths: o.Paths, Exe: o.Exe, Log: s.log,
		OnInput: func(at time.Time) {
			s.mu.Lock()
			s.humanAt = &at
			s.mu.Unlock()
			s.noteHumanInput(at)
		},
		OnViewers: func(n int) {
			s.mu.Lock()
			s.viewers = n
			s.mu.Unlock()
		},
		OnStop: func() { s.requestStop("the dashboard's stop button") },
	})
	if reg == nil {
		reg = nopRegistrar{}
	}
	s.mu.Lock()
	s.reg = reg
	s.mu.Unlock()
	ready := proto.Ready{Name: s.name, Display: di.Display, Width: o.Width, Height: o.Height, DashboardURL: reg.URL(), PID: s.self.PID}
	if regErr != nil {
		ready.DashboardURL, ready.DashboardError = "", regErr.Error()
		s.log.Warn("dashboard unavailable", "err", regErr)
	}
	line := ready.Line()
	if o.JSON {
		line = ready.JSON()
	}
	if _, err := io.WriteString(o.Stdout, line+"\n"); err != nil {
		s.log.Warn("writing the ready line", "err", err)
	}
	s.log.Info("ready", "display", di.Display, "size", info.Size(), "bus", info.Bus)
	s.logStarted(di.Display, info.Width, info.Height)
	return proto.ExitOK, nil
}

func ownerExe(p proc.Process) string {
	if p.Exe != "" {
		return p.Exe
	}
	if len(p.Argv) > 0 {
		return p.Argv[0]
	}
	return p.Comm
}

func (s *server) stopReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopWhy == "" {
		return "stopped"
	}
	return s.stopWhy
}

// watchOwner handles the owner's exit (ownerGone): a stop, unless attach
// processes keep the session up.
func (s *server) watchOwner() {
	if err := s.ownerFd.Wait(s.life); err != nil {
		if s.life.Err() == nil {
			s.log.Error("watching the owner", "err", err)
		}
		return
	}
	s.ownerGone()
}

// wait runs until something ends the session and returns the exit
// status.
func (s *server) wait(ctx context.Context) int {
	size := time.NewTicker(SizePoll)
	defer size.Stop()
	reap := time.NewTicker(time.Second)
	defer reap.Stop()
	touch := time.NewTicker(shimTouchEvery)
	defer touch.Stop()
	go s.watchInputLock()
	for {
		select {
		case <-ctx.Done():
			s.log.Info("stopping", "reason", "signal")
			s.endWhy = "a signal"
			return proto.ExitOK
		case <-s.stopCh:
			s.log.Info("stopping", "reason", s.stopReason())
			s.endWhy = s.stopReason()
			return proto.ExitOK
		case <-s.disp.Done():
			err := s.disp.Err()
			s.log.Error("stopping", "reason", "the desktop ended", "err", err)
			s.endWhy = fmt.Sprintf("the desktop ended (%v)", err)
			if errors.Is(err, backend.ErrDisplayDied) {
				return proto.ExitDesktopDied
			}
			return proto.ExitFailure
		case <-size.C:
			s.pollSize()
		case <-reap.C:
			s.reapOrphans(false)
			s.endHumanSpan(false)
			go s.trackIfIdle()
		case <-touch.C:
			s.touchShims()
		}
	}
}

// pollSize notices a viewer resizing the desktop. It runs on the main
// loop, so it never waits for sizeMu: while a resize request holds it
// (Xvnc can be slow to resize) this poll is skipped, and signals and
// stop are still handled at once.
func (s *server) pollSize() {
	if !s.sizeMu.TryLock() {
		return
	}
	defer s.sizeMu.Unlock()
	ctx, cancel := context.WithTimeout(s.life, 2*time.Second)
	defer cancel()
	s.refreshSizeLocked(ctx)
}

// refreshSize reads the live desktop size and, when it changed, records
// it in session.json and sends the dashboard an update. A desktop that a
// viewer shrank below MinWidth x MinHeight is resized back up to the
// minimum on the short side first. It returns the size now recorded.
func (s *server) refreshSize(ctx context.Context) (int, int, error) {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	return s.refreshSizeLocked(ctx)
}

// refreshSizeLocked is refreshSize with sizeMu held.
func (s *server) refreshSizeLocked(ctx context.Context) (int, int, error) {
	w, h, err := s.disp.Size(ctx)
	if err != nil {
		return 0, 0, err
	}
	if (w < MinWidth || h < MinHeight) && !s.isStopping() {
		nw, nh := max(w, MinWidth), max(h, MinHeight)
		s.log.Warn("the desktop was resized below the minimum; restoring it", "size", fmt.Sprintf("%dx%d", w, h), "min", fmt.Sprintf("%dx%d", MinWidth, MinHeight))
		if err := s.disp.Resize(ctx, nw, nh); err != nil {
			s.log.Error("restoring the minimum size", "err", err)
		} else if w2, h2, err := s.disp.Size(ctx); err == nil {
			w, h = w2, h2
		}
	}
	s.mu.Lock()
	if w == s.info.Width && h == s.info.Height {
		s.mu.Unlock()
		return w, h, nil
	}
	s.info.Width, s.info.Height = w, h
	info := s.info
	s.mu.Unlock()
	s.log.Info("desktop resized", "size", info.Size())
	if err := s.saveInfo(); err != nil {
		s.log.Error("writing session.json", "err", err)
	}
	s.registration().Update(info)
	return w, h, nil
}

// checkSize refuses a desktop size outside MinWidth x MinHeight to
// session.max_size.
func (s *server) checkSize(w, h int) error {
	max := s.o.Config.Session.MaxSize
	if w < MinWidth || h < MinHeight || w > max.W || h > max.H {
		return fmt.Errorf("size %dx%d is outside %dx%d to %s (session.max_size)", w, h, MinWidth, MinHeight, max)
	}
	return nil
}

// saveInfo writes the current session.json.
func (s *server) saveInfo() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	info := s.info
	s.mu.Unlock()
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return paths.WriteFileAtomic(s.o.Paths.SessionJSON(info.Name), append(b, '\n'), 0o600)
}

// ownerWarning returns a warning when the owner can't end the session
// in practice: init, or a systemd user manager, which live until the
// machine or the login ends. That happens when the session is started
// straight from a terminal emulator or a service, or with --owner-pid
// naming such a process (given says so).
func ownerWarning(p proc.Process, given bool) string {
	advice := "; pass --owner-pid with the agent's pid"
	if given {
		advice = "; give --owner-pid the agent's pid instead"
	}
	if p.PID == 1 {
		return "the owner is init (pid 1), so the session ends only with stop or a signal" + advice
	}
	if p.Name() == "systemd" && len(p.Argv) > 1 && slices.Contains(p.Argv[1:], "--user") {
		return "the owner is a systemd user manager, so the session ends only with stop or a signal" + advice
	}
	return ""
}
