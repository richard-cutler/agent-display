//go:build integration

package x11

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func needX(t *testing.T) {
	t.Helper()
	testutil.NeedTools(t, Xvnc, Openbox, "/usr/bin/xdotool", "/usr/bin/wmctrl")
}

func start(t *testing.T, lock string, o backend.StartOptions) *display {
	t.Helper()
	if o.Dir == "" {
		o.Dir = t.TempDir()
	}
	if o.Name == "" {
		o.Name = "itest"
	}
	if o.Width == 0 {
		o.Width, o.Height = 1024, 768
	}
	if o.DisplayBase == 0 {
		o.DisplayBase = 100
	}
	o.AllocLock = lock
	o.Env = os.Environ()
	o.Log = &testLog{t: t}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d, err := New().Start(ctx, o)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { d.Stop(context.Background()) })
	return d.(*display)
}

type testLog struct{ t *testing.T }

func (l *testLog) Write(p []byte) (int, error) {
	l.t.Logf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func tool(t *testing.T, d *display, prog string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(prog, args...)
	cmd.Env = d.Env(os.Environ())
	b, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(b)), err
}

func waitFor(t *testing.T, what string, limit time.Duration, f func() bool) {
	t.Helper()
	testutil.Eventually(t, limit, 50*time.Millisecond, what, f)
}

func TestStartStop(t *testing.T) {
	needX(t)
	lock := filepath.Join(t.TempDir(), "alloc.lock")
	dir := t.TempDir()
	d := start(t, lock, backend.StartOptions{Dir: dir, Width: 1280, Height: 720, Bus: true})
	if ok, err := wmRunning(context.Background(), d.xsock, d.cookie); err != nil || !ok {
		t.Errorf("openbox does not own WM_S0 when Start returns: %v %v", ok, err)
	}
	info := d.Info()
	if info.Number < 100 || info.Display != ":"+itoa(info.Number) {
		t.Errorf("info %+v", info)
	}
	if fi, err := os.Lstat(info.VNCSocket); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("vnc.sock %v %v", fi, err)
	}
	if out, err := tool(t, d, "/usr/bin/xdotool", "getdisplaygeometry"); err != nil || out != "1280 720" {
		t.Errorf("xdotool: %q %v", out, err)
	}
	waitFor(t, "openbox", 10*time.Second, func() bool {
		out, err := tool(t, d, "/usr/bin/wmctrl", "-m")
		return err == nil && strings.Contains(out, "Openbox")
	})
	// dbus-daemon refuses to start for a uid without a passwd entry, as in
	// the test container.
	if _, err := os.Stat(DBusDaemon); err != nil {
		t.Log("no dbus-daemon")
	} else if _, err := user.LookupId(strconv.Itoa(os.Getuid())); err != nil {
		t.Logf("no bus expected: %v", err)
	} else {
		if info.Bus != filepath.Join(dir, "bus") {
			t.Errorf("bus %q", info.Bus)
		}
		if v, _ := sessenv.Get(d.Env(nil), "DBUS_SESSION_BUS_ADDRESS"); v != "unix:path="+info.Bus {
			t.Errorf("DBUS_SESSION_BUS_ADDRESS %q", v)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if w, h, err := d.Size(ctx); err != nil || w != 1280 || h != 720 {
		t.Errorf("Size %d %d %v", w, h, err)
	}
	if err := d.Resize(ctx, 800, 600); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	waitFor(t, "the new size", 5*time.Second, func() bool {
		w, h, err := d.Size(ctx)
		return err == nil && w == 800 && h == 600
	})
	if c, err := d.DialVNC(ctx); err != nil {
		t.Errorf("DialVNC: %v", err)
	} else {
		c.Close()
	}

	lockFile := "/tmp/.X" + itoa(info.Number) + "-lock"
	if err := d.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.Done():
	default:
		t.Error("Done open after Stop")
	}
	if d.Err() != nil {
		t.Errorf("Err %v", d.Err())
	}
	for _, p := range []string{info.XAuthority, info.VNCSocket, filepath.Join(dir, "bus"), lockFile, d.xsock} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind: %v", p, err)
		}
	}
	if pids := d.HelperPIDs(); len(pids) != 0 {
		t.Errorf("helpers still running: %v", pids)
	}
}

func TestXvncDies(t *testing.T) {
	needX(t)
	d := start(t, "", backend.StartOptions{})
	info := d.Info()
	// SIGKILL, so Xvnc leaves its lock file behind for Stop to clean.
	d.xvnc.cmd.Process.Kill()
	select {
	case <-d.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done not closed after Xvnc died")
	}
	if !errors.Is(d.Err(), backend.ErrDisplayDied) {
		t.Errorf("Err %v", d.Err())
	}
	d.Stop(context.Background())
	if !errors.Is(d.Err(), backend.ErrDisplayDied) {
		t.Errorf("Err after Stop %v", d.Err())
	}
	if _, err := os.Lstat("/tmp/.X" + itoa(info.Number) + "-lock"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file left behind: %v", err)
	}
	if pids := d.HelperPIDs(); len(pids) != 0 {
		t.Errorf("helpers still running: %v", pids)
	}
}

