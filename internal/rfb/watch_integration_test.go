//go:build integration && linux

package rfb

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/itest"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// maxPointerPixels bounds what one pointer move may change on the
// watched screen. It stays under the CLI's DefaultMinPixels (500), so a
// pointer moved by a click never counts as a change by default.
const maxPointerPixels = 300

// TestWatchXtigervnc: against a real Xtigervnc, the watcher keeps up
// with incremental updates. A pointer move is a small change (Xtigervnc
// draws the pointer into the framebuffer once xdotool moves it, Cursor
// encoding or not), and the root window changing colour is counted
// pixel for pixel.
func TestWatchXtigervnc(t *testing.T) {
	testutil.NeedTools(t, "/usr/bin/Xtigervnc", "/usr/bin/xdotool", "/usr/bin/xsetroot")
	x := itest.StartX(t, itest.Options{Width: 320, Height: 200})
	env := append(os.Environ(), x.Env()...)
	xrun := func(args ...string) {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
	}
	// Without a cursor of its own the root window's pointer is empty
	// and never drawn; openbox sets this one on a session's desktop.
	xrun("xsetroot", "-solid", "black", "-cursor_name", "left_ptr")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := DialSocket(ctx, x.VNCSocket)
	if err != nil {
		t.Fatal(err)
	}
	w, err := Watch(ctx, c, WatchOptions{})
	if err != nil {
		t.Fatalf("%v\n%s", err, x.Log())
	}
	defer w.Close()
	type res struct {
		u   Update
		err error
	}
	updates := make(chan res, 64)
	go func() {
		for {
			u, err := w.Next()
			updates <- res{u, err}
			if err != nil {
				return
			}
		}
	}()
	for _, p := range [][2]string{{"10", "10"}, {"200", "150"}, {"50", "120"}, {"300", "20"}} {
		xrun("xdotool", "mousemove", p[0], p[1])
		time.Sleep(50 * time.Millisecond)
	}
	deadline := time.After(time.Second)
	most := 0
quiet:
	for {
		select {
		case r := <-updates:
			if r.err != nil {
				t.Fatal(r.err)
			}
			most = max(most, r.u.Changed)
		case <-deadline:
			break quiet
		}
	}
	t.Logf("a pointer move changed at most %d pixels", most)
	if most > maxPointerPixels {
		t.Errorf("a pointer move changed %d pixels, over %d", most, maxPointerPixels)
	}
	xrun("xsetroot", "-solid", "white")
	for {
		select {
		case r := <-updates:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.u.Changed <= maxPointerPixels {
				continue
			}
			// All but the pointer's pixels.
			if r.u.Changed < 320*200-maxPointerPixels || r.u.Changed > 320*200 {
				t.Errorf("the root window turning white changed %d pixels, want about %d", r.u.Changed, 320*200)
			}
			return
		case <-time.After(5 * time.Second):
			t.Fatal("no update after xsetroot")
		}
	}
}
