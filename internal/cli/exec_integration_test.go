//go:build integration

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// cli runs the binary with env and stdin and returns its exit status,
// stdout and stderr.
func cli(t *testing.T, bin string, env []string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("%q: %v", args, err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), errb.String()
}

// exec connects stdin, stdout and stderr, passes -e, and exits with the
// command's status or 127/126 when it can't run.
func TestExecStdioAndStatus(t *testing.T) {
	bin, env := realSession(t, "execio")
	code, out, errb := cli(t, bin, env, "hello\n", "-s", "execio", "exec", "-e", "FOO=bar", "--",
		"sh", "-c", `read x; echo "out:$x:$FOO:$DISPLAY"; echo err >&2; exit 7`)
	if code != 7 || !strings.HasPrefix(out, "out:hello:bar::") || strings.TrimSpace(errb) != "err" {
		t.Errorf("exit %d stdout %q stderr %q", code, out, errb)
	}
	if code, _, errb := cli(t, bin, env, "", "-s", "execio", "exec", "--", "no-such-program-here"); code != proto.ExitNotFound {
		t.Errorf("missing program: exit %d (%s)", code, errb)
	}
	if code, _, errb := cli(t, bin, env, "", "-s", "execio", "exec", "--", "/etc/hostname"); code != proto.ExitNotExecutable {
		t.Errorf("not executable: exit %d (%s)", code, errb)
	}
	// An X client reaches the session's X server.
	if code, out, errb := cli(t, bin, env, "", "-s", "execio", "exec", "--", "xdotool", "getdisplaygeometry"); code != 0 || strings.TrimSpace(out) == "" {
		t.Errorf("xdotool: exit %d %q (%s)", code, out, errb)
	}

	// exec registers like foreground run, so stop ends it.
	secs := strconv.Itoa(6000 + os.Getpid()%1000)
	long := exec.Command(bin, "-s", "execio", "exec", "--", "sleep", secs)
	long.Env = env
	if err := long.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { long.Wait(); close(done) }()
	t.Cleanup(func() { long.Process.Kill(); <-done })
	// Once the command runs (exec replaced itself with it), it has
	// registered.
	testutil.Eventually(t, 10*time.Second, 50*time.Millisecond, "the exec's command to start", func() bool {
		return len(marked("execio", []string{"sleep", secs})) == 1
	})
	if code, _, errb := cli(t, bin, env, "", "stop", "execio"); code != 0 {
		t.Fatalf("stop: exit %d (%s)", code, errb)
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Error("the exec outlived the session")
	}
}

// shell runs an interactive shell on a terminal with the session's
// environment, and refuses without one.
func TestShellOnTerminal(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("no script(1) to give the shell a terminal")
	}
	bin, env := realSession(t, "shellpty")
	env = append(env, "SHELL=/bin/sh")
	if code, _, errb := cli(t, bin, env, "", "-s", "shellpty", "shell"); code != proto.ExitUsage || !strings.Contains(errb, "not a terminal") {
		t.Errorf("no terminal: exit %d (%s)", code, errb)
	}
	cmd := exec.Command(script, "-qec", bin+" -s shellpty shell", "/dev/null")
	cmd.Env = env
	cmd.Stdin = strings.NewReader("tty >/dev/null && echo TTY-OK \"$DISPLAY\"\nexit 5\n")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Run()
	if code := cmd.ProcessState.ExitCode(); code != 5 || !strings.Contains(out.String(), "TTY-OK :") {
		t.Errorf("exit %d, output %q", code, out.String())
	}
}

// findChromium returns Playwright's newest Chromium, or a Chromium on
// PATH, or "".
func findChromium() string {
	if home, err := os.UserHomeDir(); err == nil {
		m, _ := filepath.Glob(filepath.Join(home, ".cache/ms-playwright/chromium-*/chrome-linux*/chrome"))
		slices.Sort(m)
		if len(m) > 0 {
			return m[len(m)-1]
		}
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// browser starts a real Chromium reachable through the printed
// endpoint, puts it in the environment of exec, reuses it, and the
// session's stop ends it.
func TestBrowserChromium(t *testing.T) {
	chromium := findChromium()
	if chromium == "" {
		if testutil.InContainer() {
			t.Fatal("no Chromium in the test container")
		}
		t.Skip("no Chromium: neither Playwright's nor one on PATH")
	}
	bin, env := realSessionWith(t, "cdp", func(root string) []string {
		dir := filepath.Join(root, "cfg", "agent-display")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[session]\ncdp_browser = "+strconv.Quote(chromium)+"\n"), 0o600)
		return nil
	})
	args := []string{"-s", "cdp", "browser", "--json", "--", "--disable-gpu"}
	if os.Getuid() == 0 || testutil.InContainer() {
		// The test container has no usable Chromium sandbox.
		args = append(args, "--no-sandbox")
	}
	code, out, errb := cli(t, bin, env, "", append(args, "about:blank")...)
	if code != 0 {
		logs, _ := filepath.Glob(filepath.Join(envGet(env, "XDG_STATE_HOME"), "agent-display", "cdp", "*.log"))
		var out []byte
		for _, l := range logs {
			b, _ := os.ReadFile(l)
			out = append(out, b...)
		}
		t.Fatalf("browser: exit %d (%s)\nbrowser output:\n%s", code, errb, out)
	}
	var r proto.BrowserReply
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.URL == "" || r.PID == 0 || r.Reused {
		t.Fatalf("reply %q: %v", out, err)
	}
	if !strings.HasPrefix(r.URL, "ws://127.0.0.1:") || r.Port < 9222 {
		t.Errorf("endpoint %+v", r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := cdp.Call(ctx, cdp.Info{URL: r.URL, Token: r.Token}, "Target.getTargets", nil)
	if err != nil {
		t.Fatalf("Target.getTargets over %s: %v", r.URL, err)
	}
	if !strings.Contains(string(res), `"type":"page"`) {
		t.Errorf("no page target: %s", res)
	}

	code, out, errb = cli(t, bin, env, "", "-s", "cdp", "exec", "--", "sh", "-c", `echo "$AGENT_DISPLAY_CDP_URL"`)
	if code != 0 || strings.TrimSpace(out) != r.URL {
		t.Errorf("AGENT_DISPLAY_CDP_URL in exec: %q (exit %d, %s)", out, code, errb)
	}
	code, out, errb = cli(t, bin, env, "", "-s", "cdp", "browser")
	if code != 0 || strings.TrimSpace(out) != r.URL || strings.Contains(errb, "started") {
		t.Errorf("second browser: exit %d %q (%s)", code, out, errb)
	}

	if code, _, errb := cli(t, bin, env, "", "stop", "cdp"); code != 0 {
		t.Fatalf("stop: exit %d (%s)", code, errb)
	}
	testutil.Eventually(t, 15*time.Second, 100*time.Millisecond, "the browser to exit with the session", func() bool {
		return syscall.Kill(r.PID, 0) != nil
	})
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(r.Port)), time.Second); err == nil {
		c.Close()
		t.Error("the CDP port still answers after the session ended")
	}
}
