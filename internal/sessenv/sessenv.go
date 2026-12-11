// Package sessenv builds the environment programs get on a session's
// desktop. `run`, `run --detach` (through the session's run op) and
// `env` all use Build, so a program sees the same variables however it
// was started.
package sessenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// EnvSession names the session for nested `run` calls and scripts.
const EnvSession = "AGENT_DISPLAY_SESSION"

// EnvRun marks a program started through `run` and everything it
// starts: its value is RunToken of the registered foreground process,
// or of the session for detached programs. Descendants keep it in their
// environment after they daemonize and reparent away, which is how the
// session finds them at teardown.
const EnvRun = "AGENT_DISPLAY_RUN"

// EnvCDPURL is the managed browser's CDP WebSocket endpoint, token
// included, set while `agent-display browser` has one running.
const EnvCDPURL = "AGENT_DISPLAY_CDP_URL"

// RunToken is the value of EnvRun for a process: "<pid>:<start>".
func RunToken(id proto.Identity) string { return fmt.Sprintf("%d:%d", id.PID, id.Start) }

// Display is what Build needs to know about the desktop.
type Display struct {
	Name string
	// Display is ":<n>".
	Display string
	// XAuthority is the path of the session's Xauthority file.
	XAuthority string
	// Bus is the private D-Bus socket's path, or "" when the session runs
	// no bus.
	Bus string
	// Run is the EnvRun value for the program being started; "" leaves
	// EnvRun out (`env`). An EnvRun inherited from base is always
	// dropped.
	Run string
	// Shims is the session's URL opener shim directory
	// (paths.Paths.ShimDir), or "" for none. Build puts it first in
	// PATH, and Overrides points BROWSER and GIO_LAUNCH_DESKTOP into it.
	Shims string
	// Data is the session's shim data directory (paths.Paths.ShimData),
	// or "" for none. Build puts it first in XDG_DATA_DIRS.
	Data string
	// CDPURL is the managed browser's endpoint for EnvCDPURL, or "" while
	// none runs. An EnvCDPURL inherited from base is always dropped.
	CDPURL string
	// Path, when set, replaces the caller's PATH under the shims: the
	// Docker backend's container PATH (proto.DockerInfo.Path).
	Path string
}

// ForSession describes a session's desktop from its session.json, and
// from cdp.json while the session's managed browser runs.
func ForSession(s proto.SessionInfo, p paths.Paths) Display {
	d := Display{Name: s.Name, Display: s.Display, XAuthority: p.Xauthority(s.Name),
		Shims: p.ShimDir(s.Name, s.PID, s.Start), Data: p.ShimData(s.Name, s.PID, s.Start)}
	if s.Bus {
		d.Bus = p.Bus(s.Name)
	}
	if k := s.Docker; k != nil {
		// The paths of a desktop in the Docker backend's container.
		d.XAuthority, d.Shims, d.Data, d.Path, d.Bus = k.XAuthority, k.Shims, "", k.Path, ""
		if s.Bus {
			d.Bus = k.Bus
		}
	}
	if info, err := cdp.ReadInfo(p.CDPInfo(s.Name)); err == nil {
		d.CDPURL = info.URL
	}
	return d
}

// HostDesktop lists the IPC variables of the host's compositor or
// window manager (Hyprland, sway, i3, niri). With them a program could
// ask the real desktop to open windows, run commands or move focus.
var HostDesktop = []string{"HYPRLAND_INSTANCE_SIGNATURE", "HYPRLAND_CMD", "SWAYSOCK", "I3SOCK", "NIRI_SOCKET"}

// HostSessionHints are variables that name the host's desktop session.
// xdg-open (every copy, including those bundled with programs) reads
// them when XDG_CURRENT_DESKTOP is not a desktop it knows, which ours
// (openbox) isn't, and each one makes it hand links to that desktop's
// opener (kde-open, gio, mate-open, qtxdg) instead of its generic path
// that the shims catch. DE is taken as is when it is set (xdg-open's
// detectDE only fills it in when empty), and DESKTOP starting with
// "Enlightenment" selects enlightenment_open.
var HostSessionHints = []string{"DE", "DESKTOP", "KDE_FULL_SESSION", "KDE_SESSION_VERSION", "KDE_SESSION_UID",
	"GNOME_DESKTOP_SESSION_ID", "MATE_DESKTOP_SESSION_ID", "LXQT_SESSION_CONFIG"}

// Unset lists the variables Build removes: left in place, any of them
// can put a window on the real desktop or reach its compositor.
var Unset = slices.Concat([]string{"WAYLAND_SOCKET"}, HostDesktop, HostSessionHints, []string{"DBUS_SESSION_BUS_ADDRESS"})

