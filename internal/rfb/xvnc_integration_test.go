//go:build integration && linux

package rfb

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/itest"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
	"golang.org/x/sys/unix"
)

// TestXtigervnc checks the installed Xtigervnc against what the X11
// backend relies on: version 1.15 or later, the flags itest.StartX
// passes (-rfbport -1 needs 1.15), a 0600 Unix RFB socket with security
// None, and a full-resolution screenshot through Shoot.
func TestXtigervnc(t *testing.T) {
	const xvnc = "/usr/bin/Xtigervnc"
	bin, err := os.ReadFile(xvnc)
	if err != nil {
		t.Skipf("no %s: %v", xvnc, err)
	}
	// Xtigervnc 1.15 prints nothing for -version, so read the version
	// string compiled into the binary.
	m := regexp.MustCompile(`TigerVNC (\d+)\.(\d+)\.(\d+)`).FindSubmatch(bin)
	if m == nil {
		t.Fatal("no TigerVNC version string in the binary")
	}
	major, _ := strconv.Atoi(string(m[1]))
	minor, _ := strconv.Atoi(string(m[2]))
	if major < 1 || (major == 1 && minor < 15) {
		t.Fatalf("TigerVNC %s.%s, need 1.15 or later", m[1], m[2])
	}
	t.Logf("TigerVNC %s.%s.%s", m[1], m[2], m[3])

	x := itest.StartX(t, itest.Options{Width: 640, Height: 360})
	if fi, err := os.Lstat(x.VNCSocket); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("vnc.sock: %v %v", fi, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := DialSocket(ctx, x.VNCSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := Shoot(ctx, c, ShotOptions{MaxScreenWidth: 3840, MaxScreenHeight: 2160})
	if err != nil {
		t.Fatalf("shot: %v\n%s", err, x.Log())
	}
	if s.Width != 640 || s.Height != 360 || s.Scale() != 1 {
		t.Errorf("shot %dx%d scale %v", s.Width, s.Height, s.Scale())
	}
}

// xvncAlive reports whether Xvnc still serves a screenshot.
func xvncAlive(t *testing.T, sock string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := DialSocket(ctx, sock)
	if err != nil {
		return false
	}
	defer c.Close()
	_, err = Shoot(ctx, c, ShotOptions{MaxScreenWidth: 3840, MaxScreenHeight: 2160})
	return err == nil
}

// SetDesktopSize from a client that never sent SetEncodings with
// ExtendedDesktopSize crashes Xvnc 1.15 when sent to it directly, and
// the bridge keeps it from getting there.
func TestBridgeKeepsCrashingResizeFromXvnc(t *testing.T) {
	// One screen, id 1, at 0,0 and 800x600.
	crash := msg(msgSetDesktopSize, 0, uint16(800), uint16(600), 1, 0, uint32(1), uint16(0), uint16(0), uint16(800), uint16(600), uint32(0))

	// Through the bridge: dropped, and Xvnc lives.
	x := itest.StartX(t, itest.Options{Width: 640, Height: 360})
	vnc, err := net.Dial("unix", x.VNCSocket)
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Bridge(ctx, server, nil, vnc, BridgeOptions{MaxWidth: 3840, MaxHeight: 2160})
	b := browser{t, client}
	b.handshake()
	b.write(crash)
	time.Sleep(500 * time.Millisecond)
	if !xvncAlive(t, x.VNCSocket) {
		t.Fatalf("Xvnc died behind the bridge:\n%s", x.Log())
	}
	// After the client asks for ExtendedDesktopSize, the resize goes
	// through and works.
	b.write(setEncodings(encExtendedDesktopSize))
	b.write(crash)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx2, c2 := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := DialSocket(ctx2, x.VNCSocket)
		if err != nil {
			c2()
			t.Fatalf("Xvnc died after an allowed resize:\n%s", x.Log())
		}
		s, err := Shoot(ctx2, conn, ShotOptions{MaxScreenWidth: 3840, MaxScreenHeight: 2160})
		conn.Close()
		c2()
		if err == nil && s.Width == 800 && s.Height == 600 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not resized: %v %v", s, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	client.Close()

	// Sent straight to vnc.sock (what any program of the user could do),
	// the same message kills Xvnc: the bridge is the only protection.
	sock := startCrashableXvnc(t)
	raw, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rb := browser{t, raw}
	rb.handshake()
	rb.write(crash)
	time.Sleep(time.Second)
	if xvncAlive(t, sock) {
		t.Log("Xvnc survived the crash input sent directly; this Xvnc build may have the bug fixed")
	} else {
		t.Log("Xvnc crashed on SetDesktopSize without ExtendedDesktopSize, as expected when sent directly")
	}
}

// startCrashableXvnc starts an Xvnc that this test expects to crash. It
// runs in a temporary directory the test removes, with RLIMIT_CORE 0 set
// on it before anything can make it crash, so it never leaves a core
// file in the package directory.
func startCrashableXvnc(t *testing.T) string {
	t.Helper()
	dir := testutil.ShortTempDir(t)
	n, ok := testutil.FreeDisplay(600, 700)
	if !ok {
		t.Skip("no free display number")
	}
	sock := filepath.Join(dir, "vnc.sock")
	cmd := exec.Command("/usr/bin/Xtigervnc", fmt.Sprintf(":%d", n), "-rfbunixpath", sock, "-rfbunixmode", "0600", "-rfbport", "-1",
		"-SecurityTypes", "None", "-nolisten", "tcp", "-geometry", "640x360", "-depth", "24", "-AlwaysShared", "-AcceptSetDesktopSize=1")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if err := unix.Prlimit(cmd.Process.Pid, unix.RLIMIT_CORE, &unix.Rlimit{}, nil); err != nil {
		t.Fatalf("RLIMIT_CORE: %v", err)
	}
	if !testutil.Poll(15*time.Second, 50*time.Millisecond, func() bool {
		_, e1 := os.Stat(sock)
		_, e2 := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n))
		return e1 == nil && e2 == nil
	}) {
		t.Fatal("Xvnc did not start")
	}
	return sock
}

