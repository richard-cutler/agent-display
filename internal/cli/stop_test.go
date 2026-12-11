package cli

import (
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

func TestStop(t *testing.T) {
	e := newTestEnv(t)
	s := e.session("demo")
	asked := useSession(t, s, nil)
	var polls atomic.Int32
	swap(t, &processAlive, func(id proto.Identity) bool {
		if id != s.ID() {
			t.Errorf("polled %v", id)
		}
		return polls.Add(1) < 3
	})
	swap(t, &stopPoll, time.Millisecond)
	fake := e.serve(t, "demo", okHandler)
	a, out, errb := e.app()
	if code := a.main([]string{"stop", "demo"}); code != 0 {
		t.Fatalf("exit %d (%s)", code, errb)
	}
	if out.String() != "session \"demo\" stopped\n" || (*asked)[0] != "demo" {
		t.Errorf("%q %q", out, *asked)
	}
	if r := fake.requests(); len(r) != 1 || r[0].Op != proto.OpStop {
		t.Errorf("requests %+v", r)
	}
	a, _, _ = e.app()
	if code := a.main([]string{"stop", "demo", "-s", "other"}); code != proto.ExitUsage {
		t.Errorf("disagreeing names: %d", code)
	}
	a, _, _ = e.app()
	if code := a.main([]string{"stop", "a", "b"}); code != proto.ExitUsage {
		t.Errorf("two names: %d", code)
	}
}

func TestStopWaitCoversTeardown(t *testing.T) {
	// About 22 s: 5 s for programs after SIGTERM, 2 s more, then 5 s
	// each for openbox, Xvnc and the bus.
	if stopWait < 25*time.Second {
		t.Errorf("stopWait %v is under a worst-case teardown", stopWait)
	}
}

func TestStopTimeoutAndGone(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	swap(t, &stopWait, 20*time.Millisecond)
	swap(t, &stopPoll, time.Millisecond)
	swap(t, &processAlive, func(proto.Identity) bool { return true })
	e.serve(t, "demo", okHandler)
	a, _, errb := e.app()
	if code := a.main([]string{"stop"}); code != proto.ExitFailure || !strings.Contains(errb.String(), "still running") {
		t.Errorf("timeout: %d %s", code, errb)
	}

	// The session exited before the stop request: no socket, no process.
	e2 := newTestEnv(t)
	useSession(t, e2.session("gone"), nil)
	swap(t, &processAlive, func(proto.Identity) bool { return false })
	a, out, errb := e2.app()
	if code := a.main([]string{"stop", "gone"}); code != 0 || !strings.Contains(out.String(), "stopped") {
		t.Errorf("gone: %d %q %s", code, out, errb)
	}
	// Alive but not answering: SIGTERM to the verified pid, then the
	// same wait.
	var alive atomic.Bool
	alive.Store(true)
	swap(t, &processAlive, func(proto.Identity) bool { return alive.Load() })
	var signalled []proto.Identity
	swap(t, &signalSession, func(id proto.Identity, sig syscall.Signal) error {
		if sig != syscall.SIGTERM {
			t.Errorf("signal %v", sig)
		}
		signalled = append(signalled, id)
		alive.Store(false)
		return nil
	})
	a, out, errb = e2.app()
	if code := a.main([]string{"stop", "gone"}); code != 0 || !strings.Contains(errb.String(), "sent SIGTERM to pid 4242") ||
		len(signalled) != 1 || signalled[0] != e2.session("gone").ID() || !strings.Contains(out.String(), "stopped") {
		t.Errorf("no answer: %d %q %q %v", code, out, errb, signalled)
	}
	// Not answering, and the signal fails too.
	alive.Store(true)
	swap(t, &signalSession, func(proto.Identity, syscall.Signal) error { return syscall.EPERM })
	a, _, _ = e2.app()
	if code := a.main([]string{"stop", "gone"}); code != proto.ExitFailure {
		t.Errorf("no answer, no signal: %d", code)
	}
	useSession(t, proto.SessionInfo{}, &resolve.LookupError{Reason: "none"})
	a, _, _ = e2.app()
	if code := a.main([]string{"stop"}); code != proto.ExitNoSession {
		t.Errorf("lookup: %d", code)
	}
}

func TestStopStartingSession(t *testing.T) {
	// A starting session (no control socket yet) is stopped with SIGTERM
	// and no wait for ready.
	e := newTestEnv(t)
	swap(t, &readyWait, time.Hour)
	swap(t, &stopPoll, time.Millisecond)
	s := e.session("demo")
	s.State, s.Display = proto.StateStarting, ""
	s = liveSession(t, e, s)
	var alive atomic.Bool
	alive.Store(true)
	swap(t, &processAlive, func(proto.Identity) bool { return alive.Load() })
	swap(t, &signalSession, func(id proto.Identity, sig syscall.Signal) error {
		if id != s.ID() || sig != syscall.SIGTERM {
			t.Errorf("signal %v to %v", sig, id)
		}
		alive.Store(false)
		return nil
	})
	a, out, errb := e.app()
	if code := a.main([]string{"stop", "demo"}); code != 0 || !strings.Contains(out.String(), "stopped") {
		t.Errorf("%d %q %q", code, out, errb)
	}
}

func TestSignalSessionChecksStart(t *testing.T) {
	self, err := proc.Self()
	if err != nil {
		t.Fatal(err)
	}
	// The right pid with the wrong start time is a reused pid: no signal.
	if err := signalSession(proto.Identity{PID: self.PID, Start: self.Start + 1}, syscall.SIGTERM); err == nil {
		t.Fatal("signalled a pid whose start time differs")
	}
	// Signal 0 checks the path without killing anything.
	if err := signalSession(self, 0); err != nil {
		t.Errorf("signal 0 to self: %v", err)
	}
}
