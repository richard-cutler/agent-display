package sessenv

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/richard-cutler/agent-display/internal/paths"
)

// Programs on a desktop open links through xdg-open, a few older names
// for it, $BROWSER, `gio open`, or GIO's library calls (gtk_show_uri,
// g_app_info_launch_default_for_uri). All of them would read the user's
// mimeapps.list and start the user's browser, which hands the URL to a
// browser already running on the real desktop. The session puts shims
// for them first in PATH (ShimDir), points BROWSER at the xdg-open shim,
// and points GIO_LAUNCH_DESKTOP at a launcher shim: GIO runs every
// desktop file it launches through that program, so a handler that GIO
// picked from the user's mimeapps.list is caught there. Every shim hands
// over to the hidden `agent-display open-url` command, which decides
// what to do; the shims decide nothing themselves.
//
// Copies of xdg-open run by absolute path (/usr/bin/xdg-open, the one
// bundled with Node's `open` package) take their generic path, since
// Build sets an XDG_CURRENT_DESKTOP they don't know and removes the
// HostSessionHints. That path asks `xdg-mime` (found in PATH, so the
// shim) for the handler's desktop id and looks it up in XDG_DATA_HOME,
// then XDG_DATA_DIRS. The xdg-mime shim answers OpenDesktopID for web
// links and browsers, and for any other handler the ShadowAlias of a
// shadow file it writes (WriteShadow), an id no real file has, so the
// lookup always ends in the session's shim data directory. At start
// WriteShimData also writes a shadow under each id the user's mime lists
// name, for GIO and for programs that read the lists themselves. A
// shadow is faithful to the real desktop file except for Exec, which
// hands off to HandlerShim; open-url then decides from the real file.
//
// Not covered: programs that run the real handler or browser by
// absolute path themselves, a lookup of a handler whose real desktop
// file is in XDG_DATA_HOME by anything but the xdg-mime shim (a copy of
// xdg-mime run by absolute path, a program that reads the mime lists
// itself, as KDE's KIO does), ids past MaxShadows or the start's time
// budget for programs that read the lists themselves, run-mailcap and
// mimeopen for a local file with no handler in the mime lists, D-Bus
// activation (the private bus has no services, so it fails), and
// anything that clears its environment or sets its own PATH, BROWSER,
// XDG_DATA_DIRS or GIO_LAUNCH_DESKTOP.

// ShimNames are the shims that run `agent-display open-url --as NAME --
// ARGS...`. gnome-www-browser and www-browser are Debian alternatives
// like x-www-browser. The names from kde-open on are the desktop openers a
// copy of xdg-open runs when a program on the session sets
// XDG_CURRENT_DESKTOP, DE or a desktop's own variable itself.
var ShimNames = []string{"xdg-open", "x-www-browser", "sensible-browser", "gnome-open", "gnome-www-browser", "www-browser",
	"gio", "xdg-settings", "xdg-mime",
	"kde-open", "kde-open5", "kde-open6", "kfmclient", "exo-open", "qtxdg-mat", "enlightenment_open", "dde-open",
	"pcmanfm", "pcmanfm-qt", "mate-open", "gvfs-open"}

// HandlerShim is the program the shadow desktop files run (see
// WriteShadow), as `agent-display-handler --id ID -- URIS...`. Its
// script runs `open-url --as AsHandler`.
const (
	HandlerShim = "agent-display-handler"
	AsHandler   = "handler"
)

// SessionIDFlag is the open-url flag every shim script passes with
// SessionID of the session that wrote it. open-url refuses when it does
// not match the live session of that name, so a shell holding the PATH
// of an ended session never opens links on a new session that took the
// same name.
const SessionIDFlag = "--session-id"

// SessionID is the value of SessionIDFlag: "<pid>-<start>" of the
// session process, as in session.json.
func SessionID(pid int, start uint64) string { return fmt.Sprintf("%d-%d", pid, start) }

var sessionIDRE = regexp.MustCompile(`^[0-9]{1,10}-[0-9]{1,20}$`)

// SettingsShims are the ShimNames for the tools that read or change the
// user's default applications. open-url refuses changes and passes
// queries to the real tool.
var SettingsShims = []string{"xdg-settings", "xdg-mime"}

