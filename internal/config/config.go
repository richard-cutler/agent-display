// Package config loads ~/.config/agent-display/config.toml. Every key
// is optional; Defaults holds the values used for missing keys. Unknown
// keys are an error, so a typo doesn't silently keep a default.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Environment variables that override single keys.
// AGENT_DISPLAY_CONFIG, the file's path, is handled by package paths.
const (
	EnvListen = "AGENT_DISPLAY_LISTEN"
)

// Limits on values.
const (
	// MaxScreen is the largest size session.max_size may be: the RFB
	// bridge's framebuffer limit (rfb.MaxScreen).
	MaxScreen = 8192
	// MinHumanIdle and MaxHumanIdle bound session.human_idle.
	MinHumanIdle = time.Second
	MaxHumanIdle = 10 * time.Minute
	// MaxGrace bounds dashboard.grace.
	MaxGrace = time.Hour
	// MaxSessions bounds session.max_sessions.
	MaxSessions = 64
	// MaxLiveTiles bounds dashboard.max_live_tiles.
	MaxLiveTiles = 32
)

// session.backend values.
const (
	BackendX11    = "x11"
	BackendDocker = "docker"
)

// DefaultBackend is session.backend when the file doesn't set it:
// BackendDocker on macOS, which can't run X servers itself, and
// BackendX11 elsewhere.
func DefaultBackend() string {
	if runtime.GOOS == "darwin" {
		return BackendDocker
	}
	return BackendX11
}

// Size is a desktop size, written "WxH" in the file.
type Size struct{ W, H int }

func (s Size) String() string { return strconv.Itoa(s.W) + "x" + strconv.Itoa(s.H) }

// ParseSize parses "WxH" with both sides from 1 to MaxScreen.
func ParseSize(v string) (Size, error) {
	w, h, ok := strings.Cut(v, "x")
	if !ok {
		return Size{}, fmt.Errorf("size %q is not WxH", v)
	}
	var s Size
	var err1, err2 error
	s.W, err1 = strconv.Atoi(w)
	s.H, err2 = strconv.Atoi(h)
	if err1 != nil || err2 != nil || s.W < 1 || s.H < 1 || s.W > MaxScreen || s.H > MaxScreen {
		return Size{}, fmt.Errorf("size %q must be WxH with each side from 1 to %d", v, MaxScreen)
	}
	return s, nil
}

func (s *Size) UnmarshalText(b []byte) error {
	v, err := ParseSize(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}

func (s Size) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Fits reports whether s is no larger than max in either direction.
func (s Size) Fits(max Size) bool { return s.W <= max.W && s.H <= max.H }

// Duration is a time.Duration written as a Go duration string ("5s").
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.Duration.String()), nil }

// Config is the whole file.
type Config struct {
	Session   Session   `toml:"session"`
	Owner     Owner     `toml:"owner"`
	Dashboard Dashboard `toml:"dashboard"`
	Docker    Docker    `toml:"docker"`
}

// Docker is the [docker] table: the Docker backend's container.
type Docker struct {
	// Mounts are host directories mounted into the container at the same
	// path, besides HOME. Commands may only run with a working directory
	// inside HOME or one of them.
	Mounts []string `toml:"mounts"`
	// Grace is how long the container stays after its last session ends.
	Grace Duration `toml:"grace"`
	// VNCPortBase: display N serves VNC on 127.0.0.1 at VNCPortBase+N.
	// (The managed browser's CDP port is session.cdp_base+N.)
	VNCPortBase int `toml:"vnc_port_base"`
}

