// Package launch turns "run this command on that session's desktop" into
// the command to start on this machine. With the native X11 backend the
// command runs as given, with the session's environment. With the Docker
// backend it runs inside the session's container through docker exec.
//
// The CLI uses it for everything it starts on a desktop itself
// (foreground run, exec, shell, the X tools behind the input commands),
// and the session process uses it for detached runs, so both backends
// get every command without the callers knowing which one is in use.
package launch

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// Options say how the command is attached to the caller.
type Options struct {
	// Stdin keeps the caller's standard input connected (docker exec -i).
	Stdin bool
	// TTY allocates a terminal for an interactive shell (docker exec -t).
	TTY bool
}

// Cmd is a command ready to start on this machine.
type Cmd struct {
	// Path is the program to start; Args is its full argv, Args[0]
	// included.
	Path string
	Args []string
	// Env is the complete environment for the local process. For the
	// Docker backend it is the caller's own environment, unchanged
	// (docker reads its configuration from it).
	Env []string
	// Files are the local process's descriptors from 3 on
	// (exec.Cmd.ExtraFiles). For the Docker backend, Files[0] holds the
	// command's environment for docker's --env-file. Close them once the
	// process has started.
	Files []*os.File
	// Dir is the local working directory; "" for the Docker backend,
	// where the working directory inside the container is in Args.
	Dir string
	// Signal, when set, sends a signal to the command where it runs. The
	// Docker backend sets it: killing the local docker exec doesn't reach
	// the command in the container, so a caller passing on a signal (or
	// giving up on the command) calls Signal as well. nil means the local
	// process is the command.
	Signal func(sig syscall.Signal) error
}

// Exec returns an unstarted exec.Cmd for c.
func (c Cmd) Exec() *exec.Cmd {
	cmd := exec.Command(c.Path, c.Args[1:]...)
	cmd.Args = c.Args
	cmd.Env, cmd.Dir = c.Env, c.Dir
	cmd.ExtraFiles = c.Files
	return cmd
}

// Close closes c.Files, which the started process has its own copies of.
func (c Cmd) Close() {
	for _, f := range c.Files {
		f.Close()
	}
}

// Local reports whether s's programs run on this machine as given (the
// x11 backend), so that argv[0] is resolved, and the working directory
// checked, against this machine's files.
func Local(s proto.SessionInfo) bool {
	return s.Backend == "" || s.Backend == proto.BackendX11
}

// ErrUnknownBackend is returned for a session whose backend this build
// doesn't know.
var ErrUnknownBackend = errors.New("unknown display backend")

// Command returns how to run argv on s's desktop, with env (already
// built for the session, see sessenv) as the command's environment and
// cwd as its working directory. host is the caller's own environment,
// which the Docker backend passes to the docker CLI. argv[0] must
// already be resolved for the target: a path, or a name the target's
// PATH finds.
func Command(s proto.SessionInfo, argv, env []string, cwd string, host []string, o Options) (Cmd, error) {
	if len(argv) == 0 {
		return Cmd{}, errors.New("launch: empty command")
	}
	switch s.Backend {
	case "", proto.BackendX11:
		return Cmd{Path: argv[0], Args: slices.Clone(argv), Env: env, Dir: cwd}, nil
	case proto.BackendDocker:
		return dockerCommand(s, argv, env, cwd, host, o)
	}
	return Cmd{}, fmt.Errorf("%w %q", ErrUnknownBackend, s.Backend)
}
