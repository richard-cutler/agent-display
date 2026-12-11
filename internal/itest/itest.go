// Package itest has helpers for the tagged integration tests (go test
// -tags integration, run in the Docker image by scripts/itest.sh). A
// test that needs a real X server and no session process calls StartX,
// which runs Xtigervnc (and optionally openbox) directly from the test
// with the flags the X11 backend gives it, apart from the clipboard
// limit, blacklist and log settings.
//
// Of this module it imports only testutil, which imports nothing but
// the standard library. backend/x11 imports ctl and rfb, so their tests
// could not start a desktop through a package that imported it.
package itest

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// X is a running Xtigervnc started by StartX.
type X struct {
	// Dir is a private temporary directory holding the files below.
	Dir string
	// Number and Display are the display number and ":<n>".
	Number  int
	Display string
	// XAuthority is the cookie file; VNCSocket the 0600 RFB socket.
	XAuthority string
	VNCSocket  string

	mu     sync.Mutex
	stderr bytes.Buffer
}

// Env returns DISPLAY and XAUTHORITY for programs on this X server.
func (x *X) Env() []string {
	return []string{"DISPLAY=" + x.Display, "XAUTHORITY=" + x.XAuthority}
}

// Log returns what Xtigervnc (and openbox) wrote to stderr so far.
func (x *X) Log() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stderr.String()
}

func (x *X) Write(p []byte) (int, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stderr.Write(p)
}

// Options for StartX.
type Options struct {
	Width, Height int
	// Openbox also starts openbox on the display.
	Openbox bool
}

// StartX starts Xtigervnc on a free display number and waits for its VNC
// socket and X socket. It skips the test when Xtigervnc isn't installed,
// and stops everything when the test ends.
func StartX(t testing.TB, o Options) *X {
	t.Helper()
	const xvnc = "/usr/bin/Xtigervnc"
	if _, err := os.Stat(xvnc); err != nil {
		t.Skipf("no %s (run the integration tests with scripts/itest.sh)", xvnc)
	}
	if o.Width == 0 {
		o.Width, o.Height = 1024, 768
	}
	// Under /tmp, not $TMPDIR: socket paths must fit in 107 bytes.
	dir := testutil.ShortTempDir(t)
	x := &X{Dir: dir, XAuthority: filepath.Join(dir, "Xauthority"), VNCSocket: filepath.Join(dir, "vnc.sock")}
	x.Number = freeDisplay(t)
	x.Display = ":" + strconv.Itoa(x.Number)
	if err := writeXauthority(x.XAuthority, x.Number); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(xvnc, x.Display,
		"-rfbunixpath", x.VNCSocket, "-rfbunixmode", "0600", "-rfbport", "-1",
		"-SecurityTypes", "None", "-nolisten", "tcp", "-auth", x.XAuthority,
		"-geometry", strconv.Itoa(o.Width)+"x"+strconv.Itoa(o.Height), "-depth", "24",
		"-AlwaysShared", "-AcceptSetDesktopSize=1",
		"-SendPrimary=0", "-SetPrimary=0",
		"-FrameRate", "30", "-desktop", "itest")
	cmd.Stderr = x
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	xsock := "/tmp/.X11-unix/X" + strconv.Itoa(x.Number)
	if !testutil.Poll(15*time.Second, 50*time.Millisecond, func() bool {
		_, e1 := os.Lstat(x.VNCSocket)
		_, e2 := os.Lstat(xsock)
		return e1 == nil && e2 == nil
	}) {
		t.Fatalf("Xtigervnc not ready after 15 s:\n%s", x.Log())
	}
	if o.Openbox {
		ob := exec.Command("/usr/bin/openbox")
		ob.Env = append(os.Environ(), x.Env()...)
		ob.Stderr = x
		if err := ob.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ob.Process.Kill()
			ob.Wait()
		})
		// openbox takes the WM selection within a few hundred ms; tests
		// that need EWMH (wmctrl) should poll rather than rely on this.
		time.Sleep(300 * time.Millisecond)
	}
	return x
}

// freeDisplay picks a display number from 200 up with no lock file and
// no socket. Good enough for a container where only tests run.
func freeDisplay(t testing.TB) int {
	n, ok := testutil.FreeDisplay(200+os.Getpid()%300, 1200)
	if !ok {
		t.Fatal("no free display number")
	}
	return n
}

// writeXauthority writes a FamilyWild MIT-MAGIC-COOKIE-1 entry for the
// display, as backend/x11 does.
func writeXauthority(path string, display int) error {
	cookie := make([]byte, 16)
	if _, err := rand.Read(cookie); err != nil {
		return err
	}
	var b []byte
	field := func(s []byte) {
		b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
		b = append(b, s...)
	}
	b = binary.BigEndian.AppendUint16(b, 0xffff)
	field(nil)
	field([]byte(strconv.Itoa(display)))
	field([]byte("MIT-MAGIC-COOKIE-1"))
	field(cookie)
	return os.WriteFile(path, b, 0o600)
}
