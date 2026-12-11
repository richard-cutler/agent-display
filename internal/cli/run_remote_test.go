package cli

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A foreground command that runs elsewhere gets each caught signal
// through its remote signal; the local client keeps running until the
// command ends, and its status is the exit status.
func TestForwardSignals(t *testing.T) {
	cmd := exec.Command("sleep", "1000")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []syscall.Signal
	remote := func(sig syscall.Signal) error {
		mu.Lock()
		got = append(got, sig)
		n := len(got)
		mu.Unlock()
		// The command in the container exits on the second signal, and
		// the docker exec client with it.
		if n == 2 {
			cmd.Process.Signal(syscall.SIGTERM)
		}
		return nil
	}
	sigs := make(chan os.Signal, 2)
	sigs <- syscall.SIGINT
	sigs <- syscall.SIGHUP
	code := forwardSignals(cmd, sigs, remote, io.Discard)
	if code != 128+int(syscall.SIGTERM) {
		t.Errorf("exit status %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != syscall.SIGINT || got[1] != syscall.SIGHUP {
		t.Errorf("remote signals %v", got)
	}
}

// When the remote signal fails, the signal goes to the local client.
func TestForwardSignalsFallback(t *testing.T) {
	cmd := exec.Command("sleep", "1000")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sigs := make(chan os.Signal, 1)
	sigs <- syscall.SIGTERM
	var stderr strings.Builder
	done := make(chan int, 1)
	go func() {
		done <- forwardSignals(cmd, sigs, func(syscall.Signal) error { return errors.New("no container") }, &stderr)
	}()
	select {
	case code := <-done:
		if code != 128+int(syscall.SIGTERM) {
			t.Errorf("exit status %d", code)
		}
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("the local client still runs")
	}
	if !strings.Contains(stderr.String(), "no container") {
		t.Errorf("stderr %q", stderr.String())
	}
}
