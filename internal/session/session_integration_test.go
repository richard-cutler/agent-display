//go:build integration

package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/x11"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func needDesktop(t *testing.T) {
	t.Helper()
	testutil.NeedTools(t, x11.Xvnc, x11.Openbox, "/usr/bin/xdotool", "/usr/bin/xterm")
}

// child is a session process: the test binary in the session role.
type child struct {
	t      *testing.T
	cmd    *exec.Cmd
	stderr *lockedBuffer
	done   chan struct{}
	code   int
	ready  proto.Ready
	p      paths.Paths
	env    []string // the environment the session got
	owner  *exec.Cmd
}

type childEnv struct {
	opts      childOptions
	dashboard bool
	listen    string
	config    string // config.toml content
	// extraEnv is added to the session process's environment.
	extraEnv []string
	// base is the directory holding the XDG directories; "" makes a
	// new one. Sessions sharing a base share a dashboard.
	base string
}

// startSession starts a session owned by a fresh `sleep` and waits for
// its ready line. Each gets private XDG directories, so nothing touches
// the user's real agent-display state.
func startSession(t *testing.T, ce childEnv) *child {
	t.Helper()
	needDesktop(t)
	base := ce.base
	var err error
	if base == "" {
		if base, err = os.MkdirTemp("", "ads"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(base) })
	}
	rt := filepath.Join(base, "rt")
	os.Mkdir(rt, 0o700)
	cfgPath := filepath.Join(base, "config.toml")
	os.WriteFile(cfgPath, []byte(ce.config), 0o600)
	if ce.listen == "" {
		ce.listen = testutil.FreeAddr(t)
	}
	c := &child{t: t, stderr: &lockedBuffer{}, done: make(chan struct{})}
	c.owner, _ = startProc(t, "sleep", "1000")
	ce.opts.OwnerPID = c.owner.Process.Pid
	ce.opts.JSON = true
	ob, _ := json.Marshal(ce.opts)
	env := []string{}
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		switch k {
		case "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "AGENT_DISPLAY_LISTEN", "AGENT_DISPLAY_CONFIG", "AGENT_DISPLAY_SESSION":
			continue
		}
		env = append(env, e)
	}
	env = append(env, "XDG_RUNTIME_DIR="+rt, "XDG_STATE_HOME="+filepath.Join(base, "state"), "XDG_CONFIG_HOME="+filepath.Join(base, "config"),
		"AGENT_DISPLAY_LISTEN="+ce.listen, "AGENT_DISPLAY_CONFIG="+cfgPath, envRole+"=session", envOptions+"="+string(ob))
	if ce.dashboard {
		env = append(env, envDashboard+"=1")
	}
	env = sessenv.Merge(env, ce.extraEnv)
	c.env = env
	c.p, err = paths.FromEnv(func(k string) string { v, _ := sessenv.Get(env, k); return v }, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	c.cmd = exec.Command(os.Args[0], "-test.run=^$")
	c.cmd.Env = env
	c.cmd.Dir = base
	c.cmd.Stderr = c.stderr
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		lines <- line
		io.Copy(io.Discard, out)
	}()
	go func() {
		c.cmd.Wait()
		c.code = c.cmd.ProcessState.ExitCode()
		close(c.done)
	}()
	t.Cleanup(func() {
		c.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-c.done:
		case <-time.After(20 * time.Second):
			c.cmd.Process.Kill()
			<-c.done
		}
		if t.Failed() || os.Getenv("AGENT_DISPLAY_TEST_LOG") == "1" {
			t.Logf("session log:\n%s", c.stderr.String())
		}
	})
	select {
	case line := <-lines:
		if err := json.Unmarshal([]byte(line), &c.ready); err != nil {
			<-c.done
			t.Fatalf("ready line %q: %v\n%s", line, err, c.stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("no ready line:\n%s", c.stderr.String())
	}
	return c
}

func (c *child) wait(limit time.Duration) int {
	c.t.Helper()
	select {
	case <-c.done:
		return c.code
	case <-time.After(limit):
		c.t.Fatalf("session still running after %v:\n%s", limit, c.stderr.String())
		return -1
	}
}

func (c *child) info() proto.SessionInfo {
	c.t.Helper()
	b, err := os.ReadFile(c.p.SessionJSON(c.ready.Name))
	if err != nil {
		c.t.Fatal(err)
	}
	info, err := proto.ParseSessionInfo(b)
	if err != nil {
		c.t.Fatal(err)
	}
	return info
}

func (c *child) call(req proto.Request, reply any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return proto.Call(ctx, c.p.ControlSock(c.ready.Name), req, reply)
}

// deskEnv is the environment `run` builds for a program on the desktop.
func (c *child) deskEnv(base []string) []string {
	return sessenv.Build(base, sessenv.ForSession(c.info(), c.p))
}

// xvncPID reads Xvnc's pid from its lock file.
func (c *child) xvncPID() int {
	b, err := os.ReadFile("/tmp/.X" + strings.TrimPrefix(c.ready.Display, ":") + "-lock")
	if err != nil {
		c.t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// childByComm returns the session's child process with this comm.
func (c *child) childByComm(comm string) int {
	kids, _ := procSys{}.Children(c.cmd.Process.Pid)
	for _, k := range kids {
		if p, err := (procSys{}).Read(k); err == nil && p.Comm == comm && !isZombie(k) {
			return k
		}
	}
	return 0
}

// xsearch returns the windows matching xdotool search args on the
// session's desktop.
func (c *child) xsearch(args ...string) []string {
	cmd := exec.Command("/usr/bin/xdotool", append([]string{"search"}, args...)...)
	cmd.Env = c.deskEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil && testing.Verbose() {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			c.t.Logf("xdotool search %q: %v: %s", args, err, ee.Stderr)
		}
	}
	return strings.Fields(string(out))
}

func waitUntil(t *testing.T, what string, limit time.Duration, f func() bool) {
	t.Helper()
	if !testutil.Poll(limit, 100*time.Millisecond, f) {
		t.Fatalf("timed out after %v waiting for %s", limit, what)
	}
}

func gone(pid int) bool {
	return syscall.Kill(pid, 0) != nil || isZombie(pid)
}

// The full life of a session: programs started both ways, their
// windows, a resize from a VNC client, and teardown when the owner
// exits, including a double-forked child and a foreground program's own
// child.
func TestSessionLifecycle(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "life", Width: 1024, Height: 768}})
	if c.ready.Name != "life" || c.ready.Width != 1024 || !strings.HasPrefix(c.ready.Display, ":") || c.ready.DashboardError == "" {
		t.Errorf("ready %+v", c.ready)
	}
	info := c.info()
	if info.State != proto.StateReady || info.Display != c.ready.Display || info.Owner.PID != c.owner.Process.Pid {
		t.Errorf("session.json %+v", info)
	}
	xvnc := c.xvncPID()
	dir := c.p.SessionDir("life")

	// Detached: an xterm and a program that double-forks away from its
	// process group.
	var det proto.RunReply
	if err := c.call(proto.Request{Op: proto.OpRun, Argv: []string{"xterm", "-name", "detached-xterm", "-title", "detached-xterm", "-e", "sleep", "1000"}, Cwd: "/", Env: os.Environ()}, &det); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "orphan")
	if err := c.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "setsid sleep 1000 & echo $! > " + pidFile}, Cwd: "/", Env: os.Environ()}, nil); err != nil {
		t.Fatal(err)
	}
	// Foreground: what `run` does, register itself, then exec the
	// program.
	sock := c.p.ControlSock("life")
	_, fgDone, line := registerChildEnv(t, registerOptions{Sock: sock, Exec: []string{"/usr/bin/xterm", "-name", "fg-xterm", "-title", "fg-xterm", "-e", "sleep", "1000"}}, c.deskEnv(os.Environ()))
	if line != "registered" {
		t.Fatalf("register: %s", line)
	}
	fg2, fg2Done, line := registerChild(t, registerOptions{Sock: sock, Exec: []string{"sh", "-c", "sleep 1000 & wait"}})
	if line != "registered" {
		t.Fatalf("register: %s", line)
	}

	waitUntil(t, "the fg xterm", 20*time.Second, func() bool { return len(c.xsearch("--onlyvisible", "--classname", "^fg-xterm$")) > 0 })
	waitUntil(t, "both xterm windows", 20*time.Second, func() bool {
		return len(c.xsearch("--onlyvisible", "--classname", "^detached-xterm$")) > 0 && len(c.xsearch("--onlyvisible", "--classname", "^fg-xterm$")) > 0
	})
	var wr proto.WindowsReply
	if err := c.call(proto.Request{Op: proto.OpWindows}, &wr); err != nil {
		t.Errorf("windows: %v", err)
	} else {
		titles := map[string]bool{}
		for _, w := range wr.Windows {
			titles[w.Title] = true
		}
		if !titles["detached-xterm"] || !titles["fg-xterm"] {
			t.Errorf("windows %+v", wr.Windows)
		}
	}

	var orphan, fgChild int
	waitUntil(t, "the orphan", 10*time.Second, func() bool {
		b, _ := os.ReadFile(pidFile)
		orphan, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		p, err := procSys{}.Read(orphan)
		return orphan > 0 && err == nil && p.PPID == c.cmd.Process.Pid
	})
	waitUntil(t, "the foreground program's child", 10*time.Second, func() bool {
		kids, _ := procSys{}.Children(fg2.Process.Pid)
		if len(kids) > 0 {
			fgChild = kids[0]
		}
		return fgChild > 0
	})

	// A VNC client resizes the desktop; the session notices.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vc, err := rfb.DialSocket(ctx, c.p.VNCSock("life"))
	if err != nil {
		t.Fatal(err)
	}
	if err := x11.ResizeVNC(ctx, vc, 1280, 800); err != nil {
		t.Fatalf("resize: %v", err)
	}
	vc.Close()
	waitUntil(t, "the new size in session.json", 5*time.Second, func() bool {
		i := c.info()
		return i.Width == 1280 && i.Height == 800
	})

	// The owner exits: everything goes.
	c.owner.Process.Kill()
	if code := c.wait(30 * time.Second); code != proto.ExitOK {
		t.Errorf("exit %d", code)
	}
	<-fgDone
	<-fg2Done
	for what, pid := range map[string]int{"detached xterm": det.PID, "orphan": orphan, "foreground child": fgChild, "Xvnc": xvnc} {
		if !gone(pid) {
			t.Errorf("%s (pid %d) survived", what, pid)
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	for _, p := range []string{dir, c.p.SessionLogDir("life"), "/tmp/.X11-unix/X" + strings.TrimPrefix(c.ready.Display, ":")} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind: %v", p, err)
		}
	}
}

