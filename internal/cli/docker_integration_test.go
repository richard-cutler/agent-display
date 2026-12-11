//go:build integration

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/docker"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helperbin"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// needDocker skips without a Docker daemon on this machine. Inside the
// test container there is none to start containers with, so it skips
// there too, like the Docker tests of the backend and the session.
func needDocker(t *testing.T) {
	t.Helper()
	if testutil.InContainer() {
		t.Skip("starts its own container; run with go test -tags integration on the host")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.OSType}}").Output(); err != nil || strings.TrimSpace(string(out)) != "linux" {
		t.Skipf("docker is not usable: %v", err)
	}
}

// dockerSession starts a real session on the Docker backend, in a
// container of the test's own that is removed at cleanup, and returns
// the binary, the environment and the session's HOME. HOME is the one
// directory the container mounts, so commands that start programs run
// there. The desktop image is built first when it isn't, since the
// first build takes far longer than a session may take to get ready.
func dockerSession(t *testing.T, name string) (string, []string, string) {
	t.Helper()
	needDocker(t)
	// The container needs a static Linux binary for its helper; the one
	// BuildBinary builds may link libc dynamically.
	helper := filepath.Join(t.TempDir(), "agent-display")
	build := exec.Command("go", "build", "-trimpath", "-o", helper, "./cmd/agent-display")
	build.Dir = testutil.ModuleRoot(t)
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	container := fmt.Sprintf("agent-display-itest-%d-%d-cli", os.Getuid(), os.Getpid())
	var home string
	bin, env := realSessionWith(t, name, func(root string) []string {
		home = root
		// Registered before the session's own cleanup, so it runs after
		// the session has stopped.
		t.Cleanup(func() { exec.Command("docker", "rm", "-f", container).Run() })
		dir := filepath.Join(root, "cfg", "agent-display")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := "[session]\nbackend = \"docker\"\nkeep_logs = true\n\n[docker]\ngrace = \"1s\"\n"
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		imageEnv := []string{"PATH=/usr/bin:/bin", "HOME=" + root, "XDG_CONFIG_HOME=" + filepath.Join(root, "cfg")}
		status := exec.Command(testutil.BuildBinary(t), "image", "status", "--json")
		status.Env = imageEnv
		out, err := status.Output()
		var st struct {
			Built *bool  `json:"built"`
			Tag   string `json:"tag"`
		}
		if err != nil || json.Unmarshal(out, &st) != nil {
			t.Fatalf("image status: %v: %s", err, out)
		}
		if st.Built == nil || !*st.Built {
			t.Logf("building the desktop image %s; the first build takes minutes", st.Tag)
			b := exec.Command(testutil.BuildBinary(t), "image", "build")
			b.Env = imageEnv
			if out, err := b.CombinedOutput(); err != nil {
				t.Fatalf("image build: %v\n%s", err, out)
			}
		}
		return []string{helperbin.EnvBinary + "=" + helper, docker.EnvContainer + "=" + container}
	})
	return bin, env, home
}

