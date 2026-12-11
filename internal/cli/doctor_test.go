package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/deps"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

type fakeFI struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeFI) Name() string { return "x" }

func (f fakeFI) Size() int64 { return 0 }

func (f fakeFI) Mode() fs.FileMode { return f.mode }

func (f fakeFI) ModTime() time.Time { return time.Time{} }

func (f fakeFI) IsDir() bool { return f.mode.IsDir() }

func (f fakeFI) Sys() any { return &syscall.Stat_t{Uid: f.uid} }

// goodProbes is a Linux host where everything is in place.
func goodProbes(e *testEnv) doctorProbes {
	me := uint32(os.Getuid())
	return doctorProbes{
		goos:     "linux",
		missing:  func([]deps.Dep) []deps.Dep { return nil },
		tigervnc: func(string) (int, int, int, error) { return 1, 15, 0, nil },
		lstat: func(p string) (fs.FileInfo, error) {
			switch p {
			case x11UnixDir:
				return fakeFI{mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: 0}, nil
			case e.vars["XDG_RUNTIME_DIR"]:
				return fakeFI{mode: fs.ModeDir | 0o700, uid: me}, nil
			}
			return nil, fs.ErrNotExist
		},
		pidfd: func() bool { return true },
		port:  func(context.Context, string) (bool, string, error) { return true, "", nil },
	}
}

func runDoctor(t *testing.T, e *testEnv, pr doctorProbes) (int, string) {
	t.Helper()
	a, out, errb := e.app()
	code := ExitCode(a.doctor(pr))
	if errb.Len() > 0 {
		t.Logf("stderr: %s", errb)
	}
	return code, out.String()
}

// x11Default skips a test of the x11 backend's checks that relies on
// x11 being the default backend, which it is on Linux only.
func x11Default(t *testing.T) {
	t.Helper()
	if config.DefaultBackend() != config.BackendX11 {
		t.Skip("the default backend here is " + config.DefaultBackend())
	}
}

func TestDoctorAllGood(t *testing.T) {
	x11Default(t)
	e := newTestEnv(t)
	code, out := runDoctor(t, e, goodProbes(e))
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	for _, want := range []string{"ok    /usr/bin/Xtigervnc\n", "ok    TigerVNC 1.15.0\n", "ok    /tmp/.X11-unix is root-owned",
		"ok    XDG_RUNTIME_DIR " + e.vars["XDG_RUNTIME_DIR"] + " is private", "ok    pidfd_open works",
		"ok    dashboard address 127.0.0.1:7390 is free", "(not present; using defaults)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "apt install") || strings.Contains(out, "FAIL") {
		t.Errorf("unexpected failure:\n%s", out)
	}
}

func TestDoctorMissingPackages(t *testing.T) {
	x11Default(t)
	e := newTestEnv(t)
	pr := goodProbes(e)
	pr.missing = func(all []deps.Dep) []deps.Dep {
		var out []deps.Dep
		for _, d := range all {
			if d.Package == "xdotool" || d.Package == "x11-utils" || d.Package == "dbus-bin" || d.Package == "tigervnc-standalone-server" {
				out = append(out, d)
			}
		}
		return out
	}
	pr.tigervnc = func(string) (int, int, int, error) {
		t.Error("version read from a missing binary")
		return 0, 0, 0, nil
	}
	code, out := runDoctor(t, e, pr)
	if code != proto.ExitFailure {
		t.Errorf("exit %d", code)
	}
	if n := strings.Count(out, "sudo apt install"); n != 1 {
		t.Errorf("%d apt lines:\n%s", n, out)
	}
	if !strings.Contains(out, "  sudo apt install dbus-bin tigervnc-standalone-server x11-utils xdotool\n") {
		t.Errorf("apt line:\n%s", out)
	}
	if !strings.Contains(out, "FAIL  /usr/bin/xdotool is missing (package xdotool)") ||
		!strings.Contains(out, "warn  /usr/bin/dbus-daemon is missing (package dbus-bin; optional)") {
		t.Errorf("rows:\n%s", out)
	}
}

