// This file is the session's side of the dashboard: Register, the held
// registration connection with its reconnects, and spawning a dashboard
// when none answers.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// ClientOptions configure a session's registration.
type ClientOptions struct {
	Config config.Config
	Paths  paths.Paths
	// Exe is the binary spawned as `<Exe> dashboard`; "" means
	// os.Executable().
	Exe string
	Log *slog.Logger

	// Callbacks for dashboard-to-session messages. They run on the
	// registration's reader goroutine, one at a time, and must not block.
	// nil ignores the message.
	OnInput   func(at time.Time)
	OnViewers func(n int)
	OnStop    func()
}

// ackWait bounds the wait for the dashboard's first message (the viewers
// message it sends right after a register) on a new connection. A
// connection the dashboard closes before that, because it was shutting
// down, is retried at once.
var ackWait = proto.SpawnWait

// connectTries is how many times one connect attempt retries a
// connection the dashboard closed before acknowledging it.
const connectTries = 3

// Registration is a session's held connection to the dashboard. It
// keeps the latest session info and runs, and resends them in a
// register message after every reconnect.
type Registration struct {
	o   ClientOptions
	log *slog.Logger
	exe string

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	info     proto.SessionInfo
	runs     []proto.RunInfo
	stopping bool
	conn     *clientConn
}

// Backoff for spawning a dashboard after a spawned one failed (exited
// with an error, or did not answer within proto.SpawnWait: its port
// taken by another program, say). It is recorded in paths.SpawnFailed,
// so it holds for every session in the runtime directory, and doubles
// with each failure up to maxSpawnBackoff. Sessions keep dialling
// meanwhile, so a dashboard started by hand is found at once.
var (
	minSpawnBackoff = time.Minute
	maxSpawnBackoff = 15 * time.Minute
)

// spawnFailure is the content of paths.SpawnFailed.
type spawnFailure struct {
	At      time.Time     `json:"at"`
	Backoff time.Duration `json:"backoff"`
	// Listen is the address the failed dashboard was to serve, and
	// Taken says whether something else held it when the spawn failed.
	// A failure caused by a taken address is over as soon as the
	// address is free again, so spawnBlocked then lets a spawn through.
	Listen string `json:"listen,omitempty"`
	Taken  bool   `json:"taken,omitempty"`
}

func readSpawnFailure(p paths.Paths) (spawnFailure, bool) {
	b, err := paths.ReadFileNoFollow(p.SpawnFailed(), 4096)
	if err != nil {
		return spawnFailure{}, false
	}
	var f spawnFailure
	if json.Unmarshal(b, &f) != nil || f.Backoff <= 0 {
		return spawnFailure{}, false
	}
	return f, true
}

// spawnBlocked returns until when spawning is held off, if it is.
// Invariant: a backoff recorded because the listen address was taken
// never holds off a spawn once that address can be bound again; any
// other failure holds for its whole backoff.
func spawnBlocked(p paths.Paths, now time.Time) (time.Time, bool) {
	return spawnBlockedFor(p, now, "")
}

// spawnBlockedFor is spawnBlocked for a session whose dashboard.listen
// is listen ("" when unknown).
func spawnBlockedFor(p paths.Paths, now time.Time, listen string) (time.Time, bool) {
	f, ok := readSpawnFailure(p)
	if !ok {
		return time.Time{}, false
	}
	if f.Taken && listen != "" && f.Listen == listen && listenFree(listen) {
		return time.Time{}, false
	}
	until := f.At.Add(f.Backoff)
	// A clock set back would otherwise hold spawning off for long.
	if now.Before(until) && !now.Before(f.At) {
		return until, true
	}
	return time.Time{}, false
}

// recordSpawnFailure doubles the backoff in paths.SpawnFailed and
// returns it. spawn.lock is held.
func recordSpawnFailure(p paths.Paths, now time.Time) time.Duration {
	return recordSpawnFailureFor(p, now, "")
}

// recordSpawnFailureFor is recordSpawnFailure that also records whether
// listen was taken at the time.
func recordSpawnFailureFor(p paths.Paths, now time.Time, listen string) time.Duration {
	f, _ := readSpawnFailure(p)
	b := min(max(2*f.Backoff, minSpawnBackoff), maxSpawnBackoff)
	nf := spawnFailure{At: now, Backoff: b}
	if listen != "" {
		nf.Listen, nf.Taken = listen, !listenFree(listen)
	}
	data, _ := json.Marshal(nf)
	paths.WriteFileAtomic(p.SpawnFailed(), data, 0o600)
	return b
}

