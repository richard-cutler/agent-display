package dashboard

import (
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
)

// Closing the stream that resized the desktop puts the size back.
func TestResizeRestoredOnClose(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	noResizeOp(t, fs, 200*time.Millisecond)
	c.CloseNow()
	// The size the session reported before the first resize.
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
}

// With two resizing streams, only the last one to close restores.
func TestResizeRestoredByLastStream(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()

	c1, r1 := viewer(t, d, "demo", "")
	c2, r2 := viewer(t, d, "demo", "")
	r1.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	r2.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	c1.CloseNow()
	noResizeOp(t, fs, 500*time.Millisecond)
	c2.Close(websocket.StatusNormalClosure, "")
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)

	// A stream that never resized doesn't restore anything.
	c3, _ := viewer(t, d, "demo", "")
	c3.CloseNow()
	noResizeOp(t, fs, 300*time.Millisecond)
}

// A size set by something other than the viewers (the agent) is left
// alone, and so is a desktop already back at its size.
func TestResizeNotRestoredWhenChangedElsewhere(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	fs.mu.Lock()
	fs.liveSize = &[2]int{1024, 768}
	fs.mu.Unlock()
	c.CloseNow()
	noResizeOp(t, fs, 500*time.Millisecond)

	fs.mu.Lock()
	fs.liveSize = nil
	fs.mu.Unlock()
	// The page put the size back itself before closing.
	c, rc = viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	rc.setDesktopSize(fs.info.Width, fs.info.Height)
	waitFakeSize(t, fs, fs.info.Width, fs.info.Height)
	c.CloseNow()
	noResizeOp(t, fs, 500*time.Millisecond)
}

// Sizes below 320x200 (or above max_size) from a viewer never
// reach the desktop; view-only streams can't resize at all.
func TestResizeLimits(t *testing.T) {
	e := newEnv(t)
	e.cfg.Session.MaxSize.W, e.cfg.Session.MaxSize.H = 1920, 1080
	fs := e.newSession("demo")
	d := e.start()
	fs.register()

	c, rc := viewer(t, d, "demo", "")
	for _, z := range [][2]int{{100, 80}, {319, 600}, {800, 199}, {1921, 600}, {800, 1081}} {
		rc.setDesktopSize(z[0], z[1])
	}
	rc.setDesktopSize(320, 200)
	waitFakeSize(t, fs, 320, 200)
	if n := fs.vnc.Count(rfbtest.MsgSetDesktopSize); n != 1 {
		t.Errorf("%d SetDesktopSize reached the desktop, want 1", n)
	}
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)

	vo, vrc := viewer(t, d, "demo", "?view_only=1")
	vrc.setDesktopSize(800, 600)
	vrc.click(1, 1)
	time.Sleep(300 * time.Millisecond)
	if n := fs.vnc.Count(rfbtest.MsgSetDesktopSize); n != 1 {
		t.Errorf("view only resized the desktop (%d messages)", n)
	}
	vo.CloseNow()
	noResizeOp(t, fs, 300*time.Millisecond)
}