func TestDoctorOptionalOnly(t *testing.T) {
	x11Default(t)
	e := newTestEnv(t)
	pr := goodProbes(e)
	pr.missing = func(all []deps.Dep) []deps.Dep {
		var out []deps.Dep
		for _, d := range all {
			if d.Optional {
				out = append(out, d)
			}
		}
		return out
	}
	code, out := runDoctor(t, e, pr)
	if code != 0 || !strings.Contains(out, "sudo apt install dbus-bin fonts-dejavu-core") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

func TestDoctorHostProblems(t *testing.T) {
	x11Default(t)
	e := newTestEnv(t)
	cases := map[string]struct {
		change func(*doctorProbes)
		want   string
	}{
		"old tigervnc": {func(p *doctorProbes) { p.tigervnc = func(string) (int, int, int, error) { return 1, 13, 1, nil } },
			"FAIL  TigerVNC 1.13.1 is too old"},
		"no version": {func(p *doctorProbes) {
			p.tigervnc = func(string) (int, int, int, error) { return 0, 0, 0, errors.New("no TigerVNC version string") }
		}, "FAIL  TigerVNC version: no TigerVNC"},
		"no pidfd": {func(p *doctorProbes) { p.pidfd = func() bool { return false } }, "FAIL  pidfd_open is not available"},
		"port taken": {func(p *doctorProbes) {
			p.port = func(context.Context, string) (bool, string, error) {
				return false, "", errors.New("in use by another program")
			}
		}, "FAIL  dashboard address 127.0.0.1:7390: in use by another program"},
		"x11 not sticky": {func(p *doctorProbes) { p.lstat = lstatWith(p.lstat, x11UnixDir, fakeFI{mode: fs.ModeDir | 0o777}) },
			"FAIL  /tmp/.X11-unix doesn't have the sticky bit"},
		"x11 not root": {func(p *doctorProbes) {
			p.lstat = lstatWith(p.lstat, x11UnixDir, fakeFI{mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: 1000})
		}, "FAIL  /tmp/.X11-unix is not owned by root"},
		"x11 missing": {func(p *doctorProbes) { p.lstat = lstatWith(p.lstat, x11UnixDir, nil) }, "FAIL  /tmp/.X11-unix doesn't exist"},
		"runtime open": {func(p *doctorProbes) {
			p.lstat = lstatWith(p.lstat, e.vars["XDG_RUNTIME_DIR"], fakeFI{mode: fs.ModeDir | 0o755, uid: uint32(os.Getuid())})
		}, "is open to other users"},
		"runtime not mine": {func(p *doctorProbes) {
			p.lstat = lstatWith(p.lstat, e.vars["XDG_RUNTIME_DIR"], fakeFI{mode: fs.ModeDir | 0o700, uid: uint32(os.Getuid()) + 1})
		}, "is not owned by you"},
	}
	for name, c := range cases {
		pr := goodProbes(e)
		c.change(&pr)
		code, out := runDoctor(t, e, pr)
		if code != proto.ExitFailure || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit %d, want 1 and %q:\n%s", name, code, c.want, out)
		}
	}

	pr := goodProbes(e)
	pr.port = func(context.Context, string) (bool, string, error) { return false, "version v0.1.0", nil }
	if code, out := runDoctor(t, e, pr); code != 0 || !strings.Contains(out, "held by a running agent-display dashboard (version v0.1.0)") {
		t.Errorf("held by dashboard: %d\n%s", code, out)
	}

	delete(e.vars, "XDG_RUNTIME_DIR")
	if code, out := runDoctor(t, e, goodProbes(e)); code != 0 || !strings.Contains(out, "warn  XDG_RUNTIME_DIR is not set") {
		t.Errorf("no runtime dir: %d\n%s", code, out)
	}
}

