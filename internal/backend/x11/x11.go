// Package x11 is the native X11 backend: Xtigervnc and openbox as
// children of the session process, a private D-Bus daemon when
// available, the Xauthority cookie, display number allocation and the
// abstract-socket listener check.
//
// Display numbers start at StartOptions.DisplayBase and are picked
// under a flock, and a lock file left by a dead X server is cleaned up
// on the way. Xvnc and the helpers get PR_SET_PDEATHSIG, so they never
// outlive the session process, and openbox is restarted a few times if
// it exits.
package x11

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"golang.org/x/sys/unix"
)

// Absolute paths of the programs the backend runs. doctor checks the
// same paths.
const (
	Xvnc       = "/usr/bin/Xtigervnc"
	Openbox    = "/usr/bin/openbox"
	DBusDaemon = "/usr/bin/dbus-daemon"
)

// X11Dir is where X servers put their sockets. It must be root's sticky
// directory: a user owning it could delete another session's socket and
// serve an impostor in its place.
const X11Dir = "/tmp/.X11-unix"

// Timing.
const (
	// Poll and ReadyTimeout govern waiting for vnc.sock and
	// /tmp/.X11-unix/X<N> after starting Xvnc.
	Poll         = 50 * time.Millisecond
	ReadyTimeout = 15 * time.Second
	// MaxDisplayTries is how many display numbers allocation tries.
	MaxDisplayTries = 1024
	// OpenboxRestarts is how many times openbox is restarted within
	// OpenboxWindow before the display gives up.
	OpenboxRestarts = 3
	OpenboxWindow   = time.Minute
	// StopGrace is how long each helper gets after SIGTERM.
	StopGrace = 5 * time.Second
)

// maxStartRetries is how often Start moves on to the next display number
// when Xvnc finds its number taken after all ("server already active").
const maxStartRetries = 8

// busTimeout is how long Start waits for dbus-daemon's socket.
const busTimeout = 5 * time.Second

// Backend is the X11 backend.
type Backend struct {
	// The fields below are for tests; the zero value is the real system.
	xvnc, openbox, dbus string
	alloc               *allocator
	x11Dir              string
	now                 func() time.Time
	// tcp, when set, serves RFB on TCP instead of vnc.sock.
	tcp *TCP
}

// New returns the X11 backend.
func New() *Backend { return &Backend{} }

// TCP makes the backend serve RFB on a loopback TCP port with VNC
// authentication instead of on vnc.sock with none, which is how the
// Docker backend's helper runs it inside its container: the host can
// reach a TCP port there, not a Unix socket. Info().VNCSocket is then "".
type TCP struct {
	// PortBase is added to the display number for the port.
	PortBase int
	// PasswordFile is Xvnc's -PasswordFile.
	PasswordFile string
	// Skip, if set, reports display numbers that may not be used, such as
	// those whose ports are taken.
	Skip func(n int) bool
}

// NewTCP returns the X11 backend serving RFB as t says.
func NewTCP(t TCP) *Backend { return &Backend{tcp: &t} }

// Port is the RFB port of display n.
func (t *TCP) Port(n int) int { return t.PortBase + n }

var _ backend.Backend = (*Backend)(nil)

func (b *Backend) progs() (xvnc, openbox, dbus string) {
	xvnc, openbox, dbus = Xvnc, Openbox, DBusDaemon
	if b.xvnc != "" {
		xvnc = b.xvnc
	}
	if b.openbox != "" {
		openbox = b.openbox
	}
	if b.dbus != "" {
		dbus = b.dbus
	}
	return
}

