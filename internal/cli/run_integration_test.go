//go:build integration

package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// marked returns the pids of processes whose argv is want and whose
// environment holds AGENT_DISPLAY_SESSION=name.
func marked(name string, want []string) []int {
	var pids []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil || !slices.Equal(strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), want) {
			continue
		}
		env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		if err == nil && slices.Contains(strings.Split(string(env), "\x00"), "AGENT_DISPLAY_SESSION="+name) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// TestStopEndsDaemonizedDescendants: stop ends a foreground run's child
// that daemonized with setsid. run puts AGENT_DISPLAY_RUN in CMD's
// environment, and teardown finds such descendants by it.
func TestStopEndsDaemonizedDescendants(t *testing.T) {
	bin, env := realSession(t, "daemon")
	secs := strconv.Itoa(7000 + os.Getpid()%1000)
	sleeper := []string{"sleep", secs}
	run := exec.Command(bin, "-s", "daemon", "run", "--", "sh", "-c", "(setsid sleep "+secs+" &); exec sleep 300")
	run.Env = env
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		run.Process.Kill()
		run.Wait()
		// Only processes this test started carry its session name.
		for _, pid := range marked("daemon", sleeper) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for len(marked("daemon", sleeper)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the setsid sleep didn't start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	pid := marked("daemon", sleeper)[0]
	if b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); !bytes.Contains(b, []byte("AGENT_DISPLAY_RUN=")) {
		t.Error("the run's descendant has no AGENT_DISPLAY_RUN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	stop := exec.CommandContext(ctx, bin, "stop", "daemon")
	stop.Env = env
	if out, err := stop.CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	deadline = time.Now().Add(5 * time.Second)
	for len(marked("daemon", sleeper)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the setsid sleep (pid %d) survived stop", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
