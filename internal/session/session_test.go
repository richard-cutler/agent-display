package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/dashboard"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func testPaths(t *testing.T) paths.Paths {
	// Short, so a session's control socket fits in a sockaddr_un under
	// macOS's long $TMPDIR.
	d := testutil.ShortTempDir(t)
	return paths.Paths{Runtime: d + "/rt", State: d + "/st", Config: d + "/cfg", ConfigPath: d + "/cfg/config.toml"}
}

// lockedBuffer is a bytes.Buffer safe for the session's goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startProc starts a program the test owns and reaps it in the
// background; done closes when it has exited.
func startProc(t *testing.T, argv ...string) (*exec.Cmd, chan struct{}) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
	})
	return cmd, done
}

// harness runs Run in the test process with a fake backend. Tests that
// use it don't run in parallel: teardown ends every descendant of the
// session process, which is the test binary here.
type harness struct {
	t      *testing.T
	p      paths.Paths
	be     *fakeBackend
	reg    *fakeReg
	ctl    *fakeCtl
	owner  *exec.Cmd
	ownerD chan struct{}
	stdout *lockedBuffer
	stderr *lockedBuffer
	code   chan int
	name   string
	ready  proto.Ready
}

func newHarness(t *testing.T, mod func(*Options)) *harness {
	t.Helper()
	h := &harness{t: t, p: testPaths(t), be: &fakeBackend{}, reg: &fakeReg{}, ctl: &fakeCtl{},
		stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, code: make(chan int, 1)}
	oldReg, oldCtl := register, defaultCtl
	register = func(_ context.Context, info proto.SessionInfo, _ []proto.RunInfo, o dashboard.ClientOptions) (registrar, error) {
		h.reg.mu.Lock()
		h.reg.opts = o
		h.reg.infos = append(h.reg.infos, info)
		h.reg.events = append(h.reg.events, "register:"+info.State)
		h.reg.mu.Unlock()
		return h.reg, nil
	}
	defaultCtl = h.ctl
	t.Cleanup(func() { register, defaultCtl = oldReg, oldCtl })
	h.owner, h.ownerD = startProc(t, "sleep", "1000")
	cwd := filepath.Join(t.TempDir(), "My Project")
	os.Mkdir(cwd, 0o755)
	o := Options{OwnerPID: h.owner.Process.Pid, JSON: true, Cwd: cwd, Env: []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"},
		Config: config.Defaults(), Paths: h.p, Backend: h.be, Stdout: h.stdout, Stderr: h.stderr}
	if mod != nil {
		mod(&o)
	}
	go func() { h.code <- Run(context.Background(), o) }()
	return h
}

