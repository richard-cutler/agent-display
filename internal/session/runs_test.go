package session

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// fakeScan replaces the environment scan of s.
func fakeScan(s *server, f func(key string, values map[string]bool, timeout time.Duration) ([]proc.EnvMatch, bool)) {
	s.withEnv = f
}

func tokenServer(t *testing.T) *server {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	s.disp = &fakeDisplay{done: make(chan struct{})}
	s.o.Paths.EnsureRuntime()
	os.MkdirAll(s.o.Paths.SessionDir("t"), 0o700)
	s.name = "t"
	return s
}

// The token of an ended run goes once complete scans have found no
// process carrying it; running runs, carried tokens and the session's
// own token stay, and an incomplete scan never drops anything.
func TestTokenPruning(t *testing.T) {
	s := tokenServer(t)
	self := sessenv.RunToken(s.self)
	ended := proc.Identity{PID: 1 << 22, Start: 5}
	carried := proc.Identity{PID: 1<<22 + 1, Start: 6}
	running := proc.Identity{PID: 1<<22 + 2, Start: 7}
	s.mu.Lock()
	s.addTokenLocked(s.self)
	for _, id := range []proc.Identity{ended, carried, running} {
		s.addTokenLocked(id)
		e := s.addRunLocked(proto.RunInfo{PID: id.PID}, id, nil)
		if id != running {
			close(e.done)
		}
	}
	s.mu.Unlock()
	var complete atomic.Bool
	fakeScan(s, func(_ string, values map[string]bool, _ time.Duration) ([]proc.EnvMatch, bool) {
		var out []proc.EnvMatch
		if t := sessenv.RunToken(carried); values[t] {
			out = append(out, proc.EnvMatch{Identity: proc.Identity{PID: 1<<22 + 9, Start: 1}, Value: t})
		}
		return out, complete.Load()
	})
	has := func(id proc.Identity) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tokens[sessenv.RunToken(id)]
	}
	for range 5 {
		s.track()
	}
	if !has(ended) {
		t.Fatal("an incomplete scan dropped a token")
	}
	complete.Store(true)
	s.track()
	if !has(ended) {
		t.Error("dropped after one miss")
	}
	s.track()
	if has(ended) {
		t.Error("the ended run's token is still there")
	}
	if !has(carried) || !has(running) || !s.tokens[self] {
		t.Errorf("tokens %v", s.tokens)
	}
	// The pids file follows.
	b, _ := os.ReadFile(s.o.Paths.RunPIDs("t"))
	if strings.Contains(string(b), sessenv.RunToken(ended)) || !strings.Contains(string(b), sessenv.RunToken(carried)) {
		t.Errorf("pids file:\n%s", b)
	}
	// Pruning keeps the set small, so more than maxTracked runs over a
	// session's life still get their tokens tracked.
	s.mu.Lock()
	for i := range maxTracked {
		id := proc.Identity{PID: 1<<23 + i, Start: 1}
		s.addTokenLocked(id)
		e := s.addRunLocked(proto.RunInfo{PID: id.PID}, id, nil)
		close(e.done)
	}
	s.mu.Unlock()
	s.track()
	s.track()
	s.mu.Lock()
	n := len(s.tokens)
	s.mu.Unlock()
	if n > 10 {
		t.Errorf("%d tokens left after pruning", n)
	}
}

// A scan stuck in the kernel doesn't hold up teardown or pile up
// goroutines: scanWithin times out, at most one scan runs, and teardown
// falls back to the known processes.
func TestScanTimeout(t *testing.T) {
	s := tokenServer(t)
	s.addToken(s.self)
	release := make(chan struct{})
	var calls atomic.Int32
	fakeScan(s, func(string, map[string]bool, time.Duration) ([]proc.EnvMatch, bool) {
		calls.Add(1)
		<-release
		return nil, true
	})
	defer close(release)
	start := time.Now()
	if _, ok := s.scanWithin(100 * time.Millisecond); ok {
		t.Fatal("a stuck scan finished")
	}
	for range 5 {
		s.scanWithin(20 * time.Millisecond)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("timed-out scans took %v", d)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d scans started while one was stuck", n)
	}
	sleeper, _ := startProc(t, "sleep", "1000")
	p, _ := procSys{}.Read(sleeper.Process.Pid)
	s.mu.Lock()
	s.tracked = map[proc.Identity]bool{p.Identity: true}
	s.mu.Unlock()
	res := s.teardownScan()
	if len(res.ids) != 1 || res.ids[0] != p.Identity {
		t.Errorf("fallback targets %v", res.ids)
	}
	// The main loop's track gives up without blocking it.
	s.trackTimeout = 200 * time.Millisecond
	done := make(chan struct{})
	go func() { s.trackIfIdle(); close(done) }()
	select {
	case <-done:
	case <-time.After(s.trackTimeout + 2*time.Second):
		t.Error("track did not give up")
	}
}

// pidsFileText reads the harness session's pids file.
func pidsFileText(h *harness) string {
	b, _ := os.ReadFile(h.p.RunPIDs(h.name))
	return string(b)
}

