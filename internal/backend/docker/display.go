package docker

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
	"github.com/richard-cutler/agent-display/internal/backend/x11"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// Timing.
var (
	// ReadyTimeout bounds the wait for the helper's ready event.
	ReadyTimeout = 60 * time.Second
	// VNCWait bounds the wait for Xvnc's port to answer from this
	// machine after the helper said ready.
	VNCWait = 15 * time.Second
	// StopTimeout bounds the helper's stop: the programs get 5 s after
	// SIGTERM, then openbox, Xvnc and the bus up to 5 s each.
	StopTimeout = 30 * time.Second
)

// errClosing is a display refused by a container that is stopping.
var errClosing = errors.New("the container is stopping")

// Files the display keeps in the session directory.
const (
	// PasswordFile holds the VNC password, mode 0600.
	PasswordFile = "vnc-password"
	vncSockName  = "vnc.sock"
	xauthName    = "Xauthority"
)

// display is one desktop in the container.
type display struct {
	name, dir string
	c         *client
	spec      spec
	password  string
	key       string
	log       *slog.Logger

	info  backend.Info
	dinfo proto.DockerInfo
	ready helper.Ready

	cmd    *exec.Cmd
	exited chan struct{} // closed once cmd was waited for
	inMu   sync.Mutex
	in     io.WriteCloser

	mu      sync.Mutex
	nextID  int
	pending map[int]chan helper.Message
	diedMsg string

	vncL net.Listener

	stopping atomic.Bool
	stopOnce sync.Once
	done     chan struct{}
	doneOnce sync.Once
	err      error
}