// Register connects to dashboard.sock and sends register, spawning a
// dashboard first if none answers: it takes spawn.lock, dials again,
// starts `<Exe> dashboard` in its own session with stdin /dev/null and
// stdout and stderr appended to paths.DashboardLog(), and waits up to
// proto.SpawnWait for it to answer.
//
// It always returns a usable *Registration. The error is the first
// attempt's failure, for the ready line ("dashboard unavailable
// (<err>)"); the Registration keeps retrying in the background with
// backoff from proto.ReconnectMin to proto.ReconnectMax, as it does
// after a dropped connection. Close stops it.
//
// The spawned dashboard is a child of the calling process in its own
// session and process group; SpawnedPIDs lists it so a subreaper's
// teardown can leave it running.
func Register(ctx context.Context, info proto.SessionInfo, runs []proto.RunInfo, o ClientOptions) (*Registration, error) {
	r := &Registration{o: o, log: o.Log, exe: o.Exe, info: info, runs: trimRuns(runs), done: make(chan struct{})}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	first := make(chan error, 1)
	go r.loop(first)
	select {
	case err := <-first:
		return r, err
	case <-ctx.Done():
		return r, fmt.Errorf("connecting to the dashboard: %w", ctx.Err())
	}
}

// URL is the dashboard deep link for this session
// (proto.DashboardURL with dashboard.listen and, in token mode, the
// token).
func (r *Registration) URL() string {
	r.mu.Lock()
	name := r.info.Name
	r.mu.Unlock()
	tok := ""
	if r.o.Config.Dashboard.Token {
		tok, _ = config.ReadToken(r.o.Paths.TokenFile())
	}
	u, err := proto.DashboardURL(r.o.Config.Dashboard.Listen, name, tok)
	if err != nil {
		return ""
	}
	return u
}

// Update records new session info and sends an update if connected.
func (r *Registration) Update(info proto.SessionInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info = info
	if r.conn != nil {
		r.conn.send(proto.RegMsg{Type: proto.RegUpdate, Session: &info})
	}
}

// Run records a run that started or ended and sends an update if
// connected.
func (r *Registration) Run(run proto.RunInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = upsertRun(r.runs, run)
	if r.conn != nil {
		r.conn.send(proto.RegMsg{Type: proto.RegUpdate, Run: &run})
	}
}

// Action sends a new action log entry if connected. Entries added
// while the dashboard is away are not sent later: the dashboard asks the
// session for the log (op actions) when a page wants it.
func (r *Registration) Action(a proto.Action) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != nil {
		r.conn.send(proto.RegMsg{Type: proto.RegAction, Action: &a})
	}
}

// Dashboard returns the identity of the dashboard at the other end of
// the registration connection: the pid in the connection's peer
// credentials and that process's start time, read when the connection
// was made. ok is false while the session isn't registered (no
// connection, or one the dashboard hasn't answered yet or that failed).
// A reconnect replaces it.
func (r *Registration) Dashboard() (proto.Identity, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cc := r.conn
	if cc == nil || !cc.acked || cc.peer.PID <= 0 {
		return proto.Identity{}, false
	}
	select {
	case <-cc.done:
		return proto.Identity{}, false
	default:
	}
	return cc.peer, true
}

// connPeer returns the identity of the process at the other end of c,
// or a zero Identity when it can't be read.
func connPeer(c net.Conn) proto.Identity {
	cred, err := proto.ConnPeerCred(c)
	if err != nil || cred.PID <= 0 {
		return proto.Identity{}
	}
	p, err := proc.Host.Read(cred.PID)
	if err != nil || p.Dead() {
		return proto.Identity{}
	}
	return p.Identity
}

// Stopping sends stopping if connected. Later Updates are still sent
// until Close. From now on a lost connection is only redialled, so a
// stopping session never spawns a dashboard.
func (r *Registration) Stopping() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopping = true
	if r.conn != nil {
		r.conn.send(proto.RegMsg{Type: proto.RegStopping})
	}
}

// Close closes the connection and stops reconnecting. Safe to call more
// than once.
func (r *Registration) Close() error {
	r.cancel()
	r.mu.Lock()
	c := r.conn
	r.conn = nil
	r.mu.Unlock()
	if c != nil {
		c.flushAndClose(time.Second)
	}
	<-r.done
	return nil
}

