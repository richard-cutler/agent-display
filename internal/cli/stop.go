package cli

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// Waiting for a stopped session's process to exit. A teardown can take
// about 22 s in the worst case: 5 s for programs to exit after SIGTERM,
// 2 s more for the rest, then up to 5 s each for openbox, Xvnc and the
// bus.
var (
	stopWait = 30 * time.Second
	stopPoll = 100 * time.Millisecond
)

// cmdStop is `stop [NAME]` (NAME or -s; without either, the usual
// lookup): send op stop to the session and wait until its process has
// exited (up to stopWait). When the control socket doesn't answer (the
// session is still starting, or wedged), it sends SIGTERM to the session
// process instead, after checking its pid and start time.
func cmdStop(a *app, args []string) error {
	f := a.flags("stop", "[NAME] [-s NAME]")
	var name string
	f.session(&name)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 1); err != nil {
		return err
	}
	if len(pos) == 1 {
		if name != "" && name != pos[0] {
			return usageErrorf("stop: NAME %q and --session %q disagree", pos[0], name)
		}
		name = pos[0]
	}
	s, err := findAnySession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	callErr := proto.Call(a.ctx, p.ControlSock(s.Name), proto.Request{Op: proto.OpStop}, nil)
	var re *proto.RemoteError
	switch {
	case callErr == nil:
	case errors.As(callErr, &re) && re.Code == proto.CodeStopping:
	case !processAlive(s.ID()):
		// It ended between the lookup and the call.
	case errors.Is(callErr, context.Canceled):
		return callErr
	default:
		if err := signalSession(s.ID(), syscall.SIGTERM); err != nil {
			if errors.Is(err, proc.ErrGone) {
				break
			}
			return fmt.Errorf("stop %q: the control socket failed (%v), and so did SIGTERM: %w", s.Name, callErr, err)
		}
		fmt.Fprintf(a.stderr, "agent-display: stop %q: the control socket failed (%v); sent SIGTERM to pid %d\n", s.Name, callErr, s.PID)
	}
	if err := waitGone(a.ctx, s.ID()); err != nil {
		return fmt.Errorf("session %q (pid %d) %w", s.Name, s.PID, err)
	}
	_, err = fmt.Fprintf(a.stdout, "session %q stopped\n", s.Name)
	return err
}

// signalSession sends sig to the process id names, through a handle
// (proc.OpenPidfd) opened and then checked against id.Start, so a reused
// pid is never signalled (on macOS see proc.Pidfd.Signal for the small
// window that remains). It returns an error wrapping proc.ErrGone when
// id has exited.
var signalSession = func(id proto.Identity, sig syscall.Signal) error {
	fd, err := proc.OpenPidfd(id)
	if err != nil {
		return err
	}
	defer fd.Close()
	if !proc.Alive(proc.Host, id) {
		return fmt.Errorf("pid %d with start %d: %w", id.PID, id.Start, proc.ErrGone)
	}
	return fd.Signal(sig)
}

// waitGone polls until id's process has exited, up to stopWait.
func waitGone(ctx context.Context, id proto.Identity) error {
	deadline := time.Now().Add(stopWait)
	for processAlive(id) {
		if time.Now().After(deadline) {
			return fmt.Errorf("is still running %v after the stop request", stopWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(stopPoll):
		}
	}
	return nil
}
