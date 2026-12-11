// Package testutil has helpers shared by this module's tests.
//
// It imports only the standard library, so any package's tests can use
// it without an import cycle. Starting a real X server is the job of
// package itest.
package testutil

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// ShortTempDir returns a new directory directly under /tmp that is
// removed when the test ends. A Unix socket path must fit in 107 bytes,
// and t.TempDir under a long $TMPDIR, with a long test name, can exceed
// that once a few path elements are added. The path has no symlinks in
// it (on macOS /tmp is one, to /private/tmp), so it compares equal to
// what a program reports as its working directory.
func ShortTempDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "adt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return resolved(t, dir)
}

// TempDir is t.TempDir with the symlinks in its path resolved. On macOS
// $TMPDIR is under /var, a symlink to /private/var, so a test that
// compares a path under t.TempDir with one the code resolved needs this.
func TempDir(t testing.TB) string {
	t.Helper()
	return resolved(t, t.TempDir())
}

func resolved(t testing.TB, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// True and False return the absolute paths of true(1) and false(1),
// which are in /bin on Debian and in /usr/bin on macOS.
func True(t testing.TB) string  { t.Helper(); return lookPath(t, "true") }
func False(t testing.TB) string { t.Helper(); return lookPath(t, "false") }

func lookPath(t testing.TB, name string) string {
	t.Helper()
	for _, dir := range []string{"/bin", "/usr/bin"} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	t.Fatalf("no %s in /bin or /usr/bin", name)
	return ""
}

// Poll calls cond every interval until it returns true or timeout has
// passed, and reports whether it returned true. cond is called at least
// once, and once more after the last sleep.
func Poll(timeout, interval time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(interval)
	}
	return true
}

// Eventually polls cond every interval and fails the test with "timed
// out waiting for <what>" when it is still false after timeout.
func Eventually(t testing.TB, timeout, interval time.Duration, what string, cond func() bool) {
	t.Helper()
	if !Poll(timeout, interval, cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// NeedTools skips the test with "no <path>" when one of the files, given
// as absolute paths, does not exist.
func NeedTools(t testing.TB, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("no %s", p)
		}
	}
}

// InContainer reports whether the tests run in the test container
// (scripts/itest.sh and CI set AGENT_DISPLAY_IN_CONTAINER=1), where
// every tool is expected to be installed.
func InContainer() bool {
	return os.Getenv("AGENT_DISPLAY_IN_CONTAINER") == "1"
}

// RequireTools fails the test when one of the files, given as absolute
// paths, does not exist. It is for tests that already skipped outside
// the test container, where a missing tool is a broken image.
func RequireTools(t testing.TB, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s not installed in the test container", p)
		}
	}
}

// FreeDisplay returns the first X display number n with from <= n < to
// that has neither a lock file nor a socket in /tmp, and false when
// there is none. Nothing reserves the number, so packages whose tests
// run in parallel scan ranges that do not overlap.
func FreeDisplay(from, to int) (int, bool) {
	for n := from; n < to; n++ {
		_, e1 := os.Lstat("/tmp/.X" + strconv.Itoa(n) + "-lock")
		_, e2 := os.Lstat("/tmp/.X11-unix/X" + strconv.Itoa(n))
		if os.IsNotExist(e1) && os.IsNotExist(e2) {
			return n, true
		}
	}
	return 0, false
}

// FreeAddr returns a loopback address, "127.0.0.1:<port>", whose port
// was free a moment ago.
func FreeAddr(t testing.TB) string {
	t.Helper()
	return freeTCP(t).String()
}

// FreePort returns a loopback TCP port that was free a moment ago.
func FreePort(t testing.TB) int {
	t.Helper()
	return freeTCP(t).Port
}

func freeTCP(t testing.TB) *net.TCPAddr {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr)
}

// ModuleRoot returns the directory holding go.mod, found by walking up
// from the working directory, which for a test is its package directory.
func ModuleRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = parent
	}
}

// XDGOpenFixture returns the absolute path of the xdg-open script that
// the npm package "open" 11.0.4 ships, kept in sessenv's testdata.
func XDGOpenFixture(t testing.TB) string {
	t.Helper()
	p := filepath.Join(ModuleRoot(t), "internal", "sessenv", "testdata", "npm-open-11.0.4-xdg-open")
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	return p
}

var built struct {
	once sync.Once
	dir  string
	bin  string
	err  error
	out  []byte
}

// BuildBinary builds cmd/agent-display and returns the path of the
// binary. The build runs once per test binary; later calls return the
// same file, so a test must not change or remove it. The file lives in a
// temporary directory that RemoveBinary deletes, and a package that
// calls BuildBinary calls RemoveBinary from TestMain after m.Run.
func BuildBinary(t testing.TB) string {
	t.Helper()
	root := ModuleRoot(t)
	built.once.Do(func() {
		if built.dir, built.err = os.MkdirTemp("", "agent-display-test-"); built.err != nil {
			return
		}
		built.bin = filepath.Join(built.dir, "agent-display")
		cmd := exec.Command("go", "build", "-o", built.bin, "./cmd/agent-display")
		cmd.Dir = root
		built.out, built.err = cmd.CombinedOutput()
	})
	if built.err != nil {
		t.Fatalf("go build: %v\n%s", built.err, built.out)
	}
	return built.bin
}

// RemoveBinary deletes what BuildBinary built. It does nothing when
// BuildBinary was never called.
func RemoveBinary() {
	if built.dir != "" {
		os.RemoveAll(built.dir)
	}
}
