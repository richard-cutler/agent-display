// Package paths names every file and directory agent-display uses and
// has the helpers that open them safely: every open uses O_NOFOLLOW,
// directories are created 0700, and files that others read are written
// atomically.
//
// Layout:
//
//	<Runtime>/                         0700; $XDG_RUNTIME_DIR/agent-display, else FallbackRuntime
//	                                   (/tmp/agent-display-<uid>; $TMPDIR/agent-display on macOS
//	                                   when the session sockets fit under it)
//	  alloc.lock                       flock for session names and display numbers
//	  docker.lock                      flock taken while the Docker backend sets up its container
//	  docker-start-failed              the last failed container start, for the backoff
//	  dashboard.lock                   flock held by the running dashboard
//	  dashboard.pid                    the running dashboard's pid and start time
//	  spawn.lock                       flock taken while spawning a dashboard
//	  dashboard-spawn-failed           the last failed dashboard spawn, for the backoff
//	  dashboard.sock                   session-to-dashboard registration socket
//	  dashboard-restore/<name>.json    a desktop size to put back after a viewer resized it
//	  nonces/                          one-time links of `open --browser` in token mode
//	  sessions/<name>/                 0700, one per running session
//	    session.json                   what `list` and the session lookup read
//	    Xauthority  vnc.sock  control.sock
//	    bus  bus.conf                  the private D-Bus socket and dbus-daemon's config
//	    input.lock                     flock of the input commands, with the holder's record
//	    keymap-bound.json              the keycodes `type` has bound
//	    pids                           the programs the session tracks, for teardown
//	    browser-profiles               browser profile directories outside <State>, for teardown
//	    cdp.json  cdp.sock             the managed browser's CDP endpoint, while it runs
//	    browser-fresh-*/               a `browser --fresh` profile, removed when the browser exits
//	    clip-*  shots/                 clipboard text being served; screenshots
//	  shims/<name>-<pid>-<start>/      0700, URL opener shims; kept after the session ends
//	    bin/  share/applications/
//	<State>/                           ~/.local/state/agent-display ($XDG_STATE_HOME)
//	  dashboard.log  logs.lock
//	  <name>/session.log  <name>/<n>.log  <name>/browser-profile/
//	  _profiles/<name>/                the managed browser's profile, kept across sessions
//	~/snap/<snap>/common/agent-display/<name>/  profile of a snap browser
//	<Config>/                          ~/.config/agent-display ($XDG_CONFIG_HOME)
//	  config.toml  token
//
// Not every name has a method here: the dashboard's own files are named
// in internal/dashboard and internal/config (NonceDir), the input lock
// files in internal/ctl, and bus.conf in internal/backend/x11.
package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// App is the directory name under each base directory.
const App = "agent-display"

// Environment variables read by FromEnv.
const (
	EnvRuntimeDir = "XDG_RUNTIME_DIR"
	EnvStateHome  = "XDG_STATE_HOME"
	EnvConfigHome = "XDG_CONFIG_HOME"
	EnvHome       = "HOME"
	// EnvConfig overrides the config file's path.
	EnvConfig = "AGENT_DISPLAY_CONFIG"
)

// Paths is one user's set of agent-display directories. The zero value is
// not usable; get one from Default or FromEnv.
type Paths struct {
	// Runtime holds sockets, locks and the session registry.
	Runtime string
	// RuntimeFallback is true when XDG_RUNTIME_DIR was unset and Runtime
	// is FallbackRuntime. EnsureRuntime then checks that an existing
	// directory is the user's own with mode 0700.
	RuntimeFallback bool
	// State holds logs.
	State string
	// Config holds config.toml and the dashboard token.
	Config string
	// ConfigPath is the config file: AGENT_DISPLAY_CONFIG if set, else
	// <Config>/config.toml.
	ConfigPath string
	// Home is HOME when it is absolute, else "". Only snap browser
	// profiles use it.
	Home string
}

// Default is FromEnv with the process environment and uid.
func Default() (Paths, error) { return FromEnv(os.Getenv, os.Getuid()) }

