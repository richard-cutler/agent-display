package resolve_test

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// startLeaf runs script under `sh -c` in its own process group and
// waits for a descendant named leaf, returning its process.
func startLeaf(t *testing.T, script, leaf string) proc.Process {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d, _ := proc.Host.Descendants(cmd.Process.Pid)
		for _, pid := range d {
			if p, err := proc.Host.Read(pid); err == nil && p.Name() == leaf {
				return p
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s under %q", leaf, script)
	return proc.Process{}
}

// A real chain on this host: the test binary stands in for the agent,
// and `sh -c` plus wrappers stand in for its tool calls. sleep plays the
// session process. The "; :" stops sh from exec'ing its last command.
func TestRealChain(t *testing.T) {
	self, err := proc.Self()
	if err != nil {
		t.Fatal(err)
	}
	// macOS has no timeout(1).
	chain := `env A=1 nice sh -c 'sleep 60; :'; :`
	if _, err := exec.LookPath("timeout"); err == nil {
		chain = "timeout 60 " + chain
	}
	sess := startLeaf(t, chain, "sleep")
	o, err := resolve.Owner(proc.Host, sess.PID, rules)
	if err != nil {
		t.Fatal(err)
	}
	if o.Identity != self {
		c, _ := proc.Chain(proc.Host, sess.PID)
		t.Fatalf("owner %d %q, want the test process %d; chain %+v", o.PID, o.Argv, self.PID, c)
	}

	g := newRegs(t)
	g.add("real", sess.Identity, o)

	// The owner itself and another tool call under it both find it.
	f, err := resolve.Find(proc.Host, g.p, resolve.Query{Caller: os.Getpid()})
	if err != nil || f.Session.Name != "real" {
		t.Fatalf("from the owner: %+v %v", f, err)
	}
	other := startLeaf(t, `sh -c 'sleep 61; :'; :`, "sleep")
	f, err = resolve.Find(proc.Host, g.p, resolve.Query{Caller: other.PID})
	if err != nil || f.Session.Name != "real" {
		t.Fatalf("from another tool call: %+v %v", f, err)
	}

	// The test's parent (go test, or the shell that ran the binary) is
	// above the owner and doesn't match.
	if m := resolve.Matches(proc.Host, os.Getppid(), []protoSession{g.read("real")}); len(m) != 0 {
		t.Fatalf("parent matched %v", m)
	}

	// The session exits: it is no longer live.
	syscall.Kill(sess.PID, syscall.SIGKILL)
	deadline := time.Now().Add(5 * time.Second)
	for proc.Alive(proc.Host, sess.Identity) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	live, err := resolve.Live(proc.Host, g.p)
	if err != nil || len(live) != 0 {
		t.Fatalf("live after exit: %v %v", names(live), err)
	}
}