// LaunchShim is the GIO_LAUNCH_DESKTOP shim. GIO runs it as
// `gio-launch-desktop HANDLER-ARGV...` with GIO_LAUNCHED_DESKTOP_FILE
// set; it runs `agent-display open-url --as gio-launch-desktop --
// HANDLER-ARGV...`, like the other shims.
const LaunchShim = "gio-launch-desktop"

// EnvBrowser and EnvGIOLaunch are the variables Overrides points at the
// shims.
const (
	EnvBrowser   = "BROWSER"
	EnvGIOLaunch = "GIO_LAUNCH_DESKTOP"
)

// DefaultPath is the PATH Build puts after the shim directory when the
// caller's environment has none.
const DefaultPath = "/usr/local/bin:/usr/bin:/bin"

// DefaultDataDirs is the XDG_DATA_DIRS Build puts after the shim data
// directory when the caller's environment has none (the XDG base
// directory specification's default).
const DefaultDataDirs = "/usr/local/share:/usr/share"

// DataDirsPrepend returns the directory Build puts first in
// XDG_DATA_DIRS, or "".
func DataDirsPrepend(d Display) string { return d.Data }

// DataDirsValue returns the XDG_DATA_DIRS Build sets for a caller whose
// XDG_DATA_DIRS is base: the shim data directory, then base without any
// copy of it (DefaultDataDirs when base is empty). Without a shim data
// directory it returns base unchanged.
func DataDirsValue(d Display, base string) string {
	if d.Data == "" {
		return base
	}
	if base == "" {
		base = DefaultDataDirs
	}
	return prependList(d.Data, base)
}

// prependList returns dir followed by the entries of the colon list
// base other than dir.
func prependList(dir, base string) string {
	parts := []string{dir}
	for _, e := range filepath.SplitList(base) {
		if e != dir {
			parts = append(parts, e)
		}
	}
	return strings.Join(parts, string(filepath.ListSeparator))
}

// PathPrepend returns the directory Build puts first in PATH, or "".
func PathPrepend(d Display) string { return d.Shims }

// PathValue returns the PATH Build sets for a caller whose PATH is base:
// the shim directory, then base without any copy of it (DefaultPath when
// base is empty). Without a shim directory it returns base unchanged.
func PathValue(d Display, base string) string {
	if d.Shims == "" {
		return base
	}
	if d.Path != "" {
		base = d.Path
	}
	if base == "" {
		base = DefaultPath
	}
	return prependList(d.Shims, base)
}

// WriteShims creates dir (0700) and writes the shims into it (ShimNames,
// LaunchShim and HandlerShim), each running exe (an absolute path) with
// the session id sessionID. Each file is written atomically, so a
// program never runs a half-written shim.
func WriteShims(dir, exe, sessionID string) error {
	if !filepath.IsAbs(exe) {
		return fmt.Errorf("the agent-display binary %q is not an absolute path", exe)
	}
	// os.Executable reports a binary replaced on disk as "PATH (deleted)";
	// the file at PATH is then the new binary, which is what a shim
	// should run.
	exe = strings.TrimSuffix(exe, " (deleted)")
	if !sessionIDRE.MatchString(sessionID) {
		return fmt.Errorf("session id %q is not <pid>-<start>", sessionID)
	}
	if err := paths.MkdirPrivate(dir); err != nil {
		return err
	}
	for _, name := range append(slices.Clone(ShimNames), LaunchShim, HandlerShim) {
		as := name
		if name == HandlerShim {
			as = AsHandler
		}
		if err := paths.WriteFileAtomic(filepath.Join(dir, name), []byte(ShimScript(exe, as, sessionID)), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// ShimScript is the shell script of a shim that runs open-url --as as.
// It decides nothing itself. sessionID must be a SessionID (digits and
// one "-"), which needs no quoting; WriteShims checks it.
func ShimScript(exe, as, sessionID string) string {
	return "#!/bin/sh\nexec " + shQuote(exe) + " open-url --as " + as + " " + SessionIDFlag + " " + sessionID + " -- \"$@\"\n"
}

// shQuote quotes s for POSIX sh.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
