//go:build integration

package cli

// Helpers shared by the integration tests: the built binary, a real
// session with private directories, and a web server that records what
// was asked of it.

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/deps"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// TestMain removes the binary the tests built once they have all run.
func TestMain(m *testing.M) {
	code := m.Run()
	testutil.RemoveBinary()
	os.Exit(code)
}

// realSession starts `agent-display session` with private directories
// and a dashboard port of its own, and returns the binary and the
// environment for further commands. It skips the test when the runtime
// packages are missing.
func realSession(t *testing.T, name string) (string, []string) {
	t.Helper()
	return realSessionWith(t, name, nil)
}

// realSessionWith is realSession with setup run first: it gets the
// private root (HOME) and returns more environment for the session and
// the commands.
func realSessionWith(t *testing.T, name string, setup func(root string) []string) (string, []string) {
	t.Helper()
	if err := deps.Check(); err != nil {
		t.Skipf("runtime packages missing: %v", err)
	}
	bin := testutil.BuildBinary(t)
	root := testutil.ShortTempDir(t)
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + root, "XDG_RUNTIME_DIR=" + filepath.Join(root, "rt"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"), "XDG_CONFIG_HOME=" + filepath.Join(root, "cfg"),
		"AGENT_DISPLAY_LISTEN=" + testutil.FreeAddr(t), "LANG=C.UTF-8"}
	if err := os.Mkdir(filepath.Join(root, "rt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		env = append(env, setup(root)...)
	}
	cmd := exec.Command(bin, "session", "--name", name, "--owner-pid", strconv.Itoa(os.Getpid()))
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	})
	ready := make(chan bool, 1)
	go func() {
		s := bufio.NewScanner(out)
		ok := s.Scan() && strings.Contains(s.Text(), "ready")
		ready <- ok
		for s.Scan() {
		}
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatalf("no ready line; stderr:\n%s", stderr.String())
		}
	case <-time.After(40 * time.Second):
		t.Fatalf("no ready line after 40 s; stderr:\n%s", stderr.String())
	}
	return bin, env
}

// envGet returns the value of k in env, or "".
func envGet(env []string, k string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, k+"="); ok {
			return v
		}
	}
	return ""
}

// hits is a web server on 127.0.0.1 that records the paths asked for.
type hits struct {
	mu    sync.Mutex
	paths map[string]int
	base  string
}

func serveHits(t *testing.T) *hits {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hits{paths: map[string]int{}, base: "http://" + l.Addr().String()}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.paths[r.URL.Path]++
		h.mu.Unlock()
		fmt.Fprintf(w, "<!doctype html><title>open-url %s</title><h1>%s</h1>", r.URL.Path, r.URL.Path)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return h
}

func (h *hits) count(p string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.paths[p]
}

func (h *hits) wait(t *testing.T, p string) {
	t.Helper()
	for deadline := time.Now().Add(40 * time.Second); h.count(p) == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("the session's browser never asked for %s", p)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runLogs counts the session's detached-run logs, one per program the
// session started for `run --detach` or open-url.
func runLogs(t *testing.T, env []string, name string) int {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(envGet(env, "XDG_STATE_HOME"), "agent-display", name, "*.log"))
	return len(m)
}
