package dashboard

import (
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
)

// An interactive viewer is static until the person clicks, scrolls or
// presses a key: a hover neither reaches the desktop nor marks the human
// active. After a click hovers pass and count, and once human_idle (1 s
// in these tests) passes with no input the viewer is static again.
func TestWSHoverIsStaticUntilInput(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, c)
	pointers := func() int { return fs.vnc.Count(rfbtest.MsgPointerEvent) }
	active := func() bool { return sessionsOf(t, d)["demo"].HumanActive }
	noInput := func(when string) {
		t.Helper()
		select {
		case <-fs.inputs:
			t.Errorf("%s: input reported to the session", when)
		case <-time.After(300 * time.Millisecond):
		}
		if active() {
			t.Errorf("%s: the human is active", when)
		}
	}
	drain := func() {
		for {
			select {
			case <-fs.inputs:
			case <-time.After(100 * time.Millisecond):
				return
			}
		}
	}

	for i := range 20 {
		rc.pointer(i, i)
	}
	rc.frame()
	if n := pointers(); n != 0 {
		t.Errorf("%d hovers reached the desktop before any click", n)
	}
	noInput("hover")

	// A click takes control: it and the hovers after it pass and count.
	rc.click(3, 3)
	for i := range 5 {
		rc.pointer(i, i)
	}
	rc.frame()
	if n := pointers(); n != 7 {
		t.Errorf("%d pointer events after the click, want 7 (press, release, 5 hovers)", n)
	}
	eventually(t, 2*time.Second, "human active after a click", active)

	// Idle again: hovers are dropped once more.
	eventually(t, 5*time.Second, "human idle", func() bool { return !active() })
	drain()
	rc.pointer(9, 9)
	rc.frame()
	if n := pointers(); n != 7 {
		t.Errorf("a hover after going idle reached the desktop (%d pointer events)", n)
	}
	noInput("hover after idle")

	// A wheel step (button 4 down, then up) takes control too.
	rc.pointerMask(1<<3, 9, 9)
	rc.pointerMask(0, 9, 9)
	rc.pointer(10, 10)
	rc.frame()
	if n := pointers(); n != 10 {
		t.Errorf("%d pointer events after the wheel, want 10", n)
	}
	eventually(t, 2*time.Second, "human active after a wheel step", active)

	eventually(t, 5*time.Second, "human idle", func() bool { return !active() })
	drain()
	// So does a key.
	keys := fs.vnc.Count(rfbtest.MsgKeyEvent)
	rc.key(0x61)
	rc.pointer(11, 11)
	rc.frame()
	if n := fs.vnc.Count(rfbtest.MsgKeyEvent); n != keys+1 {
		t.Errorf("the key did not reach the desktop")
	}
	if n := pointers(); n != 11 {
		t.Errorf("%d pointer events after the key, want 11", n)
	}
	eventually(t, 2*time.Second, "human active after a key", active)
}

// A button held past human_idle is still released on the desktop: the
// release that ends a press passes even when the viewer is static.
func TestWSReleaseAfterIdlePasses(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, c)
	active := func() bool { return sessionsOf(t, d)["demo"].HumanActive }
	rc.pointerMask(1, 2, 2)
	rc.frame()
	eventually(t, 2*time.Second, "human active after a press", active)
	eventually(t, 5*time.Second, "human idle with the button held", func() bool { return !active() })
	rc.pointer(4, 4)
	rc.pointer(5, 5)
	rc.frame()
	// The release counts as input, so the hover after it passes too.
	if n := fs.vnc.Count(rfbtest.MsgPointerEvent); n != 3 {
		t.Errorf("%d pointer events, want 3 (press, release, hover)", n)
	}
}
