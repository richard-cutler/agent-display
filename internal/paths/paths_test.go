package paths

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromEnv(t *testing.T) {
	p, err := FromEnv(env(map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOME": "/home/u"}), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if p.Runtime != "/run/user/1000/agent-display" || p.RuntimeFallback {
		t.Errorf("runtime %q fallback %v", p.Runtime, p.RuntimeFallback)
	}
	if p.State != "/home/u/.local/state/agent-display" || p.Config != "/home/u/.config/agent-display" ||
		p.ConfigPath != "/home/u/.config/agent-display/config.toml" {
		t.Errorf("state %q config %q %q", p.State, p.Config, p.ConfigPath)
	}
	if got := p.ControlSock("demo"); got != "/run/user/1000/agent-display/sessions/demo/control.sock" {
		t.Errorf("control sock %q", got)
	}
	if got := p.RunLog("demo", 3); got != "/home/u/.local/state/agent-display/demo/3.log" {
		t.Errorf("run log %q", got)
	}

	p, err = FromEnv(env(map[string]string{"XDG_RUNTIME_DIR": "relative", "HOME": "/h",
		"XDG_STATE_HOME": "/s", "XDG_CONFIG_HOME": "/c", "AGENT_DISPLAY_CONFIG": "/x/y.toml"}), 42)
	if err != nil {
		t.Fatal(err)
	}
	if p.Runtime != "/tmp/agent-display-42" || !p.RuntimeFallback || p.State != "/s/agent-display" ||
		p.Config != "/c/agent-display" || p.ConfigPath != "/x/y.toml" {
		t.Errorf("%+v", p)
	}
	if _, err := FromEnv(env(nil), 1); err == nil {
		t.Error("no HOME and no XDG dirs passed")
	}
}

func TestLongestSocketPathFits(t *testing.T) {
	p, _ := FromEnv(env(map[string]string{"XDG_RUNTIME_DIR": "/run/user/4294967294", "HOME": "/h"}), 0)
	name := "a2345678901234567890123456789012"
	if err := CheckSocketPath(p.ControlSock(name)); err != nil {
		t.Error(err)
	}
	if err := CheckSocketPath(p.CDPSock(name)); err != nil {
		t.Error(err)
	}
}

func TestPrivateDirAndFiles(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "a", "b")
	if err := MkdirPrivate(d); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivateDir(d); !errors.Is(err, ErrNotPrivate) {
		t.Errorf("0755 dir: %v", err)
	}
	os.Chmod(d, 0o700)
	link := filepath.Join(root, "link")
	os.Symlink(d, link)
	if err := CheckPrivateDir(link); !errors.Is(err, ErrNotPrivate) {
		t.Errorf("symlink: %v", err)
	}

	f := filepath.Join(d, "s.json")
	if err := WriteFileAtomic(f, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadFileNoFollow(f, 10); err != nil || string(b) != "{}" {
		t.Errorf("read %q %v", b, err)
	}
	if _, err := ReadFileNoFollow(f, 1); !errors.Is(err, ErrTooLarge) {
		t.Errorf("limit: %v", err)
	}
	fl := filepath.Join(d, "fl")
	os.Symlink(f, fl)
	if _, err := ReadFileNoFollow(fl, 10); err == nil {
		t.Error("followed a symlink")
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if ents, _ := os.ReadDir(d); len(ents) != 2 {
		t.Errorf("temp files left: %v", ents)
	}
}

func TestLocks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	l, err := LockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
		t.Errorf("second lock: %v", err)
	}
	l.Unlock()
	l.Unlock()
	l2, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	l2.Unlock()
}

func TestShimAndProfilePaths(t *testing.T) {
	p := Paths{Runtime: "/run/user/1/agent-display", State: "/home/u/.local/state/agent-display"}
	if got := p.ShimRoot("demo-x", 42, 777); got != "/run/user/1/agent-display/shims/demo-x-42-777" {
		t.Errorf("ShimRoot = %q", got)
	}
	if got := p.ShimDir("demo-x", 42, 777); got != "/run/user/1/agent-display/shims/demo-x-42-777/bin" {
		t.Errorf("ShimDir = %q", got)
	}
	if got := p.ShimData("demo-x", 42, 777); got != "/run/user/1/agent-display/shims/demo-x-42-777/share" {
		t.Errorf("ShimData = %q", got)
	}
	// Outside the session directory, so it outlives it.
	if strings.HasPrefix(p.ShimRoot("demo", 1, 2), p.SessionDir("demo")) {
		t.Error("the shim root is inside the session directory")
	}
	if got := p.BrowserProfile("demo"); got != "/home/u/.local/state/agent-display/demo/browser-profile" {
		t.Errorf("BrowserProfile = %q", got)
	}
	if got := p.ManagedProfile("demo"); got != "/home/u/.local/state/agent-display/_profiles/demo" {
		t.Errorf("ManagedProfile = %q", got)
	}
	// Session names start with [a-z0-9], so no session's log directory
	// (removed at teardown) is the profiles directory.
	if c := filepath.Base(p.ManagedProfilesDir())[0]; c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
		t.Errorf("ManagedProfilesDir %q could be a session's log directory", p.ManagedProfilesDir())
	}
	if got := p.CDPInfo("demo"); got != p.SessionDir("demo")+"/cdp.json" {
		t.Errorf("CDPInfo = %q", got)
	}
}