// FromEnv computes the paths from an environment and a uid. Relative XDG
// values are ignored, as the XDG base directory spec requires. It needs
// HOME only when XDG_STATE_HOME or XDG_CONFIG_HOME is unset.
func FromEnv(getenv func(string) string, uid int) (Paths, error) {
	var p Paths
	if rt := getenv(EnvRuntimeDir); filepath.IsAbs(rt) {
		p.Runtime = filepath.Join(rt, App)
	} else {
		p.Runtime = FallbackRuntime(getenv, uid)
		p.RuntimeFallback = true
	}
	home := getenv(EnvHome)
	if filepath.IsAbs(home) {
		p.Home = filepath.Clean(home)
	}
	base := func(env, rel string) (string, error) {
		if v := getenv(env); filepath.IsAbs(v) {
			return filepath.Join(v, App), nil
		}
		if !filepath.IsAbs(home) {
			return "", fmt.Errorf("neither %s nor HOME is set to an absolute path", env)
		}
		return filepath.Join(home, rel, App), nil
	}
	var err error
	if p.State, err = base(EnvStateHome, ".local/state"); err != nil {
		return Paths{}, err
	}
	if p.Config, err = base(EnvConfigHome, ".config"); err != nil {
		return Paths{}, err
	}
	p.ConfigPath = filepath.Join(p.Config, "config.toml")
	if c := getenv(EnvConfig); c != "" {
		p.ConfigPath = c
	}
	return p, nil
}

// EnvTmpDir is the per-user temporary directory macOS sets for every
// login session.
const EnvTmpDir = "TMPDIR"

// FallbackRuntime is Runtime when XDG_RUNTIME_DIR is unset, as it
// usually is on macOS. See fallbackRuntime.
func FallbackRuntime(getenv func(string) string, uid int) string {
	return fallbackRuntime(getenv, uid, runtime.GOOS)
}

// fallbackRuntime is /tmp/agent-display-<uid>, except on macOS
// (goos "darwin") with an absolute TMPDIR: there it is
// $TMPDIR/agent-display, since macOS gives each user a TMPDIR of their
// own (under /var/folders, mode 0700) and /tmp is shared. A TMPDIR so
// long that a session's sockets wouldn't fit in macOS's 104-byte
// sun_path gets /tmp/agent-display-<uid> too, which EnsureRuntime
// accepts only as a 0700 directory of the user's own.
func fallbackRuntime(getenv func(string) string, uid int, goos string) string {
	if goos == "darwin" {
		if t := getenv(EnvTmpDir); filepath.IsAbs(t) {
			if r := filepath.Join(t, App); len(r)+longestRuntimeSocket <= darwinMaxSocketPath {
				return r
			}
		}
	}
	return filepath.Join("/tmp", App+"-"+strconv.Itoa(uid))
}

// longestRuntimeSocket is the length of the longest socket path below
// Runtime: sessions/<name>/control.sock for a 32-character name.
const longestRuntimeSocket = len("/sessions/") + 32 + len("/control.sock")

// darwinMaxSocketPath is MaxSocketPath on macOS, for fallbackRuntime's
// goos parameter.
const darwinMaxSocketPath = 103

// Runtime directory entries.

func (p Paths) AllocLock() string     { return filepath.Join(p.Runtime, "alloc.lock") }
func (p Paths) DashboardLock() string { return filepath.Join(p.Runtime, "dashboard.lock") }
func (p Paths) SpawnLock() string     { return filepath.Join(p.Runtime, "spawn.lock") }
func (p Paths) DashboardSock() string { return filepath.Join(p.Runtime, "dashboard.sock") }
func (p Paths) SessionsDir() string   { return filepath.Join(p.Runtime, "sessions") }

// SpawnFailed records the last failed dashboard spawn, so that every
// session in the runtime directory backs off from spawning another.
func (p Paths) SpawnFailed() string { return filepath.Join(p.Runtime, "dashboard-spawn-failed") }

// SessionDir is sessions/<name>. The name must be valid
// (proto.ValidName); these helpers don't check it.
func (p Paths) SessionDir(name string) string { return filepath.Join(p.SessionsDir(), name) }

func (p Paths) SessionJSON(name string) string {
	return filepath.Join(p.SessionDir(name), "session.json")
}
func (p Paths) Xauthority(name string) string { return filepath.Join(p.SessionDir(name), "Xauthority") }
func (p Paths) VNCSock(name string) string    { return filepath.Join(p.SessionDir(name), "vnc.sock") }
func (p Paths) ControlSock(name string) string {
	return filepath.Join(p.SessionDir(name), "control.sock")
}