func TestDoctorDockerBackend(t *testing.T) {
	e := newTestEnv(t)
	pr := goodProbes(e)
	called := false
	pr.docker = func(context.Context, []string) (string, error) {
		called = true
		return "", errors.New("the Docker daemon is not running: start it")
	}
	// With the x11 backend the Docker check doesn't run.
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/x11.toml"
	os.WriteFile(e.root+"/x11.toml", []byte("[session]\nbackend = \"x11\"\n"), 0o600)
	if code, out := runDoctor(t, e, pr); code != 0 || called {
		t.Errorf("x11: exit %d, docker checked %v:\n%s", code, called, out)
	}
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/docker.toml"
	os.WriteFile(e.root+"/docker.toml", []byte("[session]\nbackend = \"docker\"\n"), 0o600)
	code, out := runDoctor(t, e, pr)
	if code != proto.ExitFailure || !strings.Contains(out, "FAIL  Docker backend: the Docker daemon is not running: start it") {
		t.Errorf("docker down: exit %d:\n%s", code, out)
	}
	pr.docker = func(context.Context, []string) (string, error) { return "OrbStack (arm64)", nil }
	if code, out := runDoctor(t, e, pr); code != 0 || !strings.Contains(out, "ok    Docker backend: OrbStack (arm64)") {
		t.Errorf("docker up: exit %d:\n%s", code, out)
	}

	// The X stack is in the container, so the host's X programs, TigerVNC,
	// /tmp/.X11-unix and the browser for links don't matter. Linux still
	// needs pidfds for the owner watch.
	pr.missing = func(all []deps.Dep) []deps.Dep { return all }
	pr.tigervnc = func(string) (int, int, int, error) {
		t.Error("TigerVNC checked with the docker backend")
		return 0, 0, 0, nil
	}
	pr.lstat = lstatWith(pr.lstat, x11UnixDir, nil)
	code, out = runDoctor(t, e, pr)
	if code != 0 {
		t.Errorf("docker without X programs: exit %d:\n%s", code, out)
	}
	for _, bad := range []string{"Xtigervnc", "X11-unix", "apt install", "links opened on a session"} {
		if strings.Contains(out, bad) {
			t.Errorf("docker output has %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "ok    pidfd_open works") {
		t.Errorf("no pidfd check:\n%s", out)
	}
}

// TestDoctorDarwin: on macOS doctor checks the process table in place
// of pidfds, takes the runtime directory under TMPDIR as normal, and
// refuses the x11 backend.
func TestDoctorDarwin(t *testing.T) {
	e := newTestEnv(t)
	delete(e.vars, "XDG_RUNTIME_DIR")
	pr := goodProbes(e)
	pr.goos = "darwin"
	pr.missing = func([]deps.Dep) []deps.Dep {
		t.Error("X programs checked on macOS")
		return nil
	}
	pr.pidfd = func() bool {
		t.Error("pidfd checked on macOS")
		return false
	}
	pr.procTable = func() error { return nil }
	pr.docker = func(_ context.Context, env []string) (string, error) {
		if len(env) == 0 {
			t.Error("docker check without the environment")
		}
		return "Docker Desktop (arm64)", nil
	}
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/docker.toml"
	os.WriteFile(e.root+"/docker.toml", []byte("[session]\nbackend = \"docker\"\n"), 0o600)
	code, out := runDoctor(t, e, pr)
	fb := paths.FallbackRuntime(e.getenv, os.Getuid())
	for _, want := range []string{"ok    runtime directory " + fb + "\n", "ok    the process table can be read\n",
		"ok    Docker backend: Docker Desktop (arm64)\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if code != 0 || strings.Contains(out, "warn") || strings.Contains(out, "X11-unix") {
		t.Errorf("exit %d:\n%s", code, out)
	}

	pr.procTable = func() error { return errors.New("sysctl: operation not permitted") }
	if code, out := runDoctor(t, e, pr); code != proto.ExitFailure ||
		!strings.Contains(out, "FAIL  the process table can't be read (sysctl: operation not permitted)") {
		t.Errorf("no process table: exit %d:\n%s", code, out)
	}

	pr.procTable = func() error { return nil }
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/x11.toml"
	os.WriteFile(e.root+"/x11.toml", []byte("[session]\nbackend = \"x11\"\n"), 0o600)
	if code, out := runDoctor(t, e, pr); code != proto.ExitFailure ||
		!strings.Contains(out, `FAIL  session.backend "x11" needs Linux`) || strings.Contains(out, "Docker backend") {
		t.Errorf("x11 on macOS: exit %d:\n%s", code, out)
	}
}

func TestDoctorBadConfig(t *testing.T) {
	e := newTestEnv(t)
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/bad.toml"
	os.WriteFile(e.root+"/bad.toml", []byte("[session]\nnope = 1\n"), 0o600)
	var listen string
	pr := goodProbes(e)
	pr.port = func(_ context.Context, l string) (bool, string, error) { listen = l; return true, "", nil }
	code, out := runDoctor(t, e, pr)
	// The address is unknown, so it isn't probed (the default would be
	// the wrong one).
	if code != proto.ExitFailure || !strings.Contains(out, "FAIL  config: ") || listen != "" ||
		!strings.Contains(out, "warn  dashboard address not checked") {
		t.Errorf("exit %d listen %q:\n%s", code, listen, out)
	}

	// A bad AGENT_DISPLAY_LISTEN is blamed on the variable.
	os.WriteFile(e.root+"/bad.toml", []byte("[session]\nkeep_logs = true\n"), 0o600)
	e.vars["AGENT_DISPLAY_LISTEN"] = "garbage"
	code, out = runDoctor(t, e, pr)
	if code != proto.ExitFailure || !strings.Contains(out, `FAIL  config: AGENT_DISPLAY_LISTEN="garbage"`) || listen != "" {
		t.Errorf("bad env: exit %d listen %q:\n%s", code, listen, out)
	}
	delete(e.vars, "AGENT_DISPLAY_LISTEN")

	// AGENT_DISPLAY_CONFIG naming a missing file is an error.
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/missing.toml"
	code, out = runDoctor(t, e, pr)
	if code != proto.ExitFailure || !strings.Contains(out, "AGENT_DISPLAY_CONFIG names a config file that can't be read") {
		t.Errorf("missing file: exit %d:\n%s", code, out)
	}

	// An empty owner.shells is allowed, with a warning.
	os.WriteFile(e.root+"/shells.toml", []byte("[owner]\nshells = []\n"), 0o600)
	e.vars["AGENT_DISPLAY_CONFIG"] = e.root + "/shells.toml"
	code, out = runDoctor(t, e, pr)
	if code != 0 || !strings.Contains(out, "warn  owner.shells is empty") || listen == "" {
		t.Errorf("empty shells: exit %d:\n%s", code, out)
	}
}

func TestDoctorUnsafeFallbackRuntime(t *testing.T) {
	e := newTestEnv(t)
	delete(e.vars, "XDG_RUNTIME_DIR")
	fb := fmt.Sprintf("/tmp/agent-display-%d", os.Getuid())
	for name, fi := range map[string]fs.FileInfo{
		"link": fakeFI{mode: fs.ModeSymlink | 0o777, uid: uint32(os.Getuid())},
		"open": fakeFI{mode: fs.ModeDir | 0o755, uid: uint32(os.Getuid())},
	} {
		pr := goodProbes(e)
		pr.lstat = lstatWith(pr.lstat, fb, fi)
		if code, out := runDoctor(t, e, pr); code != proto.ExitFailure || !strings.Contains(out, "FAIL  XDG_RUNTIME_DIR is not set, and the fallback "+fb) {
			t.Errorf("%s: exit %d:\n%s", name, code, out)
		}
	}
}

func lstatWith(base func(string) (fs.FileInfo, error), path string, fi fs.FileInfo) func(string) (fs.FileInfo, error) {
	return func(p string) (fs.FileInfo, error) {
		if p == path {
			if fi == nil {
				return nil, fs.ErrNotExist
			}
			return fi, nil
		}
		return base(p)
	}
}

func TestProbePort(t *testing.T) {
	ctx := context.Background()
	// A free port: take one and let it go.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	if free, _, err := probePort(ctx, addr); !free || err != nil {
		t.Errorf("free port: %v %v", free, err)
	}

	dash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proto.PathInfo {
			w.Write([]byte(`{"version":"v1.2.3","commit":"abc","novnc":"1.7.0","token_required":false,"max_live_tiles":6,"human_idle_ms":5000}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer dash.Close()
	if free, d, err := probePort(ctx, dash.Listener.Addr().String()); free || d != "version v1.2.3" || err != nil {
		t.Errorf("dashboard: %v %q %v", free, d, err)
	}

	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	if free, d, err := probePort(ctx, other.Listener.Addr().String()); free || d != "" || err == nil {
		t.Errorf("other server: %v %q %v", free, d, err)
	}
}

// TestDoctorSpawnMarker: doctor reports the failed-spawn record and
// when the next spawn is allowed.
func TestDoctorSpawnMarker(t *testing.T) {
	e := newTestEnv(t)
	a, _, _ := e.app()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	if _, ok := a.spawnMarker("127.0.0.1:7390", true, now); ok {
		t.Error("a result without a record")
	}
	write := func(r spawnRecord) {
		b, _ := json.Marshal(r)
		if err := os.WriteFile(e.p.SpawnFailed(), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(spawnRecord{At: now.Add(-time.Minute), Backoff: 4 * time.Minute, Listen: "127.0.0.1:7390", Taken: true})
	r, _ := a.spawnMarker("127.0.0.1:7390", false, now)
	if r.status != checkWarn || !strings.Contains(r.what, "(in 3m0s), or as soon as the address is free") || !strings.Contains(r.what, "because 127.0.0.1:7390 was taken") {
		t.Errorf("held: %+v", r)
	}
	if r, _ := a.spawnMarker("127.0.0.1:7390", true, now); r.status != checkOK || !strings.Contains(r.what, "free now") {
		t.Errorf("free again: %+v", r)
	}
	write(spawnRecord{At: now.Add(-time.Minute), Backoff: 4 * time.Minute})
	if r, _ := a.spawnMarker("127.0.0.1:7390", true, now); r.status != checkWarn || strings.Contains(r.what, "as soon as") {
		t.Errorf("other failure: %+v", r)
	}
	if r, _ := a.spawnMarker("", true, now.Add(time.Hour)); r.status != checkOK || !strings.Contains(r.what, "backoff is over") {
		t.Errorf("over: %+v", r)
	}
	os.WriteFile(e.p.SpawnFailed(), []byte("junk"), 0o600)
	if r, ok := a.spawnMarker("", true, now); !ok || r.status != checkWarn {
		t.Errorf("junk: %+v", r)
	}
}

// TestDoctorBrowser: doctor says which browser links start, warns when
// there is none, and warns about a Chrome or Firefox template without
// {profile}.
func TestDoctorBrowser(t *testing.T) {
	e := newTestEnv(t)
	a, _, _ := e.app()
	fakeBrowsers(t)
	if st, what := a.checkBrowser(nil); st != checkWarn || !strings.Contains(what, "no browser") {
		t.Errorf("none: %s %s", st, what)
	}
	dir := fakeBrowsers(t, "chromium")
	if st, what := a.checkBrowser(nil); st != checkOK || !strings.Contains(what, dir+"/chromium") {
		t.Errorf("chromium: %s %s", st, what)
	}
	e.vars["PATH"] = dir
	if st, what := a.checkBrowser([]string{"chromium", "{url}"}); st != checkWarn || !strings.Contains(what, "without {profile}") {
		t.Errorf("no profile: %s %s", st, what)
	}
	if st, what := a.checkBrowser([]string{"chromium", "--user-data-dir={profile}", "{url}"}); st != checkOK {
		t.Errorf("template: %s %s", st, what)
	}
	if st, _ := a.checkBrowser([]string{"nonesuch", "{url}"}); st != checkWarn {
		t.Errorf("missing program: %s", st)
	}
}