func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// startDisplay runs `helper display` in the container and waits until
// the desktop is up and reachable from here.
func (b *Backend) startDisplay(ctx context.Context, c *client, srv server, s spec, o backend.StartOptions) (*display, error) {
	d := &display{
		name: o.Name, dir: o.Dir, c: c, spec: s, password: helper.NewPassword(), key: newKey(),
		log: newLogger(logOr(o.Log)), pending: map[int]chan helper.Message{},
		exited: make(chan struct{}), done: make(chan struct{}),
	}
	ok := false
	defer func() {
		if !ok {
			d.Stop(context.Background())
		}
	}()
	cfg := helper.DisplayConfig{
		Key: d.key, Name: o.Name, Width: o.Width, Height: o.Height,
		DisplayBase: o.DisplayBase, VNCPortBase: b.cfg.Docker.VNCPortBase, CDPPortBase: b.cfg.Session.CDPBase,
		Busy: busyDisplays(o.DisplayBase, b.cfg.Docker.VNCPortBase, b.cfg.Session.CDPBase),
		Bus:  o.Bus, Password: d.password, Env: helperEnv(s.Home),
	}
	if p := b.p.ManagedProfile(o.Name); insideMounts(p, s.Mounts) {
		cfg.Profile = p
	}
	line, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	readyCh := make(chan helper.Ready, 1)
	if err := d.startHelper(o.Log, readyCh); err != nil {
		return nil, err
	}
	if err := d.write(line); err != nil {
		return nil, fmt.Errorf("talking to the container's helper: %w", err)
	}
	t := time.NewTimer(ReadyTimeout)
	defer t.Stop()
	select {
	case r := <-readyCh:
		d.ready = r
	case <-d.exited:
		code := d.cmd.ProcessState.ExitCode()
		if code == helper.ExitClosing {
			return nil, errClosing
		}
		msg := d.diedMessage()
		if code == helper.ExitDied {
			return nil, fmt.Errorf("%w: %s", backend.ErrDisplayDied, msg)
		}
		return nil, fmt.Errorf("the container's helper exited at start (status %d): %s", code, msg)
	case <-t.C:
		return nil, fmt.Errorf("the desktop in the container was not ready within %v", ReadyTimeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	d.info = backend.Info{Display: d.ready.Display, Number: d.ready.Number,
		XAuthority: filepath.Join(o.Dir, xauthName), VNCSocket: filepath.Join(o.Dir, vncSockName), Bus: d.ready.Bus}
	d.dinfo = proto.DockerInfo{
		Container: s.Name, User: s.User, Helper: s.HelperPath, Key: d.key,
		XAuthority: helper.XAuthority(d.key), Bus: d.ready.Bus, Shims: helper.ShimDir(d.key),
		Path: ContainerPath, Mounts: s.Mounts, VNCPort: d.ready.VNCPort, CDPPort: d.ready.CDPPort,
	}
	cookie, err := hex.DecodeString(d.ready.Cookie)
	if err != nil || len(cookie) == 0 {
		return nil, errors.New("the container's helper sent no X cookie")
	}
	if err := x11.WriteXauthority(d.info.XAuthority, d.ready.Number, cookie); err != nil {
		return nil, err
	}
	if err := writePrivate(filepath.Join(o.Dir, PasswordFile), d.password+"\n"); err != nil {
		return nil, err
	}
	if err := d.waitVNC(ctx, srv); err != nil {
		return nil, err
	}
	if err := d.serveVNCSocket(); err != nil {
		return nil, err
	}
	go d.watch()
	ok = true
	return d, nil
}

// helperEnv is the environment openbox and the bus start with in the
// container.
func helperEnv(home string) []string {
	env := []string{"HOME=" + home, "PATH=" + ContainerPath, "LANG=C.UTF-8"}
	if v := os.Getenv("LANG"); v != "" {
		env = append(env, "LANG="+v)
	}
	if tz := hostTZ(os.Getenv, os.Readlink); tz != "" {
		env = append(env, "TZ="+tz)
	}
	return sessenv.Merge(nil, env)
}

func logOr(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func writePrivate(path, s string) error {
	os.Remove(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, s)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// startHelper starts the long-lived docker exec of `helper display`.
// Its stderr goes to the log line by line; its stdout carries Messages.
func (d *display) startHelper(logw io.Writer, readyCh chan<- helper.Ready) error {
	cmd := d.c.command(context.Background(), "exec", "-i", "-u", d.spec.User, d.spec.Name, d.spec.HelperPath, "helper", "display")
	cmd.Dir = "/"
	// Its own process group: a terminal's ctrl-C reaches the session,
	// which then stops the desktop in order.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		errR.Close()
		errW.Close()
		return fmt.Errorf("starting docker exec: %w", err)
	}
	errW.Close()
	d.cmd, d.in = cmd, in
	go d.copyLog(errR)
	go d.read(out, readyCh)
	return nil
}

// copyLog logs each line of the helper's stderr.
func (d *display) copyLog(r io.ReadCloser) {
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 64<<10)
	for sc.Scan() {
		if s := strings.TrimSpace(sc.Text()); s != "" {
			d.log.Info(s, "from", "container")
			d.mu.Lock()
			if after, ok := strings.CutPrefix(s, "agent-display helper: "); ok {
				d.diedMsg = after
			}
			d.mu.Unlock()
		}
	}
}

// read handles the helper's messages until its stdout ends, then waits
// for the process.
func (d *display) read(r io.Reader, readyCh chan<- helper.Ready) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m helper.Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			d.log.Warn("bad message from the container's helper", "err", err)
			continue
		}
		switch {
		case m.ID != 0:
			d.mu.Lock()
			ch := d.pending[m.ID]
			delete(d.pending, m.ID)
			d.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		case m.Event == helper.EventReady && m.Ready != nil:
			select {
			case readyCh <- *m.Ready:
			default:
			}
		case m.Event == helper.EventDied:
			d.mu.Lock()
			d.diedMsg = m.Error
			d.mu.Unlock()
		}
	}
	d.cmd.Wait()
	close(d.exited)
	d.mu.Lock()
	for id, ch := range d.pending {
		close(ch)
		delete(d.pending, id)
	}
	d.mu.Unlock()
}

func (d *display) diedMessage() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.diedMsg == "" {
		return "no reason given"
	}
	return d.diedMsg
}

// write sends one line to the helper.
func (d *display) write(line []byte) error {
	d.inMu.Lock()
	defer d.inMu.Unlock()
	if d.in == nil {
		return errors.New("the helper's input is closed")
	}
	_, err := d.in.Write(append(line, '\n'))
	return err
}

// request sends r and waits for its reply.
func (d *display) request(ctx context.Context, r helper.Request) (helper.Message, error) {
	ch := make(chan helper.Message, 1)
	d.mu.Lock()
	d.nextID++
	r.ID = d.nextID
	select {
	case <-d.exited:
		d.mu.Unlock()
		return helper.Message{}, errors.New("the desktop is gone")
	default:
	}
	d.pending[r.ID] = ch
	d.mu.Unlock()
	line, err := json.Marshal(r)
	if err != nil {
		return helper.Message{}, err
	}
	if err := d.write(line); err != nil {
		return helper.Message{}, err
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return helper.Message{}, errors.New("the desktop is gone")
		}
		if m.Error != "" {
			return m, errors.New(m.Error)
		}
		return m, nil
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.pending, r.ID)
		d.mu.Unlock()
		return helper.Message{}, ctx.Err()
	}
}

