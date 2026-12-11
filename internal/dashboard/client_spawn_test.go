package dashboard

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// countingExe writes a dashboard stand-in that appends a line to a file
// each time it runs and exits with code.
func countingExe(t *testing.T, dir string, code int) (exe, count string) {
	t.Helper()
	count = filepath.Join(dir, "spawns")
	exe = filepath.Join(dir, "fake-dashboard")
	script := "#!/bin/sh\necho \"$$\" >> '" + count + "'\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe, count
}

func spawnCount(count string) int {
	b, _ := os.ReadFile(count)
	return strings.Count(string(b), "\n")
}

// A dashboard that fails to start is not started again at every
// reconnect attempt, and its pid leaves SpawnedPIDs once it is reaped.
func TestRegisterBacksOffAfterFailedSpawn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	exe, count := countingExe(t, e.dir, 1)
	fs := e.newSession("demo")
	o := fs.clientOptions()
	o.Exe = exe
	r, err := Register(t.Context(), fs.info, nil, o)
	// On error the registration keeps redialling in the background; close
	// it so it can't spawn again after the test.
	if r != nil {
		defer r.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "exited with status 1") {
		t.Fatalf("first attempt: %v", err)
	}
	if n := spawnCount(count); n != 1 {
		t.Fatalf("%d spawns on the first attempt", n)
	}
	// Only this test's dashboard: SpawnedPIDs is shared by every test in
	// the process.
	b, _ := os.ReadFile(count)
	spawned, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	eventually(t, 2*time.Second, "the failed dashboard leaving SpawnedPIDs", func() bool { return !slices.Contains(SpawnedPIDs(), spawned) })
	// The loop retries after 1 s and 2 s; both only dial.
	time.Sleep(3500 * time.Millisecond)
	if n := spawnCount(count); n != 1 {
		t.Errorf("%d spawns after the backoff started, want 1", n)
	}
}

// A stopping session whose dashboard connection drops redials but never
// spawns a dashboard.
func TestStoppingSessionDoesNotSpawn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	exe, count := countingExe(t, e.dir, 0)
	l, err := net.Listen("unix", e.p.DashboardSock())
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan net.Conn, 10)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	fs := e.newSession("demo")
	o := fs.clientOptions()
	o.Exe = exe
	done := make(chan *Registration, 1)
	go func() {
		r, err := Register(t.Context(), fs.info, nil, o)
		if err != nil {
			t.Error(err)
		}
		done <- r
	}()
	c := <-conns
	n := 0
	proto.WriteLine(c, proto.RegMsg{Type: proto.RegViewers, Viewers: &n})
	r := <-done
	defer r.Close()
	r.Stopping()
	l.Close()
	c.Close()
	time.Sleep(3500 * time.Millisecond)
	if n := spawnCount(count); n != 0 {
		t.Errorf("a stopping session spawned %d dashboards", n)
	}
}

