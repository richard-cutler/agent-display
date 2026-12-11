//go:build integration

package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// readPIDFile waits for a pid written by a test program.
func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitUntil(t, path, 10*time.Second, func() bool {
		b, _ := os.ReadFile(path)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return pid > 0
	})
	t.Cleanup(func() {
		// Only the process this test started, if it is still that one.
		if p, err := (procSys{}).Read(pid); err == nil && p.Comm == "sleep" && !gone(pid) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid
}

func pidsFileHas(c *child, pid int) bool {
	b, _ := os.ReadFile(c.p.RunPIDs(c.ready.Name))
	ids, _, _ := readPIDs(b)
	for _, id := range ids {
		if id.PID == pid {
			return true
		}
	}
	return false
}

// A descendant of a foreground run that daemonizes (and so reparents
// away from the run, not to the session) is ended at teardown.
func TestForegroundDaemonEndsAtTeardown(t *testing.T) {
	c := startSession(t, childEnv{opts: childOptions{Name: "fgdaemon"}})
	pidFile := filepath.Join(t.TempDir(), "daemon")
	_, _, line := registerChild(t, registerOptions{Sock: c.p.ControlSock("fgdaemon"),
		Exec: []string{"sh", "-c", "(setsid sleep 6161 & echo $! > " + pidFile + "); sleep 300"}})
	if line != "registered" {
		t.Fatalf("register: %s", line)
	}
	daemon := readPIDFile(t, pidFile)
	waitUntil(t, "the daemon in the pids file", 10*time.Second, func() bool { return pidsFileHas(c, daemon) })
	if p, err := (procSys{}).Read(daemon); err != nil || p.PPID == c.cmd.Process.Pid {
		t.Fatalf("daemon %d not reparented away from the session: %+v %v", daemon, p, err)
	}
	if err := c.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	c.wait(20 * time.Second)
	waitUntil(t, "the daemon to end", 5*time.Second, func() bool { return gone(daemon) })
}

// After a session is SIGKILLed, a setsid grandchild of a detached
// program survives it; the next session in the runtime directory ends
// it when it prunes the stale directory.
func TestKilledSessionSurvivorsEnded(t *testing.T) {
	base, err := os.MkdirTemp("", "ads")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	c := startSession(t, childEnv{opts: childOptions{Name: "killed"}, base: base})
	pidFile := filepath.Join(t.TempDir(), "survivor")
	if err := c.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "setsid sleep 6162 & echo $! > " + pidFile + "; sleep 1000"}, Cwd: "/", Env: os.Environ()}, nil); err != nil {
		t.Fatal(err)
	}
	surv := readPIDFile(t, pidFile)
	waitUntil(t, "the survivor in the pids file", 10*time.Second, func() bool { return pidsFileHas(c, surv) })
	c.cmd.Process.Kill()
	c.wait(10 * time.Second)
	// It outlives the session (PDEATHSIG ends only the detached sh).
	time.Sleep(300 * time.Millisecond)
	if gone(surv) {
		t.Fatal("the grandchild died with the session; nothing to test")
	}
	start := func() uint64 { p, _ := (procSys{}).Read(surv); return p.Start }()
	startSession(t, childEnv{opts: childOptions{Name: "next"}, base: base})
	waitUntil(t, "the survivor to end", 5*time.Second, func() bool {
		return gone(surv) || !proc.Alive(procSys{}, proc.Identity{PID: surv, Start: start})
	})
	if _, err := os.Lstat(c.p.SessionDir("killed")); err == nil {
		t.Error("the stale directory is still there")
	}
}

