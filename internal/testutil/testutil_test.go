package testutil

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestShortTempDir(t *testing.T) {
	var dir string
	t.Run("in use", func(t *testing.T) {
		dir = ShortTempDir(t)
		// /tmp is a symlink on macOS, and dir has none in it.
		tmp, err := filepath.EvalSymlinks("/tmp")
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(dir) != tmp {
			t.Errorf("%s is not directly under %s", dir, tmp)
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", dir, err)
		}
	})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("%s is still there after the test: %v", dir, err)
	}
}

func TestPoll(t *testing.T) {
	n := 0
	if !Poll(time.Second, time.Millisecond, func() bool { n++; return n == 3 }) || n != 3 {
		t.Errorf("Poll stopped after %d calls", n)
	}
	n = 0
	if Poll(0, time.Millisecond, func() bool { n++; return false }) {
		t.Error("Poll reported true for a condition that never held")
	}
	if n == 0 {
		t.Error("Poll with no time left never called the condition")
	}
}

func TestFreeAddrAndPort(t *testing.T) {
	addr := FreeAddr(t)
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("FreeAddr %q: %v", addr, err)
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 {
		t.Errorf("FreeAddr port %q", port)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(FreePort(t)))
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestFreeDisplay(t *testing.T) {
	if n, ok := FreeDisplay(5, 5); ok {
		t.Errorf("an empty range gave display %d", n)
	}
	n, ok := FreeDisplay(900, 1000)
	if !ok {
		t.Skip("no free display number from 900 to 999")
	}
	if n < 900 || n >= 1000 {
		t.Errorf("display %d is outside the range", n)
	}
}

func TestModuleRootAndFixture(t *testing.T) {
	root := ModuleRoot(t)
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatal(err)
	}
	p := XDGOpenFixture(t)
	if !filepath.IsAbs(p) || !strings.HasPrefix(p, root+"/") {
		t.Errorf("fixture path %q", p)
	}
	b, err := os.ReadFile(p)
	if err != nil || !strings.HasPrefix(string(b), "#!") {
		t.Errorf("the fixture is not a script: %v", err)
	}
}