// A dashboard that never answers (its port taken: it keeps retrying the
// bind for as long as the session waits) counts as a failed spawn, and
// the failure holds off spawning for every later session in the runtime
// directory, which then reports at once instead of waiting.
func TestSpawnFailureSharedAcrossSessions(t *testing.T) {
	e := newEnv(t)
	count := filepath.Join(e.dir, "spawns")
	exe := filepath.Join(e.dir, "hung-dashboard")
	os.WriteFile(exe, []byte("#!/bin/sh\necho \"$$\" >> '"+count+"'\nexec sleep 30\n"), 0o755)
	t.Cleanup(func() {
		b, _ := os.ReadFile(count)
		for l := range strings.FieldsSeq(string(b)) {
			if pid, _ := strconv.Atoi(l); pid > 0 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	fs := e.newSession("one")
	o := fs.clientOptions()
	o.Exe = exe
	r, err := Register(t.Context(), fs.info, nil, o)
	defer r.Close()
	if err == nil || !strings.Contains(err.Error(), "did not start within") {
		t.Fatalf("first: %v", err)
	}
	if _, ok := readSpawnFailure(e.p); !ok {
		t.Fatal("no spawn failure recorded")
	}
	fs2 := e.newSession("two")
	o2 := fs2.clientOptions()
	o2.Exe = exe
	t0 := time.Now()
	r2, err := Register(t.Context(), fs2.info, nil, o2)
	defer r2.Close()
	if d := time.Since(t0); d > time.Second {
		t.Errorf("second session waited %v", d)
	}
	if err == nil || !strings.Contains(err.Error(), "not starting another until") {
		t.Errorf("second: %v", err)
	}
	if n := spawnCount(count); n != 1 {
		t.Errorf("%d spawns, want 1", n)
	}
}

func TestSpawnBackoffDoubles(t *testing.T) {
	e := newEnv(t)
	e.p.EnsureRuntime()
	now := time.Now()
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		if got := recordSpawnFailure(e.p, now); got != want {
			t.Errorf("backoff %v, want %v", got, want)
		}
	}
	for range 10 {
		recordSpawnFailure(e.p, now)
	}
	if f, _ := readSpawnFailure(e.p); f.Backoff != maxSpawnBackoff {
		t.Errorf("capped at %v", f.Backoff)
	}
	if _, ok := spawnBlocked(e.p, now.Add(maxSpawnBackoff+time.Second)); ok {
		t.Error("still blocked after the backoff")
	}
	if _, ok := spawnBlocked(e.p, now.Add(-time.Hour)); ok {
		t.Error("blocked with the clock set back")
	}
}

// A backoff recorded while the listen address was taken lets a spawn
// through once the address is free; a failure with the address free
// holds for the whole backoff.
func TestSpawnBackoffPortFreed(t *testing.T) {
	e := newEnv(t)
	e.p.EnsureRuntime()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	now := time.Now()
	recordSpawnFailureFor(e.p, now, addr)
	if f, _ := readSpawnFailure(e.p); !f.Taken || f.Listen != addr {
		t.Fatalf("recorded %+v", f)
	}
	if _, ok := spawnBlockedFor(e.p, now, addr); !ok {
		t.Error("not blocked while the address is taken")
	}
	l.Close()
	if _, ok := spawnBlockedFor(e.p, now, addr); ok {
		t.Error("still blocked after the address was freed")
	}
	// A session for another address, or one that doesn't say, honours it.
	if _, ok := spawnBlockedFor(e.p, now, "127.0.0.1:1"); !ok {
		t.Error("another address was let through")
	}
	if _, ok := spawnBlocked(e.p, now); !ok {
		t.Error("an unknown address was let through")
	}

	// The failure happened with the address free: the backoff holds.
	os.Remove(e.p.SpawnFailed())
	recordSpawnFailureFor(e.p, now, addr)
	if f, _ := readSpawnFailure(e.p); f.Taken {
		t.Fatalf("recorded as taken: %+v", f)
	}
	if _, ok := spawnBlockedFor(e.p, now, addr); !ok {
		t.Error("a failure with the address free did not hold")
	}
	if listenFree("127.0.0.1:0") || listenFree("nonsense") {
		t.Error("listenFree on an address that says nothing")
	}
}

// A taken port fails listenHTTP before a spawning session gives up
// waiting (proto.SpawnWait), so the session sees the dashboard exit.
func TestListenRetryShorterThanSpawnWait(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	start := time.Now()
	if l2, err := listenHTTP(t.Context(), l.Addr().String()); err == nil {
		l2.Close()
		t.Fatal("listened on a taken port")
	}
	if d := time.Since(start); d < listenRetry || d > proto.SpawnWait-time.Second {
		t.Errorf("listenHTTP gave up after %v (listenRetry %v, SpawnWait %v)", d, listenRetry, proto.SpawnWait)
	}
}

// A spawned dashboard that dies of a signal fails the spawn at once,
// instead of after the whole proto.SpawnWait.
func TestSpawnNoticesKilledDashboard(t *testing.T) {
	e := newEnv(t)
	exe := filepath.Join(e.dir, "fake-dashboard")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nkill -KILL $$\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fs := e.newSession("demo")
	o := fs.clientOptions()
	o.Exe = exe
	start := time.Now()
	r, err := Register(t.Context(), fs.info, nil, o)
	if r != nil {
		defer r.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("register: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the spawn failure took %v", d)
	}
}
