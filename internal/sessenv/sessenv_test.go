package sessenv

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func TestBuildFromWaylandHost(t *testing.T) {
	base := []string{"PATH=/usr/bin", "WAYLAND_DISPLAY=wayland-1", "QT_QPA_PLATFORM=wayland", "DISPLAY=:0",
		"ELECTRON_OZONE_PLATFORM_HINT=wayland", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus", "WAYLAND_SOCKET=3",
		"HYPRLAND_INSTANCE_SIGNATURE=abc_1_2", "HYPRLAND_CMD=Hyprland", "SWAYSOCK=/run/user/1000/sway-ipc.sock",
		"I3SOCK=/run/user/1000/i3/ipc-socket", "NIRI_SOCKET=/run/user/1000/niri.sock",
		"XDG_SESSION_DESKTOP=Hyprland", "XDG_MENU_PREFIX=hyprland-", "XDG_BACKEND=wayland", "AGENT_DISPLAY_RUN=1:2",
		"KDE_FULL_SESSION=true", "KDE_SESSION_VERSION=6", "KDE_SESSION_UID=1000", "GNOME_DESKTOP_SESSION_ID=this-is-deprecated",
		"MATE_DESKTOP_SESSION_ID=x", "LXQT_SESSION_CONFIG=session", "DESKTOP_SESSION=gnome",
		"PROJECT=x", "junk", "PATH=/dup"}
	env := Build(base, Display{Name: "demo", Display: ":101", XAuthority: "/r/demo/Xauthority"})
	want := map[string]string{"PATH": "/usr/bin", "DISPLAY": ":101", "XAUTHORITY": "/r/demo/Xauthority", "QT_QPA_PLATFORM": "xcb",
		"ELECTRON_OZONE_PLATFORM_HINT": "x11", "GDK_BACKEND": "x11", "SDL_VIDEODRIVER": "x11", "MOZ_ENABLE_WAYLAND": "0",
		"XDG_SESSION_TYPE": "x11", "XDG_CURRENT_DESKTOP": "openbox", "XDG_SESSION_DESKTOP": "openbox", "XDG_BACKEND": "x11", "XDG_MENU_PREFIX": "", "AGENT_DISPLAY_SESSION": "demo", "PROJECT": "x",
		"NO_AT_BRIDGE": "1", "GTK_A11Y": "none", "GSETTINGS_BACKEND": "memory",
		// libwayland connects to $XDG_RUNTIME_DIR/wayland-0 when this is
		// unset, so it names a path that can't exist instead.
		"WAYLAND_DISPLAY": NoWayland, "DESKTOP_SESSION": "openbox",
		// Without a private bus, an address no client can connect to, so
		// nothing falls back to $XDG_RUNTIME_DIR/bus.
		"DBUS_SESSION_BUS_ADDRESS": NoBus}
	for k, v := range want {
		if got, ok := Get(env, k); !ok || got != v {
			t.Errorf("%s=%q, want %q", k, got, v)
		}
	}
	for _, k := range slices.Concat([]string{"WAYLAND_SOCKET"}, HostDesktop, HostSessionHints) {
		if _, ok := Get(env, k); ok {
			t.Errorf("%s kept", k)
		}
	}
	if len(env) != len(want) {
		t.Errorf("env has %d entries, want %d: %v", len(env), len(want), env)
	}
	env = Build(base, Display{Name: "demo", Display: ":101", XAuthority: "x", Bus: "/r/demo/bus"})
	if v, _ := Get(env, "DBUS_SESSION_BUS_ADDRESS"); v != "unix:path=/r/demo/bus" {
		t.Errorf("bus %q", v)
	}
}

func TestLookPath(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "tool")
	os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "plain"), nil, 0o644)
	env := []string{"PATH=/nonexistent:" + dir}
	if p, err := LookPath("tool", env, "/"); err != nil || p != prog {
		t.Errorf("%q %v", p, err)
	}
	if _, err := LookPath("missing", env, "/"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if _, err := LookPath("./plain", env, dir); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("not executable: %v", err)
	}
	if p, err := LookPath("./tool", nil, dir); err != nil || p != prog {
		t.Errorf("relative: %q %v", p, err)
	}
}

func TestChromeWarning(t *testing.T) {
	if w := ChromeWarning([]string{"/usr/bin/chromium", "https://x"}); !strings.Contains(w, "--no-first-run --no-default-browser-check") {
		t.Errorf("warning %q", w)
	}
	if ChromeWarning([]string{"chromium", "--user-data-dir=/tmp/p"}) != "" || ChromeWarning([]string{"xterm"}) != "" {
		t.Error("needless warning")
	}
	if !slices.Contains(Overrides(Display{}), "GDK_BACKEND=x11") {
		t.Error("overrides")
	}
}

func TestBusAddress(t *testing.T) {
	for in, want := range map[string]string{
		"/run/user/1000/agent-display/sessions/x/bus": "unix:path=/run/user/1000/agent-display/sessions/x/bus",
		"/tmp/it's here/a,b;c=d%e/bus":                "unix:path=/tmp/it%27s%20here/a%2cb%3bc%3dd%25e/bus",
		"/tmp/ü/bus":                                  "unix:path=/tmp/%c3%bc/bus",
	} {
		if got := BusAddress(in); got != want {
			t.Errorf("BusAddress(%q) = %q, want %q", in, got, want)
		}
	}
	env := Build(nil, Display{Name: "q", Display: ":1", XAuthority: "x", Bus: "/tmp/a'b/bus"})
	if v, _ := Get(env, "DBUS_SESSION_BUS_ADDRESS"); v != "unix:path=/tmp/a%27b/bus" {
		t.Errorf("bus %q", v)
	}
}