// run and register record the run before they reply, so a session
// killed right after leaves the pids and tokens for the next start.
// (The background track may also have written them by the time this
// reads the file; TestKilledRightAfterRun kills a session at once.)
func TestPIDsWrittenBeforeReply(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	info := h.sessionJSON()
	var rr proto.RunReply
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sleep", "1000"}, Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, &rr); err != nil {
		t.Fatal(err)
	}
	p, err := procSys{}.Read(rr.PID)
	if err != nil {
		t.Fatal(err)
	}
	got := pidsFileText(h)
	for _, want := range []string{"t " + sessenv.RunToken(info.ID()) + "\n", fmt.Sprintf("p %d %d\n", rr.PID, p.Start)} {
		if !strings.Contains(got, want) {
			t.Errorf("pids file lacks %q right after run replied:\n%s", want, got)
		}
	}
	cmd, _, line := registerChild(t, registerOptions{Sock: h.p.ControlSock(h.name)})
	if line != "registered" {
		t.Fatalf("register: %s", line)
	}
	rp, _ := procSys{}.Read(cmd.Process.Pid)
	got = pidsFileText(h)
	for _, want := range []string{"t " + sessenv.RunToken(rp.Identity) + "\n", fmt.Sprintf("p %d %d\n", rp.PID, rp.Start)} {
		if !strings.Contains(got, want) {
			t.Errorf("pids file lacks %q right after register replied:\n%s", want, got)
		}
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// The info op reports a detached program that still runs after more
// than MaxRuns newer runs, so `wait --exit` can find it, and then its
// exit status once it ends. The registration list stays at MaxRuns.
func TestInfoRunsKeepRunning(t *testing.T) {
	s := tokenServer(t)
	cmd := exec.Command("sh", "-c", "exit 3")
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	old := proc.Identity{PID: 1 << 22, Start: 5}
	s.mu.Lock()
	e := s.addRunLocked(proto.RunInfo{ID: 1, PID: old.PID, Detached: true, Argv: []string{"long", "job"}}, old, cmd)
	for i := range proto.MaxRuns + 5 {
		id := proc.Identity{PID: 1<<22 + 1 + i, Start: 1}
		s.addRunLocked(proto.RunInfo{ID: i + 2, PID: id.PID, Argv: []string{"x"}}, id, nil)
	}
	if n := len(s.runInfosLocked()); n != proto.MaxRuns {
		t.Errorf("the registration list has %d runs, want %d", n, proto.MaxRuns)
	}
	s.mu.Unlock()
	info := func() proto.InfoReply {
		t.Helper()
		r, err := s.infoOp(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return r.(proto.InfoReply)
	}
	r := info()
	if len(r.Runs) != proto.MaxRuns+6 {
		t.Fatalf("info reports %d runs, want all %d running", len(r.Runs), proto.MaxRuns+6)
	}
	got := r.Runs[0]
	if got.PID != old.PID || got.EndedAt != nil || len(got.Argv) != 0 {
		t.Fatalf("first run %+v, want the running pid %d without argv", got, old.PID)
	}
	if last := r.Runs[len(r.Runs)-1]; last.ID != proto.MaxRuns+6 || len(last.Argv) != 1 {
		t.Errorf("last run %+v, want the newest in full", last)
	}
	// The newer runs end first, then the old one; newer runs started after
	// that push out the runs that ended before it.
	s.mu.Lock()
	newer := slices.Clone(s.runs[1:])
	s.mu.Unlock()
	for _, n := range newer {
		s.endRun(n, nil)
	}
	s.endRun(e, cmd.ProcessState)
	s.mu.Lock()
	for i := range 3 {
		id := proc.Identity{PID: 1<<23 + i, Start: 1}
		s.addRunLocked(proto.RunInfo{ID: proto.MaxRuns + 7 + i, PID: id.PID}, id, nil)
	}
	s.mu.Unlock()
	r = info()
	run, ok := findRunByID(r.Runs, 1)
	if !ok || run.EndedAt == nil || run.ExitCode == nil || *run.ExitCode != 3 {
		t.Fatalf("info after the old run ended: %+v (found %v)", run, ok)
	}
}

func findRunByID(runs []proto.RunInfo, id int) (proto.RunInfo, bool) {
	for _, r := range runs {
		if r.ID == id {
			return r, true
		}
	}
	return proto.RunInfo{}, false
}

// A pids write after teardown began (a track in flight) must not land
// in a session directory of the same name made since.
func TestNoPIDsWriteAfterTeardown(t *testing.T) {
	s := tokenServer(t)
	s.addToken(s.self)
	s.savePIDs()
	if _, err := os.Stat(s.o.Paths.RunPIDs(s.name)); err != nil {
		t.Fatalf("savePIDs wrote nothing: %v", err)
	}
	s.removeFiles()
	os.RemoveAll(s.o.Paths.SessionDir(s.name))
	os.MkdirAll(s.o.Paths.SessionDir(s.name), 0o700) // a new session's
	s.savePIDs()
	if _, err := os.Stat(s.o.Paths.RunPIDs(s.name)); err == nil {
		t.Error("a pids file was written after teardown removed the session directory")
	}
}
