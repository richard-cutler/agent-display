//go:build integration

package ctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// typeInto focuses w and waits for it.
func (d *desk) focusWait(id, title string) {
	d.t.Helper()
	if err := Focus(context.Background(), d.tg, id); err != nil {
		d.t.Fatal(err)
	}
	d.waitFocus(title)
}

// emptyKeycodes counts keycodes with no keysym.
func (d *desk) emptyKeycodes() int {
	d.t.Helper()
	k, err := dialKeymap(context.Background(), d.tg)
	if err != nil {
		d.t.Fatal(err)
	}
	defer k.Close()
	n := 0
	for kc := k.minKC; kc <= k.maxKC; kc++ {
		empty := true
		for _, s := range k.row(kc) {
			empty = empty && s == 0
		}
		if empty {
			n++
		}
	}
	return n
}

// typeConcurrently types a and b at once into one xterm and returns what
// it received.
func typeConcurrently(t *testing.T, title, a, b string) string {
	d := startDesk(t)
	w, out := d.utf8Xterm(title)
	d.focusWait(w.ID, title)
	var wg sync.WaitGroup
	for i, s := range []string{a, b} {
		wg.Go(func() {
			// Start the second while the first is binding.
			time.Sleep(time.Duration(i) * 5 * time.Millisecond)
			if err := Type(context.Background(), d.tg, s); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := Key(context.Background(), d.tg, []string{"Return"}); err != nil {
		t.Fatal(err)
	}
	var got string
	d.waitFor("the typed line", func() bool {
		b, _ := os.ReadFile(out)
		got = string(b)
		return strings.HasSuffix(got, "\n")
	})
	return strings.TrimSuffix(got, "\n")
}

// Two Type calls on one display at the same time would take the same
// spare keycodes and clear each other's bindings, losing characters.
// The input lock makes one run after the other, so both texts arrive
// whole.
func TestConcurrentTypeIntegration(t *testing.T) {
	a, b := strings.Repeat("é", 30), strings.Repeat("ü", 500)
	got := typeConcurrently(t, "conc", a, b)
	if got != a+b && got != b+a {
		t.Errorf("typed é×%d ü×%d (%d characters), want é×30 and ü×500 one after the other", strings.Count(got, "é"), strings.Count(got, "ü"), len([]rune(got)))
	}
}

// TestConcurrentScriptsIntegration types Greek and Cyrillic at once:
// each needs more keycodes than are spare, so each binds in pieces, and
// the pieces of one must not land among the other's.
func TestConcurrentScriptsIntegration(t *testing.T) {
	greek := strings.Repeat("αβγδεζηθικλμνξοπρστυφχψω", 3)
	cyr := strings.Repeat("абвгдежзийклмнопрстуфхцчшщъыьэюя", 2)
	got := typeConcurrently(t, "scripts", greek, cyr)
	if got != greek+cyr && got != cyr+greek {
		t.Errorf("typed %q\nwant the Greek and the Cyrillic one after the other", got)
	}
}

// TestTypeKillChild is not a test: TestTypeKilledIntegration runs the
// test binary with it to have a Type it can SIGKILL.
func TestTypeKillChild(t *testing.T) {
	if os.Getenv("CTL_KILL_CHILD") == "" {
		t.Skip("helper for TestTypeKilledIntegration")
	}
	tg := Target{Name: "child", Display: os.Getenv("DISPLAY"), XAuthority: os.Getenv("XAUTHORITY"), SessionDir: os.Getenv("CTL_SESSION_DIR")}
	if err := Type(context.Background(), tg, os.Getenv("CTL_KILL_TEXT")); err != nil {
		t.Fatal(err)
	}
}

// A Type killed with SIGKILL between bind and unbind leaves its
// keycodes bound. The next Type clears what the dead one left, so the
// spare keycodes never run out and a Type into a GTK entry after two
// kills still delivers every non-ASCII character.
func TestTypeKilledIntegration(t *testing.T) {
	if _, err := os.Stat("/usr/bin/zenity"); err != nil {
		t.Skip("no zenity")
	}
	ctx := context.Background()
	d := startDesk(t)
	empty := d.emptyKeycodes()
	w, _ := d.utf8Xterm("sink")
	d.focusWait(w.ID, "sink")
	bound := filepath.Join(d.tg.SessionDir, BoundFile)
	text := strings.Repeat("αβγδεζηθικλμνξοπρστυφχψωабвгдежзийклмнопрстуфхцчшщъыьэюя", 4)
	for i := range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTypeKillChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), "CTL_KILL_CHILD=1", "CTL_SESSION_DIR="+d.tg.SessionDir, "CTL_KILL_TEXT="+text,
			"DISPLAY="+d.tg.Display, "XAUTHORITY="+d.tg.XAuthority)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Kill only once this child's own record is written and its keys
		// are bound: a record is written just before the keys are bound,
		// and a record of the previous kill is still there (and cleared
		// by this child) when it starts.
		d.waitFor(fmt.Sprintf("bindings of type %d", i+1), func() bool {
			b, err := os.ReadFile(bound)
			if err != nil {
				return false
			}
			var r boundRecord
			return json.Unmarshal(b, &r) == nil && r.Owner.PID == cmd.Process.Pid && d.emptyKeycodes() < empty
		})
		cmd.Process.Signal(syscall.SIGKILL)
		cmd.Wait()
		if _, err := os.Stat(bound); err != nil {
			t.Fatalf("kill %d: the record of its bindings is gone: %v\n%s", i+1, err, out.String())
		}
		// Wait for the input lock to come free (its xdotool dies with
		// it), taking it with a bare flock: LockInput would clear the
		// bindings this test wants to see left behind.
		lf, err := os.OpenFile(filepath.Join(d.tg.SessionDir, InputLockFile), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		lf.Close()
	}
	if n := d.emptyKeycodes(); n >= empty {
		t.Fatalf("the killed types left nothing bound (%d empty keycodes, %d before): the test killed too late", n, empty)
	}
	// The next holder clears the bindings and releases the key a killed
	// xdotool may have left down (which X would repeat into the next
	// window with focus).
	l, err := LockInput(ctx, d.tg, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Unlock()
	if n := d.emptyKeycodes(); n != empty {
		t.Errorf("after the next lock: %d empty keycodes, %d before the kills", n, empty)
	}
	km, err := dialKeymap(ctx, d.tg)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := km.releaseStuck(ctx); err != nil || n != 0 {
		t.Errorf("keys still down after the next lock: %d %v", n, err)
	}
	km.Close()

	z := exec.Command("/usr/bin/zenity", "--entry", "--title=entrytest", "--text=type here")
	z.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + d.dir, "LANG=C.UTF-8", "LC_ALL=C.UTF-8",
		"NO_AT_BRIDGE=1", "GTK_A11Y=none", "GSETTINGS_BACKEND=memory", "DBUS_SESSION_BUS_ADDRESS=disabled:"}, d.x.Env()...)
	var zout, zerr bytes.Buffer
	z.Stdout, z.Stderr = &zout, &zerr
	if err := z.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { z.Process.Kill(); z.Wait() })
	var id string
	d.waitFor("the zenity window", func() bool {
		ws, _ := Windows(ctx, d.tg)
		for _, w := range ws {
			if w.Title == "entrytest" {
				id = w.ID
				return true
			}
		}
		return false
	})
	d.focusWait(id, "entrytest")
	time.Sleep(500 * time.Millisecond)
	want := "abc héllo wörld"
	if err := Type(ctx, d.tg, want); err != nil {
		t.Fatal(err)
	}
	if err := Key(ctx, d.tg, []string{"Return"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- z.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("zenity: %v %s", err, zerr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("zenity did not exit")
	}
	if got := strings.TrimSuffix(zout.String(), "\n"); got != want {
		t.Errorf("zenity got %q, want %q", got, want)
	}
	if n := d.emptyKeycodes(); n != empty {
		t.Errorf("%d empty keycodes after the next type, %d before the kills", n, empty)
	}
	if _, err := os.Stat(bound); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("binding record left: %v", err)
	}
}

