package x11

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/rfb"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// display is one running desktop: Xvnc, openbox and maybe dbus-daemon.
type display struct {
	name   string
	dir    string
	shims  string
	data   string
	cookie []byte
	now    func() time.Time

	openboxPath string
	x11Dir      string
	xsock       string // /tmp/.X11-unix/X<N>
	lockFile    string // /tmp/.X<N>-lock
	wmEnv       []string
	// tcp is set in TCP mode (Backend.tcp).
	tcp *TCP

	// logw gets the log in slog's text format; log writes to it. Each
	// helper's output reaches it line by line through a pipe of its own
	// (see startHelper), so the session's stderr has one format.
	logw    io.Writer
	log     *slog.Logger
	tail    tailBuffer
	copying sync.WaitGroup

	mu   sync.Mutex
	info backend.Info
	xvnc *helper
	wm   *helper
	bus  *helper

	stopping atomic.Bool
	stopCh   chan struct{}
	done     chan struct{}
	doneOnce sync.Once
	err      error
	stopOnce sync.Once
}

func newDisplay(o backend.StartOptions, now func() time.Time) *display {
	d := &display{
		name: o.Name, dir: o.Dir, shims: o.Shims, data: o.Data, now: now,
		logw:   logOrDiscard(o.Log),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		wmEnv:  o.Env,
	}
	d.cookie = make([]byte, 16)
	if _, err := rand.Read(d.cookie); err != nil {
		panic(err)
	}
	d.info.XAuthority = filepath.Join(o.Dir, "Xauthority")
	d.info.VNCSocket = filepath.Join(o.Dir, "vnc.sock")
	d.log = slog.New(slog.NewTextHandler(d.logw, nil))
	return d
}

func (d *display) setNumber(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.info.Number = n
	d.info.Display = ":" + strconv.Itoa(n)
	d.xsock = filepath.Join(d.x11Dir, "X"+strconv.Itoa(n))
	d.lockFile = filepath.Join(filepath.Dir(d.x11Dir), ".X"+strconv.Itoa(n)+"-lock")
}

func (d *display) logf(format string, args ...any) {
	d.log.Warn(fmt.Sprintf(format, args...))
}

// helper is one supervised child process.
type helper struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error // valid once done is closed
}