// A session started from a program on another session's desktop ends
// through its own teardown when the outer session stops: its helpers
// are not killed ahead of it, and its log shows an orderly stop.
func TestNestedSessionEndsInOrder(t *testing.T) {
	outer := startSession(t, childEnv{opts: childOptions{Name: "outer"}, config: "[session]\nkeep_logs = true\n"})
	innerOwner, _ := startProc(t, "sleep", "1000")
	opts, _ := json.Marshal(childOptions{Name: "inner", OwnerPID: innerOwner.Process.Pid, JSON: true})
	env := sessenv.Merge(outer.env, []string{envOptions + "=" + string(opts)})
	self, _ := os.Executable()
	var rr proto.RunReply
	if err := outer.call(proto.Request{Op: proto.OpRun, Argv: []string{self, "session"}, Cwd: "/", Env: env}, &rr); err != nil {
		t.Fatal(err)
	}
	var inner proto.SessionInfo
	waitUntil(t, "the inner session to be ready", 40*time.Second, func() bool {
		b, err := os.ReadFile(outer.p.SessionJSON("inner"))
		if err != nil {
			return false
		}
		inner, err = proto.ParseSessionInfo(b)
		return err == nil && inner.State == proto.StateReady
	})
	// The inner session's helpers don't carry the outer run's token.
	kids, _ := procSys{}.Children(inner.PID)
	for _, k := range kids {
		if v, ok := sessenv.Get(environOf(t, k), sessenv.EnvRun); ok {
			t.Errorf("inner helper %d carries %s=%s", k, sessenv.EnvRun, v)
		}
	}
	if err := outer.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if code := outer.wait(60 * time.Second); code != proto.ExitOK {
		t.Errorf("outer exit %d", code)
	}
	if !gone(inner.PID) {
		t.Error("the inner session outlived the outer one")
	}
	log, _ := os.ReadFile(outer.p.SessionLog("inner"))
	s := string(log)
	// The last line ("stopped") goes to stderr only, after session.log
	// is closed.
	if !strings.Contains(s, "msg=stopping reason=signal") {
		t.Errorf("the inner session did not stop on its own; its log:\n%s", s)
	}
	if strings.Contains(s, "level=ERROR") || strings.Contains(s, "the desktop ended") || strings.Contains(s, "openbox exited") {
		t.Errorf("the inner session's helpers died first; its log:\n%s", s)
	}
	if strings.Contains(outer.stderr.String(), "killing nested sessions") {
		t.Errorf("the outer session had to kill the inner one:\n%s", outer.stderr.String())
	}
}

// A session SIGKILLed right after `run` or `register` replied leaves the
// run in its pids file, so the next session start ends what it left:
// here a detached program and a registered foreground program that both
// ignore SIGTERM, so only the next session's SIGKILL ends them.
func TestKilledRightAfterRun(t *testing.T) {
	base, err := os.MkdirTemp("", "ads")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	type left struct{ det, fg proc.Identity }
	var prev *left
	check := func(l *left) {
		t.Helper()
		waitUntil(t, "the programs a killed session left to end", 10*time.Second, func() bool {
			// An orphan may be reparented to this test process (an
			// in-process session made it a subreaper), which doesn't
			// reap it: a zombie has ended.
			ended := func(id proc.Identity) bool { return !proc.Alive(procSys{}, id) || isZombie(id.PID) }
			return ended(l.det) && ended(l.fg)
		})
	}
	for i := range 20 {
		c := startSession(t, childEnv{opts: childOptions{Name: "killed"}, base: base})
		if prev != nil {
			check(prev)
		}
		pidFile := filepath.Join(t.TempDir(), "det")
		var rr proto.RunReply
		if err := c.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", `trap "" TERM; echo $$ > ` + pidFile + `; exec sleep 6180`}, Cwd: "/", Env: os.Environ()}, &rr); err != nil {
			t.Fatal(err)
		}
		fg, _, line := registerChild(t, registerOptions{Sock: c.p.ControlSock("killed"), Exec: []string{"sh", "-c", `trap "" TERM HUP; exec sleep 6181`}})
		if line != "registered" {
			t.Fatalf("register: %s", line)
		}
		c.cmd.Process.Signal(syscall.SIGKILL)
		c.wait(10 * time.Second)
		dp, err := procSys{}.Read(rr.PID)
		if err != nil {
			t.Fatalf("round %d: the detached program died with the session: %v", i, err)
		}
		fp, err := procSys{}.Read(fg.Process.Pid)
		if err != nil {
			t.Fatalf("round %d: the foreground program died with the session: %v", i, err)
		}
		prev = &left{det: dp.Identity, fg: fp.Identity}
		t.Cleanup(func() {
			for _, id := range []proc.Identity{dp.Identity, fp.Identity} {
				if proc.Alive(procSys{}, id) {
					syscall.Kill(id.PID, syscall.SIGKILL)
				}
			}
		})
	}
	startSession(t, childEnv{opts: childOptions{Name: "killed"}, base: base})
	check(prev)
}
