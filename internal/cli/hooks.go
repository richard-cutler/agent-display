package cli

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/richard-cutler/agent-display/internal/deps"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// How the commands reach sessions, processes and exec. They are
// variables so tests can replace them without a real session, /proc
// walk or exec.
var (
	// findSession is a.lookupReady: the session, once it is past starting.
	findSession = func(a *app, name string) (proto.SessionInfo, error) { return a.lookupReady(name) }
	// findAnySession is a.lookup, in any state, for stop.
	findAnySession = func(a *app, name string) (proto.SessionInfo, error) { return a.lookup(name) }
	// liveSessions is resolve.Live on the host's /proc.
	liveSessions = func(p paths.Paths) ([]proto.SessionInfo, error) { return resolve.Live(proc.Host, p) }
	// processAlive reports whether a process is still running.
	processAlive = func(id proto.Identity) bool { return proc.Alive(proc.Host, id) }
	// selfIdentity is the calling process's pid and start time.
	selfIdentity = func() (proto.Identity, error) {
		id, err := proc.Self()
		if err != nil {
			return proto.Identity{PID: os.Getpid()}, err
		}
		return id, nil
	}
	// execve replaces the process image.
	execve = syscall.Exec
	// chdir changes the working directory before execve.
	chdir = os.Chdir
	// terminal reports whether r is a terminal, for shell.
	terminal = func(r io.Reader) bool {
		f, ok := r.(*os.File)
		return ok && isTerminal(f.Fd())
	}
	// checkDeps is deps.Check, run by `session` before it starts anything.
	checkDeps = deps.Check
	// openBrowser runs xdg-open with the caller's environment.
	openBrowser = func(ctx context.Context, env []string, url string) error {
		cmd := exec.CommandContext(ctx, "xdg-open", url)
		cmd.Env = env
		return cmd.Run()
	}
)
