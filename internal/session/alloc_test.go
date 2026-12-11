package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// allocServer is a server that has done what start does before
// allocName.
func allocServer(t *testing.T, p paths.Paths, name, cwd string) *server {
	t.Helper()
	s := newServer(Options{Name: name, Cwd: cwd, Paths: p, Config: config.Defaults()})
	s.sys = procSys{}
	self, err := s.sys.Self()
	if err != nil {
		t.Fatal(err)
	}
	s.info = proto.SessionInfo{Schema: proto.SessionSchema, PID: self.PID, Start: self.Start, State: proto.StateStarting}
	if err := p.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	return s
}

func writeSession(t *testing.T, p paths.Paths, name string, id proc.Identity) {
	t.Helper()
	os.MkdirAll(p.SessionDir(name), 0o700)
	b, _ := json.Marshal(proto.SessionInfo{Schema: 1, Name: name, PID: id.PID, Start: id.Start})
	if err := os.WriteFile(p.SessionJSON(name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAllocName(t *testing.T) {
	p := testPaths(t)
	cwd := filepath.Join(t.TempDir(), "Repo.Name")
	os.MkdirAll(filepath.Join(cwd, "sub"), 0o755)
	os.Mkdir(filepath.Join(cwd, ".git"), 0o755)
	self, _ := procSys{}.Self()
	dead := exec.Command(testutil.True(t))
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	deadID := proc.Identity{PID: dead.Process.Pid, Start: 1}

	alloc := func(name, cwd string) (string, error) {
		s := allocServer(t, p, name, cwd)
		return s.allocName()
	}
	// The git root's basename, sanitized.
	if n, err := alloc("", filepath.Join(cwd, "sub")); err != nil || n != "repo-name" {
		t.Fatalf("default name %q %v", n, err)
	}
	info, err := proto.ParseSessionInfo(must(os.ReadFile(p.SessionJSON("repo-name"))))
	if err != nil || info.State != proto.StateStarting || info.PID != self.PID {
		t.Errorf("first session.json %+v %v", info, err)
	}
	if fi, err := os.Stat(p.SessionDir("repo-name")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("session dir %v %v", fi, err)
	}
	// Taken by a live session: the next suffix.
	if n, err := alloc("", cwd); err != nil || n != "repo-name-2" {
		t.Errorf("second %q %v", n, err)
	}
	// An explicit name that is taken is an error.
	if _, err := alloc("repo-name", cwd); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("explicit taken name: %v", err)
	}
	// A stale directory (dead pid, or no session.json) is reused.
	writeSession(t, p, "stale", deadID)
	os.WriteFile(filepath.Join(p.SessionDir("stale"), "leftover"), nil, 0o600)
	if n, err := alloc("stale", cwd); err != nil || n != "stale" {
		t.Errorf("stale %q %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(p.SessionDir("stale"), "leftover")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the stale directory was not cleared")
	}
	os.MkdirAll(p.SessionDir("empty"), 0o700)
	if n, err := alloc("empty", cwd); err != nil || n != "empty" {
		t.Errorf("empty dir %q %v", n, err)
	}
	// Same pid, other start time: stale.
	writeSession(t, p, "reused", proc.Identity{PID: self.PID, Start: self.Start + 1})
	if n, err := alloc("reused", cwd); err != nil || n != "reused" {
		t.Errorf("reused pid %q %v", n, err)
	}
}

func TestAllocNameLimit(t *testing.T) {
	p := testPaths(t)
	self, _ := procSys{}.Self()
	for i := range 3 {
		writeSession(t, p, "s"+strconv.Itoa(i), self)
	}
	s := allocServer(t, p, "", "/x")
	s.o.Config.Session.MaxSessions = 3
	if _, err := s.allocName(); err == nil || !strings.Contains(err.Error(), "max_sessions") {
		t.Errorf("limit: %v", err)
	}
}

// Sessions allocating at once under the flock all get different names.
func TestAllocNameConcurrent(t *testing.T) {
	p := testPaths(t)
	const n = 8
	names := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			s := allocServer(t, p, "", "/work/demo")
			name, err := s.allocName()
			if err != nil {
				t.Error(err)
			}
			names <- name
		})
	}
	wg.Wait()
	close(names)
	seen := map[string]bool{}
	for name := range names {
		if seen[name] {
			t.Errorf("%q allocated twice", name)
		}
		seen[name] = true
	}
	if len(seen) != n || !seen["demo"] || !seen["demo-8"] {
		t.Errorf("names %v", seen)
	}
}