// NoWayland is WAYLAND_DISPLAY on a session: a path that can never be a
// socket (nothing can exist under /dev/null). Unsetting the variable is
// not enough: libwayland then connects to $XDG_RUNTIME_DIR/wayland-0,
// which is the real compositor on GNOME and KDE.
const NoWayland = "/dev/null/agent-display-no-wayland"

// NoBus is DBUS_SESSION_BUS_ADDRESS for a session without a private bus.
// Leaving the variable unset is not enough: libdbus and GDBus then fall
// back to $XDG_RUNTIME_DIR/bus, the real desktop's bus. An address with
// an unknown transport makes every client fail at once instead.
const NoBus = "disabled:"

// Overrides returns the variables Build sets, as KEY=value, in a fixed
// order. PATH is not among them, since its value depends on the
// caller's PATH: see PathValue.
//
// Besides the display and toolkit variables: NO_AT_BRIDGE and GTK_A11Y
// keep GTK 3 and GTK 4 from looking for the accessibility bus, and
// GSETTINGS_BACKEND=memory keeps GSettings off dconf, which would
// create $XDG_RUNTIME_DIR/dconf and needs dconf-service from the host's
// D-Bus services, which the private bus doesn't offer.
// XDG_SESSION_DESKTOP, DESKTOP_SESSION and XDG_BACKEND match the X11
// openbox desktop (xdg-open maps some DESKTOP_SESSION values to desktop
// openers, as for HostSessionHints), and an empty XDG_MENU_PREFIX (the
// same as none) replaces a host prefix such as "hyprland-", which would
// make menu libraries look for the host desktop's menu file. BROWSER
// and GIO_LAUNCH_DESKTOP lead to the URL opener shims (see ShimNames),
// so links open on the session and not on the real desktop.
func Overrides(d Display) []string {
	bus := NoBus
	if d.Bus != "" {
		bus = BusAddress(d.Bus)
	}
	out := []string{
		"DISPLAY=" + d.Display,
		"XAUTHORITY=" + d.XAuthority,
		"WAYLAND_DISPLAY=" + NoWayland,
		"XDG_SESSION_TYPE=x11",
		"GDK_BACKEND=x11",
		"QT_QPA_PLATFORM=xcb",
		"SDL_VIDEODRIVER=x11",
		"ELECTRON_OZONE_PLATFORM_HINT=x11",
		"MOZ_ENABLE_WAYLAND=0",
		DesktopPins[0],
		DesktopPins[1],
		DesktopPins[2],
		"XDG_BACKEND=x11",
		"XDG_MENU_PREFIX=",
		"NO_AT_BRIDGE=1",
		"GTK_A11Y=none",
		"GSETTINGS_BACKEND=memory",
		EnvSession + "=" + d.Name,
		"DBUS_SESSION_BUS_ADDRESS=" + bus,
	}
	if d.Shims != "" {
		// Copies of xdg-open run $BROWSER unquoted, so a shim path with
		// a space can't be in it; the bare name resolves through PATH,
		// where the shim directory is first.
		browser, _ := execProgram(d.Shims, "xdg-open")
		out = append(out, EnvBrowser+"="+browser, EnvGIOLaunch+"="+filepath.Join(d.Shims, LaunchShim))
	}
	if d.Run != "" {
		out = append(out, EnvRun+"="+d.Run)
	}
	if d.CDPURL != "" {
		out = append(out, EnvCDPURL+"="+d.CDPURL)
	}
	return out
}

// DesktopPins are the desktop variables Overrides sets.
var DesktopPins = []string{"XDG_CURRENT_DESKTOP=openbox", "XDG_SESSION_DESKTOP=openbox", "DESKTOP_SESSION=openbox"}

// PinDesktop returns env with HostSessionHints removed and DesktopPins
// set, whatever a program on the session changed: xdg-mime run with it
// takes its generic path, which never calls a desktop's own tool.
func PinDesktop(env []string) []string {
	var kept []string
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); !slices.Contains(HostSessionHints, k) {
			kept = append(kept, e)
		}
	}
	return Merge(kept, DesktopPins)
}