func (r *Registration) loop(first chan<- error) {
	defer close(r.done)
	backoff := proto.ReconnectMin
	reported := false
	first0 := true
	for {
		cc, err := r.connect()
		if !reported {
			first <- err
			reported = true
		}
		if err == nil {
			first0 = false
		}
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			// The first failure goes to Register's caller, which reports
			// it; later ones are logged here.
			if !first0 {
				r.log.Warn("dashboard unavailable", "err", err, "retry_in", backoff)
			}
			first0 = false
			if !r.sleep(backoff) {
				return
			}
			backoff = min(backoff*2, proto.ReconnectMax)
			continue
		}
		backoff = proto.ReconnectMin
		cc.read(r)
		r.mu.Lock()
		if r.conn == cc {
			r.conn = nil
		}
		r.mu.Unlock()
		cc.close()
		if r.ctx.Err() != nil {
			return
		}
		r.log.Warn("dashboard connection lost; reconnecting", "retry_in", backoff)
		if !r.sleep(backoff) {
			return
		}
	}
}

func (r *Registration) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

func (r *Registration) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-r.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// connect does connect-or-spawn, sends register (and stopping, if the
// session already is) and waits for the dashboard's first message.
func (r *Registration) connect() (*clientConn, error) {
	var lastErr error
	for range connectTries {
		// A stopping session only dials: spawning a dashboard for it would
		// start one that has nothing to show.
		c, err := connectOrSpawnListen(r.ctx, r.o.Paths, r.exe, r.o.Config.Dashboard.Listen, r.log, !r.isStopping())
		if err != nil {
			return nil, err
		}
		cc := newClientConn(c)
		cc.peer = connPeer(c)
		r.mu.Lock()
		if r.ctx.Err() != nil {
			r.mu.Unlock()
			cc.close()
			return nil, r.ctx.Err()
		}
		info := r.info
		cc.send(proto.RegMsg{Type: proto.RegRegister, Session: &info, Runs: append([]proto.RunInfo(nil), r.runs...)})
		if r.stopping {
			cc.send(proto.RegMsg{Type: proto.RegStopping})
		}
		r.conn = cc
		r.mu.Unlock()
		go cc.writer()

		if err := cc.waitAck(); err != nil {
			r.mu.Lock()
			if r.conn == cc {
				r.conn = nil
			}
			r.mu.Unlock()
			cc.close()
			if r.ctx.Err() != nil {
				return nil, r.ctx.Err()
			}
			lastErr = err
			continue
		}
		r.mu.Lock()
		cc.acked = true
		r.mu.Unlock()
		return cc, nil
	}
	return nil, lastErr
}

// clientConn is the session's end of one registration connection.
type clientConn struct {
	c    net.Conn
	lr   *proto.LineReader
	out  chan []byte
	done chan struct{}
	once sync.Once
	// drain asks the writer to write what is queued and stop;
	// writerDone is closed when it has stopped.
	drain      chan struct{}
	drainOnce  sync.Once
	writerDone chan struct{}
	// first is the message waitAck read, handled by read.
	first *proto.RegMsg
	// peer is the dashboard process at the other end (connPeer), and
	// acked is set once it answered the registration; both are read
	// under Registration.mu (Dashboard).
	peer  proto.Identity
	acked bool
}

func newClientConn(c net.Conn) *clientConn {
	return &clientConn{c: c, lr: proto.NewLineReader(c, proto.MaxRegLine), out: make(chan []byte, regQueue), done: make(chan struct{}),
		drain: make(chan struct{}), writerDone: make(chan struct{})}
}

// flushAndClose writes the queued messages (a final stopping, say), for
// at most d, then closes the connection.
func (cc *clientConn) flushAndClose(d time.Duration) {
	cc.drainOnce.Do(func() { close(cc.drain) })
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-cc.writerDone:
	case <-t.C:
	}
	cc.close()
}

func (cc *clientConn) close() {
	cc.once.Do(func() {
		close(cc.done)
		cc.c.Close()
	})
}

func (cc *clientConn) send(m proto.RegMsg) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	select {
	case <-cc.done:
	case cc.out <- append(b, '\n'):
	default:
		// The dashboard isn't reading; drop the connection and resend
		// the full state on the next one.
		cc.close()
	}
}

