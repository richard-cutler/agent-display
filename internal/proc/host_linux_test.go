package proc_test

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"golang.org/x/sys/unix"
)

// These tests run against the host's /proc with processes they start
// themselves, and signal only those.

func TestSelfAndHostRead(t *testing.T) {
	id, err := proc.Self()
	if err != nil {
		t.Fatal(err)
	}
	if id.PID != os.Getpid() || id.Start == 0 {
		t.Fatalf("Self = %+v", id)
	}
	p, err := proc.Host.Read(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if p.Identity != id || p.PPID != os.Getppid() {
		t.Fatalf("Read(self) = %+v", p)
	}
	exe, _ := os.Executable()
	if p.Exe != exe {
		t.Fatalf("exe %q, want %q", p.Exe, exe)
	}
	if len(p.Argv) == 0 || p.Argv[0] != os.Args[0] {
		t.Fatalf("argv %q", p.Argv)
	}
	c, err := proc.Chain(proc.Host, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if len(c) < 2 || c[0].PID != os.Getpid() || c[1].PID != os.Getppid() {
		t.Fatalf("chain starts %v", c)
	}
	if !proc.Alive(proc.Host, id) || proc.Alive(proc.Host, proc.Identity{PID: id.PID, Start: id.Start + 1}) {
		t.Fatal("Alive")
	}
}

// startChain starts sh, which starts sleep twice (one in a subshell, so
// it is a grandchild), and returns sh's process and the pids sh printed.
func startChain(t *testing.T) (*exec.Cmd, []int) {
	t.Helper()
	cmd := exec.Command("sh", "-c", `sleep 60 & echo $!; (sleep 60 & echo $!; wait) & wait`)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	})
	sc := bufio.NewScanner(out)
	var pids []int
	for len(pids) < 2 && sc.Scan() {
		n, err := strconv.Atoi(strings.TrimSpace(sc.Text()))
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, n)
	}
	if len(pids) < 2 {
		t.Fatal("sh printed no pids")
	}
	return cmd, pids
}

func TestRealChildrenDescendantsChain(t *testing.T) {
	cmd, sleeps := startChain(t)
	sh := cmd.Process.Pid

	// The subshell may not have started its sleep yet when we look.
	var d []int
	for range 100 {
		var err error
		d, err = proc.Host.Descendants(sh)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(d, sleeps[0]) && slices.Contains(d, sleeps[1]) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.Contains(d, sleeps[0]) || !slices.Contains(d, sleeps[1]) || len(d) != 3 {
		t.Fatalf("descendants of sh %d = %v, want both sleeps %v and the subshell", sh, d, sleeps)
	}
	kids, err := proc.Host.Children(sh)
	if err != nil {
		t.Fatal(err)
	}
	if len(kids) != 2 || !slices.Contains(kids, sleeps[0]) || slices.Contains(kids, sleeps[1]) {
		t.Fatalf("children of sh = %v, sleeps %v", kids, sleeps)
	}
	// Breadth first: the grandchild sleep comes after both children.
	if slices.Index(d, sleeps[1]) != 2 {
		t.Fatalf("descendants order %v", d)
	}

	// The shell prints $! right after fork, so the grandchild can still
	// be a copy of the shell (named dash, say) until it execs sleep.
	var c []proc.Process
	for range 200 {
		var err error
		if c, err = proc.Chain(proc.Host, sleeps[1]); err != nil {
			t.Fatal(err)
		}
		if c[0].Name() == "sleep" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(c) < 4 || c[0].PID != sleeps[1] || c[2].PID != sh || c[3].PID != os.Getpid() {
		t.Fatalf("chain of the grandchild: %v", c)
	}
	if c[0].Name() != "sleep" || c[2].Name() == "" || c[2].Argv[1] != "-c" {
		t.Fatalf("chain names: %q %q", c[0].Name(), c[2].Argv)
	}
}

func TestPidfdWait(t *testing.T) {
	if !proc.PidfdSupported() {
		t.Skip("no pidfd_open")
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	p, err := proc.Host.Read(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := proc.OpenPidfd(p.Identity)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if fd.ID() != p.Identity {
		t.Fatal("ID")
	}

	// ctx ends first.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err = fd.Wait(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait with expired ctx = %v", err)
	}

	// Two waiters, then the process exits.
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- fd.Wait(context.Background()) }()
	}
	time.Sleep(20 * time.Millisecond)
	cmd.Process.Kill()
	for range 2 {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("Wait = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Wait didn't return after exit")
		}
	}
	// Exited (still a zombie until cmd.Wait): Wait returns at once.
	if err := fd.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := fd.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fd.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if err := fd.Wait(context.Background()); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Wait after Close = %v", err)
	}
}

func TestPidfdNotAChild(t *testing.T) {
	if !proc.PidfdSupported() {
		t.Skip("no pidfd_open")
	}
	// Our parent is not our child; it outlives the test.
	pp, err := proc.Host.Read(os.Getppid())
	if err != nil {
		t.Fatal(err)
	}
	fd, err := proc.OpenPidfd(pp.Identity)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := fd.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait on live parent = %v", err)
	}
}

func TestOpenPidfdGone(t *testing.T) {
	self, _ := proc.Self()
	if _, err := proc.OpenPidfd(proc.Identity{PID: self.PID, Start: self.Start + 1}); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("wrong start: %v", err)
	}
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := proc.OpenPidfd(proc.Identity{PID: cmd.Process.Pid, Start: 1}); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("exited process: %v", err)
	}
	if _, err := proc.OpenPidfd(proc.Identity{}); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("pid 0: %v", err)
	}
}

func TestSubreaper(t *testing.T) {
	if err := proc.SetChildSubreaper(); err != nil {
		t.Fatal(err)
	}
	ok, err := proc.IsChildSubreaper()
	if err != nil || !ok {
		t.Fatalf("IsChildSubreaper = %v %v", ok, err)
	}
	// sh starts a sleep and exits; the orphan reparents to us.
	out, err := exec.Command("sh", "-c", "sleep 60 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		syscall.Kill(pid, syscall.SIGKILL)
		var ws unix.WaitStatus
		unix.Wait4(pid, &ws, 0, nil)
	}()
	p, err := proc.Host.Read(pid)
	if err != nil {
		t.Fatal(err)
	}
	if p.PPID != os.Getpid() {
		t.Fatalf("orphan's parent is %d, want us (%d)", p.PPID, os.Getpid())
	}
	kids, _ := proc.Host.Children(os.Getpid())
	if !slices.Contains(kids, pid) {
		t.Fatalf("our children %v lack %d", kids, pid)
	}
}

func TestPidfdSignal(t *testing.T) {
	c := exec.Command("sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	p, err := proc.Host.Read(c.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := proc.OpenPidfd(p.Identity)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if err := fd.Signal(unix.SIGTERM); err != nil {
		t.Fatal(err)
	}
	c.Wait()
	if c.ProcessState.Sys().(interface{ Signaled() bool }).Signaled() == false {
		t.Errorf("sleep not signalled: %v", c.ProcessState)
	}
	if err := fd.Signal(unix.SIGTERM); err == nil {
		t.Error("signal to a reaped process succeeded")
	}
}
