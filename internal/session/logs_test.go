package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

type failWriter struct {
	err error
	n   int
}

func (w *failWriter) Write(p []byte) (int, error) {
	w.n++
	return 0, w.err
}

// A stderr whose reader went away is dropped; session.log keeps getting
// the log.
func TestLogWriterDropsBrokenStderr(t *testing.T) {
	for _, err := range []error{syscall.EPIPE, syscall.EIO, os.ErrClosed} {
		stderr := &failWriter{err: fmt.Errorf("write: %w", err)}
		file := &lockedBuffer{}
		l := &logWriter{ws: []io.Writer{stderr, file}}
		for range 3 {
			l.Write([]byte("line\n"))
		}
		if stderr.n != 1 || file.String() != "line\nline\nline\n" {
			t.Errorf("%v: stderr written %d times, file %q", err, stderr.n, file.String())
		}
	}
}

// With SIGPIPE taken, a session whose stderr pipe has no reader keeps
// running and logs to session.log.
func TestSessionSurvivesClosedStderr(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	h := newHarness(t, func(o *Options) { o.Stderr = w })
	h.waitReady()
	var ir proto.InfoReply
	if err := h.call(proto.Request{Op: proto.OpInfo}, &ir); err != nil {
		t.Fatal(err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	w.Close()
}

// Run logs get numbers no existing file has, and the log directory is
// recreated when it went away.
func TestRunLogs(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Config.Session.KeepLogs = true })
	h.waitReady()
	dir := h.p.SessionLogDir(h.name)
	os.WriteFile(h.p.RunLog(h.name, 1), []byte("an earlier session\n"), 0o600)
	var rr proto.RunReply
	run := func() {
		t.Helper()
		if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{testutil.True(t)}, Cwd: "/"}, &rr); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if rr.Log != h.p.RunLog(h.name, 2) {
		t.Errorf("first log %s", rr.Log)
	}
	if b, _ := os.ReadFile(h.p.RunLog(h.name, 1)); string(b) != "an earlier session\n" {
		t.Errorf("the kept log changed: %q", b)
	}
	os.RemoveAll(dir)
	run()
	if _, err := os.Stat(rr.Log); err != nil {
		t.Errorf("after the directory went away: %v", err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// A log directory with a live session's marker is in use; one with only
// dead markers or this session's own is not.
func TestLogDirInUse(t *testing.T) {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	dir := t.TempDir()
	mark := func(id proc.Identity) {
		p := filepath.Join(dir, fmt.Sprintf("%s%d-%d", logMarkerPrefix, id.PID, id.Start))
		os.WriteFile(p, nil, 0o600)
	}
	mark(s.self)
	mark(proc.Identity{PID: s.self.PID, Start: s.self.Start + 1})
	if s.logDirInUse(dir) {
		t.Error("in use with only this session's and a dead marker")
	}
	other, _ := startProc(t, "sleep", "1000")
	op, _ := procSys{}.Read(other.Process.Pid)
	mark(op.Identity)
	if !s.logDirInUse(dir) {
		t.Error("not in use with a live session's marker")
	}
}

// openLog holds paths.LogLock across the check, cleanup and marker
// creation, so it waits while another session in another runtime
// directory holds it.
func TestOpenLogTakesLogLock(t *testing.T) {
	p := testPaths(t)
	s := allocServer(t, p, "logs", "/x")
	s.name = "logs"
	if err := paths.MkdirPrivate(p.State); err != nil {
		t.Fatal(err)
	}
	l, err := paths.LockFile(p.LogLock())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.openLog() }()
	select {
	case err := <-done:
		t.Fatalf("openLog returned while the lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	l.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("openLog did not finish")
	}
	if s.logMarker == "" {
		t.Error("no marker")
	}
	s.logFile.Close()
}

func TestCapFileRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	c, err := openCapFile(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	size := func(p string) int64 {
		fi, err := os.Stat(p)
		if err != nil {
			return -1
		}
		return fi.Size()
	}
	for i := range 7 {
		if _, err := c.Write([]byte(strconv.Itoa(i) + "abc")); err != nil {
			t.Fatal(err)
		}
		if n := size(path); n > 10 {
			t.Fatalf("the log grew to %d bytes", n)
		}
	}
	// 7 writes of 4 bytes: rotated after 2, 4 and 6 writes.
	b, _ := os.ReadFile(path)
	old, _ := os.ReadFile(path + ".1")
	if string(b) != "6abc" || string(old) != "4abc5abc" {
		t.Errorf("log %q, rotated %q", b, old)
	}
	// One write over the cap goes whole into a fresh file.
	big := strings.Repeat("z", 25)
	c.Write([]byte(big))
	if b, _ := os.ReadFile(path); string(b) != big {
		t.Errorf("big write: %q", b)
	}
	c.Close()
	if _, err := c.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("write after close: %v", err)
	}
	// Reopening an existing log counts its size.
	c2, err := openCapFile(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	c2.Write([]byte("123456"))
	if b, _ := os.ReadFile(path); string(b) != "123456" {
		t.Errorf("reopened log not rotated: %q", b)
	}
	c2.Close()
}

// A detached run's log is complete when the run is reported ended, and
// a child that keeps the pipe open doesn't hold up the run's end.
func TestRunLogPipe(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	dir := t.TempDir()
	var r proto.RunReply
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "echo hello; echo err >&2"}, Cwd: dir, Env: []string{"PATH=/usr/bin:/bin"}}, &r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the run to end", func() bool {
		_, _, runs := h.reg.snapshot()
		for _, ri := range runs {
			if ri.PID == r.PID && ri.EndedAt != nil {
				return true
			}
		}
		return false
	})
	if b, _ := os.ReadFile(r.Log); string(b) != "hello\nerr\n" {
		t.Errorf("log %q", b)
	}
	start := time.Now()
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "sleep 30 & echo started"}, Cwd: dir, Env: []string{"PATH=/usr/bin:/bin"}}, &r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second run to end", func() bool {
		_, _, runs := h.reg.snapshot()
		for _, ri := range runs {
			if ri.PID == r.PID && ri.EndedAt != nil {
				return true
			}
		}
		return false
	})
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the run's end waited %v for its child", d)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// A log that can't be written or rotated (its directory removed, the
// disk full) must not close the pipe: the program would die of SIGPIPE.
// The log comes back once its directory can be created again.
func TestLogPipeSurvivesLogErrors(t *testing.T) {
	old := reopenEvery
	reopenEvery = 10 * time.Millisecond
	t.Cleanup(func() { reopenEvery = old })
	dir := t.TempDir()
	sub := filepath.Join(dir, "logs")
	os.Mkdir(sub, 0o700)
	cf, err := openCapFile(filepath.Join(sub, "1.log"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	w, done, err := logPipe(cf)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", "i=0; while [ $i -lt 800 ]; do echo 0123456789012345678901234567890123456789; i=$((i+1)); sleep 0.001; done; echo finished")
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	time.Sleep(50 * time.Millisecond)
	os.RemoveAll(sub)
	err = cmd.Wait()
	<-done
	if cmd.ProcessState.ExitCode() != 0 {
		t.Fatalf("the program was killed because its log could not rotate: %v (%v)", cmd.ProcessState, err)
	}
	b, err := os.ReadFile(filepath.Join(sub, "1.log"))
	if err != nil || !strings.Contains(string(b), "finished") {
		t.Errorf("the log did not come back: %v %q", err, b)
	}
}

// A closed log stays closed: reopening is only for failures.
func TestCapFileClosedStaysClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	c, err := openCapFile(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := c.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("write after close: %v", err)
	}
	if b, _ := os.ReadFile(path); len(b) != 0 {
		t.Errorf("a closed log was written: %q", b)
	}
}

// Logs of ended detached runs beyond the newest keepRunLogs are removed.
func TestRunLogsPruned(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	n := keepRunLogs + 5
	var logs []string
	for range n {
		var rr proto.RunReply
		if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"true"}, Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, &rr); err != nil {
			t.Fatal(err)
		}
		logs = append(logs, rr.Log)
		// One at a time, so the runs end in order.
		eventually(t, "the run to end", func() bool {
			_, _, runs := h.reg.snapshot()
			for _, ri := range runs {
				if ri.PID == rr.PID && ri.EndedAt != nil {
					return true
				}
			}
			return false
		})
	}
	for i, l := range logs {
		_, err := os.Stat(l)
		if i < n-keepRunLogs && err == nil {
			t.Errorf("log %d (%s) of an old run is still there", i, l)
		}
		if i >= n-keepRunLogs && err != nil {
			t.Errorf("log %d of a recent run is gone: %v", i, err)
		}
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// After the session has ended a log drops output: it never recreates
// the log directory (now maybe a new same-name session's) or rotates
// a file there.
func TestLogDropsAfterEnd(t *testing.T) {
	old := reopenEvery
	reopenEvery = time.Millisecond
	t.Cleanup(func() { reopenEvery = old })
	dir := filepath.Join(t.TempDir(), "logs")
	os.Mkdir(dir, 0o700)
	var ended atomic.Bool
	c, err := openCapFile(filepath.Join(dir, "1.log"), 8)
	if err != nil {
		t.Fatal(err)
	}
	c.ended = &ended
	c.Write([]byte("before\n"))
	ended.Store(true)
	os.RemoveAll(dir)
	time.Sleep(5 * time.Millisecond)
	if n, err := c.Write([]byte("after the end\n")); err != nil || n != 14 {
		t.Errorf("write after the end: %d %v", n, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the log directory came back: %v", err)
	}
	// A new session's log at the same path is neither written nor
	// rotated.
	os.Mkdir(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "1.log"), []byte("new session\n"), 0o600)
	c.Write([]byte("more output past the cap\n"))
	if b, _ := os.ReadFile(filepath.Join(dir, "1.log")); string(b) != "new session\n" {
		t.Errorf("the new log is %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "1.log.1")); err == nil {
		t.Error("the new log was rotated")
	}
}