// waitVNC waits until Xvnc's port answers VNC authentication from here.
func (d *display) waitVNC(ctx context.Context, srv server) error {
	ctx, cancel := context.WithTimeout(ctx, VNCWait)
	defer cancel()
	var last error
	for {
		c, err := dialAuthenticated(ctx, d.ready.VNCPort, d.password)
		if err == nil {
			c.Close()
			return nil
		}
		if _, ok := errors.AsType[*AuthError](err); ok {
			return err
		}
		last = err
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return hostNetworkError(srv, fmt.Sprintf("the desktop's VNC port %d: %v", d.ready.VNCPort, last))
			}
			return ctx.Err()
		case <-d.exited:
			return fmt.Errorf("the container's helper exited: %s", d.diedMessage())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// serveVNCSocket listens on vnc.sock and bridges each connection to
// Xvnc (see vnc.go).
func (d *display) serveVNCSocket() error {
	p := d.info.VNCSocket
	os.Remove(p)
	l, err := net.Listen("unix", p)
	if err != nil {
		return err
	}
	if err := os.Chmod(p, 0o600); err != nil {
		l.Close()
		return err
	}
	d.vncL = l
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go d.bridge(c)
		}
	}()
	return nil
}

func (d *display) bridge(c net.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	up, err := dialAuthenticated(ctx, d.ready.VNCPort, d.password)
	cancel()
	if err != nil {
		d.log.Warn("connecting a viewer to the desktop", "err", err)
		c.Close()
		return
	}
	if err := serveNone(c); err != nil {
		c.Close()
		up.Close()
		return
	}
	splice(c, up)
}

// watch ends the display when the helper exits on its own.
func (d *display) watch() {
	<-d.exited
	if d.stopping.Load() {
		return
	}
	code := d.cmd.ProcessState.ExitCode()
	msg := d.diedMessage()
	if code == helper.ExitDied || code == 0 {
		d.finish(fmt.Errorf("%w: %s", backend.ErrDisplayDied, msg))
		return
	}
	d.finish(fmt.Errorf("%w: the container's helper exited with status %d (%s); the container may have stopped", backend.ErrDisplayDied, code, msg))
}

func (d *display) finish(err error) {
	d.doneOnce.Do(func() {
		d.mu.Lock()
		d.err = err
		d.mu.Unlock()
		close(d.done)
	})
}

// sessionInfo is enough of session.json for package launch and ctl.
func (d *display) sessionInfo() proto.SessionInfo {
	di := d.dinfo
	return proto.SessionInfo{Name: d.name, Backend: proto.BackendDocker, Display: d.info.Display, Bus: d.info.Bus != "", Docker: &di}
}

// Describe puts the backend and the container's details into s.
func (d *display) Describe(s *proto.SessionInfo) {
	di := d.dinfo
	s.Backend = proto.BackendDocker
	s.Docker = &di
}

// Info describes the display.
func (d *display) Info() backend.Info { return d.info }

// Env returns base with the desktop's variables applied, with the
// container's paths.
func (d *display) Env(base []string) []string {
	return sessenv.Build(base, sessenv.Display{Name: d.name, Display: d.info.Display,
		XAuthority: d.dinfo.XAuthority, Bus: d.dinfo.Bus, Shims: d.dinfo.Shims, Path: d.dinfo.Path})
}

// Command returns docker exec of argv in the container (package launch).
// Cancelling ctx kills the command in the container too.
func (d *display) Command(ctx context.Context, argv []string, env []string, cwd string) *exec.Cmd {
	lc, err := launch.Command(d.sessionInfo(), argv, env, cwd, os.Environ(), launch.Options{})
	if err != nil {
		cmd := exec.CommandContext(ctx, "docker")
		cmd.Err = err
		return cmd
	}
	cmd := exec.CommandContext(ctx, lc.Path, lc.Args[1:]...)
	// This process's copy of the environment file closes when the
	// garbage collector finds it unused.
	cmd.Args, cmd.Env, cmd.ExtraFiles = lc.Args, lc.Env, lc.Files
	cmd.Cancel = func() error {
		go lc.Signal(syscall.SIGKILL)
		return cmd.Process.Kill()
	}
	return cmd
}