// waitReady waits for the ready line.
func (h *harness) waitReady() {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(h.stdout.String(), "\n") {
		select {
		case c := <-h.code:
			h.t.Fatalf("Run returned %d before ready:\n%s", c, h.stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("no ready line:\n%s", h.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := json.Unmarshal([]byte(h.stdout.String()), &h.ready); err != nil {
		h.t.Fatalf("ready line %q: %v", h.stdout.String(), err)
	}
	h.name = h.ready.Name
}

func (h *harness) call(req proto.Request, reply any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return proto.Call(ctx, h.p.ControlSock(h.name), req, reply)
}

func (h *harness) wait() int {
	h.t.Helper()
	select {
	case c := <-h.code:
		return c
	case <-time.After(20 * time.Second):
		h.t.Fatalf("Run did not return:\n%s", h.stderr.String())
		return -1
	}
}

func (h *harness) sessionJSON() proto.SessionInfo {
	h.t.Helper()
	b, err := os.ReadFile(h.p.SessionJSON(h.name))
	if err != nil {
		h.t.Fatal(err)
	}
	info, err := proto.ParseSessionInfo(b)
	if err != nil {
		h.t.Fatal(err)
	}
	return info
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	testutil.Eventually(t, 10*time.Second, 20*time.Millisecond, what, f)
}

func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil && !isZombie(pid)
}

// needSubreaper skips a test about programs that left the session's
// process tree with setsid(1) and were reparented to the session. Only
// Linux has a subreaper, and macOS has no setsid command.
func needSubreaper(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs setsid(1) and a subreaper, which only Linux has")
	}
}

// The owner exiting ends the session, and a double-forked child that
// left its process group dies with it.
func TestOwnerExit(t *testing.T) {
	needSubreaper(t)
	h := newHarness(t, func(o *Options) { o.Config.Session.KeepLogs = true })
	h.waitReady()
	pidFile := filepath.Join(t.TempDir(), "pid")
	err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "setsid sleep 1000 & echo $! > " + pidFile + "; exit 0"},
		Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var orphan int
	eventually(t, "the orphan's pid", func() bool {
		b, _ := os.ReadFile(pidFile)
		orphan, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return orphan > 0
	})
	eventually(t, "the orphan to reparent to the session", func() bool {
		p, err := procSys{}.Read(orphan)
		return err == nil && p.PPID == os.Getpid()
	})
	h.owner.Process.Kill()
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	if alive(orphan) {
		syscall.Kill(orphan, syscall.SIGKILL)
		t.Error("the double-forked child survived")
	}
	if !strings.Contains(h.stderr.String(), "exited") {
		t.Errorf("log:\n%s", h.stderr.String())
	}
	// keep_logs keeps the log directory.
	if b, err := os.ReadFile(h.p.SessionLog(h.name)); err != nil || !strings.Contains(string(b), "ready") {
		t.Errorf("session.log %q %v", b, err)
	}
	if _, err := os.Stat(h.p.RunLog(h.name, 1)); err != nil {
		t.Error(err)
	}
}

func TestDisplayDies(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{
		{fmt.Errorf("%w: Xvnc exited", backend.ErrDisplayDied), proto.ExitDesktopDied},
		{errors.New("openbox exited 4 times"), proto.ExitFailure},
	} {
		h := newHarness(t, nil)
		h.waitReady()
		h.be.display().die(tc.err)
		if c := h.wait(); c != tc.code {
			t.Errorf("%v: exit %d, want %d", tc.err, c, tc.code)
		}
		if _, err := os.Lstat(h.p.SessionDir(h.name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("session directory left behind: %v", err)
		}
	}
}

// A program that ignores SIGTERM gets SIGKILL after KillGrace.
func TestKillGrace(t *testing.T) {
	if testing.Short() {
		t.Skip("takes KillGrace")
	}
	h := newHarness(t, nil)
	h.waitReady()
	var rr proto.RunReply
	err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", `trap "" TERM; echo ok; while :; do sleep 0.1; done`},
		Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, &rr)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the trap", func() bool { b, _ := os.ReadFile(rr.Log); return len(b) > 0 })
	t0 := time.Now()
	h.owner.Process.Kill()
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	if d := time.Since(t0); d < KillGrace {
		t.Errorf("stopped after %v, before the grace period", d)
	}
	if alive(rr.PID) {
		t.Error("the program survived")
	}
}

func TestStartFailures(t *testing.T) {
	// The backend fails; ErrDisplayDied means exit 5.
	for _, tc := range []struct {
		err  error
		code int
	}{
		{errors.New("no display"), proto.ExitFailure},
		{fmt.Errorf("%w: at start", backend.ErrDisplayDied), proto.ExitDesktopDied},
	} {
		var h *harness
		h = newHarness(t, func(o *Options) { o.Backend.(*fakeBackend).err = tc.err })
		if c := h.wait(); c != tc.code {
			t.Errorf("%v: exit %d, want %d", tc.err, c, tc.code)
		}
		ents, _ := os.ReadDir(h.p.SessionsDir())
		if len(ents) != 0 || h.stdout.String() != "" || !strings.Contains(h.stderr.String(), tc.err.Error()) {
			t.Errorf("after a failed start: dirs %v stdout %q stderr %q", ents, h.stdout.String(), h.stderr.String())
		}
	}
	// The owner is already gone.
	cmd := exec.Command(testutil.True(t))
	cmd.Run()
	h := newHarness(t, func(o *Options) { o.OwnerPID = cmd.Process.Pid })
	if c := h.wait(); c != proto.ExitFailure || h.be.startCnt != 0 {
		t.Errorf("dead owner: exit %d, starts %d", c, h.be.startCnt)
	}
	// Too large.
	h = newHarness(t, func(o *Options) { o.Width, o.Height = 5000, 5000 })
	if c := h.wait(); c != proto.ExitUsage || !strings.Contains(h.stderr.String(), "max_size") {
		t.Errorf("too large: exit %d: %s", c, h.stderr.String())
	}
}

func TestStoppingRefuses(t *testing.T) {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.disp = &fakeDisplay{done: make(chan struct{})}
	s.stopping = true
	_, err := s.run(context.Background(), proto.Request{Op: proto.OpRun, Argv: []string{testutil.True(t)}, Cwd: "/"})
	var re *proto.RemoteError
	if !errors.As(err, &re) || re.Code != proto.CodeStopping {
		t.Errorf("run: %v", err)
	}
	self, _ := procSys{}.Self()
	ctx := context.WithValue(context.Background(), peerKey{}, self.PID)
	_, err = s.register(ctx, proto.Request{Op: proto.OpRegister, PID: self.PID, Start: self.Start})
	if !errors.As(err, &re) || re.Code != proto.CodeStopping {
		t.Errorf("register: %v", err)
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// A dashboard the session spawned is left running at teardown, with its
// children; xclip-style orphans are not.
func TestTeardownSkipsDashboard(t *testing.T) {
	dash, _ := startProc(t, "sh", "-c", "sleep 1000 & wait")
	old := spawnedDashboards
	spawnedDashboards = func() []int { return []int{dash.Process.Pid} }
	t.Cleanup(func() { spawnedDashboards = old })
	var dashChild int
	eventually(t, "the dashboard's child", func() bool {
		kids, _ := procSys{}.Children(dash.Process.Pid)
		if len(kids) > 0 {
			dashChild = kids[0]
		}
		return dashChild > 0
	})
	h := newHarness(t, nil)
	h.waitReady()
	if err := h.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	if !alive(dash.Process.Pid) || !alive(dashChild) {
		t.Error("teardown ended the spawned dashboard")
	}
}

// registerChild starts the test binary as a process that registers
// itself on ro.Sock, and returns it with its first line of output.
func registerChild(t *testing.T, ro registerOptions) (*exec.Cmd, chan struct{}, string) {
	t.Helper()
	return registerChildEnv(t, ro, os.Environ())
}

// registerChildEnv is registerChild with the child's environment, which
// the program it execs inherits.
func registerChildEnv(t *testing.T, ro registerOptions, env []string) (*exec.Cmd, chan struct{}, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ro)
	cmd := exec.Command(exe)
	cmd.Env = append(append([]string(nil), env...), envRole+"=register", envOptions+"="+string(b))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 1)
	go func() {
		r := bufio.NewReader(out)
		l, _ := r.ReadString('\n')
		lines <- strings.TrimSpace(l)
		io.Copy(io.Discard, r)
	}()
	var line string
	select {
	case line = <-lines:
	case <-time.After(10 * time.Second):
		t.Fatal("the registering child said nothing")
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
	})
	return cmd, done, line
}

