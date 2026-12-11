package session

import (
	"errors"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// fakeRemote records the signals a run's remote signal gets.
type fakeRemote struct {
	mu   sync.Mutex
	got  []syscall.Signal
	fail bool
}

func (f *fakeRemote) signal(sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, sig)
	if f.fail {
		return errors.New("the container is gone")
	}
	return nil
}

func (f *fakeRemote) signals() []syscall.Signal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

// remoteRun adds a detached run whose local client is a sleep in its own
// process group, as startDetached starts it, with a fake remote signal.
func remoteRun(t *testing.T, s *server, f *fakeRemote) (proc.Identity, chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "1000")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
	})
	p, err := s.sys.Read(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	e := s.addRunLocked(proto.RunInfo{PID: p.PID, Detached: true}, p.Identity, cmd)
	e.remote = f.signal
	s.mu.Unlock()
	return p.Identity, done
}

func exited(done chan struct{}, within time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(within):
		return false
	}
}

// A detached run in the container gets teardown's SIGTERM through its
// remote signal, while its local docker exec client is left to exit with
// the command; SIGKILL goes to both.
func TestSignalAllRemote(t *testing.T) {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	s.disp = &fakeDisplay{done: make(chan struct{})}
	f := &fakeRemote{}
	id, done := remoteRun(t, s, f)

	// The scan finds the client as a descendant of the session.
	s.signalAll([]proc.Identity{id}, syscall.SIGTERM)
	if got := f.signals(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("remote signals %v", got)
	}
	if exited(done, 200*time.Millisecond) {
		t.Fatal("SIGTERM reached the local client")
	}
	s.signalAll([]proc.Identity{id}, syscall.SIGKILL)
	if got := f.signals(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Errorf("remote signals %v", got)
	}
	if !exited(done, 5*time.Second) {
		t.Error("SIGKILL did not end the local client")
	}
}

// When the remote signal fails, the signal goes to the local client, so
// teardown still ends the run.
func TestSignalAllRemoteFails(t *testing.T) {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	s.disp = &fakeDisplay{done: make(chan struct{})}
	f := &fakeRemote{fail: true}
	id, done := remoteRun(t, s, f)
	s.signalAll([]proc.Identity{id}, syscall.SIGTERM)
	if got := f.signals(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Errorf("remote signals %v", got)
	}
	if !exited(done, 5*time.Second) {
		t.Error("the local client is still running after a failed remote signal")
	}
}