// Session is the [session] table.
type Session struct {
	// Size is the desktop size when `session --size` isn't given.
	Size Size `toml:"size"`
	// MaxSize bounds --size and resizes from viewers.
	MaxSize Size `toml:"max_size"`
	// DisplayBase is the first X display number tried.
	DisplayBase int `toml:"display_base"`
	// MaxSessions is how many sessions one user may run at once.
	MaxSessions int `toml:"max_sessions"`
	// HumanIdle is how long after human input the desktop counts as in
	// use (input commands exit 3).
	HumanIdle Duration `toml:"human_idle"`
	// KeepLogs keeps ~/.local/state/agent-display/<name>/ after the
	// session ends.
	KeepLogs bool `toml:"keep_logs"`
	// Browser is the command line `open-url` starts on the session for a
	// link a program opens (xdg-open and the other shims): an argv list
	// in which {profile} becomes the session's private profile directory
	// and {url} the URL; one element must hold {url}. The program must
	// be a browser: openers and shells are refused (checkBrowser). Empty
	// means the first of Chrome, Chromium and Firefox found.
	Browser []string `toml:"browser"`
	// Backend is the display backend: BackendX11 (X servers on this
	// machine, Linux only) or BackendDocker (X servers in a container).
	// The default is DefaultBackend.
	Backend string `toml:"backend"`
	// ForwardEnv names the caller's variables that exec, run and shell
	// pass to programs in a Docker session's container. With the x11
	// backend programs get the caller's whole environment anyway.
	ForwardEnv []string `toml:"forward_env"`
	// CDPBase is the first CDP port of the managed browser: a session
	// on display :N tries CDPBase+N, then the next free port.
	CDPBase int `toml:"cdp_base"`
	// CDPBrowser is the Chromium `browser` starts, a path or a name
	// searched in the session's PATH. Empty means the first of
	// CDPBrowsers found, then Playwright's Chromium.
	CDPBrowser string `toml:"cdp_browser"`
}

// CDPBrowsers are the programs `browser` looks for when
// session.cdp_browser is empty, in order.
var CDPBrowsers = []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"}

// MaxCDPBase bounds session.cdp_base, leaving room for the display
// number and the search for a free port above it.
const MaxCDPBase = 65535 - 2048

// Owner is the [owner] table.
type Owner struct {
	// Shells are executable basenames that, run with -c, are skipped when
	// computing the owner.
	Shells []string `toml:"shells"`
	// Wrappers are executable basenames always skipped.
	Wrappers []string `toml:"wrappers"`
}

// Dashboard is the [dashboard] table.
type Dashboard struct {
	// Listen is the HTTP address, host:port.
	Listen string `toml:"listen"`
	// Token turns on the token for listening beyond loopback.
	Token bool `toml:"token"`
	// AllowedHosts are extra Host header names (without port) accepted
	// besides 127.0.0.1, localhost and [::1].
	AllowedHosts []string `toml:"allowed_hosts"`
	// Grace is how long the dashboard waits after the last session ends.
	Grace Duration `toml:"grace"`
	// MaxLiveTiles is how many grid tiles stream live at once.
	MaxLiveTiles int `toml:"max_live_tiles"`
}

// Defaults returns the configuration used for missing keys.
func Defaults() Config {
	return Config{
		Session: Session{
			Size:        Size{1600, 900},
			MaxSize:     Size{3840, 2160},
			DisplayBase: 100,
			MaxSessions: 8,
			HumanIdle:   Duration{5 * time.Second},
			Backend:     DefaultBackend(),
			ForwardEnv:  []string{"LANG", "TZ", "TERM"},
			CDPBase:     9222,
		},
		Owner: Owner{
			Shells:   []string{"sh", "bash", "zsh", "fish", "dash", "ksh", "mksh"},
			Wrappers: slices.Clone(LaunchWrappers),
		},
		Dashboard: Dashboard{
			Listen:       "127.0.0.1:7390",
			AllowedHosts: []string{},
			Grace:        Duration{10 * time.Second},
			MaxLiveTiles: 6,
		},
		Docker: Docker{
			Mounts:      []string{},
			Grace:       Duration{time.Minute},
			VNCPortBase: 5900,
		},
	}
}