func TestSessionXvncDies(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "die"}})
	syscall.Kill(c.xvncPID(), syscall.SIGKILL)
	if code := c.wait(30 * time.Second); code != proto.ExitDesktopDied {
		t.Errorf("exit %d, want %d", code, proto.ExitDesktopDied)
	}
	if _, err := os.Lstat(c.p.SessionDir("die")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("session directory left behind: %v", err)
	}
	if _, err := os.Lstat("/tmp/.X" + strings.TrimPrefix(c.ready.Display, ":") + "-lock"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Xvnc lock left behind: %v", err)
	}
}

// openbox is restarted after a crash; the fourth crash within a minute
// ends the session.
func TestSessionOpenboxRestarts(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "wm"}})
	var first int
	waitUntil(t, "openbox", 10*time.Second, func() bool { first = c.childByComm("openbox"); return first > 0 })
	syscall.Kill(first, syscall.SIGKILL)
	next := 0
	waitUntil(t, "a new openbox", 10*time.Second, func() bool {
		next = c.childByComm("openbox")
		return next > 0 && next != first
	})
	select {
	case <-c.done:
		t.Fatalf("session ended after one openbox crash: %d", c.code)
	default:
	}
	for range 3 {
		p := c.childByComm("openbox")
		if p == 0 {
			break
		}
		syscall.Kill(p, syscall.SIGKILL)
		waitUntil(t, "openbox replaced or the session ended", 10*time.Second, func() bool {
			select {
			case <-c.done:
				return true
			default:
			}
			q := c.childByComm("openbox")
			return q != 0 && q != p
		})
	}
	if code := c.wait(30 * time.Second); code != proto.ExitFailure {
		t.Errorf("exit %d, want %d", code, proto.ExitFailure)
	}
	if !strings.Contains(c.stderr.String(), "openbox exited 4 times") {
		t.Errorf("log:\n%s", c.stderr.String())
	}
}

