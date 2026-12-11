package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func noenv(string) string { return "" }

func TestDefaultsWithoutFile(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "missing.toml"), noenv)
	if err != nil {
		t.Fatal(err)
	}
	d := Defaults()
	if c.Session.Size != (Size{1600, 900}) || c.Session.MaxSize != (Size{3840, 2160}) || c.Session.DisplayBase != 100 ||
		c.Session.MaxSessions != 8 || c.Session.HumanIdle.Duration != 5*time.Second || c.Session.KeepLogs ||
		c.Dashboard.Listen != "127.0.0.1:7390" || c.Dashboard.Token || c.Dashboard.Grace.Duration != 10*time.Second ||
		c.Dashboard.MaxLiveTiles != 6 || len(c.Owner.Shells) != 7 || len(c.Owner.Wrappers) != 11 {
		t.Errorf("defaults %+v", c)
	}
	if err := d.Validate(); err != nil {
		t.Error(err)
	}
}

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadFile(t *testing.T) {
	p := write(t, `
[session]
size = "1280x720"
human_idle = "2s"
keep_logs = true

[owner]
shells = ["bash"]

[dashboard]
listen = "0.0.0.0:8000"
token = true
allowed_hosts = ["box.lan"]
grace = "0s"
`)
	c, err := Load(p, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if c.Session.Size != (Size{1280, 720}) || c.Session.MaxSize != (Size{3840, 2160}) || c.Session.HumanIdle.Duration != 2*time.Second ||
		!c.Session.KeepLogs || len(c.Owner.Shells) != 1 || len(c.Owner.Wrappers) != 11 || c.Dashboard.Listen != "0.0.0.0:8000" ||
		c.Dashboard.Grace.Duration != 0 || c.Dashboard.AllowedHosts[0] != "box.lan" {
		t.Errorf("loaded %+v", c)
	}
}

func TestEnvOverride(t *testing.T) {
	c, err := Load("", func(k string) string {
		if k == EnvListen {
			return "127.0.0.2:9000"
		}
		return ""
	})
	if err != nil || c.Dashboard.Listen != "127.0.0.2:9000" {
		t.Errorf("%v %v", c.Dashboard.Listen, err)
	}
	_, err = Load("", func(k string) string {
		if k == EnvListen {
			return "0.0.0.0:9000"
		}
		return ""
	})
	if err == nil || !strings.HasPrefix(err.Error(), EnvListen+`="0.0.0.0:9000"`) {
		t.Errorf("non-loopback override without token: %v", err)
	}

	// A bad value in the file is blamed on the file, a bad override on
	// the variable, and an override can fix the file's value.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[dashboard]\nlisten = \"0.0.0.0:7503\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == EnvListen {
				return v
			}
			return ""
		}
	}
	if _, err := Load(path, env("")); err == nil || !strings.HasPrefix(err.Error(), path+": ") {
		t.Errorf("bad file: %v", err)
	}
	if c, err := Load(path, env("127.0.0.1:7600")); err != nil || c.Dashboard.Listen != "127.0.0.1:7600" {
		t.Errorf("override fixing the file: %v %v", c.Dashboard.Listen, err)
	}
	good := filepath.Join(dir, "good.toml")
	if err := os.WriteFile(good, []byte("[session]\nkeep_logs = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(good, env("garbage")); err == nil || !strings.HasPrefix(err.Error(), EnvListen+`="garbage"`) {
		t.Errorf("bad override: %v", err)
	}
}

func TestRefusals(t *testing.T) {
	cases := map[string]string{
		"unknown key":    "[session]\nsizes = \"1x1\"\n",
		"unknown table":  "[viewer]\nx = 1\n",
		"bad size":       "[session]\nsize = \"big\"\n",
		"size over max":  "[session]\nsize = \"4000x3000\"\n",
		"max over limit": "[session]\nmax_size = \"9000x9000\"\n",
		"human idle low": "[session]\nhuman_idle = \"10ms\"\n",
		"bad duration":   "[dashboard]\ngrace = \"soon\"\n",
		"no token":       "[dashboard]\nlisten = \"0.0.0.0:7390\"\n",
		"all interfaces": "[dashboard]\nlisten = \":7390\"\n",
		"lan ip":         "[dashboard]\nlisten = \"192.168.1.2:7390\"\n",
		"no port":        "[dashboard]\nlisten = \"127.0.0.1\"\n",
		"host with port": "[dashboard]\nallowed_hosts = [\"a:1\"]\n",
		"shell path":     "[owner]\nshells = [\"/bin/sh\"]\n",
		"zero sessions":  "[session]\nmax_sessions = 0\n",
		"negative tiles": "[dashboard]\nmax_live_tiles = -1\n",
		"wrong type":     "[session]\ndisplay_base = \"100\"\n",
	}
	for name, s := range cases {
		if _, err := Load(write(t, s), noenv); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, h := range []string{"localhost", "127.0.0.1", "127.1.2.3", "::1"} {
		if !IsLoopback(h) {
			t.Errorf("%s not loopback", h)
		}
	}
}

func TestToken(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cfg", "token")
	a, err := EnsureToken(p)
	if err != nil || len(a) < 40 {
		t.Fatalf("%q %v", a, err)
	}
	b, err := EnsureToken(p)
	if err != nil || a != b {
		t.Errorf("second read %q %v", b, err)
	}
	os.Chmod(p, 0o644)
	if _, err := ReadToken(p); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("readable token: %v", err)
	}
}

