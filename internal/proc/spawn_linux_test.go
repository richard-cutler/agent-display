package proc_test

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
)

// A child started with Pdeathsig from a thread that then exits gets the
// signal at once; one started through StartLocked doesn't.
func TestStartLockedSurvivesThreadExit(t *testing.T) {
	// The runtime never ends the main thread, so a goroutine that lands
	// on it is parked there until the test ends and the next one tried.
	release := make(chan struct{})
	defer close(release)

	start := func(useLocked bool) chan struct{} {
		cmd := exec.Command("sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		for {
			started := make(chan error)
			onMain := make(chan bool)
			// The goroutine locks its thread and returns without
			// unlocking, so the runtime ends that thread.
			go func() {
				runtime.LockOSThread()
				if syscall.Gettid() == os.Getpid() {
					onMain <- true
					<-release
					runtime.UnlockOSThread()
					return
				}
				onMain <- false
				if useLocked {
					started <- proc.StartLocked(cmd)
				} else {
					started <- cmd.Start()
				}
			}()
			if <-onMain {
				continue
			}
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			break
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
		return done
	}

	select {
	case <-start(false):
	case <-time.After(5 * time.Second):
		t.Fatal("PDEATHSIG was not delivered when the forking thread exited")
	}
	select {
	case <-start(true):
		t.Fatal("the child started through StartLocked died with the calling thread")
	case <-time.After(500 * time.Millisecond):
	}
}