// Start allocates a display, writes Xauthority, starts the bus (if
// asked and dbus-daemon exists), Xvnc (with the flags of XvncArgs and
// PR_SET_PDEATHSIG=SIGTERM), waits for it, runs the listener check and
// starts openbox. The returned Display supervises Xvnc and openbox
// until Stop.
func (b *Backend) Start(ctx context.Context, o backend.StartOptions) (backend.Display, error) {
	if o.Width < 1 || o.Height < 1 || o.Width > 8192 || o.Height > 8192 {
		return nil, fmt.Errorf("bad desktop size %dx%d", o.Width, o.Height)
	}
	if !filepath.IsAbs(o.Dir) {
		return nil, fmt.Errorf("session directory %q is not absolute", o.Dir)
	}
	if o.DisplayBase < 1 {
		o.DisplayBase = 100
	}
	x11Dir := b.x11Dir
	if x11Dir == "" {
		x11Dir = X11Dir
		if err := CheckX11Dir(x11Dir); err != nil {
			return nil, err
		}
	}
	alloc := b.alloc
	if alloc == nil {
		alloc = hostAllocator()
	}
	xvncPath, openboxPath, dbusPath := b.progs()
	now := b.now
	if now == nil {
		now = time.Now
	}

	d := newDisplay(o, now)
	d.openboxPath = openboxPath
	d.x11Dir = x11Dir
	alloc.log = d.logw
	if b.tcp != nil {
		d.tcp = b.tcp
		d.info.VNCSocket = ""
		alloc.skip = b.tcp.Skip
	}
	ok := false
	defer func() {
		if !ok {
			d.Stop(context.Background())
		}
	}()
	if d.tcp == nil {
		if err := paths.CheckSocketPath(d.info.VNCSocket); err != nil {
			return nil, err
		}
	}

	if err := d.startX(ctx, alloc, xvncPath, o); err != nil {
		return nil, err
	}
	if err := checkXListeners(d.xvnc.cmd.Process.Pid, d.xsock); err != nil {
		return nil, err
	}

	// The bus comes after Xvnc so that its environment names the
	// desktop, and before openbox so that openbox gets its address.
	if o.Bus {
		if fi, err := os.Stat(dbusPath); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			if err := d.startBus(ctx, dbusPath); err != nil {
				d.logf("no private D-Bus: %v", err)
			}
		}
	}

	wm, err := d.startHelper("openbox", openboxPath, nil, d.helperEnv())
	if err != nil {
		return nil, fmt.Errorf("starting openbox: %w", err)
	}
	d.mu.Lock()
	d.wm = wm
	d.mu.Unlock()
	// A client that maps a window while openbox is still taking over the
	// screen waits seconds for it, so Start returns once openbox owns
	// WM_S0. A window manager that never gets there is reported by the
	// supervisor, not here.
	d.waitWM(ctx, wm)
	go d.watchX()
	go d.superviseWM()
	ok = true
	return d, nil
}

// startX picks a display number under the allocation lock, writes the
// cookie for it and starts Xvnc, moving on to the next number when Xvnc
// reports the display taken.
func (d *display) startX(ctx context.Context, alloc *allocator, xvncPath string, o backend.StartOptions) error {
	tried := map[int]bool{}
	for attempt := 0; ; attempt++ {
		var lock *paths.Lock
		if o.AllocLock != "" {
			var err error
			if lock, err = paths.LockFile(o.AllocLock); err != nil {
				return err
			}
		}
		n, err := alloc.pick(o.DisplayBase, tried)
		if err != nil {
			lock.Unlock()
			return err
		}
		tried[n] = true
		d.setNumber(n)
		if err := writeXauthority(d.info.XAuthority, n, d.cookie); err != nil {
			lock.Unlock()
			return fmt.Errorf("writing %s: %w", d.info.XAuthority, err)
		}
		d.tail.Reset()
		xenv := withoutKeys(o.Env, append(xvncDropped[:len(xvncDropped):len(xvncDropped)], hostDesktopVars...)...)
		h, err := d.startHelper("Xvnc", xvncPath, d.xvncArgs(n, o), xenv)
		if err != nil {
			lock.Unlock()
			return fmt.Errorf("starting Xvnc: %w", err)
		}
		d.mu.Lock()
		d.xvnc = h
		d.mu.Unlock()
		err = d.waitReady(ctx, alloc, lock)
		lock.Unlock()
		if err == nil {
			return nil
		}
		h.stop(context.Background(), StopGrace)
		if errors.Is(err, errDisplayTaken) && attempt < maxStartRetries {
			d.logf("display :%d is taken; trying the next one", n)
			continue
		}
		return err
	}
}

var errDisplayTaken = errors.New("display number taken")

// xvncDropped are the session environment's variables Xvnc doesn't get
// (besides the host compositor's): the host's display, bus and desktop
// identity, none of which describe the desktop Xvnc serves.
var xvncDropped = []string{"DISPLAY", "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "XAUTHORITY",
	"DBUS_SESSION_BUS_ADDRESS", "XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP",
	"XDG_MENU_PREFIX", "XDG_BACKEND", sessenv.EnvRun}

// waitReady waits until vnc.sock and the X socket exist, failing early
// if Xvnc exits. It releases lock as soon as Xvnc has created its lock
// file, since from then on the number is visibly taken.
func (d *display) waitReady(ctx context.Context, alloc *allocator, lock *paths.Lock) error {
	n := d.info.Number
	xvnc := d.xvnc
	deadline := time.Now().Add(ReadyTimeout)
	for {
		if lock != nil {
			if _, err := os.Lstat(alloc.lockPath(n)); err == nil {
				lock.Unlock()
				lock = nil
			}
		}
		e1 := d.rfbReady()
		_, e2 := os.Stat(d.xsock)
		if e1 == nil && e2 == nil {
			return nil
		}
		if time.Now().After(deadline) {
			missing := d.info.VNCSocket
			if d.tcp != nil {
				missing = "the RFB port " + strconv.Itoa(d.tcp.Port(n))
			}
			if e1 == nil {
				missing = d.xsock
			}
			return fmt.Errorf("%s did not appear within %s", missing, ReadyTimeout)
		}
		select {
		case <-xvnc.done:
			// The log copier may lag a little behind the exit.
			time.Sleep(100 * time.Millisecond)
			if strings.Contains(d.tail.String(), "already active") || alloc.heldByOther(n, xvnc.pid()) {
				return fmt.Errorf("%w: :%d", errDisplayTaken, n)
			}
			return fmt.Errorf("%w: Xvnc exited at start (%v); its log: %s", backend.ErrDisplayDied, xvnc.err, lastLines(d.tail.String(), 5))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(Poll):
		}
	}
}