// Load reads the file at path over Defaults, applies the environment
// overrides from getenv (nil means os.Getenv) and validates the result. A
// missing file is not an error: the result is Defaults plus overrides.
func Load(path string, getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	c := Defaults()
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return Config{}, err
	default:
		if err := Parse(b, &c); err != nil {
			return Config{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	file := c
	v := getenv(EnvListen)
	if v != "" {
		c.Dashboard.Listen = v
	}
	if err := c.Validate(); err != nil {
		// Blame the variable when the file alone is valid.
		if v != "" && file.Validate() == nil {
			return Config{}, fmt.Errorf("%s=%q: %w", EnvListen, v, err)
		}
		if path != "" {
			return Config{}, fmt.Errorf("%s: %w", path, err)
		}
		return Config{}, err
	}
	return c, nil
}

// Parse decodes TOML into c, keeping c's values for missing keys and
// refusing unknown keys. It doesn't validate.
func Parse(b []byte, c *Config) error {
	md, err := toml.Decode(string(b), c)
	if err != nil {
		return err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	return nil
}

// Validate checks every value. It refuses a non-loopback
// dashboard.listen without dashboard.token = true.
func (c Config) Validate() error {
	s := c.Session
	if s.MaxSize.W < 1 || s.MaxSize.H < 1 || s.MaxSize.W > MaxScreen || s.MaxSize.H > MaxScreen {
		return fmt.Errorf("session.max_size %s must be at most %dx%d", s.MaxSize, MaxScreen, MaxScreen)
	}
	if s.Size.W < 1 || s.Size.H < 1 || !s.Size.Fits(s.MaxSize) {
		return fmt.Errorf("session.size %s is larger than session.max_size %s", s.Size, s.MaxSize)
	}
	if s.DisplayBase < 1 || s.DisplayBase > 65535-1024 {
		return fmt.Errorf("session.display_base %d must be from 1 to %d", s.DisplayBase, 65535-1024)
	}
	if s.MaxSessions < 1 || s.MaxSessions > MaxSessions {
		return fmt.Errorf("session.max_sessions %d must be from 1 to %d", s.MaxSessions, MaxSessions)
	}
	if s.HumanIdle.Duration < MinHumanIdle || s.HumanIdle.Duration > MaxHumanIdle {
		return fmt.Errorf("session.human_idle %v must be from %v to %v", s.HumanIdle.Duration, MinHumanIdle, MaxHumanIdle)
	}
	if s.Backend != BackendX11 && s.Backend != BackendDocker {
		return fmt.Errorf("session.backend %q must be %q or %q", s.Backend, BackendX11, BackendDocker)
	}
	if err := checkBrowser(s.Browser, c.Owner.Wrappers); err != nil {
		return err
	}
	for _, n := range s.ForwardEnv {
		if !ValidEnvName(n) {
			return fmt.Errorf("session.forward_env: %q is not a variable name", n)
		}
	}
	if s.CDPBase < 1024 || s.CDPBase > MaxCDPBase {
		return fmt.Errorf("session.cdp_base %d must be from 1024 to %d", s.CDPBase, MaxCDPBase)
	}
	if strings.ContainsRune(s.CDPBrowser, 0) || s.CDPBrowser != "" && strings.TrimSpace(s.CDPBrowser) == "" {
		return errors.New("session.cdp_browser must be a program name or path")
	}
	for _, list := range [][]string{c.Owner.Shells, c.Owner.Wrappers} {
		for _, n := range list {
			if n == "" || strings.Contains(n, "/") {
				return fmt.Errorf("owner: %q must be an executable basename", n)
			}
		}
	}
	d := c.Dashboard
	host, port, err := net.SplitHostPort(d.Listen)
	if err != nil {
		return fmt.Errorf("dashboard.listen %q: %w", d.Listen, err)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("dashboard.listen %q: port must be from 1 to 65535", d.Listen)
	}
	if !IsLoopback(host) && !d.Token {
		return fmt.Errorf("dashboard.listen %q is not a loopback address; set dashboard.token = true to listen there", d.Listen)
	}
	for _, h := range d.AllowedHosts {
		if h == "" || strings.ContainsAny(h, ":/ ") {
			return fmt.Errorf("dashboard.allowed_hosts: %q must be a host name without a port", h)
		}
	}
	if d.Grace.Duration < 0 || d.Grace.Duration > MaxGrace {
		return fmt.Errorf("dashboard.grace %v must be from 0 to %v", d.Grace.Duration, MaxGrace)
	}
	if d.MaxLiveTiles < 0 || d.MaxLiveTiles > MaxLiveTiles {
		return fmt.Errorf("dashboard.max_live_tiles %d must be from 0 to %d", d.MaxLiveTiles, MaxLiveTiles)
	}
	return c.Docker.validate(s.DisplayBase)
}

// maxDisplays is how many display numbers the backends try from
// session.display_base (x11.MaxDisplayTries).
const maxDisplays = 1024

func (k Docker) validate(displayBase int) error {
	for _, m := range k.Mounts {
		if !filepath.IsAbs(m) || filepath.Clean(m) == "/" || strings.ContainsAny(m, ",:\n\x00") {
			return fmt.Errorf("docker.mounts: %q must be an absolute directory other than / without a comma or colon", m)
		}
	}
	if k.Grace.Duration < 0 || k.Grace.Duration > MaxGrace {
		return fmt.Errorf("docker.grace %v must be from 0 to %v", k.Grace.Duration, MaxGrace)
	}
	if k.VNCPortBase < 1 || k.VNCPortBase+displayBase+maxDisplays > 65535 {
		return fmt.Errorf("docker.vnc_port_base %d must be at least 1 and, with session.display_base %d and %d display numbers, stay below port 65536", k.VNCPortBase, displayBase, maxDisplays)
	}
	return nil
}

// IsLoopback reports whether a listen host only reaches this machine:
// "localhost" or an IP in 127.0.0.0/8 or ::1. An empty host (all
// interfaces) is not loopback.
func IsLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidEnvName reports whether s is a portable environment variable
// name: a letter or underscore, then letters, digits and underscores.
func ValidEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c == '_', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// BrowserRefused are programs session.browser may not name: openers,
// which would hand the link to the user's desktop (or back to the
// session's own shims), and shells and env, which would run text from a
// link as a command line.
var BrowserRefused = []string{
	"xdg-open", "x-www-browser", "www-browser", "sensible-browser", "gnome-open", "kde-open", "kde-open5", "gio", "open",
	"sh", "bash", "zsh", "dash", "ksh", "mksh", "fish", "csh", "tcsh", "busybox", "env",
}

// LaunchWrappers are programs that run another program: owner.wrappers'
// default, and what `run` looks through for its single-instance
// warning. session.browser may not name one (or one of
// owner.wrappers): a wrapper can run an opener, which open-url would
// then run again for every link.
var LaunchWrappers = []string{"env", "timeout", "nohup", "setsid", "stdbuf", "nice", "ionice", "chrt", "taskset", "script", "time"}

// checkBrowser checks a session.browser template (empty is fine).
// wrappers are owner.wrappers.
func checkBrowser(b []string, wrappers []string) error {
	if len(b) == 0 {
		return nil
	}
	if strings.TrimSpace(b[0]) == "" {
		return errors.New("session.browser: the first element must name the browser program")
	}
	for _, a := range b {
		if strings.ContainsRune(a, 0) {
			return errors.New("session.browser: an argument holds a NUL byte")
		}
	}
	if prog := filepath.Base(b[0]); slices.Contains(BrowserRefused, prog) {
		return fmt.Errorf("session.browser: %q is an opener or a shell, not a browser; name the browser program itself, such as [\"chromium\", \"--user-data-dir={profile}\", \"--no-first-run\", \"--no-default-browser-check\", \"{url}\"]", prog)
	}
	if prog := filepath.Base(b[0]); slices.Contains(LaunchWrappers, prog) || slices.Contains(wrappers, prog) {
		return fmt.Errorf("session.browser: %q is a launch wrapper, not a browser; name the browser program itself as the first element", prog)
	}
	if !slices.ContainsFunc(b[1:], func(a string) bool { return strings.Contains(a, "{url}") }) {
		return errors.New("session.browser: no argument holds {url}; add one where the link goes, such as \"{url}\" at the end")
	}
	return nil
}