// clipFromXvnc connects an RFB client to sock and returns the length of
// the first ServerCutText, or -1 when none came within wait.
func clipFromXvnc(t *testing.T, sock string, started chan<- struct{}, wait time.Duration) int {
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Error(err)
		close(started)
		return -1
	}
	defer c.Close()
	b := browser{t, c}
	b.handshake()
	b.write(setEncodings(encRaw))
	close(started)
	c.SetReadDeadline(time.Now().Add(wait))
	r := bufio.NewReader(c)
	read := func(n int) ([]byte, error) {
		buf := make([]byte, n)
		_, err := io.ReadFull(r, buf)
		return buf, err
	}
	for {
		t0, err := r.ReadByte()
		if err != nil {
			return -1
		}
		switch t0 {
		case 0:
			h, err := read(3)
			if err != nil {
				return -1
			}
			for range int(binary.BigEndian.Uint16(h[1:])) {
				rh, err := read(12)
				if err != nil {
					return -1
				}
				w, hh := int(binary.BigEndian.Uint16(rh[4:])), int(binary.BigEndian.Uint16(rh[6:]))
				if _, err := read(w * hh * 4); err != nil {
					return -1
				}
			}
		case 2:
		case 3:
			h, err := read(7)
			if err != nil {
				return -1
			}
			n := int(binary.BigEndian.Uint32(h[3:]))
			if _, err := read(n); err != nil {
				return -1
			}
			return n
		default:
			return -1
		}
	}
}

// Xvnc fetches the clipboard for a connected viewer. A selection of
// proto.MaxClipText bytes served by xclip reaches the viewer, and the
// desktop's clipboard stays readable.
func TestClipboardLimitThroughXvnc(t *testing.T) {
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("no xclip")
	}
	x := itest.StartX(t, itest.Options{Width: 320, Height: 200})
	env := append(os.Environ(), x.Env()...)
	started := make(chan struct{})
	got := make(chan int, 1)
	go func() { got <- clipFromXvnc(t, x.VNCSocket, started, 10*time.Second) }()
	<-started
	text := strings.Repeat("a", proto.MaxClipText)
	in := exec.Command("xclip", "-selection", "clipboard", "-i")
	in.Env = env
	in.Stdin = strings.NewReader(text)
	if err := in.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Process.Kill(); in.Wait() })
	if n := <-got; n != proto.MaxClipText {
		t.Errorf("the viewer got %d bytes, want %d", n, proto.MaxClipText)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-o")
	out.Env = env
	b, err := out.Output()
	if err != nil || len(b) != proto.MaxClipText {
		t.Errorf("reading the clipboard back: %d bytes, %v", len(b), err)
	}
}