// session.browser is an argv list; an empty program is refused.
func TestSessionBrowser(t *testing.T) {
	c := Defaults()
	if err := Parse([]byte("[session]\nbrowser = [\"firefox\", \"--profile\", \"{profile}\", \"{url}\"]\n"), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil || len(c.Session.Browser) != 4 || c.Session.Browser[2] != "{profile}" {
		t.Errorf("%q %v", c.Session.Browser, err)
	}
	if len(Defaults().Session.Browser) != 0 {
		t.Error("a default browser template")
	}
	for _, bad := range []string{"browser = [\"\"]", "browser = [\" \", \"x\"]", "browser = [\"a\\u0000\"]", "browser = \"chromium\"",
		"browser = [\"chromium\"]", "browser = [\"chromium\", \"--new-window\"]",
		"browser = [\"xdg-open\", \"{url}\"]", "browser = [\"/usr/bin/x-www-browser\", \"{url}\"]",
		"browser = [\"sensible-browser\", \"{url}\"]", "browser = [\"gio\", \"open\", \"{url}\"]",
		"browser = [\"sh\", \"-c\", \"chromium {url}\"]", "browser = [\"/bin/bash\", \"-c\", \"x {url}\"]",
		"browser = [\"env\", \"sh\", \"-c\", \"{url}\"]", "browser = [\"open\", \"{url}\"]"} {
		c := Defaults()
		err := Parse([]byte("[session]\n"+bad+"\n"), &c)
		if err == nil {
			err = c.Validate()
		}
		if err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestExecAndBrowserKeys(t *testing.T) {
	d := Defaults().Session
	if !slices.Equal(d.ForwardEnv, []string{"LANG", "TZ", "TERM"}) || d.CDPBase != 9222 || d.CDPBrowser != "" {
		t.Errorf("defaults: forward_env %q, cdp_base %d, cdp_browser %q", d.ForwardEnv, d.CDPBase, d.CDPBrowser)
	}
	c, err := Load(write(t, "[session]\nforward_env = [\"LANG\", \"MY_VAR_2\"]\ncdp_base = 19222\ncdp_browser = \"/opt/chromium/chrome\"\n"), noenv)
	if err != nil || !slices.Equal(c.Session.ForwardEnv, []string{"LANG", "MY_VAR_2"}) || c.Session.CDPBase != 19222 || c.Session.CDPBrowser != "/opt/chromium/chrome" {
		t.Errorf("%+v %v", c.Session, err)
	}
	if c, err := Load(write(t, "[session]\nforward_env = []\n"), noenv); err != nil || len(c.Session.ForwardEnv) != 0 {
		t.Errorf("empty forward_env: %q %v", c.Session.ForwardEnv, err)
	}
	for _, bad := range []string{"forward_env = [\"A=B\"]", "forward_env = [\"\"]", "forward_env = [\"1X\"]", "forward_env = [\"A-B\"]",
		"cdp_base = 80", "cdp_base = 65000", "cdp_browser = \" \"", "cdp_browser = \"a\\u0000\""} {
		if _, err := Load(write(t, "[session]\n"+bad+"\n"), noenv); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestDocker(t *testing.T) {
	d := Defaults().Docker
	if d.Grace.Duration != time.Minute || d.VNCPortBase != 5900 || len(d.Mounts) != 0 {
		t.Errorf("defaults %+v", d)
	}
	c, err := Load(write(t, "[docker]\nmounts = [\"/work\", \"/data/x\"]\ngrace = \"5m\"\nvnc_port_base = 15900\n"), noenv)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Docker.Mounts, []string{"/work", "/data/x"}) || c.Docker.Grace.Duration != 5*time.Minute || c.Docker.VNCPortBase != 15900 {
		t.Errorf("loaded %+v", c.Docker)
	}
	for name, s := range map[string]string{
		"relative mount": "[docker]\nmounts = [\"work\"]\n",
		"root mount":     "[docker]\nmounts = [\"/\"]\n",
		"comma":          "[docker]\nmounts = [\"/a,b\"]\n",
		"colon":          "[docker]\nmounts = [\"/a:b\"]\n",
		"long grace":     "[docker]\ngrace = \"2h\"\n",
		"negative grace": "[docker]\ngrace = \"-1s\"\n",
		"port zero":      "[docker]\nvnc_port_base = 0\n",
		"port too high":  "[docker]\nvnc_port_base = 65000\n",
		"unknown key":    "[docker]\nimage = \"x\"\n",
	} {
		if _, err := Load(write(t, s), noenv); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBackend(t *testing.T) {
	want := BackendX11
	if runtime.GOOS == "darwin" {
		want = BackendDocker
	}
	if got := Defaults().Session.Backend; got != want {
		t.Errorf("default session.backend = %q, want %q", got, want)
	}
	c, err := Load(write(t, "[session]\nbackend = \"docker\"\n"), noenv)
	if err != nil || c.Session.Backend != BackendDocker {
		t.Errorf("backend = docker: %q %v", c.Session.Backend, err)
	}
	if _, err := Load(write(t, "[session]\nbackend = \"wayland\"\n"), noenv); err == nil || !strings.Contains(err.Error(), "session.backend") {
		t.Errorf("backend = wayland: %v", err)
	}
}