// SIGTERM and the stop op both end a session with status 0.
func TestSessionStop(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "term"}})
	c.cmd.Process.Signal(syscall.SIGTERM)
	if code := c.wait(30 * time.Second); code != proto.ExitOK {
		t.Errorf("SIGTERM: exit %d", code)
	}
	c = startSession(t, childEnv{opts: childOptions{Name: "stopop"}})
	if err := c.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if code := c.wait(30 * time.Second); code != proto.ExitOK {
		t.Errorf("stop op: exit %d", code)
	}
}

// With a Wayland-style environment set beforehand, GTK, Qt and Chromium
// programs started through the session still map their windows on the
// session's X display.
func TestEnvironment(t *testing.T) {
	profile := t.TempDir() // removed after the session stopped
	c := startSession(t, childEnv{opts: childOptions{Name: "envtest"}})
	inContainer := testutil.InContainer()
	wayland := []string{
		"WAYLAND_DISPLAY=wayland-agent-display-test", "QT_QPA_PLATFORM=wayland", "ELECTRON_OZONE_PLATFORM_HINT=wayland",
		"GDK_BACKEND=wayland", "XDG_SESSION_TYPE=wayland", "SDL_VIDEODRIVER=wayland", "MOZ_ENABLE_WAYLAND=1",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent/bus", "XDG_CURRENT_DESKTOP=Hyprland",
	}
	env := sessenv.Merge(os.Environ(), wayland)
	apps := []struct {
		name, prog string
		args       []string
		class      string
	}{
		{"GTK", "/usr/bin/zenity", []string{"--info", "--text=agent-display GTK probe", "--title=gtk-probe"}, "zenity"},
		{"Qt", "/usr/bin/featherpad", []string{"--standalone"}, "featherpad"},
		{"Chromium", "/usr/bin/chromium", []string{"--no-sandbox", "--no-first-run", "--no-default-browser-check", "--disable-gpu",
			"--user-data-dir=" + profile, "--class=chromium-probe", "about:blank"}, "chromium-probe"},
		{"xterm", "/usr/bin/xterm", []string{"-class", "XtermProbe", "-e", "sleep", "300"}, "XtermProbe"},
	}
	for _, a := range apps {
		t.Run(a.name, func(t *testing.T) {
			if _, err := os.Stat(a.prog); err != nil {
				if inContainer {
					t.Fatalf("%s is not in the image", a.prog)
				}
				t.Skipf("no %s", a.prog)
			}
			var rr proto.RunReply
			if err := c.call(proto.Request{Op: proto.OpRun, Argv: append([]string{a.prog}, a.args...), Cwd: "/", Env: env}, &rr); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(45 * time.Second)
			for len(c.xsearch("--onlyvisible", "--class", a.class)) == 0 {
				if time.Now().After(deadline) {
					log, _ := os.ReadFile(rr.Log)
					t.Fatalf("no %s window on %s; its log:\n%s", a.name, c.ready.Display, log)
				}
				if gone(rr.PID) {
					log, _ := os.ReadFile(rr.Log)
					t.Fatalf("%s exited without a window; its log:\n%s", a.name, log)
				}
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
	// A foreground run: the environment `run` builds itself, then exec
	// after registering. A second window of the same class shows up.
	for _, a := range apps[:2] {
		t.Run(a.name+" foreground", func(t *testing.T) {
			if _, err := os.Stat(a.prog); err != nil {
				t.Skipf("no %s", a.prog)
			}
			had := len(c.xsearch("--onlyvisible", "--class", a.class))
			_, done, line := registerChildEnv(t, registerOptions{Sock: c.p.ControlSock("envtest"), Exec: append([]string{a.prog}, a.args...)}, c.deskEnv(env))
			if line != "registered" {
				t.Fatalf("register: %s", line)
			}
			waitUntil(t, "a foreground "+a.name+" window", 45*time.Second, func() bool {
				select {
				case <-done:
					t.Fatalf("%s exited without a window", a.name)
				default:
				}
				return len(c.xsearch("--onlyvisible", "--class", a.class)) > had
			})
		})
	}
}

// With a working dashboard, the ready line carries its URL and the
// dashboard lists the session.
func TestSessionDashboard(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "dash"}, dashboard: true, config: "[dashboard]\ngrace = \"1s\"\n"})
	if c.ready.DashboardURL == "" {
		t.Fatalf("dashboard unavailable: %s", c.ready.DashboardError)
	}
	base, _, _ := strings.Cut(c.ready.DashboardURL, "#")
	var body []byte
	waitUntil(t, "the session in /api/sessions", 10*time.Second, func() bool {
		resp, err := http.Get(base + "api/sessions")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ = io.ReadAll(resp.Body)
		return strings.Contains(string(body), `"dash"`)
	})
}

// A dashboard spawned by one session outlives it and keeps serving the
// others.
func TestSessionDashboardOutlivesSpawner(t *testing.T) {
	needDesktop(t)
	base, err := os.MkdirTemp("", "ads")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	ce := childEnv{dashboard: true, base: base, listen: testutil.FreeAddr(t), config: "[dashboard]\ngrace = \"1s\"\n"}
	ce.opts.Name = "spawner"
	a := startSession(t, ce)
	if a.ready.DashboardURL == "" {
		t.Fatalf("dashboard unavailable: %s", a.ready.DashboardError)
	}
	// The dashboard is a's child; remember it so the test can clean up.
	var dash int
	kids, _ := procSys{}.Children(a.cmd.Process.Pid)
	for _, k := range kids {
		if p, err := (procSys{}).Read(k); err == nil && len(p.Argv) > 1 && p.Argv[1] == "dashboard" {
			dash = k
		}
	}
	if dash == 0 {
		t.Fatal("no dashboard child of the first session")
	}
	t.Cleanup(func() {
		if p, err := (procSys{}).Read(dash); err == nil && len(p.Argv) > 1 && p.Argv[1] == "dashboard" {
			syscall.Kill(dash, syscall.SIGTERM)
		}
	})
	ce.opts.Name = "other"
	b := startSession(t, ce)
	if b.ready.DashboardURL == "" {
		t.Fatalf("second session: dashboard unavailable: %s", b.ready.DashboardError)
	}
	a.cmd.Process.Signal(syscall.SIGTERM)
	if code := a.wait(30 * time.Second); code != proto.ExitOK {
		t.Errorf("first session: exit %d", code)
	}
	if gone(dash) {
		t.Fatal("the dashboard died with the session that spawned it")
	}
	url, _, _ := strings.Cut(b.ready.DashboardURL, "#")
	waitUntil(t, "the dashboard listing only the second session", 10*time.Second, func() bool {
		resp, err := http.Get(url + "api/sessions")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(body), `"other"`) && !strings.Contains(string(body), `"spawner"`)
	})
}