// Whatever the registry holds, teardown never targets or signals init,
// the session, its ancestors or its owner.
func TestTeardownProtects(t *testing.T) {
	owner, ownerDone := startProc(t, "sleep", "1000")
	ownerP, _ := procSys{}.Read(owner.Process.Pid)
	self, _ := procSys{}.Self()
	initP, err := procSys{}.Read(1)
	if err != nil {
		t.Skip("pid 1 not readable")
	}
	parent, _ := procSys{}.Read(os.Getppid())
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self = self
	s.owner = ownerP
	s.disp = &fakeDisplay{done: make(chan struct{})}
	s.addAncestors()
	for _, id := range []proc.Identity{initP.Identity, self, ownerP.Identity, parent.Identity} {
		s.addRunLocked(proto.RunInfo{PID: id.PID}, id, nil)
	}
	for _, id := range s.targets() {
		switch id.PID {
		case 1, self.PID, ownerP.PID, parent.PID:
			t.Errorf("teardown targets protected pid %d", id.PID)
		}
	}
	// signalAll checks again; the owner is the test's own child, so a
	// missing check would show.
	s.signalAll([]proc.Identity{ownerP.Identity}, syscall.SIGTERM)
	select {
	case <-ownerDone:
		t.Error("signalAll signalled the owner")
	case <-time.After(200 * time.Millisecond):
	}
}