// DialVNC connects to Xvnc with the session's password and returns a
// connection that speaks RFB with security None (see vnc.go).
func (d *display) DialVNC(ctx context.Context) (net.Conn, error) {
	up, err := dialAuthenticated(ctx, d.ready.VNCPort, d.password)
	if err != nil {
		return nil, err
	}
	return bridgeNone(up), nil
}

// Tool runs an X tool in the container through ctl.Tool.
func (d *display) Tool(ctx context.Context, name string, args ...string) ([]byte, error) {
	t := ctl.Target{Name: d.name, Display: d.info.Display, XAuthority: d.info.XAuthority, VNCSocket: d.info.VNCSocket, SessionDir: d.dir, Session: d.sessionInfo()}
	return ctl.Tool(ctx, t, nil, name, args...)
}

// Size asks the helper for the root window's size.
func (d *display) Size(ctx context.Context) (int, int, error) {
	m, err := d.request(ctx, helper.Request{Op: helper.OpSize})
	if err != nil {
		return 0, 0, err
	}
	return m.Width, m.Height, nil
}

// Resize asks Xvnc for a new size over RFB, as a viewer would.
func (d *display) Resize(ctx context.Context, w, h int) error {
	c, err := d.DialVNC(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return x11.ResizeVNC(ctx, c, w, h)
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

// HelperPIDs is the docker exec of the helper, which the session must
// leave to Stop.
func (d *display) HelperPIDs() []int {
	if d.cmd == nil || d.cmd.Process == nil {
		return nil
	}
	select {
	case <-d.exited:
		return nil
	default:
		return []int{d.cmd.Process.Pid}
	}
}

// Stop asks the helper to end the desktop's programs, browser and X
// server, waits for it, and removes the session directory files the
// display made.
func (d *display) Stop(ctx context.Context) error {
	d.stopOnce.Do(func() {
		d.stopping.Store(true)
		if d.vncL != nil {
			d.vncL.Close()
		}
		if d.cmd != nil {
			select {
			case <-d.exited:
			default:
				// Before it is ready the helper reads no requests; closing
				// its input ends the start and cleans up just the same.
				if d.ready.Display != "" {
					sctx, cancel := context.WithTimeout(ctx, StopTimeout)
					d.request(sctx, helper.Request{Op: helper.OpStop})
					cancel()
				}
			}
			d.inMu.Lock()
			if d.in != nil {
				d.in.Close()
				d.in = nil
			}
			d.inMu.Unlock()
			wait := 5 * time.Second
			if d.ready.Display == "" {
				wait = StopTimeout
			}
			select {
			case <-d.exited:
			case <-time.After(wait):
				d.cmd.Process.Kill()
				<-d.exited
			}
		}
		for _, n := range []string{vncSockName, xauthName, PasswordFile} {
			if d.dir != "" {
				os.Remove(filepath.Join(d.dir, n))
			}
		}
		d.finish(nil)
	})
	return nil
}

// StartBrowser starts Chromium in the container behind the CDP proxy
// (the helper runs both), or returns the running one's endpoint.
func (d *display) StartBrowser(ctx context.Context, o backend.BrowserOptions) (backend.BrowserEndpoint, error) {
	if !o.Fresh && (!filepath.IsAbs(o.Profile) || !insideMounts(filepath.Clean(o.Profile), d.dinfo.Mounts)) {
		return backend.BrowserEndpoint{}, fmt.Errorf("the browser profile %s is not in a directory the container mounts (%s)", o.Profile, strings.Join(d.dinfo.Mounts, ", "))
	}
	m, err := d.request(ctx, helper.Request{Op: helper.OpBrowser, Browser: &helper.BrowserRequest{
		Profile: o.Profile, Fresh: o.Fresh, URL: o.URL, Flags: o.Flags, Port: o.Port, Token: o.Token, Env: o.Env,
	}})
	if err != nil {
		return backend.BrowserEndpoint{}, err
	}
	if m.Browser == nil {
		return backend.BrowserEndpoint{}, errors.New("the container's helper sent no browser endpoint")
	}
	return backend.BrowserEndpoint{URL: m.Browser.URL, HTTP: m.Browser.HTTP, Port: m.Browser.Port}, nil
}

// StopBrowser ends the managed browser, if it runs.
func (d *display) StopBrowser(ctx context.Context) error {
	_, err := d.request(ctx, helper.Request{Op: helper.OpBrowserStop})
	return err
}