// Bus is the private D-Bus socket; it exists only when the session
// started dbus-daemon (proto.SessionInfo.Bus).
func (p Paths) Bus(name string) string { return filepath.Join(p.SessionDir(name), "bus") }

// RunPIDs lists the programs a session started and their descendants,
// one "pid start" line each, so that the next session can end the ones
// that survived a session killed without a teardown.
func (p Paths) RunPIDs(name string) string { return filepath.Join(p.SessionDir(name), "pids") }

// CDPInfo is the managed browser's endpoint file (cdp.Info, 0600),
// present while the browser runs.
func (p Paths) CDPInfo(name string) string { return filepath.Join(p.SessionDir(name), "cdp.json") }

// CDPSock is the managed browser's CDP endpoint as a 0600 Unix socket.
func (p Paths) CDPSock(name string) string { return filepath.Join(p.SessionDir(name), "cdp.sock") }

// ManagedProfilesDir holds the managed browser's profiles. Its name is
// not a valid session name, so it can never be a session's log
// directory, which teardown removes.
func (p Paths) ManagedProfilesDir() string { return filepath.Join(p.State, "_profiles") }

// ManagedProfile is the profile `browser` starts the session's managed
// Chromium with. It is kept after the session ends, for the next
// session of the same name.
func (p Paths) ManagedProfile(name string) string {
	return filepath.Join(p.ManagedProfilesDir(), name)
}

// ShimsDir holds one shim root per session (ShimRoot).
func (p Paths) ShimsDir() string { return filepath.Join(p.Runtime, "shims") }

// ShimRoot is the directory of a session's URL opener shims, named after
// the session and its process (pid and start time, as in session.json).
// It is not inside the session directory: it stays after the session
// ends, so a shell that took the session's PATH from `env` still runs
// shims, which refuse, instead of the real opener further down PATH.
func (p Paths) ShimRoot(name string, pid int, start uint64) string {
	return filepath.Join(p.ShimsDir(), fmt.Sprintf("%s-%d-%d", name, pid, start))
}

// ShimDir holds the session's URL opener shims (xdg-open and friends,
// sessenv.ShimNames), which sessenv.Build puts first in PATH.
func (p Paths) ShimDir(name string, pid int, start uint64) string {
	return filepath.Join(p.ShimRoot(name, pid, start), "bin")
}

// ShimData is the XDG data directory sessenv.Build puts first in
// XDG_DATA_DIRS; its applications/ holds desktop files that run the
// shims.
func (p Paths) ShimData(name string, pid int, start uint64) string {
	return filepath.Join(p.ShimRoot(name, pid, start), "share")
}

// BrowserProfile is the private browser profile `open-url` starts the
// session's browser with. It is in the session's log directory, under
// the user's state directory, since snap and Flatpak browsers can't use
// a profile under the runtime directory. The session removes it at
// teardown, whatever session.keep_logs says.
func (p Paths) BrowserProfile(name string) string {
	return filepath.Join(p.State, name, "browser-profile")
}

// SnapBrowserProfile is the private profile for a browser installed as
// the snap named snap: <Home>/snap/<snap>/common/agent-display/<name>.
// snapd's home interface lets a snap write only non-hidden paths in
// HOME and its own ~/snap/<snap> tree, so BrowserProfile (under
// ~/.local/state) is unusable for it. It returns "" when Home is unset
// or snap is not a valid snap name, so the result is always under
// ~/snap/<snap>/common/agent-display/.
func (p Paths) SnapBrowserProfile(snap, name string) string {
	if p.Home == "" || !ValidSnapName(snap) {
		return ""
	}
	return filepath.Join(p.Home, "snap", snap, "common", App, name)
}

// SnapProfileGlob matches SnapBrowserProfile(snap, name) for every snap
// ("" without Home).
func (p Paths) SnapProfileGlob(name string) string {
	if p.Home == "" {
		return ""
	}
	return filepath.Join(p.Home, "snap", "*", "common", App, name)
}

