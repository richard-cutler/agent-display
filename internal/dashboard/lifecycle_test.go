package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// cleanupSpawned makes sure every dashboard this test spawned is gone:
// it waits for dashboard.lock to come free (the grace exit) and, if a
// child is still running after that, sends it SIGTERM. Only processes
// that are still this process's children are signalled.
func cleanupSpawned(t *testing.T, e *env, before int) {
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if l, err := paths.TryLock(e.p.DashboardLock()); err == nil {
				l.Unlock()
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		for _, pid := range SpawnedPIDs()[before:] {
			// The lock is released just before the process exits.
			for i := 0; i < 100 && isOurChild(pid); i++ {
				time.Sleep(20 * time.Millisecond)
			}
			if isOurChild(pid) {
				t.Logf("dashboard %d still running; stopping it", pid)
				syscall.Kill(pid, syscall.SIGTERM)
			}
		}
	})
}

// isOurChild reports whether pid is a live (or unreaped) child of this
// process.
func isOurChild(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return false
	}
	f := strings.Fields(s[i+1:])
	return len(f) > 2 && f[0] != "Z" && f[1] == strconv.Itoa(os.Getpid())
}

// spawnEnv prepares an installation whose dashboard is spawned as a
// child process (this test binary in dashboard mode).
func spawnEnv(t *testing.T) (*env, string) {
	e := newEnv(t)
	listen := testutil.FreeAddr(t)
	e.setenv(listen)
	e.writeConfig("[dashboard]\ngrace = \"500ms\"\n[session]\nhuman_idle = \"1s\"\n")
	cleanupSpawned(t, e, len(SpawnedPIDs()))
	return e, listen
}

func spawnOptions(fs *fakeSession) ClientOptions {
	o := fs.clientOptions()
	o.Exe = os.Args[0]
	return o
}

func countRunning(e *env) int {
	b, _ := os.ReadFile(e.p.DashboardLog())
	return strings.Count(string(b), `msg="dashboard running"`)
}

// Many sessions connecting at once, with no dashboard running, start
// exactly one.
func TestSingletonRace(t *testing.T) {
	e, listen := spawnEnv(t)
	const n = 8
	var wg sync.WaitGroup
	regs := make([]*Registration, n)
	errs := make([]error, n)
	for i := range n {
		fs := e.newSession(fmt.Sprintf("s%d", i))
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			regs[i], errs[i] = Register(ctx, fs.info, nil, spawnOptions(fs))
		})
	}
	wg.Wait()
	defer func() {
		for _, r := range regs {
			if r != nil {
				r.Close()
			}
		}
	}()
	for i, err := range errs {
		if err != nil {
			t.Errorf("session %d: %v", i, err)
		}
	}
	d := &dash{addr: listen}
	eventually(t, 5*time.Second, "all sessions registered", func() bool {
		ss := sessionsOf(t, d)
		reg := 0
		for _, s := range ss {
			if s.Registered {
				reg++
			}
		}
		return reg == n
	})
	if got := countRunning(e); got != 1 {
		b, _ := os.ReadFile(e.p.DashboardLog())
		t.Errorf("%d dashboards ran:\n%s", got, b)
	}
	if u := regs[0].URL(); !strings.HasPrefix(u, "http://"+listen+"/#/s/s") {
		t.Errorf("URL %q", u)
	}
}

// A second dashboard exits at once while one is running.
func TestSecondDashboardExits(t *testing.T) {
	e := newEnv(t)
	e.start()
	began := time.Now()
	err := Run(t.Context(), e.options())
	if !errors.Is(err, ErrRunning) {
		t.Fatalf("second dashboard: %v", err)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("second dashboard took %v to give up", took)
	}
}

// The dashboard exits dashboard.grace after the last registration
// closes; a registration within the grace period keeps it.
func TestGraceExit(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	a := e.newSession("a")
	a.register()
	time.Sleep(500 * time.Millisecond) // longer than the grace period
	if err := e.probe(); err != nil {
		t.Fatalf("dashboard gone with a session registered: %v", err)
	}
	a.end()
	time.Sleep(100 * time.Millisecond)
	b := e.newSession("b")
	b.register()
	time.Sleep(500 * time.Millisecond)
	if err := e.probe(); err != nil {
		t.Fatalf("dashboard gone although b registered within the grace period: %v", err)
	}
	ended := time.Now()
	b.end()
	if err := d.wait(t, 3*time.Second); err != nil {
		t.Fatalf("grace exit: %v", err)
	}
	if took := time.Since(ended); took < 250*time.Millisecond {
		t.Errorf("exited %v after the last session, before the grace period", took)
	}
	if _, err := os.Stat(e.p.DashboardSock()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dashboard.sock left behind: %v", err)
	}
	l, err := paths.TryLock(e.p.DashboardLock())
	if err != nil {
		t.Fatalf("dashboard.lock still held: %v", err)
	}
	l.Unlock()
	if _, err := net.Dial("tcp", d.addr); err == nil {
		t.Error("HTTP still listening")
	}
}

