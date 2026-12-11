package docker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
)

// UnusableError says why Docker can't run the backend's container, and
// what to do about it.
type UnusableError struct {
	// Reason is what is wrong, Fix the steps that fix it.
	Reason, Fix string
}

func (e *UnusableError) Error() string { return e.Reason + ": " + e.Fix }

// backendHint ends every fix on Linux, where the x11 backend is the
// alternative.
func backendHint() string {
	if runtime.GOOS == "linux" {
		return `, or set session.backend = "x11" in the config`
	}
	return ""
}

var errNoCLI = func() error {
	fix := "install Docker Desktop 4.34 or later, or OrbStack"
	if runtime.GOOS == "linux" {
		fix = "install Docker Engine (https://docs.docker.com/engine/install/)"
	}
	return &UnusableError{Reason: "docker is not installed (no docker in PATH)", Fix: fix + backendHint()}
}()

// server is what preflight learns about the Docker daemon.
type server struct {
	// Runtime is "Docker Desktop", "OrbStack" or "" for another daemon.
	Runtime string
	// Arch is the daemon's architecture as GOARCH spells it.
	Arch string
}

// goarch turns docker's architecture names into GOARCH's.
func goarch(a string) string {
	switch a {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	}
	return a
}

// daemonError turns a failed `docker info` into an UnusableError.
func daemonError(err error) error {
	msg := err.Error()
	if ce, ok := errors.AsType[*cliError](err); ok {
		msg = ce.stderr
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "permission denied"):
		return &UnusableError{Reason: "you may not use the Docker daemon (permission denied on its socket)",
			Fix: "add yourself to the docker group (sudo usermod -aG docker $USER) and log in again" + backendHint()}
	case strings.Contains(low, "cannot connect") || strings.Contains(low, "is the docker daemon running") ||
		strings.Contains(low, "connection refused") || strings.Contains(low, "no such file"):
		fix := "start Docker Desktop or OrbStack"
		if runtime.GOOS == "linux" {
			fix = "start it (sudo systemctl start docker)"
		}
		return &UnusableError{Reason: "the Docker daemon is not running", Fix: fix + backendHint()}
	}
	return &UnusableError{Reason: "docker does not answer (" + strings.TrimSpace(firstLine(msg)) + ")",
		Fix: "check that `docker info` works" + backendHint()}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// preflight checks that the daemon answers and learns its runtime and
// architecture.
func (b *Backend) preflight(ctx context.Context, c *client) (server, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := c.run(ctx, nil, "info", "--format", "{{.OperatingSystem}}|{{.Architecture}}|{{.OSType}}")
	if err != nil {
		return server{}, daemonError(err)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(parts) != 3 {
		return server{}, fmt.Errorf("docker info printed %q", out)
	}
	if parts[2] != "linux" {
		return server{}, &UnusableError{Reason: "the Docker daemon runs " + parts[2] + " containers", Fix: "switch it to Linux containers"}
	}
	s := server{Arch: goarch(parts[1])}
	switch {
	case strings.Contains(parts[0], "Docker Desktop"):
		s.Runtime = "Docker Desktop"
	case strings.Contains(strings.ToLower(parts[0]), "orbstack"):
		s.Runtime = "OrbStack"
	}
	if s.Arch != "amd64" && s.Arch != "arm64" {
		return server{}, &UnusableError{Reason: "the Docker daemon's architecture is " + parts[1], Fix: "use an amd64 or arm64 machine"}
	}
	return s, nil
}

// Check reports whether the docker CLI and daemon can run the backend,
// for `doctor`: a description of the daemon, or an error (an
// *UnusableError for the problems it knows) saying what to fix. It
// doesn't start anything; host networking is checked by the first
// session.
func Check(ctx context.Context, env []string) (string, error) {
	path, err := findDocker(env)
	if err != nil {
		return "", err
	}
	c := &client{path: path, env: env}
	s, err := (&Backend{}).preflight(ctx, c)
	if err != nil {
		return "", err
	}
	what := "Docker daemon"
	if s.Runtime != "" {
		what = s.Runtime
	}
	what += " (" + s.Arch + ")"
	src := defaultImageSource()
	if p, err := paths.FromEnv(envLookup(env), os.Getuid()); err == nil {
		if d, err := ReadDockerfile(p); err == nil {
			src = d.source()
		}
	}
	tag := src.Tag()
	v, found, err := inspectImage(ctx, c, tag)
	switch {
	case err != nil:
		return "", err
	case !found:
		what += "; the desktop image " + tag + " is built by the first session (or `agent-display image build`)"
	default:
		if err := checkVersion(src, v); err != nil {
			return "", err
		}
		what += "; desktop image " + tag
	}
	return what, nil
}

// envLookup is a getenv over env.
func envLookup(env []string) func(string) string {
	return func(k string) string {
		v := ""
		for _, e := range env {
			if val, ok := strings.CutPrefix(e, k+"="); ok {
				v = val
			}
		}
		return v
	}
}

// hostNetworkError is the UnusableError for a container port that
// doesn't reach this machine.
func hostNetworkError(s server, detail string) error {
	switch s.Runtime {
	case "Docker Desktop":
		return &UnusableError{Reason: "Docker Desktop does not forward the container's ports to this machine (" + detail + ")",
			Fix: "turn on Settings > Resources > Network > Enable host networking (Docker Desktop 4.34 or later, signed in), then restart Docker Desktop"}
	case "OrbStack":
		return &UnusableError{Reason: "OrbStack does not forward the container's ports to this machine (" + detail + ")",
			Fix: "update OrbStack and check that `docker run --net=host` containers are reachable on localhost"}
	}
	return &UnusableError{Reason: "the container's ports do not reach this machine through --net=host (" + detail + ")",
		Fix: "use a Docker daemon on this machine that supports host networking" + backendHint()}
}

// probeHostNetwork runs `helper probe` in the container and connects to
// the port it prints from this machine, which works only with host
// networking.
func (b *Backend) probeHostNetwork(ctx context.Context, c *client, s server, container, user, helperPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := c.command(ctx, "exec", "-u", user, container, helperPath, "helper", "probe")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var errb capped
	var sb strings.Builder
	errb.w, errb.n = &sb, 4096
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return err
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		return fmt.Errorf("the host networking probe: %v %s", err, strings.TrimSpace(sb.String()))
	}
	f := strings.Fields(line)
	if len(f) != 2 {
		return fmt.Errorf("the host networking probe printed %q", line)
	}
	port, err := strconv.Atoi(f[0])
	if err != nil {
		return fmt.Errorf("the host networking probe printed %q", line)
	}
	var d net.Dialer
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	var conn net.Conn
	for {
		conn, err = d.DialContext(ctx, "tcp", addr)
		if err == nil || ctx.Err() != nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return hostNetworkError(s, "nothing answers on "+addr)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || strings.TrimSpace(got) != f[1] {
		return hostNetworkError(s, "another program answers on "+addr)
	}
	return nil
}