// ValidSnapName reports whether s is a snap name as snapd allows them:
// 1 to 40 lowercase letters, digits and "-", with a letter, no "-" at
// either end and no "--".
func ValidSnapName(s string) bool {
	if len(s) == 0 || len(s) > 40 || s[0] == '-' || s[len(s)-1] == '-' || strings.Contains(s, "--") {
		return false
	}
	letter := false
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z':
			letter = true
		case c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return letter
}

// BrowserProfilesRecord lists, one per line, the browser profile
// directories open-url created for the session outside BrowserProfile
// (snap profiles), so that teardown removes exactly those.
func (p Paths) BrowserProfilesRecord(name string) string {
	return filepath.Join(p.SessionDir(name), "browser-profiles")
}

// RecordBrowserProfile appends dir to the session's
// BrowserProfilesRecord. dir must be absolute and on one line.
func RecordBrowserProfile(p Paths, name, dir string) error {
	if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\n\r\x00") {
		return fmt.Errorf("browser profile %q is not an absolute path on one line", dir)
	}
	f, err := AppendPrivate(p.BrowserProfilesRecord(name))
	if err != nil {
		return err
	}
	_, err = f.WriteString(filepath.Clean(dir) + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// RemovableProfile reports whether dir may be removed as a browser
// profile of session name: it is BrowserProfile(name) or
// SnapBrowserProfile(snap, name) for a valid snap. Teardown checks
// every recorded directory with it, so a corrupt or planted record can
// never make it remove anything else.
func (p Paths) RemovableProfile(name, dir string) bool {
	dir = filepath.Clean(dir)
	if dir == p.BrowserProfile(name) {
		return true
	}
	if p.Home == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Join(p.Home, "snap"), dir)
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) == 4 && ValidSnapName(parts[0]) && parts[1] == "common" && parts[2] == App && parts[3] == name &&
		p.SnapBrowserProfile(parts[0], name) == dir
}

// ShotsDir holds screenshots taken by `shot` without -o.
func (p Paths) ShotsDir(name string) string { return filepath.Join(p.SessionDir(name), "shots") }

// ClipPattern is the os.CreateTemp pattern for clipboard files, created
// in SessionDir.
const ClipPattern = "clip-*"

// State directory entries.

func (p Paths) DashboardLog() string { return filepath.Join(p.State, "dashboard.log") }

// LogLock is held while a session checks, clears or marks its log
// directory, which sessions in different runtime directories share.
func (p Paths) LogLock() string { return filepath.Join(p.State, "logs.lock") }

func (p Paths) SessionLogDir(name string) string { return filepath.Join(p.State, name) }
func (p Paths) SessionLog(name string) string    { return filepath.Join(p.State, name, "session.log") }

// ActionLog is a session's action log, one JSON line (proto.Action) per
// entry, rotated like the other logs.
func (p Paths) ActionLog(name string) string { return filepath.Join(p.State, name, "actions.log") }

// RunLog is the log of the n-th `run --detach` program of a session,
// counting from 1.
func (p Paths) RunLog(name string, n int) string {
	return filepath.Join(p.State, name, strconv.Itoa(n)+".log")
}

// Config directory entries.

// TokenFile holds the dashboard token when dashboard.token is on.
func (p Paths) TokenFile() string { return filepath.Join(p.Config, "token") }

// EnsureRuntime creates Runtime and Runtime/sessions with mode 0700. In
// the /tmp fallback it refuses a Runtime that already exists and is not
// a directory owned by the user with mode 0700, so another user can't
// plant it. Under XDG_RUNTIME_DIR it checks the same for the
// agent-display directory itself.
func (p Paths) EnsureRuntime() error {
	if err := MkdirPrivate(p.Runtime); err != nil {
		return err
	}
	return MkdirPrivate(p.SessionsDir())
}

// ErrNotPrivate is returned for a directory that is a link, isn't owned
// by the user or is open to others.
var ErrNotPrivate = errors.New("not a private directory owned by this user")

// CheckSocketPath reports an error for a socket path too long to bind.
func CheckSocketPath(path string) error {
	if len(path) > MaxSocketPath {
		return fmt.Errorf("socket path %s is %d bytes, over the limit of %d", path, len(path), MaxSocketPath)
	}
	return nil
}