func (h *helper) pid() int {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

func (h *helper) exited() bool {
	if h == nil {
		return true
	}
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// stop sends SIGTERM, waits up to grace (less if ctx ends) and then
// sends SIGKILL.
func (h *helper) stop(ctx context.Context, grace time.Duration) {
	if h == nil || h.cmd == nil || h.exited() {
		return
	}
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-h.done:
		return
	case <-t.C:
	case <-ctx.Done():
	}
	_ = h.cmd.Process.Kill()
	<-h.done
}

// startHelper starts a child in its own process group (so a terminal's
// ctrl-C reaches the session first and the session stops it in order)
// that gets SIGTERM if the session dies. proc.StartLocked forks it from a
// thread that lives as long as the session, which is what Pdeathsig
// needs.
//
// The child's stdout and stderr are the write end of a pipe of its own,
// an *os.File, so Wait never waits for the copying: a helper's children
// that keep the write end open (openbox's menu programs) can't hold up
// the helper's exit. copyLines turns each line into a log record.
func (d *display) startHelper(name, path string, args, env []string) (*helper, error) {
	cmd := exec.Command(path, args...)
	cmd.Env = env
	cmd.Dir = "/"
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc.SetParentDeathSignal(cmd.SysProcAttr, syscall.SIGTERM)
	err = proc.StartLocked(cmd)
	w.Close()
	if err != nil {
		r.Close()
		return nil, err
	}
	d.copying.Add(1)
	go d.copyLines(name, r)
	h := &helper{name: name, cmd: cmd, done: make(chan struct{})}
	go func() {
		h.err = cmd.Wait()
		close(h.done)
	}()
	return h, nil
}

// maxLogLine bounds one helper log record; longer lines are split.
const maxLogLine = 4 << 10

// copyLines logs each non-empty line read from r, tagged with the
// helper's name, and keeps it in the tail buffer, until r ends.
func (d *display) copyLines(name string, r *os.File) {
	defer d.copying.Done()
	defer r.Close()
	br := bufio.NewReaderSize(r, maxLogLine)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			d.tail.Write(line)
			if line[len(line)-1] != '\n' {
				d.tail.Write([]byte{'\n'})
			}
			if s := strings.TrimSpace(string(line)); s != "" {
				d.log.Info(s, "from", name)
			}
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

// busConfig is the private bus's configuration: the policy of the
// standard session bus, but no <standard_session_servicedirs/>, no
// <servicedir> and no includes. Nothing can be activated on it, so
// programs on the desktop can't start the host's portals, keyring, gvfs
// or accessibility bus, which would run with the host desktop's
// environment and write into the real $XDG_RUNTIME_DIR. A client asking
// for such a service gets ServiceUnknown at once, not an activation
// timeout. %s is the listen address, already D-Bus escaped, which
// leaves nothing XML needs escaped.
const busConfig = `<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <keep_umask/>
  <listen>%s</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>
`

// BusConfig returns the private bus's configuration file for the socket
// at sock.
func BusConfig(sock string) string {
	return fmt.Sprintf(busConfig, sessenv.BusAddress(sock))
}

// hostDesktopVars are variables of the host's compositor that helpers
// don't get: with them, a program started from openbox's menu, or
// anything the bus started, could talk to the real desktop.
var hostDesktopVars = sessenv.HostDesktop

// helperEnv is the environment openbox and dbus-daemon start with: the
// session environment (sessenv.Build) built on the session process's
// own, without the host compositor's variables.
func (d *display) helperEnv() []string {
	return d.Env(withoutKeys(d.wmEnv, hostDesktopVars...))
}

// startBus writes <dir>/bus.conf and starts dbus-daemon with it on
// <dir>/bus, then waits for the socket. It runs after Xvnc is up, so
// the daemon's environment already names the desktop.
func (d *display) startBus(ctx context.Context, path string) error {
	sock := filepath.Join(d.dir, "bus")
	conf := filepath.Join(d.dir, "bus.conf")
	_ = os.Remove(sock)
	f, err := paths.CreatePrivate(conf)
	if err != nil {
		return err
	}
	_, err = f.WriteString(BusConfig(sock))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	h, err := d.startHelper("dbus-daemon", path, []string{"--config-file=" + conf, "--nofork", "--nopidfile"}, d.helperEnv())
	if err != nil {
		return err
	}
	deadline := time.Now().Add(busTimeout)
	for {
		if fi, err := os.Lstat(sock); err == nil && fi.Mode().Type() == os.ModeSocket {
			// dbus-daemon makes its socket 0777; the directory is 0700
			// already, and the socket should say the same.
			if err := os.Chmod(sock, 0o600); err != nil {
				d.logf("chmod %s: %v", sock, err)
			}
			d.mu.Lock()
			d.bus = h
			d.info.Bus = sock
			d.mu.Unlock()
			return nil
		}
		if time.Now().After(deadline) {
			h.stop(context.Background(), StopGrace)
			return fmt.Errorf("%s did not appear within %s", sock, busTimeout)
		}
		select {
		case <-h.done:
			return fmt.Errorf("dbus-daemon exited at start (%v)", h.err)
		case <-ctx.Done():
			h.stop(context.Background(), StopGrace)
			return ctx.Err()
		case <-time.After(Poll):
		}
	}
}

// finish records why the display ended and closes Done, once.
func (d *display) finish(err error) {
	d.doneOnce.Do(func() {
		d.mu.Lock()
		d.err = err
		d.mu.Unlock()
		close(d.done)
	})
}

// watchX ends the display when Xvnc exits on its own.
func (d *display) watchX() {
	x := d.xvnc
	<-x.done
	if d.stopping.Load() {
		return
	}
	d.finish(fmt.Errorf("%w: Xvnc exited (%v)", backend.ErrDisplayDied, x.err))
}

// superviseWM restarts openbox when it exits, at most OpenboxRestarts
// times within OpenboxWindow; the next exit ends the display.
func (d *display) superviseWM() {
	var restarts []time.Time
	for {
		d.mu.Lock()
		wm := d.wm
		d.mu.Unlock()
		select {
		case <-wm.done:
		case <-d.stopCh:
			return
		}
		if d.stopping.Load() {
			return
		}
		// openbox also exits when the X server goes away; that is
		// watchX's to report.
		select {
		case <-d.xvnc.done:
			return
		case <-d.stopCh:
			return
		case <-time.After(300 * time.Millisecond):
		}
		now := d.now()
		kept := restarts[:0]
		for _, t := range restarts {
			if now.Sub(t) < OpenboxWindow {
				kept = append(kept, t)
			}
		}
		restarts = kept
		if len(restarts) >= OpenboxRestarts {
			d.finish(fmt.Errorf("openbox exited %d times within %v (last: %v)", len(restarts)+1, OpenboxWindow, wm.err))
			return
		}
		restarts = append(restarts, now)
		d.logf("openbox exited (%v); restarting it", wm.err)
		nwm, err := d.startHelper("openbox", d.openboxPath, nil, d.helperEnv())
		if err != nil {
			d.finish(fmt.Errorf("restarting openbox: %w", err))
			return
		}
		d.mu.Lock()
		d.wm = nwm
		d.mu.Unlock()
	}
}

// Info describes the display.
func (d *display) Info() backend.Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.info
}

// Env returns base with the desktop's variables applied.
func (d *display) Env(base []string) []string {
	i := d.Info()
	return sessenv.Build(base, sessenv.Display{Name: d.name, Display: i.Display, XAuthority: i.XAuthority, Bus: i.Bus, Shims: d.shims, Data: d.data})
}

// Command returns an unstarted command for argv on the display.
func (d *display) Command(ctx context.Context, argv []string, env []string, cwd string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = cwd
	return cmd
}

// DialVNC connects to vnc.sock, or in TCP mode to the RFB port, where
// the caller has to do the VNC authentication.
func (d *display) DialVNC(ctx context.Context) (net.Conn, error) {
	if d.tcp != nil {
		var dl net.Dialer
		return dl.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(d.tcp.Port(d.Info().Number))))
	}
	return rfb.DialSocket(ctx, d.info.VNCSocket)
}

