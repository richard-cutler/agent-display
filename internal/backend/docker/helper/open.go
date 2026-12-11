package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// Links opened by programs in the container go to the session's
// Chromium, the way the session's shims and open-url send them there on
// the native X11 backend, but decided here: web pages and local files
// open in Chromium with the session's profile (the managed browser's
// once it runs, so Chromium hands them to that instance), and any other
// kind of link is refused. The shims in ShimDir are first in PATH and
// BROWSER and GIO_LAUNCH_DESKTOP point into it (sessenv.Overrides).

// BrowserDesktopID is the desktop id the xdg-settings and xdg-mime shims
// report as the default browser.
const BrowserDesktopID = "chromium.desktop"

// openSettings is open.json in the display's directory.
type openSettings struct {
	Display string `json:"display"`
	Profile string `json:"profile"`
}

func writeOpenSettings(key string, o openSettings) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return paths.WriteFileAtomic(filepath.Join(DisplayDir(key), openFile), b, 0o600)
}

func readOpenSettings(key string) (openSettings, error) {
	var o openSettings
	b, err := paths.ReadFileNoFollow(filepath.Join(DisplayDir(key), openFile), 64<<10)
	if err != nil {
		return o, err
	}
	return o, json.Unmarshal(b, &o)
}

// updateOpenProfile points links at profile.
func updateOpenProfile(key, profile string) error {
	o, err := readOpenSettings(key)
	if err != nil {
		return err
	}
	o.Profile = profile
	return writeOpenSettings(key, o)
}

// ShimScript is the shim for name: it runs `<exe> helper open`.
func ShimScript(exe, key, name string) string {
	return "#!/bin/sh\nexec '" + strings.ReplaceAll(exe, "'", `'\''`) + "' helper open --key " + key + " --as " + name + " -- \"$@\"\n"
}

// writeShims writes the display's shims, running this binary.
func writeShims(key string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := ShimDir(key)
	for _, name := range append(slices.Clone(sessenv.ShimNames), sessenv.LaunchShim) {
		if err := paths.WriteFileAtomic(filepath.Join(dir, name), []byte(ShimScript(exe, key, name)), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// open is `helper open --key K --as NAME -- ARGS...`, what every shim
// runs.
func (h *cmd) open(args []string) error {
	fs := h.flags("open")
	key := fs.String("key", "", "the display's key")
	as := fs.String("as", "xdg-open", "the shim's name")
	if err := fs.Parse(args); err != nil {
		return exitCode(1, nil)
	}
	k, err := keyFlag(*key)
	if err != nil {
		return exitCode(4, err)
	}
	args = fs.Args()
	switch *as {
	case "xdg-settings":
		return h.xdgSettings(args)
	case "xdg-mime":
		return h.xdgMime(k, args)
	case "gio":
		if len(args) == 0 || args[0] != "open" {
			return h.passThrough(k, "gio", args)
		}
		return h.openTargets(k, args[1:])
	case sessenv.LaunchShim:
		// GIO runs every desktop file it launches through this program:
		// a browser launch carries web links, anything else runs as is.
		var links []string
		for _, a := range args[1:] {
			if webLink(a) {
				links = append(links, a)
			}
		}
		if len(links) == 0 {
			if len(args) == 0 {
				return exitCode(1, errors.New("gio-launch-desktop: no command"))
			}
			return h.passThrough(k, args[0], args[1:])
		}
		return h.openTargets(k, links)
	}
	var targets []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			targets = append(targets, a)
		}
	}
	return h.openTargets(k, targets)
}

func (h *cmd) xdgSettings(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "get" && args[1] == "default-web-browser":
		fmt.Fprintln(h.stdout, BrowserDesktopID)
		return nil
	case len(args) == 3 && args[0] == "check" && args[1] == "default-web-browser":
		if args[2] == BrowserDesktopID {
			fmt.Fprintln(h.stdout, "yes")
		} else {
			fmt.Fprintln(h.stdout, "no")
		}
		return nil
	case len(args) > 0 && args[0] == "set":
		return exitCode(1, errors.New("xdg-settings: the default browser of an agent-display desktop can't be changed"))
	}
	return exitCode(1, errors.New("xdg-settings: only `get default-web-browser` works on an agent-display desktop"))
}

func (h *cmd) xdgMime(key string, args []string) error {
	if len(args) == 3 && args[0] == "query" && args[1] == "default" {
		switch args[2] {
		case "x-scheme-handler/http", "x-scheme-handler/https", "text/html", "application/xhtml+xml":
			fmt.Fprintln(h.stdout, BrowserDesktopID)
			return nil
		}
	}
	if len(args) > 0 && (args[0] == "default" || args[0] == "install" || args[0] == "uninstall") {
		return exitCode(1, errors.New("xdg-mime: the handlers of an agent-display desktop can't be changed"))
	}
	return h.passThrough(key, "xdg-mime", args)
}

// passThrough runs the real program name (found in PATH after the shims)
// in place of this process.
func (h *cmd) passThrough(key, name string, args []string) error {
	shims := ShimDir(key)
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if d == "" || filepath.Clean(d) == shims {
			continue
		}
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return syscall.Exec(p, append([]string{name}, args...), os.Environ())
		}
	}
	return exitCode(3, fmt.Errorf("%s: not installed in the container", name))
}

// webLink reports whether s is an http or https URL.
func webLink(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// browserTarget reports whether s is something the session's browser
// opens: a web link, a file: URL or an existing local file.
func browserTarget(s string) bool {
	if webLink(s) {
		return true
	}
	if u, err := url.Parse(s); err == nil && u.Scheme == "file" {
		return true
	}
	if filepath.IsAbs(s) {
		_, err := os.Stat(s)
		return err == nil
	}
	return false
}

// openTargets opens each target in Chromium with the session's profile.
func (h *cmd) openTargets(key string, targets []string) error {
	if len(targets) == 0 {
		return exitCode(1, errors.New("nothing to open"))
	}
	for i, t := range targets {
		if !filepath.IsAbs(t) && !strings.Contains(t, ":") {
			if abs, err := filepath.Abs(t); err == nil {
				if _, err := os.Stat(abs); err == nil {
					targets[i] = abs
					t = abs
				}
			}
		}
		if !browserTarget(t) {
			return exitCode(3, fmt.Errorf("%q is not a link this desktop opens: only web pages and local files open, in the session's browser", t))
		}
	}
	o, err := readOpenSettings(key)
	if err != nil {
		return exitCode(4, fmt.Errorf("the desktop's link settings: %w", err))
	}
	if o.Profile == "" {
		return exitCode(4, errors.New("the desktop has no browser profile for links"))
	}
	argv := append([]string{"--user-data-dir=" + o.Profile, "--no-first-run", "--no-default-browser-check", "--password-store=basic", "--"}, targets...)
	c := exec.Command(Chromium, argv...)
	c.Env = sessenv.Merge(os.Environ(), []string{"DISPLAY=" + o.Display, EnvRunKey + "=" + key})
	c.Dir = "/"
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return exitCode(4, fmt.Errorf("starting Chromium: %w", err))
	}
	return c.Process.Release()
}