// keyDown reports whether the key with this keysym name is down on
// display, with XQueryKeymap through libX11.
func keyDown(t *testing.T, env []string, keysym string) bool {
	t.Helper()
	probe := `import ctypes, sys
x = ctypes.CDLL("libX11.so.6")
x.XOpenDisplay.restype = ctypes.c_void_p
d = x.XOpenDisplay(None)
if not d:
    sys.exit(2)
x.XStringToKeysym.restype = ctypes.c_ulong
x.XKeysymToKeycode.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
code = x.XKeysymToKeycode(ctypes.c_void_p(d), x.XStringToKeysym(sys.argv[1].encode()))
keys = (ctypes.c_char * 32)()
x.XQueryKeymap(ctypes.c_void_p(d), keys)
print("down" if keys.raw[code // 8] & (1 << (code % 8)) else "up")
`
	cmd := exec.Command("python3", "-I", "-c", probe, keysym)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("keymap probe: %v", err)
	}
	return strings.TrimSpace(string(out)) == "down"
}

// A key left down by an input command killed with SIGKILL is released by
// the session within about a second, without another input command.
func TestSessionReleasesStuckKey(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "stuck"}})
	env := c.deskEnv(os.Environ())
	xd := exec.Command("/usr/bin/xdotool", "keydown", "shift")
	xd.Env = env
	if out, err := xd.CombinedOutput(); err != nil {
		t.Fatalf("xdotool keydown: %v %s", err, out)
	}
	if !keyDown(t, env, "Shift_L") {
		t.Fatal("control: shift is not down after xdotool keydown")
	}
	// A record left by a holder that is gone, as a SIGKILLed CLI leaves.
	gone := exec.Command("true")
	gone.Run()
	gp := gone.ProcessState.Pid()
	b, _ := json.Marshal(ctl.Holder{Identity: proto.Identity{PID: gp, Start: 1}, Command: "key", Since: time.Now()})
	lock := filepath.Join(c.p.SessionDir("stuck"), ctl.InputLockFile)
	if err := os.WriteFile(lock, b, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	waitUntil(t, "the session to release shift", 5*time.Second, func() bool { return !keyDown(t, env, "Shift_L") })
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("shift was released after %v", d)
	}
	if b, _ := os.ReadFile(lock); len(b) != 0 {
		t.Errorf("the holder record is still there: %s", b)
	}
}
