package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/richard-cutler/agent-display/internal/fence"
)

// client runs the docker CLI.
type client struct {
	// path is the docker program; env its environment.
	path string
	env  []string
}

// cliError is a docker command that failed.
type cliError struct {
	args   []string
	code   int
	stderr string
}

func (e *cliError) Error() string {
	msg := strings.TrimSpace(fence.OneLine(e.stderr))
	if msg == "" {
		msg = fmt.Sprintf("exit status %d", e.code)
	}
	return fmt.Sprintf("docker %s: %s", strings.Join(e.args[:min(2, len(e.args))], " "), msg)
}

// exitCodeOf returns the docker command's exit status, or -1.
func exitCodeOf(err error) int {
	if ce, ok := errors.AsType[*cliError](err); ok {
		return ce.code
	}
	return -1
}

// run runs `docker ARGS` with stdin (nil for none) and returns its
// stdout. A failure is a *cliError with stderr.
func (c *client) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.path, args...)
	cmd.Env = c.env
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &capped{w: &errb, n: 16 << 10}
	if err := cmd.Run(); err != nil {
		code := -1
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			code = ee.ExitCode()
		}
		if ctx.Err() != nil {
			return out.Bytes(), fmt.Errorf("docker %s: %w", args[0], ctx.Err())
		}
		if code < 0 {
			return out.Bytes(), fmt.Errorf("docker %s: %w", args[0], err)
		}
		return out.Bytes(), &cliError{args: args, code: code, stderr: errb.String()}
	}
	return out.Bytes(), nil
}

// command returns an unstarted `docker ARGS`.
func (c *client) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.path, args...)
	cmd.Env = c.env
	return cmd
}

// capped keeps the first n bytes written and reports full writes.
type capped struct {
	w io.Writer
	n int
}

func (c *capped) Write(p []byte) (int, error) {
	if c.n > 0 {
		k := min(len(p), c.n)
		c.w.Write(p[:k])
		c.n -= k
	}
	return len(p), nil
}

// findDocker finds the docker CLI in the PATH of env.
func findDocker(env []string) (string, error) {
	path := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path = v
		}
	}
	for d := range strings.SplitSeq(path, ":") {
		if d == "" || d[0] != '/' {
			continue
		}
		p := d + "/docker"
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", errNoCLI
}