// TestDockerWaitAskActions runs wait, ask, answer and actions against
// one session on the Docker backend, where the desktop's programs run
// in the container and the session reaches them through the helper:
// the window conditions, settle and change on the container's screen,
// a detached program's exit status, an ask answered by the answer
// command and one that times out, and the action log of all of it.
func TestDockerWaitAskActions(t *testing.T) {
	const name = "dockwait"
	bin, env, home := dockerSession(t, name)
	// cmd names the session on every command but list, which takes no
	// -s.
	cmd := func(args ...string) *exec.Cmd {
		if args[0] != "list" {
			args = append([]string{"-s", name}, args...)
		}
		c := exec.Command(bin, args...)
		c.Env = env
		c.Dir = home
		return c
	}
	// finish waits for a started command and returns its exit status.
	finish := func(c *exec.Cmd, limit time.Duration) int {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		select {
		case err := <-done:
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				return ee.ExitCode()
			}
			if err != nil {
				t.Fatalf("%q: %v", c.Args, err)
			}
			return 0
		case <-time.After(limit):
			c.Process.Kill()
			<-done
			t.Fatalf("%q did not exit within %v", c.Args, limit)
			return -1
		}
	}
	type started struct {
		c        *exec.Cmd
		out, err *bytes.Buffer
	}
	start := func(args ...string) started {
		t.Helper()
		s := started{c: cmd(args...), out: &bytes.Buffer{}, err: &bytes.Buffer{}}
		s.c.Stdout, s.c.Stderr = s.out, s.err
		if err := s.c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.c.Process.Kill() })
		return s
	}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		s := start(args...)
		code := finish(s.c, 3*time.Minute)
		return code, s.out.String(), s.err.String()
	}
	detach := func(argv ...string) int {
		t.Helper()
		code, out, errb := run(append([]string{"run", "--detach", "--"}, argv...)...)
		f := strings.Fields(out)
		if code != 0 || len(f) < 2 || f[0] != "pid" {
			t.Fatalf("run --detach %q: exit %d, %q: %s", argv, code, out, errb)
		}
		pid, err := strconv.Atoi(f[1])
		if err != nil {
			t.Fatal(err)
		}
		return pid
	}

	var info []listEntry
	if code, out, errb := run("list", "--json"); json.Unmarshal([]byte(out), &info) != nil || len(info) != 1 || info[0].Backend != proto.BackendDocker {
		t.Fatalf("list --json: exit %d, %q: %s", code, out, errb)
	}

	// The window conditions, on an xterm in the container.
	term := detach("xterm", "-T", "dock term", "-geometry", "80x24+0+0")
	if code, out, errb := run("wait", "--window", "^dock term$", "--class", `(?i)^xterm\.`, "--active", "--timeout", "60s"); code != 0 || !strings.Contains(out, "dock term") {
		t.Fatalf("wait --window: exit %d, %q: %s", code, out, errb)
	}

	// settle, then change after typing a line into the terminal. A short
	// line in a default xterm changes about 280 pixels, under the
	// default --min-pixels of 500.
	if code, out, errb := run("wait", "--settle", "500ms", "--json", "--timeout", "60s"); code != 0 || !strings.Contains(out, `"quiet_ms"`) {
		t.Fatalf("wait --settle: exit %d, %q: %s", code, out, errb)
	}
	change := start("wait", "--change", "--min-pixels", "100", "--json", "--timeout", "60s")
	time.Sleep(2 * time.Second)
	if code, _, errb := run("type", "echo change\n"); code != 0 {
		t.Fatalf("type: exit %d: %s", code, errb)
	}
	var changed waitChangeJSON
	if code := finish(change.c, 90*time.Second); code != 0 || json.Unmarshal(change.out.Bytes(), &changed) != nil || changed.ChangedPixels < 100 || changed.TimedOut {
		t.Errorf("wait --change after typing: exit %d, %q: %s", code, change.out.String(), change.err.String())
	}

	// The shell in the xterm exits, the window goes, and so does the
	// program the session tracks.
	if code, _, errb := run("type", "exit\n"); code != 0 {
		t.Fatalf("type exit: exit %d: %s", code, errb)
	}
	if code, out, errb := run("wait", "--window", "^dock term$", "--gone", "--timeout", "60s"); code != 0 || out != "" {
		t.Errorf("wait --gone: exit %d, %q: %s", code, out, errb)
	}
	if code, out, errb := run("wait", "--exit", strconv.Itoa(term), "--timeout", "60s"); code != 0 || out != fmt.Sprintf("pid %d exited with status 0\n", term) {
		t.Errorf("wait --exit for the xterm: exit %d, %q: %s", code, out, errb)
	}

	// A detached program's exit status crosses docker exec.
	sh := detach("sh", "-c", "exit 3")
	var exited waitExitJSON
	if code, out, errb := run("wait", "--exit", strconv.Itoa(sh), "--json", "--timeout", "60s"); code != 0 ||
		json.Unmarshal([]byte(out), &exited) != nil || !exited.Exited || exited.ExitCode == nil || *exited.ExitCode != 3 {
		t.Errorf("wait --exit: exit %d, %q: %s", code, out, errb)
	}

	// An ask answered with the answer command, with input refused while
	// it is open.
	asker := start("ask", "--choice", "Approve", "--choice", "Reject", "Approve the deploy?")
	var open proto.Ask
	testutil.Eventually(t, 30*time.Second, 100*time.Millisecond, "the ask in list", func() bool {
		var l []listEntry
		_, out, _ := run("list", "--json")
		if json.Unmarshal([]byte(out), &l) == nil && len(l) == 1 && l[0].Ask != nil {
			open = *l[0].Ask
			return true
		}
		return false
	})
	if open.Message != "Approve the deploy?" || !slices.Equal(open.Choices, []string{"Approve", "Reject"}) {
		t.Errorf("open ask %+v", open)
	}
	if code, _, errb := run("click", "5", "5"); code != proto.ExitHumanActive || !strings.Contains(errb, `waiting for a person to answer "Approve the deploy?"`) {
		t.Errorf("click while asking: exit %d: %s", code, errb)
	}
	if code, out, errb := run("answer", "Approve"); code != 0 || out != "" {
		t.Fatalf("answer: exit %d, %q: %s", code, out, errb)
	}
	if code := finish(asker.c, 30*time.Second); code != 0 || asker.out.String() != "Approve\n" {
		t.Errorf("ask: exit %d, %q: %s", code, asker.out.String(), asker.err.String())
	}

	// An ask nobody answers is withdrawn after its timeout.
	if code, _, errb := run("ask", "--timeout", "2s", "Anyone there?"); code != proto.ExitTimeout || !strings.Contains(errb, "no answer after 2s") {
		t.Errorf("ask --timeout: exit %d: %s", code, errb)
	}

	code, out, errb := run("actions", "--json", "-n", "500")
	if code != 0 {
		t.Fatalf("actions: exit %d: %s", code, errb)
	}
	var entries []proto.Action
	for l := range strings.Lines(out) {
		var e proto.Action
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("actions line %q: %v", l, err)
		}
		entries = append(entries, e)
	}
	checkDockerLog(t, entries, sh, out)
}

