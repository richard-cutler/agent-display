//go:build integration

package session

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/docker"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helperbin"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// needDocker skips without a Docker daemon on this machine; inside the
// test container there is none to start containers with.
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

// staticBinary builds a static agent-display for the container's helper
// (the test binary has no helper command) and for `image build`.
func staticBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-display")
	cmd := exec.Command("go", "build", "-trimpath", "-o", bin, "./cmd/agent-display")
	cmd.Dir = testutil.ModuleRoot(t)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// A detached run in a Docker session's container gets SIGTERM from
// teardown through the helper while the desktop is still up, and its
// output still reaches the run's log: the local docker exec client is
// left to exit with the command instead of being killed first.
func TestDockerDetachedRunGetsSIGTERM(t *testing.T) {
	needDocker(t)
	bin := staticBinary(t)
	base := testutil.ShortTempDir(t)
	mount := filepath.Join(base, "mnt")
	os.Mkdir(mount, 0o755)
	container := fmt.Sprintf("agent-display-itest-%d-%d-sess", os.Getuid(), os.Getpid())
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", container).Run() })
	cfg := fmt.Sprintf("[session]\nbackend = \"docker\"\nkeep_logs = true\n\n[docker]\nmounts = [%q]\ngrace = \"1s\"\n", mount)
	extra := []string{helperbin.EnvBinary + "=" + bin, docker.EnvContainer + "=" + container}

	// The image takes long to build the first time, longer than a
	// session's ready line may take, so it is built first with the same
	// config directory.
	build := exec.Command(bin, "image", "build")
	build.Env = append(os.Environ(), "XDG_CONFIG_HOME="+filepath.Join(base, "config"))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("image build: %v\n%s", err, out)
	}

	c := startSession(t, childEnv{opts: childOptions{Name: "dock"}, base: base, config: cfg, extraEnv: extra})
	if c.info().Backend != proto.BackendDocker {
		t.Fatalf("backend %q", c.info().Backend)
	}
	marker := filepath.Join(mount, "got-term")
	// On Linux the session also sees the container's processes, which
	// carry its run token, and signals them itself, so the trap ignores
	// a second SIGTERM while it runs.
	script := `trap 'trap "" TERM; if xprop -root >/dev/null 2>&1; then echo up; else echo down; fi > ` + marker + `; echo term-output; exit 0' TERM
echo started > ` + marker + `.started
while :; do sleep 0.1; done`
	var r proto.RunReply
	if err := c.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", script}, Cwd: mount, Env: os.Environ()}, &r); err != nil {
		t.Fatalf("run: %v", err)
	}
	waitUntil(t, "the program to start in the container", 30*time.Second, func() bool {
		_, err := os.Stat(marker + ".started")
		return err == nil
	})
	if err := c.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if code := c.wait(60 * time.Second); code != proto.ExitOK {
		t.Errorf("session exit %d", code)
	}
	b, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(b)) != "up" {
		t.Errorf("the trap wrote %q (%v); want \"up\": SIGTERM must arrive while the desktop runs", b, err)
	}
	logb, err := os.ReadFile(r.Log)
	if err != nil || !strings.Contains(string(logb), "term-output") {
		t.Errorf("the run's log %s has %q (%v); the command's output after SIGTERM was cut off", r.Log, logb, err)
	}
}
