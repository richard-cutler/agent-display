//go:build integration

package ctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/itest"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// desk is a real Xtigervnc with openbox for the tests below.
type desk struct {
	t   *testing.T
	x   *itest.X
	tg  Target
	dir string
}

func startDesk(t *testing.T) *desk {
	t.Helper()
	testutil.NeedTools(t, "/usr/bin/openbox", "/usr/bin/xterm", Tools["xdotool"], Tools["wmctrl"], Tools["xclip"], Tools["xprop"], Tools["xwininfo"])
	x := itest.StartX(t, itest.Options{Width: 1024, Height: 768, Openbox: true})
	dir := t.TempDir()
	d := &desk{t: t, x: x, dir: dir, tg: Target{
		Name: "itest", Display: x.Display, XAuthority: x.XAuthority, VNCSocket: x.VNCSocket,
		SessionDir: dir, ShotsDir: filepath.Join(dir, "shots"), MaxWidth: 3840, MaxHeight: 2160,
	}}
	// Wait for openbox to manage windows: wmctrl -m answers once a
	// window manager holds the EWMH properties.
	d.waitFor("a window manager", func() bool {
		_, err := Tool(context.Background(), d.tg, nil, "wmctrl", "-m")
		return err == nil
	})
	return d
}

func (d *desk) waitFor(what string, ok func() bool) {
	d.t.Helper()
	if !testutil.Poll(15*time.Second, 50*time.Millisecond, ok) {
		d.t.Fatalf("no %s after 15 s; X log:\n%s", what, d.x.Log())
	}
}

// xterm starts an xterm whose text, cursor and background are all bg,
// running cat into a file, and waits for its window. It returns the
// window and the file.
func (d *desk) xterm(title, bg, geometry string) (proto.Window, string, *exec.Cmd) {
	d.t.Helper()
	out := filepath.Join(d.dir, strings.ReplaceAll(title, " ", "-")+".txt")
	cmd := exec.Command("/usr/bin/xterm", "-title", title, "-geometry", geometry,
		"-bg", bg, "-fg", bg, "-cr", bg, "-xrm", "XTerm*allowTitleOps: false",
		"-e", "/bin/sh", "-c", `stty -echo; exec cat > "$0"`, out)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + d.dir}, d.x.Env()...)
	cmd.Dir = d.dir
	if err := cmd.Start(); err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	var w proto.Window
	d.waitFor("window "+title, func() bool {
		ws, err := Windows(context.Background(), d.tg)
		if err != nil {
			return false
		}
		for _, x := range ws {
			if x.Title == title && x.Width > 0 {
				w = x
				return true
			}
		}
		return false
	})
	if w.PID != cmd.Process.Pid || w.Class != "xterm.XTerm" {
		d.t.Errorf("window %+v, xterm pid %d", w, cmd.Process.Pid)
	}
	return w, out, cmd
}

func (d *desk) focused() string {
	ws, err := Windows(context.Background(), d.tg)
	if err != nil {
		d.t.Fatal(err)
	}
	for _, w := range ws {
		if w.Focused {
			return w.Title
		}
	}
	return ""
}

func (d *desk) waitFocus(title string) {
	d.t.Helper()
	d.waitFor("focus on "+title, func() bool { return d.focused() == title })
}

func (d *desk) waitFile(path, want string) {
	d.t.Helper()
	var got []byte
	if testutil.Poll(10*time.Second, 50*time.Millisecond, func() bool {
		got, _ = os.ReadFile(path)
		return string(got) == want
	}) {
		return
	}
	d.t.Errorf("%s holds %q, want %q", filepath.Base(path), got, want)
}

func (d *desk) shot(o ShotOptions) (ShotResult, image.Image) {
	d.t.Helper()
	r, err := Shot(context.Background(), d.tg, o)
	if err != nil {
		d.t.Fatal(err)
	}
	b, err := os.ReadFile(r.Path)
	if err != nil {
		d.t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		d.t.Fatal(err)
	}
	if img.Bounds().Dx() != r.Width || img.Bounds().Dy() != r.Height {
		d.t.Fatalf("png %v, result %+v", img.Bounds(), r)
	}
	return r, img
}

func rgb(c color.Color) [3]uint8 {
	r, g, b, _ := c.RGBA()
	return [3]uint8{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)}
}

func TestDesktopIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	blue, green := [3]uint8{0x20, 0x40, 0xc0}, [3]uint8{0x10, 0xd0, 0x30}
	a, aFile, _ := d.xterm("itest one", "#2040c0", "60x20+40+40")
	b, bFile, _ := d.xterm("itest two", "#10d030", "60x20+540+300")
	d.waitFocus("itest two")

	t.Run("geometry and pixels", func(t *testing.T) {
		r, img := d.shot(ShotOptions{})
		if r.Width != 1024 || r.Height != 768 || r.ScreenWidth != 1024 || r.Scale != 1 || filepath.Dir(r.Path) != d.tg.ShotsDir {
			t.Errorf("shot %+v", r)
		}
		for _, c := range []struct {
			w   proto.Window
			col [3]uint8
		}{{a, blue}, {b, green}} {
			w := c.w
			// The window's content fills exactly its rectangle: the
			// corners away from the cursor are its colour, the pixels
			// just outside are the frame.
			in := []image.Point{{w.X + w.Width - 1, w.Y + w.Height - 1}, {w.X, w.Y + w.Height - 1}, {w.X + w.Width - 1, w.Y + w.Height/2}}
			out := []image.Point{{w.X + w.Width, w.Y + w.Height - 1}, {w.X - 1, w.Y + w.Height - 1}, {w.X, w.Y - 1}, {w.X + w.Width - 1, w.Y + w.Height}}
			for _, p := range in {
				if got := rgb(img.At(p.X, p.Y)); got != c.col {
					t.Errorf("%s: pixel %v inside is %v", w.Title, p, got)
				}
			}
			for _, p := range out {
				if got := rgb(img.At(p.X, p.Y)); got == c.col {
					t.Errorf("%s: pixel %v outside is the window's colour; geometry %+v", w.Title, p, w)
				}
			}
		}
	})

	t.Run("fallback matches wmctrl", func(t *testing.T) {
		viaWmctrl, err := Windows(ctx, d.tg)
		if err != nil {
			t.Fatal(err)
		}
		props, err := windowsByProps(ctx, d.tg)
		if err != nil {
			t.Fatal(err)
		}
		if len(props) != len(viaWmctrl) {
			t.Fatalf("wmctrl %+v\nprops %+v", viaWmctrl, props)
		}
		for i := range props {
			w := viaWmctrl[i]
			w.Focused = false
			if props[i] != w {
				t.Errorf("wmctrl %+v\nprops  %+v", w, props[i])
			}
		}
	})

	t.Run("click and type", func(t *testing.T) {
		if err := Click(ctx, d.tg, a.X+a.Width/2, a.Y+a.Height/2, 1, false); err != nil {
			t.Fatal(err)
		}
		d.waitFocus("itest one")
		if err := Type(ctx, d.tg, "hello world"); err != nil {
			t.Fatal(err)
		}
		if err := Key(ctx, d.tg, []string{"Return"}); err != nil {
			t.Fatal(err)
		}
		d.waitFile(aFile, "hello world\n")
	})

	t.Run("focus", func(t *testing.T) {
		if err := Focus(ctx, d.tg, b.ID); err != nil {
			t.Fatal(err)
		}
		d.waitFocus("itest two")
		v, _ := parseHexID(a.ID)
		if err := Focus(ctx, d.tg, fmt.Sprint(v)); err != nil {
			t.Fatal(err)
		}
		d.waitFocus("itest one")
	})

	t.Run("max-width click mapping", func(t *testing.T) {
		r, img := d.shot(ShotOptions{MaxWidth: 400})
		if r.Width != 400 || r.Height != 300 || FormatShot(r) != r.Path+" 400x300 scale=2.56" {
			t.Fatalf("shot %+v %q", r, FormatShot(r))
		}
		// Find the green window in the scaled image and click the middle
		// of it, mapped back with the printed scale.
		x0, y0, x1, y1 := r.Width, r.Height, -1, -1
		for y := range r.Height {
			for x := range r.Width {
				if rgb(img.At(x, y)) == green {
					x0, y0, x1, y1 = min(x0, x), min(y0, y), max(x1, x), max(y1, y)
				}
			}
		}
		if x1 < 0 {
			t.Fatal("green window not in the scaled shot")
		}
		cx, cy := float64(x0+x1)/2*r.Scale, float64(y0+y1)/2*r.Scale
		if int(cx) < b.X || int(cx) >= b.X+b.Width || int(cy) < b.Y || int(cy) >= b.Y+b.Height {
			t.Fatalf("mapped (%v, %v) is outside %+v", cx, cy, b)
		}
		if err := Click(ctx, d.tg, int(cx), int(cy), 1, false); err != nil {
			t.Fatal(err)
		}
		d.waitFocus("itest two")
	})

	t.Run("key", func(t *testing.T) {
		if err := Type(ctx, d.tg, "abc"); err != nil {
			t.Fatal(err)
		}
		if err := Key(ctx, d.tg, []string{"BackSpace", "shift+x", "Return"}); err != nil {
			t.Fatal(err)
		}
		d.waitFile(bFile, "abX\n")
	})

	t.Run("windows output", func(t *testing.T) {
		ws, err := Windows(ctx, d.tg)
		if err != nil {
			t.Fatal(err)
		}
		out := FormatWindows(ws, false)
		if !strings.Contains(out, "| "+a.ID+" ") || !strings.Contains(out, " * xterm.XTerm itest two") {
			t.Errorf("windows:\n%s", out)
		}
	})
}

func TestScrollIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	out := filepath.Join(d.dir, "lines")
	cmd := exec.Command("/usr/bin/xterm", "-title", "scroll", "-geometry", "40x10+10+10", "-xrm", "XTerm*allowTitleOps: false",
		"-e", "/bin/sh", "-c", `seq 1 300; echo ready > "$0"; exec sleep 600`, out)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + d.dir}, d.x.Env()...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	d.waitFile(out, "ready\n")
	var w proto.Window
	d.waitFor("the scroll window", func() bool {
		ws, _ := Windows(ctx, d.tg)
		for _, x := range ws {
			if x.Title == "scroll" {
				w = x
				return true
			}
		}
		return false
	})
	region := func() []byte {
		_, img := d.shot(ShotOptions{Output: filepath.Join(d.dir, "s.png")})
		var b []byte
		for y := w.Y; y < w.Y+w.Height; y++ {
			for x := w.X; x < w.X+w.Width; x++ {
				c := rgb(img.At(x, y))
				b = append(b, c[:]...)
			}
		}
		return b
	}
	// Shots include the pointer (the RFB client asks for no cursor
	// encoding), so it sits where the scrolls put it before the first.
	if err := Move(ctx, d.tg, w.X+w.Width/2, w.Y+w.Height/2); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	before := region()
	if err := Scroll(ctx, d.tg, w.X+w.Width/2, w.Y+w.Height/2, 0, -5); err != nil {
		t.Fatal(err)
	}
	var up []byte
	d.waitFor("the window to scroll up", func() bool { up = region(); return !bytes.Equal(up, before) })
	if err := Scroll(ctx, d.tg, w.X+w.Width/2, w.Y+w.Height/2, 0, 5); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the window to scroll back", func() bool { return bytes.Equal(region(), before) })
}

func TestClipboardIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	if s, err := ClipboardGet(ctx, d.tg); err != nil || s != "" {
		t.Errorf("fresh clipboard: %q %v", s, err)
	}
	text := "copied\ntext with ü and \"quotes\"\n"
	start := time.Now()
	if err := ClipboardServe(ctx, d.tg, text); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("ClipboardServe took %v", time.Since(start))
	}
	if s, err := ClipboardGet(ctx, d.tg); err != nil || s != text {
		t.Errorf("get: %q %v", s, err)
	}
	if ents, _ := os.ReadDir(d.tg.SessionDir); len(ents) != 0 {
		t.Errorf("files left in the session directory: %v", ents)
	}

	// ClipboardSet through a control socket whose clip_set handler calls
	// ClipboardServe, as the session's does.
	sock := filepath.Join(d.x.Dir, "control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		proto.Serve(sctx, l, func(ctx context.Context, req proto.Request) (any, error) {
			if req.Op != proto.OpClipSet {
				return nil, fmt.Errorf("unexpected op %s", req.Op)
			}
			return proto.Empty{}, ClipboardServe(ctx, d.tg, req.Text)
		}, nil)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	cli := d.tg
	cli.ControlSocket = sock
	for _, s := range []string{"through the session", strings.Repeat("big ", 100000), ""} {
		if err := ClipboardSet(ctx, cli, s); err != nil {
			t.Fatalf("set %d bytes: %v", len(s), err)
		}
		if got, err := ClipboardGet(ctx, d.tg); err != nil || got != s {
			t.Errorf("after set of %d bytes: %d bytes, %v", len(s), len(got), err)
		}
	}
}