// checkDockerLog checks the action log of TestDockerWaitAskActions; sh
// is the pid of the detached `sh -c 'exit 3'` and raw the actions --json
// output.
func checkDockerLog(t *testing.T, entries []proto.Action, sh int, raw string) {
	t.Helper()
	has := func(what string, f func(proto.Action) bool) {
		t.Helper()
		if !slices.ContainsFunc(entries, f) {
			t.Errorf("no %s in the action log:\n%s", what, raw)
		}
	}
	exit := func(e proto.Action, code int) bool { return e.Exit != nil && *e.Exit == code }
	command := func(e proto.Action, cmd string, args ...string) bool {
		if e.Command != cmd {
			return false
		}
		for _, a := range args {
			if !slices.Contains(e.Args, a) {
				return false
			}
		}
		return true
	}
	for _, flag := range []string{"--window", "--gone", "--settle", "--change", "--exit"} {
		has("wait "+flag, func(e proto.Action) bool { return command(e, "wait", flag) && exit(e, 0) })
	}
	has("the answered ask", func(e proto.Action) bool { return command(e, "ask", "Approve the deploy?") && exit(e, 0) })
	has("the timed-out ask", func(e proto.Action) bool {
		return command(e, "ask", "Anyone there?") && exit(e, proto.ExitTimeout)
	})
	has("the answer command", func(e proto.Action) bool { return command(e, "answer", "Approve") && exit(e, 0) })
	has("the refused click", func(e proto.Action) bool { return command(e, "click") && exit(e, proto.ExitHumanActive) })
	has("the answer for the person", func(e proto.Action) bool {
		return e.Event == proto.ActionEventAnswered && e.Source == proto.ActionAgent && e.Detail == "Approve" && e.Who != nil && e.Who.PID == os.Getpid()
	})
	has("the withdrawn ask", func(e proto.Action) bool {
		return e.Event == proto.ActionEventWithdrawn && e.Source == proto.ActionSession && e.Detail == proto.ActionWithdrawnAsker
	})
	has("the detached sh's exit", func(e proto.Action) bool {
		return e.Event == proto.ActionEventExited && e.PID == sh && exit(e, 3)
	})
}