// A dashboard that some other session spawned (one started on this
// session's desktop, say) is a descendant here, and survives teardown,
// but only a real one: the same executable holding a dashboard.lock. A
// program that merely names itself agent-display and runs as
// `dashboard` is ended like any other.
func TestTeardownSkipsNestedDashboard(t *testing.T) {
	needSubreaper(t)
	dir := t.TempDir()
	sh, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-display"), sh, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "dashboard"), []byte("sleep 1000\n:\n"), 0o644)
	self, _ := os.Executable()
	h := newHarness(t, nil)
	h.waitReady()
	// Programs on the desktop start them in sessions of their own, as a
	// nested session spawns its dashboard; they then reparent to this
	// session, the subreaper.
	script := "setsid ./agent-display dashboard </dev/null >/dev/null 2>&1 & echo $! > fake; " +
		"AGENT_DISPLAY_TEST_ROLE=fakedash AGENT_DISPLAY_TEST_LOCK=" + dir + "/dashboard.lock setsid \"$SELF\" dashboard </dev/null >/dev/null 2>&1 & echo $! > real"
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", script}, Cwd: dir, Env: []string{"PATH=/usr/bin:/bin", "SELF=" + self}}, nil); err != nil {
		t.Fatal(err)
	}
	pidOf := func(f string) int {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		return n
	}
	var fake, fakeChild, real int
	eventually(t, "both dashboards", func() bool {
		fake, real = pidOf("fake"), pidOf("real")
		if fake > 0 {
			if kids, _ := (procSys{}).Children(fake); len(kids) > 0 {
				fakeChild = kids[0]
			}
		}
		_, held := proc.HoldsFlock(real, "dashboard.lock")
		return fakeChild > 0 && real > 0 && held
	})
	t.Cleanup(func() {
		for _, p := range []int{fakeChild, fake, real} {
			if alive(p) {
				syscall.Kill(p, syscall.SIGKILL)
			}
		}
	})
	h.call(proto.Request{Op: proto.OpStop}, nil)
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	if !alive(real) {
		t.Error("teardown ended the real dashboard")
	}
	eventually(t, "the fake dashboard to end", func() bool { return !alive(fake) && !alive(fakeChild) })
}

// The owner's command line is capped in session.json.
func TestOwnerCmdlineCapped(t *testing.T) {
	long := strings.Repeat("x", 70000)
	owner, _ := startProc(t, "sh", "-c", "sleep 1000", "sh", long)
	h := newHarness(t, func(o *Options) { o.OwnerPID = owner.Process.Pid })
	h.waitReady()
	b, err := os.ReadFile(h.p.SessionJSON(h.name))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > proto.MaxSessionJSON/4 {
		t.Errorf("session.json is %d bytes", len(b))
	}
	info := h.sessionJSON()
	cl := info.Owner.Cmdline
	if len(cl) == 0 || !strings.HasSuffix(cl[len(cl)-1], proto.TruncatedMark) {
		t.Errorf("cmdline not marked truncated: %q", cl)
	}
	h.call(proto.Request{Op: proto.OpStop}, &proto.Empty{})
	h.wait()
}

// A nested session started from a program on this desktop is signalled
// at teardown, but its helpers are left to it, even though they carry
// this session's run token.
func TestTeardownLeavesNestedSessionHelpers(t *testing.T) {
	needSubreaper(t)
	self, _ := os.Executable()
	out := filepath.Join(t.TempDir(), "result")
	h := newHarness(t, nil)
	h.waitReady()
	script := `setsid "$SELF" session </dev/null >/dev/null 2>&1 & echo $! > ` + out + `.pid`
	env := []string{"PATH=/usr/bin:/bin", "SELF=" + self, envRole + "=fakesession", "AGENT_DISPLAY_TEST_OUT=" + out}
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", script}, Cwd: "/", Env: env}, nil); err != nil {
		t.Fatal(err)
	}
	var nested, helper int
	eventually(t, "the nested session and its helper", func() bool {
		b, _ := os.ReadFile(out + ".pid")
		nested, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		b, _ = os.ReadFile(out + ".helper")
		helper, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return nested > 0 && helper > 0
	})
	t.Cleanup(func() {
		for _, p := range []int{helper, nested} {
			if alive(p) {
				syscall.Kill(p, syscall.SIGKILL)
			}
		}
	})
	// The helper carries this session's token, as it would if the nested
	// session had kept the run token it inherited.
	if b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", helper)); !strings.Contains(string(b), sessenv.EnvRun+"=") {
		t.Fatal("the helper has no run token")
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	b, _ := os.ReadFile(out)
	if string(b) != "helper alive\n" {
		t.Errorf("nested session saw %q", b)
	}
	if alive(nested) || alive(helper) {
		t.Error("the nested session or its helper outlived the teardown")
	}
}

// Nothing the session starts carries a run token it inherited.
func TestSessionDropsInheritedToken(t *testing.T) {
	t.Setenv(sessenv.EnvRun, "123:456")
	var env []string
	h := newHarness(t, func(o *Options) { o.Env = append(o.Env, sessenv.EnvRun+"=123:456") })
	h.waitReady()
	h.be.mu.Lock()
	env = h.be.started.Env
	h.be.mu.Unlock()
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
	for _, e := range env {
		if strings.HasPrefix(e, sessenv.EnvRun+"=") {
			t.Errorf("the backend got %s", e)
		}
	}
	if _, ok := os.LookupEnv(sessenv.EnvRun); ok {
		t.Error("the session process kept the token in its environment")
	}
}
