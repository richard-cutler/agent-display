package cli

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

func TestEnvShells(t *testing.T) {
	e := newTestEnv(t)
	s := e.session("demo")
	asked := useSession(t, s, nil)
	xauth := e.p.Xauthority("demo")

	a, out, errb := e.app()
	if code := a.main([]string{"env", "-s", "demo"}); code != 0 {
		t.Fatalf("sh: exit %d (%s)", code, errb)
	}
	if (*asked)[0] != "demo" {
		t.Errorf("looked up %q", *asked)
	}
	sh := out.String()
	for _, line := range []string{"export DISPLAY=':101'\n", "export XAUTHORITY='" + xauth + "'\n",
		"export QT_QPA_PLATFORM='xcb'\n", "export AGENT_DISPLAY_SESSION='demo'\n",
		// WAYLAND_DISPLAY names a socket that can't exist; unset, libwayland would try wayland-0.
		"export WAYLAND_DISPLAY='" + sessenv.NoWayland + "'\n",
		"unset WAYLAND_SOCKET HYPRLAND_INSTANCE_SIGNATURE HYPRLAND_CMD SWAYSOCK I3SOCK NIRI_SOCKET DE DESKTOP KDE_FULL_SESSION",
		// Without a private bus the address is set to one that fails, so
		// clients never fall back to the real desktop's bus.
		"export DBUS_SESSION_BUS_ADDRESS='" + sessenv.NoBus + "'\n"} {
		if !strings.Contains(sh, line) {
			t.Errorf("sh output lacks %q:\n%s", line, sh)
		}
	}
	// PATH is the one caller variable it prints, with the shims first.
	shim := e.p.ShimDir("demo", 4242, 99)
	data := e.p.ShimData("demo", 4242, 99)
	if !strings.Contains(sh, "export XDG_DATA_DIRS='"+data+"':\"${XDG_DATA_DIRS:-/usr/local/share:/usr/share}\"\n") {
		t.Errorf("sh output has no XDG_DATA_DIRS:\n%s", sh)
	}
	if !strings.Contains(sh, "export PATH='"+shim+"':\"$PATH\"\n") || strings.Contains(sh, "HOME") {
		t.Errorf("sh output has caller variables or no shim PATH:\n%s", sh)
	}

	a, out, _ = e.app()
	if code := a.main([]string{"env", "--shell", "fish"}); code != 0 {
		t.Fatalf("fish: exit %d", code)
	}
	fish := out.String()
	for _, line := range []string{"set -gx DISPLAY ':101'\n", "set -gx GDK_BACKEND 'x11'\n", "set -gx PATH '" + shim + "' $PATH\n", "set -gx WAYLAND_DISPLAY '" + sessenv.NoWayland + "'\n", "set -e WAYLAND_SOCKET\n", "set -gx DBUS_SESSION_BUS_ADDRESS '" + sessenv.NoBus + "'\n"} {
		if !strings.Contains(fish, line) {
			t.Errorf("fish output lacks %q:\n%s", line, fish)
		}
	}

	s.Bus = true
	useSession(t, s, nil)
	a, out, _ = e.app()
	if code := a.main([]string{"env", "--shell=json"}); code != 0 {
		t.Fatalf("json: exit %d", code)
	}
	var m map[string]*string
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if v := m["DBUS_SESSION_BUS_ADDRESS"]; v == nil || *v != "unix:path="+e.p.Bus("demo") {
		t.Errorf("bus %v", v)
	}
	if v := m["WAYLAND_DISPLAY"]; v == nil || *v != sessenv.NoWayland {
		t.Errorf("WAYLAND_DISPLAY %v", v)
	}
	if v := m["XDG_DATA_DIRS"]; v == nil || *v != data+":/usr/local/share:/usr/share" {
		t.Errorf("XDG_DATA_DIRS %v", v)
	}
	if v, ok := m["NIRI_SOCKET"]; !ok || v != nil {
		t.Errorf("NIRI_SOCKET should be null, got %v %v", v, ok)
	}
	if v := m["PATH"]; v == nil || *v != shim+":/usr/bin:/bin" {
		t.Errorf("PATH %v", v)
	}
	set, unset := envChanges(sessenv.ForSession(s, e.p))
	if len(m) != len(set)+len(unset)+2 {
		t.Errorf("json has %d keys: %v", len(m), m)
	}
}