// Directories of sessions that died without a teardown are removed at
// the next start, with their logs unless keep_logs is set.
func TestPruneStale(t *testing.T) {
	for _, keep := range []bool{false, true} {
		p := testPaths(t)
		dead := proc.Identity{PID: 1 << 22, Start: 1}
		writeSession(t, p, "gone", dead)
		os.MkdirAll(p.SessionLogDir("gone"), 0o700)
		os.WriteFile(p.SessionLog("gone"), []byte("x\n"), 0o600)
		self, _ := procSys{}.Self()
		writeSession(t, p, "live", self)
		s := allocServer(t, p, "new", "/x")
		s.o.Config.Session.KeepLogs = keep
		if _, err := s.allocName(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(p.SessionDir("gone")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("keep=%v: stale session directory kept: %v", keep, err)
		}
		if _, err := os.Lstat(p.SessionLogDir("gone")); errors.Is(err, os.ErrNotExist) == keep {
			t.Errorf("keep=%v: log directory: %v", keep, err)
		}
		if _, err := os.Lstat(p.SessionDir("live")); err != nil {
			t.Errorf("live session directory removed: %v", err)
		}
	}
}

// A live session whose session.json is over MaxSessionJSON (one written
// by a version that stores a longer owner command line, say), or that
// can't be parsed, is not pruned by the next start.
func TestPruneLeavesUnreadable(t *testing.T) {
	p := testPaths(t)
	self, _ := procSys{}.Self()
	os.MkdirAll(p.SessionDir("live"), 0o700)
	info := proto.SessionInfo{Schema: 1, Name: "live", PID: self.PID, Start: self.Start,
		Owner: proto.Owner{PID: self.PID, Cmdline: []string{"java", "-cp", strings.Repeat("/opt/lib/x.jar:", 5000)}}}
	b, _ := json.MarshalIndent(info, "", "  ")
	if len(b) <= proto.MaxSessionJSON {
		t.Fatalf("session.json %d bytes, want it over the limit", len(b))
	}
	os.WriteFile(p.SessionJSON("live"), b, 0o600)
	os.MkdirAll(p.SessionDir("junk"), 0o700)
	os.WriteFile(p.SessionJSON("junk"), []byte("{not json"), 0o600)
	s := allocServer(t, p, "", "/x/live")
	name, err := s.allocName()
	if err != nil {
		t.Fatal(err)
	}
	if name != "live-2" {
		t.Errorf("default name %q, want live-2 next to the unreadable live", name)
	}
	for _, d := range []string{"live", "junk"} {
		if _, err := os.Lstat(p.SessionDir(d)); err != nil {
			t.Errorf("%s: directory removed by pruneStale: %v", d, err)
		}
	}
	s2 := allocServer(t, p, "junk", "/x")
	if _, err := s2.allocName(); err == nil || !strings.Contains(err.Error(), "can't be read") {
		t.Errorf("explicit name over an unreadable dir: %v", err)
	}
}

// A directory from another boot is removed without signalling what its
// pids file names; one from another pid namespace is left alone.
func TestForeignSessionDirs(t *testing.T) {
	if proto.BootID() == "" || proto.PIDNamespace() == "" {
		t.Skip("no boot id or pid namespace")
	}
	p := testPaths(t)
	victim, done := startProc(t, "sleep", "1000")
	vp, _ := procSys{}.Read(victim.Process.Pid)
	write := func(name string, info proto.SessionInfo) {
		os.MkdirAll(p.SessionDir(name), 0o700)
		b, _ := json.Marshal(info)
		os.WriteFile(p.SessionJSON(name), b, 0o600)
		// The pids file names a live process, which a matching pid and
		// start in another boot would be by accident.
		os.WriteFile(p.RunPIDs(name), fmt.Appendf(nil, "p %d %d\n", vp.PID, vp.Start), 0o600)
	}
	// The session pid is the live victim: another boot's pid means
	// nothing here.
	write("oldboot", proto.SessionInfo{Schema: 1, Name: "oldboot", PID: vp.PID, Start: vp.Start, BootID: "00000000-0000-0000-0000-000000000000", PIDNS: proto.PIDNamespace()})
	write("otherns", proto.SessionInfo{Schema: 1, Name: "otherns", PID: 1 << 22, Start: 1, BootID: proto.BootID(), PIDNS: "pid:[1]"})
	s := allocServer(t, p, "", "/x/fresh")
	if _, err := s.allocName(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p.SessionDir("oldboot")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the other boot's directory is still there: %v", err)
	}
	select {
	case <-done:
		t.Error("a process named by another boot's pids file was signalled")
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Lstat(p.SessionDir("otherns")); err != nil {
		t.Errorf("the other namespace's directory was removed: %v", err)
	}
	s2 := allocServer(t, p, "otherns", "/x")
	if _, err := s2.allocName(); err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Errorf("explicit name in another namespace: %v", err)
	}
	// A pids file from another boot without session.json is ignored too.
	os.MkdirAll(p.SessionDir("nojson"), 0o700)
	os.WriteFile(p.RunPIDs("nojson"), fmt.Appendf(nil, "b other\np %d %d\n", vp.PID, vp.Start), 0o600)
	s3 := allocServer(t, p, "", "/x/again")
	if _, err := s3.allocName(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Error("a process named by another boot's pids file was signalled")
	case <-time.After(300 * time.Millisecond):
	}
	if ids, _, boot := readPIDs([]byte("b abc\np 5 6\n")); boot != "abc" || len(ids) != 1 {
		t.Errorf("readPIDs: %v %q", ids, boot)
	}
}

// The session directory is renamed under alloc.lock before it is
// removed, and left alone once another session owns it.
func TestRemoveSessionDir(t *testing.T) {
	p := testPaths(t)
	s := allocServer(t, p, "demo", "/x")
	name, err := s.allocName()
	if err != nil {
		t.Fatal(err)
	}
	s.name = name
	s.self, _ = procSys{}.Self()
	s.removeSessionDir()
	ents, _ := os.ReadDir(p.SessionsDir())
	if len(ents) != 0 {
		t.Errorf("left %v", ents)
	}
	// Another session took the name: its directory stays.
	writeSession(t, p, "demo", proc.Identity{PID: 1, Start: 1})
	s.removeSessionDir()
	if _, err := os.Stat(p.SessionJSON("demo")); err != nil {
		t.Errorf("another session's directory was removed: %v", err)
	}
	// A leftover .gone directory of a dead session is pruned.
	os.Mkdir(filepath.Join(p.SessionsDir(), goneDirPrefix+"4194304-1"), 0o700)
	os.RemoveAll(p.SessionDir("demo"))
	s2 := allocServer(t, p, "", "/x/other")
	if _, err := s2.allocName(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.SessionsDir(), goneDirPrefix+"4194304-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gone directory kept: %v", err)
	}
}

