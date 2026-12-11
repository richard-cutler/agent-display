package dashboard

import (
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// Input that arrives after the interval while the flush timer is due
// but hasn't run yet is left to that timer, so two messages never go
// out within one interval.
func TestNoteInputLateTimer(t *testing.T) {
	var sent []time.Time
	s := &server{sessions: map[string]*entry{}}
	s.o.inputSent = func(at, _ time.Time) { sent = append(sent, at) }
	s.cfg.Session.HumanIdle.Duration = time.Hour
	e := newEntry(proto.SessionInfo{Name: "demo"})
	s.sessions["demo"] = e
	e.inputSent = time.Now().Add(-2 * proto.InputInterval)
	e.inputTimer = time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() {
		if e.inputTimer != nil {
			e.inputTimer.Stop()
		}
		if e.humanTimer != nil {
			e.humanTimer.Stop()
		}
	})
	s.noteInput("demo", e)
	if len(sent) != 0 {
		t.Errorf("sent %v with the flush timer pending", sent)
	}

	// Without a pending timer, input after the interval goes out at once.
	e.inputTimer.Stop()
	e.inputTimer = nil
	s.noteInput("demo", e)
	if len(sent) != 1 || !sent[0].Equal(e.lastInput) {
		t.Errorf("sent %v, want the input at %v", sent, e.lastInput)
	}
}

// A focus from the windows list is human input: the session hears
// of it at once, even right after other input, and the page shows the
// session as human-active.
func TestFocusIsHumanInput(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	fs.windows = []proto.Window{{ID: "0x1", Title: "Terminal", Class: "xterm", PID: 5, Width: 100, Height: 50}}
	focus := func() {
		t.Helper()
		res, b := do(t, "POST", d.url(proto.PathSessions+"/demo/focus"), `{"id":"0x1"}`, withOrigin(d.origin()), withJSON())
		if res.StatusCode != 200 {
			t.Fatalf("focus: %d %s", res.StatusCode, b)
		}
	}
	for range 2 {
		before := time.Now()
		focus()
		select {
		case in := <-fs.inputs:
			if in[0].Before(before) || in[1].Sub(before) > 500*time.Millisecond {
				t.Errorf("input %v arrived at %v, focus at %v", in[0], in[1], before)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no input message after a focus")
		}
	}
	if s := sessionsOf(t, d)["demo"]; !s.HumanActive {
		t.Error("not human-active after a focus")
	}
	// A refused request (bad id) is not an action.
	for len(fs.inputs) > 0 {
		<-fs.inputs
	}
	res, _ := do(t, "POST", d.url(proto.PathSessions+"/demo/focus"), `{"id":"nope"}`, withOrigin(d.origin()), withJSON())
	if res.StatusCode != 400 {
		t.Errorf("bad id: %d", res.StatusCode)
	}
	select {
	case in := <-fs.inputs:
		t.Errorf("input %v after a refused focus", in)
	case <-time.After(300 * time.Millisecond):
	}
}
