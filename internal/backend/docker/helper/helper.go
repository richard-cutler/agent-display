package helper

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Main runs `agent-display helper ARGS` and returns the exit status.
// Messages go to stderr as "agent-display helper: <text>".
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	h := &cmd{ctx: ctx, stdin: stdin, stdout: stdout, stderr: stderr}
	if len(args) == 0 {
		return h.fail(2, errors.New("usage: agent-display helper container|display|run|signal|status|probe|connect|clip-set|open ..."))
	}
	subs := map[string]func([]string) error{
		"container": h.container,
		"display":   h.display,
		"run":       h.run,
		"signal":    h.signal,
		"status":    h.status,
		"probe":     h.probe,
		"connect":   h.connect,
		"clip-set":  h.clipSet,
		"open":      h.open,
	}
	f, ok := subs[args[0]]
	if !ok {
		return h.fail(2, fmt.Errorf("unknown helper command %q", args[0]))
	}
	err := f(args[1:])
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exitError](err); ok {
		if ee.err != nil {
			h.fail(ee.code, ee.err)
		}
		return ee.code
	}
	return h.fail(1, err)
}

// cmd is one helper invocation.
type cmd struct {
	ctx    context.Context
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func (h *cmd) fail(code int, err error) int {
	fmt.Fprintf(h.stderr, "agent-display helper: %v\n", err)
	return code
}

// exitError ends the helper with code, printing err if it is not nil.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func exitCode(code int, err error) error { return &exitError{code: code, err: err} }

// flags returns a flag set for subcommand name that writes errors to
// stderr.
func (h *cmd) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("helper "+name, flag.ContinueOnError)
	fs.SetOutput(h.stderr)
	return fs
}

// keyFlag reads and checks --key.
func keyFlag(k string) (string, error) {
	if !ValidKey(k) {
		return "", fmt.Errorf("bad display key %q", k)
	}
	if _, err := os.Lstat(DisplayDir(k)); err != nil {
		return "", errors.New("the desktop is gone")
	}
	return k, nil
}

// envValue returns key's value in env.
func envValue(env []string, key string) string {
	for _, e := range slices.Backward(env) {
		if k, v, ok := strings.Cut(e, "="); ok && k == key {
			return v
		}
	}
	return ""
}