// Reads of the tool's own files and of user configuration never block:
// a FIFO (which would wait for a writer) or a directory fails at once.
func TestReadsNeverBlock(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	reg := filepath.Join(dir, "reg")
	os.WriteFile(reg, []byte("hello"), 0o600)
	link := filepath.Join(dir, "link")
	os.Symlink(reg, link)
	fifoLink := filepath.Join(dir, "fifolink")
	os.Symlink(fifo, fifoLink)
	for name, read := range map[string]func(string, int64) ([]byte, error){"ReadFileNoFollow": ReadFileNoFollow, "ReadConfigFile": ReadConfigFile} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, p := range []string{fifo, fifoLink, dir} {
				if _, err := read(p, 100); err == nil {
					t.Errorf("%s(%s) succeeded", name, p)
				}
			}
			if _, err := read(reg, 3); !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s over the cap: %v", name, err)
			}
			if b, err := read(reg, 5); err != nil || string(b) != "hello" {
				t.Errorf("%s: %q %v", name, b, err)
			}
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			f, _ := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if f != nil {
				f.Close()
			}
			t.Fatalf("%s blocked", name)
		}
	}
	if _, err := ReadFileNoFollow(link, 100); err == nil {
		t.Error("ReadFileNoFollow followed a link")
	}
	if b, err := ReadConfigFile(link, 100); err != nil || string(b) != "hello" {
		t.Errorf("ReadConfigFile did not follow a link: %q %v", b, err)
	}
}

func TestSnapProfiles(t *testing.T) {
	p, err := FromEnv(func(k string) string {
		return map[string]string{"HOME": "/home/u", "XDG_RUNTIME_DIR": "/run/user/1"}[k]
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.SnapBrowserProfile("firefox", "demo"); got != "/home/u/snap/firefox/common/agent-display/demo" {
		t.Errorf("SnapBrowserProfile = %q", got)
	}
	for _, bad := range []string{"", "Firefox", "../x", "a/b", "-x", "x-", "a--b", "123", strings.Repeat("a", 41)} {
		if ValidSnapName(bad) || p.SnapBrowserProfile(bad, "demo") != "" {
			t.Errorf("snap name %q accepted", bad)
		}
	}
	if (Paths{}).SnapBrowserProfile("firefox", "demo") != "" {
		t.Error("a profile without HOME")
	}
	ok := []string{p.BrowserProfile("demo"), "/home/u/snap/chromium/common/agent-display/demo", "/home/u/snap/firefox/common/agent-display/demo/"}
	for _, d := range ok {
		if !p.RemovableProfile("demo", d) {
			t.Errorf("%q not removable", d)
		}
	}
	bad := []string{"/home/u", "/home/u/snap", "/home/u/snap/firefox/common/agent-display", "/home/u/snap/firefox/common/agent-display/other",
		"/home/u/snap/firefox/common/agent-display/demo/x", "/home/u/snap/../.ssh/common/agent-display/demo", "/home/u/snap/firefox/current/agent-display/demo",
		"/home/u/snap/Fire/common/agent-display/demo", "relative/demo", p.State + "/demo", ""}
	for _, d := range bad {
		if p.RemovableProfile("demo", d) {
			t.Errorf("%q removable", d)
		}
	}
}

func TestRecordBrowserProfile(t *testing.T) {
	p := Paths{Runtime: t.TempDir()}
	os.MkdirAll(p.SessionDir("demo"), 0o700)
	for _, d := range []string{"/a/b", "/c/d"} {
		if err := RecordBrowserProfile(p, "demo", d); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"rel", "/a\n/b"} {
		if RecordBrowserProfile(p, "demo", d) == nil {
			t.Errorf("%q recorded", d)
		}
	}
	b, _ := os.ReadFile(p.BrowserProfilesRecord("demo"))
	if string(b) != "/a/b\n/c/d\n" {
		t.Errorf("record %q", b)
	}
}

func TestFallbackRuntime(t *testing.T) {
	tmp := env(map[string]string{"TMPDIR": "/var/folders/ab/cdefgh/T/"})
	if got := fallbackRuntime(tmp, 501, "darwin"); got != "/var/folders/ab/cdefgh/T/agent-display" {
		t.Errorf("darwin with TMPDIR: %q", got)
	}
	if got := fallbackRuntime(env(map[string]string{"TMPDIR": "rel"}), 501, "darwin"); got != "/tmp/agent-display-501" {
		t.Errorf("darwin with a relative TMPDIR: %q", got)
	}
	if got := fallbackRuntime(env(nil), 501, "darwin"); got != "/tmp/agent-display-501" {
		t.Errorf("darwin without TMPDIR: %q", got)
	}
	if got := fallbackRuntime(tmp, 1000, "linux"); got != "/tmp/agent-display-1000" {
		t.Errorf("linux ignores TMPDIR: %q", got)
	}
	// macOS's usual TMPDIR is too long for the longest session name's
	// control.sock in 104 bytes.
	long := env(map[string]string{"TMPDIR": "/var/folders/zz/zyxvpxvq6csfxvn_n0000000000000/T/"})
	if got := fallbackRuntime(long, 501, "darwin"); got != "/tmp/agent-display-501" {
		t.Errorf("darwin with a long TMPDIR: %q", got)
	}
	for _, e := range []func(string) string{tmp, long} {
		p := Paths{Runtime: fallbackRuntime(e, 501, "darwin")}
		if n := len(p.ControlSock("a2345678901234567890123456789012")); n > darwinMaxSocketPath {
			t.Errorf("%s: control.sock is %d bytes", p.Runtime, n)
		}
	}
}
