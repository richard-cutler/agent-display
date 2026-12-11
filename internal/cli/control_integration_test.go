//go:build integration

package cli

import (
	"bytes"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
)

// TestKilledTypeStopsTyping: a `type` killed with SIGKILL takes its
// xdotool with it, so the typing stops and the input lock comes free at
// once.
func TestKilledTypeStopsTyping(t *testing.T) {
	bin, env := realSession(t, "typing")
	cmd := exec.Command(bin, "-s", "typing", "type", "--force", strings.Repeat("abcdefghij", 200))
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var xdo proc.Identity
	for deadline := time.Now().Add(15 * time.Second); xdo.PID == 0; {
		kids, _ := proc.Host.Children(cmd.Process.Pid)
		for _, k := range kids {
			if p, err := proc.Host.Read(k); err == nil && p.Name() == "xdotool" {
				xdo = p.Identity
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("type started no xdotool; stderr:\n%s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	killed := time.Now()
	for proc.Alive(proc.Host, xdo) {
		if time.Since(killed) > time.Second {
			_ = syscall.Kill(xdo.PID, syscall.SIGKILL)
			t.Fatalf("xdotool (pid %d) still typing a second after its type was killed", xdo.PID)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The lock is free for the next command at once.
	click := exec.Command(bin, "-s", "typing", "move", "--force", "5", "5")
	click.Env = env
	start := time.Now()
	if out, err := click.CombinedOutput(); err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("move after the killed type: %v after %v\n%s", err, time.Since(start), out)
	}
}
