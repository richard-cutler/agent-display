// Package backend is the display backend interface. It has two
// implementations: native X11 (package backend/x11) and X servers in a
// Docker container (package backend/docker). The session process
// is the only user: it calls Start once, then uses the Display for the
// session's life. The CLI and the dashboard never hold a Display; they
// reach the desktop through session.json, the control socket and
// vnc.sock.
package backend

import (
	"context"
	"errors"
	"io"
	"net"
	"os/exec"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// Backend starts displays.
type Backend interface {
	// Start brings a display up and returns when it is ready: the X
	// server accepts connections, the VNC socket exists, the window
	// manager runs and, if requested and available, the private bus is
	// up. If anything fails, Start stops what it started and returns the
	// error; an error wrapping ErrDisplayDied means the X server itself
	// exited during startup (the session exits 5 then).
	Start(ctx context.Context, opts StartOptions) (Display, error)
}

// StartOptions configure one display.
type StartOptions struct {
	// Name is the session name; Xvnc gets it as -desktop.
	Name string
	// Dir is the session directory, which already exists with mode 0700.
	// The backend puts Xauthority, vnc.sock and bus in it, at the paths
	// package paths names for the session.
	Dir string
	// Width and Height are the initial desktop size, already validated
	// against session.max_size.
	Width, Height int
	// DisplayBase is the first display number to try (session.display_base).
	DisplayBase int
	// AllocLock is the path of alloc.lock. Start holds an flock on it
	// from choosing a display number until the X server has created its
	// /tmp/.X<N>-lock, so two sessions never pick the same number. ""
	// skips the lock (tests).
	AllocLock string
	// Bus asks for a private D-Bus session bus. The backend starts one
	// only if dbus-daemon exists; Display.Info().Bus says whether it did.
	Bus bool
	// Shims and Data are the session's URL opener shim directory and
	// shim data directory (paths.Paths.ShimDir and ShimData), which
	// Display.Env puts first in PATH and XDG_DATA_DIRS; "" for none.
	Shims, Data string
	// Env is the environment the window manager and bus daemon start
	// with, before Display.Env's overrides. The session passes its own
	// environment.
	Env []string
	// Log receives the stderr of every helper process (Xvnc, openbox,
	// dbus-daemon), line by line or raw. It must be safe for concurrent
	// writes. nil discards.
	Log io.Writer
}

// Info is what a running display is, for session.json and the
// environment.
type Info struct {
	// Display is ":<n>" and Number is n.
	Display string
	Number  int
	// XAuthority, VNCSocket and Bus are absolute paths; Bus is "" when no
	// bus runs.
	XAuthority string
	VNCSocket  string
	Bus        string
}

// Display is one running desktop.
type Display interface {
	// Info describes the display. It doesn't change after Start.
	Info() Info

	// Env returns base with the desktop's variables applied
	// (sessenv.Build for X11).
	Env(base []string) []string

	// Command returns an unstarted command for argv on the display. env
	// is the complete environment (already passed through Env) and cwd
	// the working directory. argv[0] is used as given; resolving it
	// against PATH is the caller's job (sessenv.LookPath). The caller
	// sets stdio, process group and pdeathsig as it needs and starts it.
	Command(ctx context.Context, argv []string, env []string, cwd string) *exec.Cmd

	// DialVNC returns a connection to the display's RFB server.
	DialVNC(ctx context.Context) (net.Conn, error)

	// Tool runs one of the X tools (xdotool, wmctrl, xprop, xclip,
	// xwininfo) against the display and returns its stdout, with the
	// limits and error format of ctl.Tool. name is a basename.
	Tool(ctx context.Context, name string, args ...string) ([]byte, error)

	// Size returns the desktop's current size, which changes when a
	// viewer resizes it (Xvnc -AcceptSetDesktopSize).
	Size(ctx context.Context) (w, h int, err error)

	// Resize sets the desktop size.
	Resize(ctx context.Context, w, h int) error

	// Done is closed when the display has died or Stop finished.
	Done() <-chan struct{}

	// Err says why Done closed: nil after Stop, an error wrapping
	// ErrDisplayDied when the X server exited, or another error (for
	// example the window manager crashing more than 3 times in a minute).
	// It is nil while Done is open.
	Err() error

	// Stop ends the window manager, then the X server, then the bus,
	// each with SIGTERM and SIGKILL after 5 s, and removes the files the
	// backend created in Dir. It is safe to call more than once and after
	// the display died. Programs started with Command are the caller's
	// to stop first.
	Stop(ctx context.Context) error
}

// BrowserHost is implemented by a Display that runs the managed browser
// itself: the Docker backend, where Chromium and its CDP proxy have to
// run next to the X server inside the container. For other displays the
// session starts Chromium with Command and serves the proxy (package
// cdp) in its own process.
type BrowserHost interface {
	// StartBrowser starts Chromium on the display with its DevTools pipe
	// behind a CDP proxy listening on 127.0.0.1:o.Port with o.Token, and
	// returns once the proxy answers. If a browser started this way is
	// still running, it returns that one's endpoint instead.
	StartBrowser(ctx context.Context, o BrowserOptions) (BrowserEndpoint, error)
	// StopBrowser ends the browser and its proxy, if running.
	StopBrowser(ctx context.Context) error
}

// BrowserOptions configure the managed browser.
type BrowserOptions struct {
	// Profile is the Chromium user data directory, as a path the display's
	// programs see; Fresh asks for a throwaway one instead.
	Profile string
	Fresh   bool
	// URL is opened first; "" for none.
	URL string
	// Flags are extra Chromium flags, already checked by the caller.
	Flags []string
	// Port and Token are the proxy's TCP port on 127.0.0.1 and its token
	// (32 lowercase hex digits).
	Port  int
	Token string
	// Env is the browser's environment, already passed through Env.
	Env []string
}

// BrowserEndpoint is where clients reach the managed browser.
type BrowserEndpoint struct {
	// URL is the browser-level WebSocket endpoint with the token, and
	// HTTP the base for /json/version (also with the token).
	URL  string
	HTTP string
	Port int
}

// Describer is implemented by a Display whose backend records more than
// the X11 backend in session.json: the Docker backend sets Backend and
// Docker. The session calls Describe once, after Start.
type Describer interface {
	Describe(s *proto.SessionInfo)
}

// ErrDisplayDied marks the X server exiting on its own.
var ErrDisplayDied = errors.New("the desktop died")