// A WM_NAME in COMPOUND_TEXT with no _NET_WM_NAME (xterm -T), which
// wmctrl prints as "N/A", is listed with its real title.
func TestWindowTitlesIntegration(t *testing.T) {
	d := startDesk(t)
	titles := []string{"עברית שלום", "日本語のタイトル", "party 🎉 time", "latin é ü", `quote "q" back\slash`}
	for i, title := range titles {
		cmd := exec.Command("/usr/bin/xterm", "-T", title, "-geometry", fmt.Sprintf("20x5+%d+10", 10+i*30), "-e", "/bin/sleep", "60")
		cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + d.dir, "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}, d.x.Env()...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	}
	check := func(name string, list func() ([]string, error)) {
		var got []string
		d.waitFor(name+" titles", func() bool {
			var err error
			got, err = list()
			return err == nil && len(got) == len(titles)
		})
		for _, want := range titles {
			found := false
			for _, g := range got {
				found = found || g == want
			}
			if !found {
				t.Errorf("%s: no window titled %q in %q", name, want, got)
			}
		}
	}
	titlesOf := func(f func(context.Context, Target) ([]string, error)) func() ([]string, error) {
		return func() ([]string, error) { return f(context.Background(), d.tg) }
	}
	check("wmctrl", titlesOf(func(ctx context.Context, tg Target) ([]string, error) {
		ws, err := Windows(ctx, tg)
		var out []string
		for _, w := range ws {
			out = append(out, w.Title)
		}
		return out, err
	}))
	check("props", titlesOf(func(ctx context.Context, tg Target) ([]string, error) {
		ws, err := windowsByProps(ctx, tg)
		var out []string
		for _, w := range ws {
			out = append(out, w.Title)
		}
		return out, err
	}))
}

// releaseStuck releases a key and a button left down, as a tool killed
// between press and release leaves them.
func TestReleaseStuckIntegration(t *testing.T) {
	ctx := context.Background()
	d := startDesk(t)
	if _, err := Tool(ctx, d.tg, nil, "xdotool", "keydown", "shift", "mousedown", "1"); err != nil {
		t.Fatal(err)
	}
	km, err := dialKeymap(ctx, d.tg)
	if err != nil {
		t.Fatal(err)
	}
	defer km.Close()
	if n, err := km.releaseStuck(ctx); err != nil || n != 2 {
		t.Fatalf("released %d (want the key and the button): %v", n, err)
	}
	if n, err := km.releaseStuck(ctx); err != nil || n != 0 {
		t.Errorf("still down: %d %v", n, err)
	}
}

// An input command whose tool was killed or failed releases what it
// left down before it unlocks, and the session's ReleaseLeftInput
// releases what a SIGKILLed holder left.
func TestUnlockReleasesStuckIntegration(t *testing.T) {
	d := startDesk(t)
	d.tg.SessionDir = t.TempDir()
	down := func() int {
		t.Helper()
		km, err := dialKeymap(context.Background(), d.tg)
		if err != nil {
			t.Fatal(err)
		}
		defer km.Close()
		// releaseStuck counts what was down (and releases it).
		k, err := km.releaseStuck(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	l, err := LockInputWith(context.Background(), d.tg, LockOptions{Command: "key"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithInputLock(context.Background(), l)
	if _, err := Tool(ctx, d.tg, nil, "xdotool", "keydown", "shift", "mousedown", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := Tool(ctx, d.tg, nil, "xdotool", "no-such-command"); err == nil {
		t.Fatal("a bad xdotool command succeeded")
	}
	l.Unlock()
	if n := down(); n != 0 {
		t.Errorf("%d still down after unlock", n)
	}

	// A holder that is gone left its record and a key down.
	if _, err := Tool(context.Background(), d.tg, nil, "xdotool", "keydown", "ctrl"); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(Holder{Identity: proto.Identity{PID: 1 << 30, Start: 1}, Command: "type", Since: time.Now()})
	if err := os.WriteFile(filepath.Join(d.tg.SessionDir, InputLockFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := ReleaseLeftInput(context.Background(), d.tg); !ok || err != nil {
		t.Fatalf("ReleaseLeftInput: %v %v", ok, err)
	}
	if n := down(); n != 0 {
		t.Errorf("%d still down after ReleaseLeftInput", n)
	}
}