func (cc *clientConn) writer() {
	defer close(cc.writerDone)
	write := func(b []byte) bool {
		_ = cc.c.SetWriteDeadline(time.Now().Add(regWriteTimeout))
		if _, err := cc.c.Write(b); err != nil {
			cc.close()
			return false
		}
		return true
	}
	for {
		select {
		case <-cc.done:
			return
		case b := <-cc.out:
			if !write(b) {
				return
			}
		case <-cc.drain:
			for {
				select {
				case b := <-cc.out:
					if !write(b) {
						return
					}
				default:
					return
				}
			}
		}
	}
}

func (cc *clientConn) next(timeout time.Duration) (proto.RegMsg, error) {
	for {
		_ = cc.c.SetReadDeadline(time.Now().Add(timeout))
		line, err := cc.lr.Next()
		if err != nil {
			return proto.RegMsg{}, err
		}
		m, err := decodeReg(line)
		if err != nil {
			continue
		}
		return m, nil
	}
}

func (cc *clientConn) waitAck() error {
	m, err := cc.next(ackWait)
	if err != nil {
		return fmt.Errorf("the dashboard closed the registration: %w", err)
	}
	cc.first = &m
	return nil
}

// read handles dashboard messages until the connection fails or is
// silent for proto.MissedPings ping intervals.
func (cc *clientConn) read(r *Registration) {
	if cc.first != nil {
		cc.handle(r, *cc.first)
	}
	silence := time.Duration(proto.MissedPings) * pingInterval
	for {
		m, err := cc.next(silence)
		if err != nil {
			return
		}
		cc.handle(r, m)
	}
}

func (cc *clientConn) handle(r *Registration, m proto.RegMsg) {
	switch m.Type {
	case proto.RegPing:
		cc.send(proto.RegMsg{Type: proto.RegPong})
	case proto.RegInput:
		at := time.Now()
		if m.At != nil {
			at = *m.At
		}
		if r.o.OnInput != nil {
			r.o.OnInput(at)
		}
	case proto.RegViewers:
		if m.Viewers != nil && r.o.OnViewers != nil {
			r.o.OnViewers(*m.Viewers)
		}
	case proto.RegStop:
		if r.o.OnStop != nil {
			r.o.OnStop()
		}
	}
}

// spawnedMu guards spawned.
var (
	spawnedMu sync.Mutex
	spawned   []int
)

// SpawnedPIDs returns the pids of the dashboard processes this process
// started through Register that are still running. They are its children
// (in their own session) and must outlive it, so a session's teardown,
// which signals its children and reparented orphans, should skip them.
// A pid leaves the list when its process has been reaped, so it can't
// stand for a later process that reused it.
func SpawnedPIDs() []int {
	spawnedMu.Lock()
	defer spawnedMu.Unlock()
	return append([]int(nil), spawned...)
}

// dialReg connects to dashboard.sock.
func dialReg(p paths.Paths) (net.Conn, error) {
	return net.DialTimeout("unix", p.DashboardSock(), 2*time.Second)
}

// errSpawnFailed marks a spawned dashboard that exited with an error.
var errSpawnFailed = errors.New("the dashboard failed to start")

