package sessenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPathValue(t *testing.T) {
	d := Display{Shims: "/r/s/demo/bin"}
	cases := []struct{ base, want string }{
		{"/usr/bin:/bin", "/r/s/demo/bin:/usr/bin:/bin"},
		{"", "/r/s/demo/bin:" + DefaultPath},
		// An inherited copy (a nested run) is not repeated.
		{"/r/s/demo/bin:/usr/bin:/r/s/demo/bin", "/r/s/demo/bin:/usr/bin"},
	}
	for _, c := range cases {
		if got := PathValue(d, c.base); got != c.want {
			t.Errorf("PathValue(%q) = %q, want %q", c.base, got, c.want)
		}
	}
	if got := PathValue(Display{}, "/usr/bin"); got != "/usr/bin" {
		t.Errorf("without shims PathValue = %q", got)
	}
	if PathPrepend(d) != d.Shims || PathPrepend(Display{}) != "" {
		t.Error("PathPrepend")
	}
}

func TestDataDirsValue(t *testing.T) {
	d := Display{Shims: "/r/shims/demo-1-2/bin", Data: "/r/shims/demo-1-2/share"}
	cases := []struct{ base, want string }{
		{"/usr/share", "/r/shims/demo-1-2/share:/usr/share"},
		{"", "/r/shims/demo-1-2/share:" + DefaultDataDirs},
		{"/r/shims/demo-1-2/share:/opt/share", "/r/shims/demo-1-2/share:/opt/share"},
	}
	for _, c := range cases {
		if got := DataDirsValue(d, c.base); got != c.want {
			t.Errorf("DataDirsValue(%q) = %q, want %q", c.base, got, c.want)
		}
	}
	if DataDirsValue(Display{}, "/x") != "/x" || DataDirsPrepend(Display{}) != "" || DataDirsPrepend(d) != d.Data {
		t.Error("without a data dir")
	}
	env := Build([]string{"XDG_DATA_DIRS=/usr/share"}, d)
	if v, _ := Get(env, "XDG_DATA_DIRS"); v != "/r/shims/demo-1-2/share:/usr/share" {
		t.Errorf("Build XDG_DATA_DIRS = %q", v)
	}
	if _, ok := Get(Overrides(d), "XDG_DATA_DIRS"); ok {
		t.Error("Overrides has XDG_DATA_DIRS")
	}
}

func TestBuildShims(t *testing.T) {
	d := Display{Name: "demo", Display: ":101", XAuthority: "/x", Shims: "/r/s/demo/bin"}
	env := Build([]string{"PATH=/usr/bin", "BROWSER=firefox", "GIO_LAUNCH_DESKTOP=/evil"}, d)
	for k, v := range map[string]string{"PATH": "/r/s/demo/bin:/usr/bin", "BROWSER": "/r/s/demo/bin/xdg-open", "GIO_LAUNCH_DESKTOP": "/r/s/demo/bin/gio-launch-desktop"} {
		if got, _ := Get(env, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	n := 0
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d PATH entries: %q", n, env)
	}
	env = Build(nil, d)
	if got, _ := Get(env, "PATH"); got != "/r/s/demo/bin:"+DefaultPath {
		t.Errorf("PATH without a base PATH = %q", got)
	}
	// Overrides carries the shim variables but never PATH.
	o := Overrides(d)
	if _, ok := Get(o, "PATH"); ok {
		t.Error("Overrides has PATH")
	}
	if _, ok := Get(Overrides(Display{Name: "x"}), "BROWSER"); ok {
		t.Error("BROWSER without shims")
	}
}

func TestWriteShims(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := WriteShims(dir, "relative/agent-display", "1-2"); err == nil {
		t.Fatal("a relative binary path was accepted")
	}
	for _, bad := range []string{"", "1", "1-2; rm -rf /", "a-b", "1-2-3"} {
		if err := WriteShims(dir, "/bin/true", bad); err == nil {
			t.Errorf("session id %q was accepted", bad)
		}
	}
	exe := "/opt/it's here/agent-display (deleted)"
	if err := WriteShims(dir, exe, SessionID(41, 977)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir: %v %v", fi.Mode(), err)
	}
	for _, n := range append(slices.Clone(ShimNames), LaunchShim, HandlerShim) {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", n, fi, err)
		}
		as := n
		if n == HandlerShim {
			as = AsHandler
		}
		b, _ := os.ReadFile(filepath.Join(dir, n))
		if string(b) != "#!/bin/sh\nexec '/opt/it'\\''s here/agent-display' open-url --as "+as+" --session-id 41-977 -- \"$@\"\n" {
			t.Errorf("%s:\n%s", n, b)
		}
	}
	for _, n := range []string{"gnome-www-browser", "www-browser"} {
		if !slices.Contains(ShimNames, n) {
			t.Errorf("no %s shim", n)
		}
	}
	// Writing again (a restart reusing the directory) replaces them.
	if err := WriteShims(dir, "/bin/true", "1-2"); err != nil {
		t.Fatal(err)
	}
}