// An explicit name whose session is stopping is waited for.
func TestAllocWaitsForStopping(t *testing.T) {
	p := testPaths(t)
	self, _ := procSys{}.Self()
	os.MkdirAll(p.SessionDir("busy"), 0o700)
	b, _ := json.Marshal(proto.SessionInfo{Schema: 1, Name: "busy", PID: self.PID, Start: self.Start, State: proto.StateStopping})
	os.WriteFile(p.SessionJSON("busy"), b, 0o600)
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.RemoveAll(p.SessionDir("busy"))
	}()
	s := allocServer(t, p, "busy", "/x")
	start := time.Now()
	name, err := s.allocName()
	if err != nil || name != "busy" {
		t.Fatalf("%q %v", name, err)
	}
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Errorf("did not wait (%v)", d)
	}
	// A running one is refused at once.
	b, _ = json.Marshal(proto.SessionInfo{Schema: 1, Name: "busy", PID: self.PID, Start: self.Start, State: proto.StateReady})
	os.WriteFile(p.SessionJSON("busy"), b, 0o600)
	start = time.Now()
	if _, err := allocServer(t, p, "busy", "/x").allocName(); err == nil || !strings.Contains(err.Error(), "already running") || time.Since(start) > time.Second {
		t.Errorf("running: %v after %v", err, time.Since(start))
	}
}
