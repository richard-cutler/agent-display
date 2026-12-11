package helper

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"golang.org/x/sys/unix"
)

// A run is one command started on a display through docker exec. The
// helper starts it in a process group of its own, records the group in
// the display's runs/<id>, passes the signals it gets on to the group,
// and exits with the command's status (128+n for signal n). The display
// ends every recorded group, and every process carrying EnvRunKey, when
// it stops. `helper signal` signals a run's group from another docker
// exec, which is how the host passes on a signal: killing the docker
// exec client doesn't reach the process inside.

// run is `helper run --key K --run ID [--tty] [--timeout D] -- ARGV...`.
func (h *cmd) run(args []string) error {
	fs := h.flags("run")
	key := fs.String("key", "", "the display's key")
	id := fs.String("run", "", "the run's id")
	tty := fs.Bool("tty", false, "the command gets the terminal's foreground")
	timeout := fs.Duration("timeout", 0, "kill the command after this long")
	if err := fs.Parse(args); err != nil {
		return exitCode(2, nil)
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return exitCode(2, errors.New("run: no command"))
	}
	k, err := keyFlag(*key)
	if err != nil {
		return exitCode(127, err)
	}
	if !ValidRunID(*id) {
		return exitCode(2, fmt.Errorf("bad run id %q", *id))
	}
	if err := unpackEnv(); err != nil {
		return exitCode(127, err)
	}
	prog, err := exec.LookPath(argv[0])
	if err != nil {
		return exitCode(127, fmt.Errorf("%s: command not found in the container", argv[0]))
	}
	c := exec.Command(prog, argv[1:]...)
	c.Args[0] = argv[0]
	c.Env = append(os.Environ(), EnvRunKey+"="+k)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if *tty {
		c.SysProcAttr.Foreground = true
		c.SysProcAttr.Ctty = 0
	}
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	if *tty {
		// The terminal's job control signals go to the command's group.
		signal.Ignore(syscall.SIGTTOU, syscall.SIGTTIN)
	}
	if err := c.Start(); err != nil {
		return exitCode(126, err)
	}
	pgid := c.Process.Pid
	rec := filepath.Join(DisplayDir(k), runsDir, *id)
	if err := paths.WriteFileAtomic(rec, []byte(strconv.Itoa(pgid)+"\n"), 0o600); err != nil {
		// The display stopped between the check and now; its stop scans
		// for EnvRunKey, but this command must not outlive it either.
		unix.Kill(-pgid, unix.SIGKILL)
		c.Wait()
		return exitCode(127, errors.New("the desktop is gone"))
	}
	defer os.Remove(rec)
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	var deadline <-chan time.Time
	if *timeout > 0 {
		t := time.NewTimer(*timeout)
		defer t.Stop()
		deadline = t.C
	}
	for {
		select {
		case s := <-sigs:
			unix.Kill(-pgid, s.(syscall.Signal))
		case <-deadline:
			unix.Kill(-pgid, unix.SIGKILL)
		case err := <-done:
			return exitCode(statusOf(c.ProcessState, err), nil)
		}
	}
}

// unpackEnv sets the variables packed in proto.EnvPacked chunks, which
// docker's env file couldn't carry as lines (package launch), and
// removes the chunks.
func unpackEnv() error {
	var enc strings.Builder
	for i := 0; ; i++ {
		name := proto.EnvPacked + strconv.Itoa(i)
		v, ok := os.LookupEnv(name)
		if !ok {
			break
		}
		enc.WriteString(v)
		os.Unsetenv(name)
	}
	if enc.Len() == 0 {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc.String())
	if err != nil {
		return fmt.Errorf("the packed environment: %w", err)
	}
	for e := range strings.SplitSeq(string(raw), "\x00") {
		name, value, _ := strings.Cut(e, "=")
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("the packed environment: %s: %w", name, err)
		}
	}
	return nil
}

// statusOf is the exit status a shell would report for ps.
func statusOf(ps *os.ProcessState, err error) int {
	if ps == nil {
		return 127
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// signal is `helper signal --key K --run ID SIGNAL`, where SIGNAL is a
// number or a name such as TERM or SIGTERM. A run that already ended is
// not an error.
func (h *cmd) signal(args []string) error {
	fs := h.flags("signal")
	key := fs.String("key", "", "the display's key")
	id := fs.String("run", "", "the run's id")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		return exitCode(2, errors.New("usage: helper signal --key K --run ID SIGNAL"))
	}
	if !ValidKey(*key) || !ValidRunID(*id) {
		return exitCode(2, errors.New("bad key or run id"))
	}
	sig, err := ParseSignal(fs.Arg(0))
	if err != nil {
		return exitCode(2, err)
	}
	pgid, ok := readRun(filepath.Join(DisplayDir(*key), runsDir, *id))
	if !ok {
		return nil
	}
	if err := unix.Kill(-pgid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

// ParseSignal reads a signal number or name (TERM, SIGTERM).
func ParseSignal(s string) (syscall.Signal, error) {
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n < 65 {
		return syscall.Signal(n), nil
	}
	name := strings.ToUpper(strings.TrimPrefix(strings.ToUpper(s), "SIG"))
	if sig := unix.SignalNum("SIG" + name); sig != 0 {
		return sig, nil
	}
	return 0, fmt.Errorf("unknown signal %q", s)
}

// readRun reads a run record's process group.
func readRun(path string) (int, bool) {
	b, err := paths.ReadFileNoFollow(path, 64)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n <= 1 {
		return 0, false
	}
	return n, true
}

// runGroups returns the process groups recorded in dir.
func runGroups(dir string) []int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range ents {
		if g, ok := readRun(filepath.Join(dir, e.Name())); ok {
			out = append(out, g)
		}
	}
	return out
}

// marked returns the pids of processes whose environment holds
// EnvRunKey=key, other than this process, reading procDir (/proc).
func marked(procDir, key string) []int {
	ents, err := os.ReadDir(procDir)
	if err != nil {
		return nil
	}
	want := []byte(EnvRunKey + "=" + key + "\x00")
	self := os.Getpid()
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid <= 1 {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procDir, e.Name(), "environ"))
		if err != nil {
			continue
		}
		if bytes.HasPrefix(b, want) || bytes.Contains(b, append([]byte{0}, want...)) {
			out = append(out, pid)
		}
	}
	return out
}

// endRuns ends the display's commands: SIGTERM to every recorded group
// and every marked process, then SIGKILL to what is left after grace.
func endRuns(key string, grace time.Duration) {
	dir := filepath.Join(DisplayDir(key), runsDir)
	signalAll := func(sig unix.Signal) int {
		n := 0
		for _, g := range runGroups(dir) {
			if unix.Kill(-g, sig) == nil {
				n++
			}
		}
		for _, p := range marked("/proc", key) {
			if unix.Kill(p, sig) == nil {
				n++
			}
		}
		return n
	}
	if signalAll(unix.SIGTERM) == 0 {
		return
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if signalAll(0) == 0 {
			return
		}
	}
	signalAll(unix.SIGKILL)
}