// utf8Xterm starts an xterm in a UTF-8 locale running cat into a file,
// like desk.xterm, with extra xterm arguments.
func (d *desk) utf8Xterm(title string, extra ...string) (proto.Window, string) {
	d.t.Helper()
	out := filepath.Join(d.dir, strings.ReplaceAll(title, " ", "-")+".txt")
	args := append([]string{"-u8", "-title", title, "-geometry", "80x24+20+20", "-xrm", "XTerm*allowTitleOps: false"}, extra...)
	args = append(args, "-e", "/bin/sh", "-c", `stty -echo; exec cat > "$0"`, out)
	cmd := exec.Command("/usr/bin/xterm", args...)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + d.dir, "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}, d.x.Env()...)
	cmd.Dir = d.dir
	if err := cmd.Start(); err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	var w proto.Window
	d.waitFor("window "+title, func() bool {
		ws, err := Windows(context.Background(), d.tg)
		if err != nil {
			return false
		}
		for _, x := range ws {
			if x.Title == title && x.Width > 0 {
				w = x
				return true
			}
		}
		return false
	})
	return w, out
}

func TestTypeUnicodeIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	w, out := d.utf8Xterm("unicode")
	if err := Focus(ctx, d.tg, w.ID); err != nil {
		t.Fatal(err)
	}
	d.waitFocus("unicode")
	text := "héllo wörld ✓ 日本 €½ ñ"
	if err := Type(ctx, d.tg, text); err != nil {
		t.Fatal(err)
	}
	if err := Key(ctx, d.tg, []string{"Return"}); err != nil {
		t.Fatal(err)
	}
	d.waitFile(out, text+"\n")
}

func TestKeyUnknownIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	err := Key(ctx, d.tg, []string{"NotAKey", "shift"})
	if err == nil || !strings.Contains(err.Error(), `"NotAKey"`) {
		t.Errorf("unknown key: %v", err)
	}
	if err := Key(ctx, d.tg, []string{"shift", "ctrl+a"}); err != nil {
		t.Errorf("known keys: %v", err)
	}
}

func TestFocusMissingIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	d.xterm("present", "#203040", "40x10+10+10")
	err := Focus(ctx, d.tg, "0x7ffffff0")
	var re *proto.RemoteError
	if !errors.As(err, &re) || re.Code != proto.CodeNoWindow || strings.Contains(err.Error(), "\n") {
		t.Errorf("missing window: %#v", err)
	}
}

func TestClassWithSpacesIntegration(t *testing.T) {
	// Chrome with --user-data-dir=DIR names its WM_CLASS instance
	// "google-chrome (DIR)"; xterm -name sets the instance the same way.
	d := startDesk(t)
	w, _ := d.utf8Xterm("spaced title", "-name", "my term (/tmp/x)")
	if w.Class != "my term (/tmp/x).XTerm" || w.Title != "spaced title" {
		t.Errorf("window %+v", w)
	}
	props, err := windowsByProps(context.Background(), d.tg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range props {
		if p.ID == w.ID && (p.Class != w.Class || p.Title != w.Title) {
			t.Errorf("fallback %+v, wmctrl %+v", p, w)
		}
	}
}

func TestTypeMaximumIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("types for about two minutes")
	}
	ctx := context.Background()
	d := startDesk(t)
	w, out := d.utf8Xterm("big")
	if err := Focus(ctx, d.tg, w.ID); err != nil {
		t.Fatal(err)
	}
	d.waitFocus("big")
	// Lines of 63 characters and a newline: a terminal line holds at most
	// 4095 characters in canonical mode.
	line := strings.Repeat("abcdefghi", 7)[:63] + "\n"
	text := strings.Repeat(line, MaxTypeBytes/len(line))
	start := time.Now()
	if err := Type(ctx, d.tg, text); err != nil {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	t.Logf("typed %d bytes in %v", len(text), time.Since(start))
	if len(text) != MaxTypeBytes {
		t.Fatalf("text is %d bytes", len(text))
	}
	d.waitFile(out, text)
}

// TestTypeRestoresKeymapIntegration checks that the keysyms Type binds
// for characters the keymap lacks are cleared again.
func TestTypeRestoresKeymapIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	before, err := dialKeymap(ctx, d.tg)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	w, out := d.utf8Xterm("restore")
	if err := Focus(ctx, d.tg, w.ID); err != nil {
		t.Fatal(err)
	}
	d.waitFocus("restore")
	if err := Type(ctx, d.tg, "€½✓"); err != nil {
		t.Fatal(err)
	}
	if err := Key(ctx, d.tg, []string{"Return"}); err != nil {
		t.Fatal(err)
	}
	d.waitFile(out, "€½✓\n")
	after, err := dialKeymap(ctx, d.tg)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if !slices.Equal(before.syms, after.syms) {
		t.Error("the keymap differs after Type")
	}
}