// fakeOpener writes shims that run a fake agent-display which logs its
// arguments, so nothing reaches a real browser.
func fakeOpener(t *testing.T) (shims, logf string) {
	t.Helper()
	root := t.TempDir()
	logf = filepath.Join(root, "calls")
	exe := filepath.Join(root, "fake-agent-display")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf 'AD %s\\n' \"$*\" >> "+shQuote(logf)+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	shims = filepath.Join(root, "s", "bin")
	if err := WriteShims(shims, exe, "7-8"); err != nil {
		t.Fatal(err)
	}
	return shims, logf
}

// Every shim, the GIO launcher too, hands its arguments to open-url
// unchanged and decides nothing itself.
func TestShimScripts(t *testing.T) {
	shims, logf := fakeOpener(t)
	run := func(name string, args ...string) {
		t.Helper()
		out, err := exec.Command(filepath.Join(shims, name), args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
	}
	run("xdg-open", "https://example.invalid/a b")
	run("gio", "open", "http://example.invalid/")
	run(LaunchShim, "/usr/bin/handler", "--new", "HTTPS://example.invalid/x")
	run(LaunchShim, "/usr/bin/slack", "slack://open")
	run(LaunchShim, "/usr/bin/evince", "/tmp/a.PDF")
	run("xdg-settings", "set", "default-web-browser", "x.desktop")
	run("xdg-mime", "query", "default", "x-scheme-handler/https")
	run("www-browser", "http://example.invalid/w")
	run(HandlerShim, "--id", "myedit.desktop", "--", "/tmp/notes.txt")
	b, _ := os.ReadFile(logf)
	want := "AD open-url --as xdg-open --session-id 7-8 -- https://example.invalid/a b\n" +
		"AD open-url --as gio --session-id 7-8 -- open http://example.invalid/\n" +
		"AD open-url --as gio-launch-desktop --session-id 7-8 -- /usr/bin/handler --new HTTPS://example.invalid/x\n" +
		"AD open-url --as gio-launch-desktop --session-id 7-8 -- /usr/bin/slack slack://open\n" +
		"AD open-url --as gio-launch-desktop --session-id 7-8 -- /usr/bin/evince /tmp/a.PDF\n" +
		"AD open-url --as xdg-settings --session-id 7-8 -- set default-web-browser x.desktop\n" +
		"AD open-url --as xdg-mime --session-id 7-8 -- query default x-scheme-handler/https\n" +
		"AD open-url --as www-browser --session-id 7-8 -- http://example.invalid/w\n" +
		"AD open-url --as handler --session-id 7-8 -- --id myedit.desktop -- /tmp/notes.txt\n"
	if string(b) != want {
		t.Errorf("calls:\n%s\nwant:\n%s", b, want)
	}
	for _, n := range append(slices.Clone(ShimNames), LaunchShim, HandlerShim) {
		b, _ := os.ReadFile(filepath.Join(shims, n))
		if strings.Contains(string(b), "case") || strings.Count(string(b), "\n") != 2 {
			t.Errorf("%s is not the one-line shim:\n%s", n, b)
		}
	}
}

// Every desktop opener a copy of xdg-open may run has a shim that
// hands off with its own name as --as.
func TestDesktopOpenerShims(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := WriteShims(dir, "/opt/ad/agent-display", "12-34"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"kde-open", "kde-open5", "kde-open6", "kfmclient", "exo-open", "qtxdg-mat", "enlightenment_open",
		"dde-open", "pcmanfm", "pcmanfm-qt", "mate-open", "gvfs-open"} {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Errorf("%s: %v", n, err)
			continue
		}
		if want := ShimScript("/opt/ad/agent-display", n, "12-34"); string(b) != want {
			t.Errorf("%s:\n%s\nwant:\n%s", n, b, want)
		}
	}
}