// BusAddress returns the D-Bus address of a Unix socket at path, escaped
// as the D-Bus specification requires: bytes outside [-0-9A-Za-z_/.\*]
// become %XX.
func BusAddress(path string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	b.WriteString("unix:path=")
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z',
			c == '-', c == '_', c == '/', c == '.', c == '\\', c == '*':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// Build returns base (the caller's environment, KEY=value) with the
// variables in Unset removed, Overrides applied, PATH set to PathValue
// and XDG_DATA_DIRS to DataDirsValue. Entries in base without "=" are
// dropped. The result has each key once, in base's order followed by
// new keys in Overrides order, then PATH and XDG_DATA_DIRS if base had
// none.
func Build(base []string, d Display) []string {
	drop := map[string]bool{}
	for _, k := range Unset {
		drop[k] = true
	}
	var kept []string
	for _, e := range base {
		k, _, ok := strings.Cut(e, "=")
		if !ok || k == "" || drop[k] || k == EnvRun || k == EnvCDPURL {
			continue
		}
		kept = append(kept, e)
	}
	out := Merge(kept, Overrides(d))
	if d.Shims != "" {
		// Merge left one PATH at most.
		p, _ := Get(out, "PATH")
		out = Merge(out, []string{"PATH=" + PathValue(d, p)})
	}
	if d.Data != "" {
		v, _ := Get(out, "XDG_DATA_DIRS")
		out = Merge(out, []string{"XDG_DATA_DIRS=" + DataDirsValue(d, v)})
	}
	return out
}

// Merge returns base with each entry of over replacing the entry with the
// same key, or appended. Later duplicates in base are dropped.
func Merge(base, over []string) []string {
	idx := map[string]int{}
	out := make([]string, 0, len(base)+len(over))
	add := func(e string) {
		k, _, _ := strings.Cut(e, "=")
		if i, ok := idx[k]; ok {
			out[i] = e
			return
		}
		idx[k] = len(out)
		out = append(out, e)
	}
	for _, e := range base {
		k, _, _ := strings.Cut(e, "=")
		if _, dup := idx[k]; !dup {
			add(e)
		}
	}
	for _, e := range over {
		add(e)
	}
	return out
}

// Get returns the value of key in env.
func Get(env []string, key string) (string, bool) {
	for _, e := range slices.Backward(env) {
		if k, v, ok := strings.Cut(e, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// Sorted returns env sorted by key, for `env` output.
func Sorted(env []string) []string {
	out := append([]string(nil), env...)
	sort.Strings(out)
	return out
}

// ErrNotFound is LookPath's error for a program not on PATH. `run` maps
// it to exit 127, and other errors from LookPath to 126.
var ErrNotFound = errors.New("not found")

// LookPath resolves argv0 like a shell would with env's PATH (not the
// calling process's). A name with a slash is used as is, made absolute
// against cwd. The result must be an executable regular file.
func LookPath(argv0 string, env []string, cwd string) (string, error) {
	if strings.Contains(argv0, "/") {
		p := argv0
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		return p, executable(p)
	}
	path, _ := Get(env, "PATH")
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		p := filepath.Join(dir, argv0)
		if executable(p) == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: %w in PATH", argv0, ErrNotFound)
}

func executable(p string) error {
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w", p, ErrNotFound)
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s: not an executable file", p)
	}
	return nil
}

// chromeNames are basenames of Chrome and Chromium binaries whose
// single-instance socket hands URLs to an already running browser on the
// real desktop.
var chromeNames = map[string]bool{
	"chromium": true, "chromium-browser": true, "google-chrome": true, "google-chrome-stable": true,
	"google-chrome-beta": true, "google-chrome-unstable": true, "chrome": true, "brave-browser": true,
	"microsoft-edge": true, "microsoft-edge-stable": true,
}

// codeNames are basenames of VS Code builds. They hand a new window to
// an instance already running for the same user through a socket in
// $XDG_RUNTIME_DIR, which `run` doesn't change, so without their own
// --user-data-dir they open on the real desktop. Other Electron apps
// often do the same, but nothing in their command line says so, so they
// are not warned about.
var codeNames = map[string]bool{"code": true, "code-insiders": true, "codium": true, "vscodium": true}

// ChromeWarning returns a warning for `run` to print when argv starts a
// Chrome-family browser or VS Code without --user-data-dir, else "".
func ChromeWarning(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	name := filepath.Base(argv[0])
	if !chromeNames[name] && !codeNames[name] {
		return ""
	}
	for _, a := range argv[1:] {
		if a == "--user-data-dir" || strings.HasPrefix(a, "--user-data-dir=") {
			return ""
		}
	}
	if codeNames[name] {
		return "warning: " + name + " without --user-data-dir may open its window in an instance already running on the real desktop; pass --user-data-dir=DIR (a new, private directory)"
	}
	return "warning: " + name + " without --user-data-dir may open in a browser already running on the real desktop; pass --user-data-dir=DIR (a new, private directory) and --no-first-run --no-default-browser-check"
}
