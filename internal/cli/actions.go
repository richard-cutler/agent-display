package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// actionsPoll is how often actions --follow asks the session for new
// entries.
var actionsPoll = 500 * time.Millisecond

// defaultActions is how many entries actions prints without -n.
const defaultActions = 20

// cmdActions is `actions [-n N] [--follow] [--json] [-s NAME]`: print
// the newest N entries of the session's action log (op actions), oldest
// first, one line each (formatAction) or as JSON lines. With --follow it
// then polls for new entries every actionsPoll until the session ends
// (exit 0, with a line on stderr) or a signal stops it (exit 0).
func cmdActions(a *app, args []string) error {
	f := a.flags("actions", "[-n N] [--follow] [--json] [-s NAME]")
	var name string
	var n int
	var follow, asJSON bool
	f.session(&name)
	f.IntVar(&n, "n", defaultActions, fmt.Sprintf("print the newest `N` entries, 0 to %d", proto.MaxActions))
	f.BoolVar(&follow, "follow", false, "keep printing new entries until the session ends")
	f.BoolVar(&asJSON, "json", false, "print JSON lines")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	if n < 0 || n > proto.MaxActions {
		return usageErrorf("actions: -n must be 0 to %d", proto.MaxActions)
	}
	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	sock := p.ControlSock(s.Name)
	print := func(list []proto.Action) error {
		for _, e := range list {
			var err error
			if asJSON {
				err = writeJSON(a.stdout, e)
			} else {
				_, err = fmt.Fprintln(a.stdout, formatAction(e))
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	// With -n 0 the first request only finds the newest entry, for
	// --follow to start after.
	limit := max(n, 1)
	var rep proto.ActionsReply
	if err := proto.Call(a.ctx, sock, proto.Request{Op: proto.OpActions, Limit: limit}, &rep); err != nil {
		return actionsError(s, err)
	}
	var last int64
	if k := len(rep.Actions); k > 0 {
		last = rep.Actions[k-1].Seq
	}
	if n > 0 {
		if err := print(rep.Actions); err != nil {
			return err
		}
	}
	if !follow {
		return nil
	}
	// The session found is the one followed: a reply from another
	// process (a new session of the same name, which has the same socket
	// path), or the session process gone, ends the follow.
	ended := func() error {
		fmt.Fprintf(a.stderr, "agent-display: session %q ended\n", s.Name)
		return nil
	}
	if !sameSession(s, rep) {
		return ended()
	}
	for {
		select {
		case <-a.ctx.Done():
			return nil
		case <-time.After(actionsPoll):
		}
		var rep proto.ActionsReply
		err := proto.Call(a.ctx, sock, proto.Request{Op: proto.OpActions, After: last}, &rep)
		if a.ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if !processAlive(s.ID()) || isStopping(err) {
				return ended()
			}
			return actionsError(s, err)
		}
		if !sameSession(s, rep) || !processAlive(s.ID()) {
			return ended()
		}
		if k := len(rep.Actions); k > 0 {
			last = rep.Actions[k-1].Seq
		}
		if err := print(rep.Actions); err != nil {
			return err
		}
	}
}

// sameSession reports whether rep came from the session process s
// names. A session too old to say is taken to be s.
func sameSession(s proto.SessionInfo, rep proto.ActionsReply) bool {
	return rep.Session == nil || *rep.Session == s.ID()
}

func isStopping(err error) bool {
	re, ok := errors.AsType[*proto.RemoteError](err)
	return ok && re.Code == proto.CodeStopping
}

// actionsError words a failed actions call. An older session without
// the action log answers that it doesn't know the op.
func actionsError(s proto.SessionInfo, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if re, ok := errors.AsType[*proto.RemoteError](err); ok && re.Code == proto.CodeUnknownOp {
		return fmt.Errorf("actions: session %q runs agent-display %s, which has no action log; restart it with this version", s.Name, s.Version)
	}
	if !processAlive(s.ID()) {
		return fmt.Errorf("actions: session %q ended", s.Name)
	}
	return fmt.Errorf("actions: session %q: %w", s.Name, err)
}

// formatAction is one entry as a line of `actions`:
//
//	12:03:04.120  agent    click 640 400             12ms  pid 4242 claude
//	12:03:05.002  agent    type --secret "(5 characters, hidden)"  80ms  pid 4242 claude  exit 3: ...
//	12:03:09.554  person   used the desktop for 8.0s
//	12:03:20.010  agent    answered "Done" for the person after 4.2s  pid 4250 bash
//	12:04:00.000  session  pid 4300 exited with status 0 after 1m2s: xterm
//
// The arguments are the agent's own and print as given, quoted where a
// shell would need it, with control characters escaped. Text written by
// other programs or by a person (errors, reasons, labels, process
// names) goes through fence.OneLine.
func formatAction(e proto.Action) string {
	ts := e.Time.Local().Format("15:04:05.000")
	d := time.Duration(e.DurationMS) * time.Millisecond
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %-7s  ", ts, e.Source)
	switch {
	case e.Source == proto.ActionAgent && e.Event != "":
		b.WriteString(agentEvent(e, d))
		if e.Who != nil {
			b.WriteString("  " + whoLabel(e.Who))
		}
	case e.Source == proto.ActionAgent:
		fmt.Fprintf(&b, "%-24s  %s", commandLine(e.Command, e.Args), shortDuration(d))
		if e.Who != nil {
			b.WriteString("  " + whoLabel(e.Who))
		}
		switch {
		case e.Exec:
			b.WriteString("  became the program, so its exit status is not known")
		case e.Exit != nil && *e.Exit != 0:
			fmt.Fprintf(&b, "  exit %d", *e.Exit)
			if e.Error != "" {
				b.WriteString(": " + fence.OneLine(e.Error))
			}
		}
	case e.Source == proto.ActionPerson:
		b.WriteString(personEvent(e, d))
	case e.Source == proto.ActionSession:
		b.WriteString(sessionEvent(e, d))
	default:
		b.WriteString(fence.OneLine(e.Event))
	}
	return strings.TrimRight(b.String(), " ")
}

// agentEvent is an ask answered or declined by a program (the answer
// command) in place of a person.
func agentEvent(e proto.Action, d time.Duration) string {
	switch e.Event {
	case proto.ActionEventAnswered:
		return fmt.Sprintf("answered %q for the person after %s", fence.OneLine(e.Detail), shortDuration(d))
	case proto.ActionEventDeclined:
		return "declined for the person after " + shortDuration(d)
	}
	return fence.OneLine(e.Event)
}

func personEvent(e proto.Action, d time.Duration) string {
	switch e.Event {
	case proto.ActionEventDesktop:
		if d < time.Second {
			return "used the desktop for under a second"
		}
		return "used the desktop for " + shortDuration(d)
	case proto.ActionEventAnswered:
		return fmt.Sprintf("answered %q after %s", fence.OneLine(e.Detail), shortDuration(d))
	case proto.ActionEventDeclined:
		return "declined after " + shortDuration(d)
	}
	return fence.OneLine(e.Event)
}

func sessionEvent(e proto.Action, d time.Duration) string {
	switch e.Event {
	case proto.ActionEventStarted:
		s := "started"
		if e.Detail != "" {
			s += ", " + fence.OneLine(e.Detail)
		}
		if e.Who != nil {
			s += ", owner " + whoLabel(e.Who)
		}
		return s
	case proto.ActionEventStopping:
		if e.Detail == "" {
			return "stopping"
		}
		return "stopping: " + fence.OneLine(e.Detail)
	case proto.ActionEventWithdrawn:
		s := "ask withdrawn after " + shortDuration(d)
		if e.Detail != "" {
			s += ": " + fence.OneLine(e.Detail)
		}
		if e.Who != nil {
			s += "; asked by " + whoLabel(e.Who)
		}
		return s
	case proto.ActionEventExited:
		how := "exited"
		switch {
		case e.Signal != "":
			how = "killed by " + fence.OneLine(e.Signal)
		case e.Exit != nil:
			how = fmt.Sprintf("exited with status %d", *e.Exit)
		}
		s := fmt.Sprintf("pid %d %s after %s", e.PID, how, shortDuration(d))
		if len(e.Args) > 0 {
			s += ": " + argsLine(e.Args)
		}
		return s
	}
	return fence.OneLine(e.Event)
}

// whoLabel is "pid N name".
func whoLabel(w *proto.ActionWho) string {
	if w.Name == "" {
		return fmt.Sprintf("pid %d", w.PID)
	}
	return fmt.Sprintf("pid %d %s", w.PID, fence.OneLine(w.Name))
}

// commandLine is the command and its arguments as one line.
func commandLine(cmd string, args []string) string {
	if len(args) == 0 {
		return cmd
	}
	return cmd + " " + argsLine(args)
}

// argsLine joins args with spaces, quoting each that is empty or holds
// a space, a quote, a backslash or a character that doesn't print, so
// control and formatting characters show as escapes.
func argsLine(args []string) string {
	out := make([]string, len(args))
	for i, s := range args {
		if s == "" || strings.ContainsFunc(s, func(r rune) bool {
			return r == ' ' || r == '"' || r == '\'' || r == '\\' || !unicode.IsPrint(r)
		}) {
			s = strconv.Quote(s)
		}
		out[i] = s
	}
	return strings.Join(out, " ")
}

// shortDuration formats d for a log line: 12ms, 1.2s, 2m3s, 1h2m.
func shortDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < 10*time.Second:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}
