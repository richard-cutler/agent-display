package cli

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// attachEvent is one --json line of attach.
type attachEvent struct {
	// Event is "attached", then "ended" (the session stopped) or
	// "detached" (a signal ended attach).
	Event   string         `json:"event"`
	Name    string         `json:"name"`
	PID     int            `json:"pid"`
	CoOwner *proto.CoOwner `json:"co_owner,omitempty"`
	IsOwner bool           `json:"is_owner,omitempty"`
}

// cmdAttach is `attach [--json] [-s NAME]`: hold the session's attach op
// (proto.Attach) until the session stops (exit 0, one line saying so) or
// a signal ends this process (exit 0, detached). While it runs, the
// session stays up and the agent above this process is a co-owner, so
// that agent's commands find the session without --session. It prints
// one line once attached.
func cmdAttach(a *app, args []string) error {
	f := a.flags("attach", "[--json] [-s NAME]")
	f.note = "Runs until the session ends or it gets SIGINT or SIGTERM; leave it in a background shell."
	var name string
	var asJSON bool
	f.session(&name)
	f.BoolVar(&asJSON, "json", false, "print JSON lines")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	c, r, err := proto.Attach(a.ctx, p.ControlSock(s.Name))
	if re, ok := errors.AsType[*proto.RemoteError](err); ok && re.Code == proto.CodeStopping {
		return fmt.Errorf("attach: session %q is stopping", s.Name)
	}
	if err != nil {
		return fmt.Errorf("attach: session %q: %w", s.Name, err)
	}
	defer c.Close()
	ev := attachEvent{Event: "attached", Name: s.Name, PID: os.Getpid(), CoOwner: &r.CoOwner, IsOwner: r.IsOwner}
	who := fence.OneLine(ownerLabel(r.CoOwner.Owner))
	line := fmt.Sprintf("agent-display: attached to session %q as co-owner %s; the session stays up until this process ends", s.Name, who)
	if r.IsOwner {
		line = fmt.Sprintf("agent-display: attached to session %q; %s above this process is its owner already, and the session stays up until this process ends", s.Name, who)
	}
	if err := attachPrint(a, asJSON, ev, line); err != nil {
		return err
	}

	closed := make(chan struct{})
	go func() {
		// The session writes nothing more; the read returns when it
		// closes the connection.
		io.Copy(io.Discard, c)
		close(closed)
	}()
	select {
	case <-closed:
		return attachPrint(a, asJSON, attachEvent{Event: "ended", Name: s.Name, PID: ev.PID},
			fmt.Sprintf("agent-display: session %q ended", s.Name))
	case <-a.ctx.Done():
		c.Close()
		return attachPrint(a, asJSON, attachEvent{Event: "detached", Name: s.Name, PID: ev.PID},
			fmt.Sprintf("agent-display: detached from session %q", s.Name))
	}
}

func attachPrint(a *app, asJSON bool, ev attachEvent, line string) error {
	if asJSON {
		return writeJSON(a.stdout, ev)
	}
	_, err := fmt.Fprintln(a.stdout, line)
	return err
}