// connectOrSpawnListen returns a connection to dashboard.sock, starting
// a dashboard when none answers and allowSpawn is set. listen is the
// address the dashboard is to serve ("" when unknown), which the spawn
// backoff checks.
func connectOrSpawnListen(ctx context.Context, p paths.Paths, exe, listen string, log *slog.Logger, allowSpawn bool) (net.Conn, error) {
	c, err := dialReg(p)
	if err == nil {
		// A dashboard runs, so an earlier failure no longer says
		// anything about the next spawn.
		os.Remove(p.SpawnFailed())
		return c, nil
	}
	if !allowSpawn {
		return nil, fmt.Errorf("no dashboard is running (%v)", err)
	}
	if until, ok := spawnBlockedFor(p, time.Now(), listen); ok {
		return nil, fmt.Errorf("no dashboard is running, and the last one started failed (see %s); not starting another until %s", p.DashboardLog(), until.Format(time.TimeOnly))
	}
	if err := p.EnsureRuntime(); err != nil {
		return nil, err
	}
	lock, err := lockCtx(ctx, p.SpawnLock())
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	// Another session may have spawned one, or seen one fail, while
	// this one waited.
	if c, err := dialReg(p); err == nil {
		return c, nil
	}
	if until, ok := spawnBlockedFor(p, time.Now(), listen); ok {
		return nil, fmt.Errorf("no dashboard is running, and the last one started failed (see %s); not starting another until %s", p.DashboardLog(), until.Format(time.TimeOnly))
	}
	failed := func(err error) error {
		b := recordSpawnFailureFor(p, time.Now(), listen)
		log.Warn("not starting another dashboard for a while", "retry_spawn_in", b)
		return err
	}
	exited, err := spawn(p, exe)
	if err != nil {
		return nil, fmt.Errorf("starting the dashboard: %w", err)
	}
	log.Info("started the dashboard", "log", p.DashboardLog())
	deadline := time.NewTimer(proto.SpawnWait)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			// The dashboard retries a port in use for about as long, so
			// this is how a taken port usually shows.
			return nil, failed(fmt.Errorf("%w: it did not start within %v (see %s)", errSpawnFailed, proto.SpawnWait, p.DashboardLog()))
		case err := <-exited:
			// Exit 0 is a dashboard that found another one holding the
			// lock; that one may still come up, so keep waiting. Any
			// other end (a status, a signal) fails the spawn at once.
			if err != nil {
				return nil, failed(fmt.Errorf("%w: %s (see %s)", errSpawnFailed, exitText(err), p.DashboardLog()))
			}
			exited = nil
		case <-tick.C:
			if c, err := dialReg(p); err == nil {
				os.Remove(p.SpawnFailed())
				return c, nil
			}
		}
	}
}

// exitText says how a spawned dashboard ended.
func exitText(err error) string {
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return "it was killed by " + ws.Signal().String()
		}
		return fmt.Sprintf("it exited with status %d", ee.ExitCode())
	}
	return "waiting for it failed: " + err.Error()
}

// lockCtx takes the flock at path, polling so that ctx can end the wait.
func lockCtx(ctx context.Context, path string) (*paths.Lock, error) {
	for {
		l, err := paths.TryLock(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, paths.ErrLocked) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// spawn starts `<exe> dashboard` in its own session, with stdin from
// /dev/null and output appended to dashboard.log. The returned channel
// gets the process's exit.
func spawn(p paths.Paths, exe string) (<-chan error, error) {
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	if err := paths.MkdirPrivate(p.State); err != nil {
		return nil, err
	}
	rotateLog(p.DashboardLog(), MaxLogBytes)
	logf, err := paths.AppendPrivate(p.DashboardLog())
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	defer null.Close()
	cmd := newDashboardCmd(exe)
	cmd.Env = dashboardEnv(os.Environ())
	cmd.Stdin = null
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	spawnedMu.Lock()
	spawned = append(spawned, pid)
	spawnedMu.Unlock()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		spawnedMu.Lock()
		spawned = slices.DeleteFunc(spawned, func(p int) bool { return p == pid })
		spawnedMu.Unlock()
		exited <- err
	}()
	return exited, nil
}

// MaxLogBytes is the size over which dashboard.log is rotated when a
// session spawns a dashboard: it becomes dashboard.log.1 (replacing the
// previous one) and a new dashboard.log starts. The dashboard writes to
// the file it was given for as long as it runs, so the cap applies from
// spawn to spawn.
const MaxLogBytes = 10 << 20

// rotateLog renames path to path.1 when it is larger than max.
func rotateLog(path string, max int64) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= max {
		return
	}
	os.Rename(path, path+".1")
}

// dashboardEnv is the environment the spawned dashboard gets: the
// session's own, without AGENT_DISPLAY_RUN. The dashboard is shared by
// every session; carrying one run's token would make that session's
// teardown treat the dashboard as one of its programs.
func dashboardEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, "AGENT_DISPLAY_RUN=") {
			out = append(out, e)
		}
	}
	return out
}

// listenFree reports whether a TCP listener can be bound on addr now.
// An address with port 0 can always be bound and says nothing, so it is
// reported as not free.
func listenFree(addr string) bool {
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "0" || port == "" {
		return false
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// newDashboardCmd is `<exe> dashboard` in a new session, so it outlives
// the spawning session's process group and terminal, run from / so it
// doesn't hold the session's working directory.
func newDashboardCmd(exe string) *exec.Cmd {
	cmd := exec.Command(exe, "dashboard")
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}