// probe connects to dashboard.sock.
func (e *env) probe() error {
	c, err := net.Dial("unix", e.p.DashboardSock())
	if err == nil {
		c.Close()
	}
	return err
}

// A dashboard started with nothing to show exits after the grace
// period too.
func TestGraceExitEmpty(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	if err := d.wait(t, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A session that registers while the dashboard is shutting down after
// its grace period ends with a working dashboard: its connect fails, it
// spawns a new one, and the new one waits for the old one's lock and
// port.
func TestRegisterDuringGraceShutdown(t *testing.T) {
	e, listen := spawnEnv(t)
	// The late session has no session.json yet, or the scan would keep the
	// old dashboard alive.
	lateInfo := e.sessionInfo("late")
	lateOpts := ClientOptions{Config: e.cfg, Paths: e.p, Exe: os.Args[0]}
	var lateReg *Registration
	lateErr := make(chan error, 1)
	d := e.start(func(o *Options) {
		o.beforeExit = func() {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				r, err := Register(ctx, lateInfo, nil, lateOpts)
				lateReg = r
				lateErr <- err
			}()
			// Hold the lock and keep the process "exiting" while the
			// new session spawns its dashboard.
			time.Sleep(500 * time.Millisecond)
		}
	})
	if d.addr != listen {
		t.Fatalf("listening on %s, not %s", d.addr, listen)
	}
	first := e.newSession("first")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	o := first.clientOptions()
	r, err := Register(ctx, first.info, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	r.Stopping()
	os.RemoveAll(e.p.SessionDir("first"))
	r.Close()
	if err := d.wait(t, 5*time.Second); err != nil {
		t.Fatalf("old dashboard: %v", err)
	}
	select {
	case err := <-lateErr:
		if err != nil {
			t.Fatalf("late session: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("late session never registered")
	}
	defer lateReg.Close()
	nd := &dash{addr: listen}
	eventually(t, 5*time.Second, "late session on the new dashboard", func() bool {
		return sessionsOf(t, nd)["late"].Registered
	})
	if got := countRunning(e); got != 1 {
		b, _ := os.ReadFile(e.p.DashboardLog())
		t.Errorf("%d spawned dashboards ran:\n%s", got, b)
	}
}

// A restarted dashboard lists the live sessions from session.json at
// once, then takes their registrations as they reconnect.
func TestRestartRecovery(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	d1 := e.start()
	a := e.newSession("alpha")
	b := e.newSession("beta")
	a.register()
	b.register()
	dead := e.newSession("dead")
	dead.info.Start = 1 // a pid reused by someone else
	dead.writeInfo()

	d1.cancel()
	if err := d1.wait(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	d2 := e.start()
	ss := sessionsOf(t, d2)
	if len(ss) != 2 || ss["dead"].Name != "" {
		t.Fatalf("after restart: %+v", ss)
	}
	// The registrations come back on their own (backoff starts at 1 s).
	eventually(t, 8*time.Second, "both re-registered", func() bool {
		ss := sessionsOf(t, d2)
		return ss["alpha"].Registered && ss["beta"].Registered
	})
	// A scanned session that dies before registering is dropped by the
	// rescan.
	e.newSession("ghost")
	eventually(t, 3*time.Second, "ghost scanned", func() bool { _, ok := sessionsOf(t, d2)["ghost"]; return ok })
	os.RemoveAll(e.p.SessionDir("ghost"))
	eventually(t, 3*time.Second, "ghost removed", func() bool { _, ok := sessionsOf(t, d2)["ghost"]; return !ok })
	// A registered session whose process dies (no stopping message) is
	// removed when its connection closes.
	a.reg.Close()
	a.reg = nil
	a.info.Start = 1
	a.writeInfo()
	eventually(t, 3*time.Second, "alpha forgotten", func() bool { _, ok := sessionsOf(t, d2)["alpha"]; return !ok })
}

// The dashboard writes dashboard.pid under its lock and removes it
// on exit.
func TestPIDFile(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	path := PIDFile(e.p.Runtime)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	var start uint64
	if _, err := fmt.Sscanf(string(b), "%d %d\n", &pid, &start); err != nil || pid != os.Getpid() || start == 0 || !strings.HasSuffix(string(b), "\n") {
		t.Errorf("dashboard.pid %q: %v", b, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("dashboard.pid mode %v %v", st.Mode(), err)
	}
	d.cancel()
	d.wait(t, 10*time.Second)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("dashboard.pid left after exit: %v", err)
	}
}