func TestOpenboxRestarts(t *testing.T) {
	needX(t)
	d := start(t, "", backend.StartOptions{})
	wmPID := func() int {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.wm.exited() {
			return 0
		}
		return d.wm.pid()
	}
	first := wmPID()
	syscall.Kill(first, syscall.SIGKILL)
	waitFor(t, "a new openbox", 10*time.Second, func() bool { p := wmPID(); return p != 0 && p != first })
	waitFor(t, "openbox managing again", 10*time.Second, func() bool {
		out, err := tool(t, d, "/usr/bin/wmctrl", "-m")
		return err == nil && strings.Contains(out, "Openbox")
	})
	// Three more exits within a minute end the display.
	for range 3 {
		p := wmPID()
		if p == 0 {
			break
		}
		syscall.Kill(p, syscall.SIGKILL)
		waitFor(t, "openbox replaced or the display ended", 10*time.Second, func() bool {
			select {
			case <-d.Done():
				return true
			default:
			}
			q := wmPID()
			return q != 0 && q != p
		})
	}
	select {
	case <-d.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("display still up after 4 openbox exits")
	}
	if err := d.Err(); err == nil || errors.Is(err, backend.ErrDisplayDied) {
		t.Errorf("Err %v", err)
	}
}

// Two displays started at once under one lock get different numbers,
// and a stale lock file at the base is cleaned up and its number used.
func TestAllocationUnderLock(t *testing.T) {
	needX(t)
	lock := filepath.Join(t.TempDir(), "alloc.lock")
	base := 700 + os.Getpid()%200
	a := hostAllocator()
	n, err := a.pick(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	stale := a.lockPath(n)
	if err := os.WriteFile(stale, []byte("      "+itoa(deadPID(t))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(stale) })
	type result struct {
		d   backend.Display
		err error
	}
	ds := make(chan result, 2)
	for range 2 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			d, err := New().Start(ctx, backend.StartOptions{Name: "itest", Dir: t.TempDir(), Width: 640, Height: 480,
				DisplayBase: n, AllocLock: lock, Env: os.Environ(), Log: &testLog{t: t}})
			ds <- result{d, err}
		}()
	}
	var got []int
	for range 2 {
		r := <-ds
		if r.err != nil {
			t.Errorf("Start: %v", r.err)
			continue
		}
		t.Cleanup(func() { r.d.Stop(context.Background()) })
		got = append(got, r.d.Info().Number)
	}
	slices.Sort(got)
	if len(got) != 2 || got[0] != n || got[1] == n {
		t.Errorf("numbers %v, want %d and another", got, n)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// Xvnc doesn't get the host desktop's bus or identity, and the bus
// socket is 0600.
func TestHostVariablesAndBusMode(t *testing.T) {
	needX(t)
	env := append(os.Environ(), "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent/host-bus",
		"XDG_SESSION_TYPE=wayland", "XDG_CURRENT_DESKTOP=Hyprland", "XDG_SESSION_DESKTOP=Hyprland",
		"XDG_MENU_PREFIX=hyprland-", "XDG_BACKEND=wayland")
	d := startEnv(t, env, backend.StartOptions{Bus: true})
	b, err := os.ReadFile("/proc/" + strconv.Itoa(d.xvnc.pid()) + "/environ")
	if err != nil {
		t.Fatal(err)
	}
	for kv := range bytes.SplitSeq(b, []byte{0}) {
		k, _, _ := strings.Cut(string(kv), "=")
		for _, bad := range xvncDropped {
			if k == bad {
				t.Errorf("Xvnc has %s", kv)
			}
		}
	}
	if d.Info().Bus != "" {
		if fi, err := os.Lstat(d.Info().Bus); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("bus socket %v %v", fi, err)
		}
	}
}

// startEnv is start with the helpers' environment.
func startEnv(t *testing.T, env []string, o backend.StartOptions) *display {
	t.Helper()
	o.Dir, o.Name, o.Width, o.Height, o.DisplayBase = t.TempDir(), "itest", 1024, 768, 100
	o.AllocLock = filepath.Join(t.TempDir(), "alloc.lock")
	o.Env = env
	o.Log = &testLog{t: t}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	disp, err := New().Start(ctx, o)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { disp.Stop(context.Background()) })
	return disp.(*display)
}

// Handshakes that fail don't lock other clients of vnc.sock out.
func TestNoBlacklist(t *testing.T) {
	needX(t)
	d := start(t, filepath.Join(t.TempDir(), "alloc.lock"), backend.StartOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for range 6 {
		c, err := d.DialVNC(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(c)
		var ver [12]byte
		io.ReadFull(r, ver[:])
		c.Write([]byte("RFB 003.008\n"))
		n, _ := r.ReadByte()
		io.CopyN(io.Discard, r, int64(n))
		c.Write([]byte{99}) // not an offered security type
		io.Copy(io.Discard, r)
		c.Close()
	}
	c, err := d.DialVNC(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, _, _, err := rfbHandshake(bufio.NewReader(c), c); err != nil {
		t.Fatalf("handshake after failed ones: %v", err)
	}
}

// A 1 MiB clipboard update from a viewer reaches the desktop's
// CLIPBOARD, where xclip reads it back whole.
func TestLargeClientCutText(t *testing.T) {
	needX(t)
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("no xclip")
	}
	d := start(t, filepath.Join(t.TempDir(), "alloc.lock"), backend.StartOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := d.DialVNC(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r := bufio.NewReader(c)
	if _, _, _, err := rfbHandshake(r, c); err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, r)
	text := make([]byte, 1<<20)
	for i := range text {
		text[i] = 'a' + byte(i%26)
	}
	msg := []byte{6, 0, 0, 0}
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(text)))
	if _, err := c.Write(append(msg, text...)); err != nil {
		t.Fatal(err)
	}
	var got []byte
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		tctx, tcancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(tctx, "xclip", "-o", "-selection", "clipboard")
		cmd.Env = d.Env(os.Environ())
		got, _ = cmd.Output()
		tcancel()
		if len(got) == len(text) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !bytes.Equal(got, text) {
		t.Fatalf("xclip read %d bytes, want %d", len(got), len(text))
	}
}