// Cookie returns the display's X cookie, which the Docker backend's
// helper hands to the host.
func (d *display) Cookie() []byte { return append([]byte(nil), d.cookie...) }

// Tool runs an X tool through ctl.Tool.
func (d *display) Tool(ctx context.Context, name string, args ...string) ([]byte, error) {
	i := d.Info()
	t := ctl.Target{Name: d.name, Display: i.Display, XAuthority: i.XAuthority, VNCSocket: i.VNCSocket, SessionDir: d.dir}
	return ctl.Tool(ctx, t, nil, name, args...)
}

// Size asks the X server for the root window's size: a new X connection
// reports the current size in its setup reply, so this needs no tool and
// doesn't show up in Xvnc's log.
func (d *display) Size(ctx context.Context) (int, int, error) {
	return querySize(ctx, d.xsock, d.cookie)
}

// Resize asks Xvnc for a new size over RFB (SetDesktopSize), the way a
// viewer would.
func (d *display) Resize(ctx context.Context, w, h int) error {
	c, err := d.DialVNC(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return ResizeVNC(ctx, c, w, h)
}

// Done is closed when the display has died or Stop finished.
func (d *display) Done() <-chan struct{} { return d.done }

// Err says why Done closed.
func (d *display) Err() error {
	select {
	case <-d.done:
	default:
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// HelperPIDs returns the pids of the running helper processes (Xvnc,
// openbox, dbus-daemon), so the session leaves them for Stop when it
// ends the programs on the desktop.
func (d *display) HelperPIDs() []int {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []int
	for _, h := range []*helper{d.xvnc, d.wm, d.bus} {
		if h != nil && !h.exited() {
			out = append(out, h.pid())
		}
	}
	return out
}

// Stop ends openbox, then Xvnc, then the bus, and removes the files the
// backend created.
func (d *display) Stop(ctx context.Context) error {
	d.stopOnce.Do(func() {
		d.stopping.Store(true)
		close(d.stopCh)
		d.mu.Lock()
		wm, xvnc, bus := d.wm, d.xvnc, d.bus
		d.mu.Unlock()
		wm.stop(ctx, StopGrace)
		xvnc.stop(ctx, StopGrace)
		bus.stop(ctx, StopGrace)
		for _, p := range []string{d.info.XAuthority, d.info.VNCSocket, filepath.Join(d.dir, "bus"), filepath.Join(d.dir, "bus.conf")} {
			if p == "" {
				continue
			}
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				d.logf("removing %s: %v", p, err)
			}
		}
		// An Xvnc that was killed leaves its lock file and socket behind.
		if xvnc != nil && d.lockFile != "" {
			removeOwnLock(d.lockFile, d.xsock, xvnc.pid())
		}
		d.waitCopying(time.Second)
		d.finish(nil)
	})
	return nil
}

// tailBuffer keeps the last 8 KiB written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - 8<<10; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tailBuffer) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = t.buf[:0]
}

// wmTimeout bounds how long Start waits for openbox to manage the screen.
const wmTimeout = 5 * time.Second

// waitWM polls until a window manager owns WM_S0, wm exits, ctx ends or
// wmTimeout passes.
func (d *display) waitWM(ctx context.Context, wm *helper) {
	deadline := time.Now().Add(wmTimeout)
	for time.Now().Before(deadline) {
		if ok, err := wmRunning(ctx, d.xsock, d.cookie); err == nil && ok {
			return
		}
		select {
		case <-wm.done:
			return
		case <-ctx.Done():
			return
		case <-time.After(Poll):
		}
	}
	d.logf("openbox has not taken the screen after %v", wmTimeout)
}

// waitCopying waits up to limit for the helpers' output to be logged.
// A helper's child that outlived it can keep its pipe open, so the wait
// is bounded.
func (d *display) waitCopying(limit time.Duration) {
	done := make(chan struct{})
	go func() {
		d.copying.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
}