func TestEnvErrors(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	a, _, _ := e.app()
	if code := a.main([]string{"env", "--shell", "csh"}); code != proto.ExitUsage {
		t.Errorf("bad shell: exit %d", code)
	}
	// POSIX shells' names read the sh form.
	for _, sh := range []string{"bash", "zsh", "dash", "ksh"} {
		a, out, _ := e.app()
		if code := a.main([]string{"env", "--shell", sh}); code != 0 || !strings.Contains(out.String(), "export DISPLAY=':101'") {
			t.Errorf("--shell %s: exit %d %q", sh, code, out)
		}
	}
	a, _, _ = e.app()
	if code := a.main([]string{"env", "extra"}); code != proto.ExitUsage {
		t.Errorf("extra arg: exit %d", code)
	}
	useSession(t, proto.SessionInfo{}, &resolve.LookupError{Reason: `no session named "x"`})
	a, _, errb := e.app()
	if code := a.main([]string{"env", "-s", "x"}); code != proto.ExitNoSession || !strings.Contains(errb.String(), `no session named "x"`) {
		t.Errorf("lookup: exit %d (%s)", code, errb)
	}
}

// The quoting must survive a real shell, and XDG_DATA_DIRS gets the
// shim data directory in front of the caller's value or of the default.
func TestEnvQuotingInShells(t *testing.T) {
	val := `it's a "path" with $HOME and \back\slash`
	set := []string{"AD_TEST=" + val}
	for _, sh := range []string{"sh", "fish"} {
		bin, err := exec.LookPath(sh)
		if err != nil {
			t.Logf("%s not installed", sh)
			continue
		}
		var b strings.Builder
		if err := writeEnv(&b, sh, set, []string{"AD_GONE"}, pathChange{dir: "/x/it's bin", full: "unused"}, pathChange{dir: "/x/sha re", full: "unused"}); err != nil {
			t.Fatal(err)
		}
		script := b.String() + "printf '%s|%s|%s' \"$AD_TEST\" \"$PATH\" \"$XDG_DATA_DIRS\"\n"
		if sh == "fish" {
			script = b.String() + "printf '%s|%s|' \"$AD_TEST\" (string join : $PATH); sh -c 'printf %s \"$XDG_DATA_DIRS\"'\n"
		}
		// "-" is XDG_DATA_DIRS set but empty, "" unset.
		for _, dd := range []string{"", "-", "/a:/b"} {
			cmd := exec.Command(bin, "-c", script)
			cmd.Env = []string{"AD_GONE=1", "HOME=" + t.TempDir(), "PATH=/usr/bin:/bin"}
			want := val + "|/x/it's bin:/usr/bin:/bin|/x/sha re:/usr/local/share:/usr/share"
			if dd == "-" {
				cmd.Env = append(cmd.Env, "XDG_DATA_DIRS=")
			} else if dd != "" {
				cmd.Env = append(cmd.Env, "XDG_DATA_DIRS="+dd)
				want = val + "|/x/it's bin:/usr/bin:/bin|/x/sha re:/a:/b"
			}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != want {
				t.Errorf("%s with XDG_DATA_DIRS=%q: %q %v, want %q", sh, dd, out, err, want)
			}
		}
	}
}

// TestEnvFishEmptyDataDirs: fish treats a set but empty XDG_DATA_DIRS
// like an unset one, whether or not fish is installed to run it.
func TestEnvFishEmptyDataDirs(t *testing.T) {
	var b strings.Builder
	if err := writeEnv(&b, "fish", nil, nil, pathChange{}, pathChange{dir: "/x/share", full: "unused"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "test -n \"$XDG_DATA_DIRS\"; or set -gx XDG_DATA_DIRS /usr/local/share /usr/share\n") || strings.Contains(b.String(), "set -q") {
		t.Errorf("fish output:\n%s", b.String())
	}
}