func TestRunToken(t *testing.T) {
	base := []string{"AGENT_DISPLAY_RUN=1:2", "PATH=/bin"}
	env := Build(base, Display{Name: "d", Run: "42:7"})
	if v, _ := Get(env, EnvRun); v != "42:7" {
		t.Errorf("%s=%q", EnvRun, v)
	}
	if _, ok := Get(Build(base, Display{Name: "d"}), EnvRun); ok {
		t.Error("inherited run token kept")
	}
}

func TestCodeWarning(t *testing.T) {
	for _, n := range []string{"code", "/usr/bin/code-insiders", "codium"} {
		w := ChromeWarning([]string{n, "."})
		if !strings.Contains(w, "--user-data-dir") {
			t.Errorf("%s: %q", n, w)
		}
	}
	if ChromeWarning([]string{"code", "--user-data-dir", "/tmp/x"}) != "" {
		t.Error("needless warning")
	}
}

// libwayland connects to $XDG_RUNTIME_DIR/wayland-0 when WAYLAND_DISPLAY
// is unset. With the session's environment a Wayland client must not
// reach a compositor listening there.
func TestNoWaylandFallback(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	probe := `import ctypes, ctypes.util, sys
name = ctypes.util.find_library("wayland-client") or "libwayland-client.so.0"
try:
    lib = ctypes.CDLL(name)
except OSError:
    sys.exit(77)
lib.wl_display_connect.restype = ctypes.c_void_p
print("connected" if lib.wl_display_connect(None) else "refused")
`
	rt := testutil.ShortTempDir(t)
	l, err := net.Listen("unix", filepath.Join(rt, "wayland-0"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conns := make(chan struct{}, 8)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns <- struct{}{}
			c.Close()
		}
	}()
	run := func(env []string) string {
		t.Helper()
		cmd := exec.Command("python3", "-I", "-c", probe)
		cmd.Env = env
		out, err := cmd.Output()
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 77 {
			t.Skip("no libwayland-client")
		}
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	base := []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=" + rt}
	// Control: unset, the client finds the fake compositor.
	if got := run(base); got != "connected" {
		t.Fatalf("control: the probe did not reach wayland-0: %s", got)
	}
	select {
	case <-conns:
	case <-time.After(2 * time.Second):
		t.Fatal("control: no connection on wayland-0")
	}
	env := Build(append(base, "WAYLAND_DISPLAY=wayland-0", "WAYLAND_SOCKET=3"), Display{Name: "demo", Display: ":1999", XAuthority: "/nonexistent"})
	if v, _ := Get(env, "WAYLAND_DISPLAY"); v != NoWayland {
		t.Fatalf("WAYLAND_DISPLAY = %q", v)
	}
	if got := run(env); got != "refused" {
		t.Errorf("with the session environment the probe got %s", got)
	}
	select {
	case <-conns:
		t.Error("a Wayland client reached $XDG_RUNTIME_DIR/wayland-0")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestBuildDropsDE(t *testing.T) {
	base := []string{"DE=xfce", "DESKTOP=Enlightenment-0.17", "PATH=/usr/bin"}
	env := Build(base, Display{Name: "x", Display: ":5", XAuthority: "/x"})
	for _, k := range []string{"DE", "DESKTOP"} {
		if _, ok := Get(env, k); ok {
			t.Errorf("%s kept", k)
		}
		if !slices.Contains(Unset, k) {
			t.Errorf("%s not in Unset", k)
		}
	}
}

// Copies of xdg-open run $BROWSER unquoted: a shim path with a space
// is given by name.
func TestBrowserBareForOddPath(t *testing.T) {
	if v, _ := Get(Overrides(Display{Shims: "/r/my rt/bin"}), EnvBrowser); v != "xdg-open" {
		t.Errorf("BROWSER = %q", v)
	}
	if v, _ := Get(Overrides(Display{Shims: "/r/rt/bin"}), EnvBrowser); v != "/r/rt/bin/xdg-open" {
		t.Errorf("BROWSER = %q", v)
	}
}

// The CDP endpoint comes from the session's cdp.json while the managed
// browser runs; an inherited one is always dropped.
func TestCDPURL(t *testing.T) {
	root := t.TempDir()
	p := paths.Paths{Runtime: root, State: root + "/st"}
	s := proto.SessionInfo{Name: "demo", Display: ":101", PID: 1, Start: 2}
	base := []string{"PATH=/bin", EnvCDPURL + "=ws://127.0.0.1:1/stale/devtools/browser"}
	if _, ok := Get(Build(base, ForSession(s, p)), EnvCDPURL); ok {
		t.Error("an inherited CDP URL was kept while no browser runs")
	}
	if err := paths.MkdirPrivate(p.SessionDir("demo")); err != nil {
		t.Fatal(err)
	}
	tok := strings.Repeat("ab", 16)
	info := cdp.Info{Port: 9323, Token: tok, URL: "ws://127.0.0.1:9323/" + tok + "/devtools/browser"}
	if err := cdp.WriteInfo(p.CDPInfo("demo"), info); err != nil {
		t.Fatal(err)
	}
	if got, _ := Get(Build(base, ForSession(s, p)), EnvCDPURL); got != info.URL {
		t.Errorf("%s=%q, want %q", EnvCDPURL, got, info.URL)
	}
}