// rfbReady reports whether the RFB server is up: vnc.sock exists, or in
// TCP mode the port accepts a connection.
func (d *display) rfbReady() error {
	if d.tcp == nil {
		_, err := os.Stat(d.info.VNCSocket)
		return err
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(d.tcp.Port(d.info.Number))), 200*time.Millisecond)
	if err != nil {
		return err
	}
	c.Close()
	return nil
}

// xvncArgs is XvncArgs, or XvncTCPArgs in TCP mode.
func (d *display) xvncArgs(n int, o backend.StartOptions) []string {
	if d.tcp != nil {
		return XvncTCPArgs(n, o, *d.tcp)
	}
	return XvncArgs(n, o)
}

// XvncTCPArgs returns Xvnc's argv after the program name for display n
// in TCP mode: RFB on 127.0.0.1 only, VNC authentication with t's
// password file, otherwise as XvncArgs.
func XvncTCPArgs(n int, o backend.StartOptions, t TCP) []string {
	args := XvncArgs(n, o)
	out := []string{args[0], "-rfbport", strconv.Itoa(t.Port(n)), "-localhost",
		"-SecurityTypes", "VncAuth", "-PasswordFile", t.PasswordFile}
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "-rfbunixpath", "-rfbunixmode", "-rfbport", "-SecurityTypes":
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// -UseBlacklist=0 in XvncArgs: TigerVNC blacklists a host after 5
// connections that fail the handshake, and every client of vnc.sock
// counts as the same host, so a few bad handshakes would lock out every
// `shot` and the dashboard for a while. Only the user can reach the
// socket (mode 0600), so the blacklist protects nothing.

// XvncLog is Xvnc's -Log setting: errors only. TigerVNC logs two status
// lines (level 10) for every RFB connection and a dozen lines of encoder
// and update tracker statistics (level 30) when one closes, and the
// dashboard's tiles and every `shot` open such connections all the time.
// The X server's own messages ("server already active") don't go through
// this setting.
const XvncLog = "*:stderr:0"

// MaxCutText is Xvnc's -MaxCutText: the largest clipboard update it
// takes from a viewer, in bytes after the extended clipboard's
// decompression. The default, 256 KiB, is below the 1 MiB a transfer may
// carry (proto.MaxClipText); text sent with CRLF line ends can be up to
// twice as long, so the limit leaves room for that.
const MaxCutText = 4 << 20

// XvncArgs returns Xvnc's argv after the program name for display n.
// It is exported so tests and `doctor` can check the flags.
func XvncArgs(n int, o backend.StartOptions) []string {
	return []string{
		":" + strconv.Itoa(n),
		"-rfbunixpath", filepath.Join(o.Dir, "vnc.sock"), "-rfbunixmode", "0600", "-rfbport", "-1",
		"-SecurityTypes", "None", "-nolisten", "tcp", "-auth", filepath.Join(o.Dir, "Xauthority"),
		"-geometry", strconv.Itoa(o.Width) + "x" + strconv.Itoa(o.Height), "-depth", "24",
		"-AlwaysShared", "-AcceptSetDesktopSize=1",
		"-SendPrimary=0", "-SetPrimary=0",
		"-UseBlacklist=0", "-MaxCutText=" + strconv.Itoa(MaxCutText),
		"-FrameRate", "30", "-desktop", o.Name,
		"-Log", XvncLog,
	}
}

// CheckX11Dir checks that dir is a real directory owned by root with
// mode 1777 (see X11Dir for why). `doctor` makes the same check.
func CheckX11Dir(dir string) error {
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != 0 || st.Mode&0o7777 != 0o1777 {
		return fmt.Errorf("%s must be a directory owned by root with mode 1777", dir)
	}
	return nil
}

func withoutKeys(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
outer:
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		for _, x := range keys {
			if k == x {
				continue outer
			}
		}
		out = append(out, e)
	}
	return out
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// logOrDiscard returns w, or io.Discard for nil.
func logOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}
