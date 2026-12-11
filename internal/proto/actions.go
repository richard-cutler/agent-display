package proto

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// The action log: what happened on a session, newest last. The CLI adds
// an entry for every command that targeted the session once it has
// finished (op action); the session adds entries of its own for a person
// using the desktop and for its own events. The session appends each
// entry as a JSON line to paths.ActionLog(name) and keeps the newest
// MaxActions in memory, which op actions returns and the dashboard shows.
//
//	action   Action                 reply Empty
//	actions  Limit, After           reply ActionsReply
const (
	OpAction  = "action"
	OpActions = "actions"
)

// Action sources.
const (
	// ActionAgent is a CLI command; the only source op action accepts.
	ActionAgent = "agent"
	// ActionPerson is a person at the dashboard.
	ActionPerson = "person"
	// ActionSession is the session process itself.
	ActionSession = "session"
)

// Events of person and session entries (Action.Event).
const (
	// ActionEventDesktop: a person used the desktop from a viewer, from
	// Time for Duration (the span from the first to the last input
	// before session.human_idle passed without any).
	ActionEventDesktop = "desktop"
	// ActionEventAnswered and ActionEventDeclined: an ask that was open
	// from Time for Duration was answered or declined. A person entry
	// when the answer came from the dashboard; an agent entry, with Who
	// the process behind it, when another process sent it (the answer
	// command). Detail is the chosen label (empty when declined). The
	// reply text is not logged, since an ask with a text field may
	// collect a code or a password.
	ActionEventAnswered = "answered"
	ActionEventDeclined = "declined"
	// ActionEventWithdrawn: an ask closed without an answer, a session
	// entry. Detail is ActionWithdrawnAsker or ActionWithdrawnStopped,
	// and Who is the asker.
	ActionEventWithdrawn = "withdrawn"
	// ActionEventStarted: the session became ready. Who is its owner.
	ActionEventStarted = "started"
	// ActionEventStopping: the session began to shut down. Detail says
	// why.
	ActionEventStopping = "stopping"
	// ActionEventExited: a detached program exited. PID, Args (its
	// command line), and Exit or Signal say which and how.
	ActionEventExited = "exited"
)

// Why an ask was withdrawn (Action.Detail of ActionEventWithdrawn).
const (
	// ActionWithdrawnAsker: the asking command stopped waiting, because
	// its --timeout passed, it was interrupted or it exited.
	ActionWithdrawnAsker = "the asker stopped waiting"
	// ActionWithdrawnStopped: the session stopped while the ask was open.
	ActionWithdrawnStopped = "the session stopped"
)

// Action log limits.
const (
	// MaxActions is how many entries the session keeps in memory, and the
	// most op actions returns.
	MaxActions = 500
	// MaxActionArgBytes bounds an entry's Args, all elements together
	// (CapArgv).
	MaxActionArgBytes = 4 << 10
	// MaxActionText bounds Error and Detail, in characters.
	MaxActionText = 200
	// MaxActionCommand bounds Command, in bytes.
	MaxActionCommand = 32
	// MaxProcessName bounds a process's name in ActionWho and Asker, in
	// bytes (CutProcessName).
	MaxProcessName = 64
	// MaxActionsReplyBytes bounds the entries of one actions reply as
	// JSON; older entries beyond it are left out.
	MaxActionsReplyBytes = 4 << 20
)

// Action is one entry of the action log.
type Action struct {
	// Seq counts the session's entries from 1. The session sets it.
	Seq int64 `json:"seq"`
	// Time is when the command or event started, Duration how long it
	// took, in milliseconds.
	Time       time.Time `json:"time"`
	DurationMS int64     `json:"duration_ms"`
	// Source is ActionAgent, ActionPerson or ActionSession.
	Source string `json:"source"`
	// Command is the CLI command's name (agent entries).
	Command string `json:"command,omitempty"`
	// Args are the command's arguments after its name, with secrets
	// replaced, or a detached program's command line (exited). At most
	// MaxActionArgBytes in all.
	Args []string `json:"args,omitempty"`
	// Exit is the command's exit status, or a detached program's. It is
	// absent when Exec is set and for a program killed by a signal.
	Exit *int `json:"exit,omitempty"`
	// Exec is set when the command replaced itself with the program it
	// runs (a foreground run, exec or shell), so its exit status is not
	// known.
	Exec bool `json:"exec,omitempty"`
	// Error is the first line of the command's error message, at most
	// MaxActionText characters.
	Error string `json:"error,omitempty"`
	// Event says what happened in person and session entries
	// (ActionEvent*).
	Event string `json:"event,omitempty"`
	// PID and Signal: the detached program and the signal that killed it
	// ("SIGTERM"), for exited.
	PID    int    `json:"pid,omitempty"`
	Signal string `json:"signal,omitempty"`
	// Detail is a short text for stopping (the reason), answered (the
	// label) and withdrawn (why), at most MaxActionText characters.
	Detail string `json:"detail,omitempty"`
	// Who is the process behind an agent entry, the owner computed from
	// the calling command (or the command itself when no owner can be
	// found), so agents sharing a desktop can be told apart; the
	// session's owner for started; the asker for withdrawn. The session
	// sets it.
	Who *ActionWho `json:"who,omitempty"`
}

// ActionWho names a process: its pid and the basename of its argv[0],
// else of its executable, at most MaxProcessName bytes.
type ActionWho struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
}

// ActionsReply is the reply to actions.
type ActionsReply struct {
	// Actions are the newest entries after Request.After, at most
	// Request.Limit, oldest first.
	Actions []Action `json:"actions"`
	// Session is the identity of the session process that answered, so
	// actions --follow notices a new session of the same name.
	Session *Identity `json:"session,omitempty"`
}

// CutActionText returns the first line of s, without surrounding
// space, cut to MaxActionText characters (ending in "...").
func CutActionText(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) <= MaxActionText {
		return line
	}
	r := []rune(line)
	return string(r[:MaxActionText-3]) + "..."
}

// CutProcessName cuts a process name to MaxProcessName bytes, on a UTF-8
// boundary. A process sets its own argv[0], so the name can be any
// length.
func CutProcessName(s string) string {
	if len(s) <= MaxProcessName {
		return s
	}
	cut := MaxProcessName
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// validateAction checks an action request: one agent entry with a
// command name. The session sets Seq and Who, and caps Args, Error and
// Detail itself.
func (r Request) validateAction() error {
	a := r.Action
	switch {
	case a == nil:
		return errors.New("action needs an entry")
	case a.Source != ActionAgent:
		return fmt.Errorf("action takes only source %q entries", ActionAgent)
	case a.Command == "" || len(a.Command) > MaxActionCommand || strings.ContainsFunc(a.Command, func(c rune) bool { return (c < 'a' || c > 'z') && c != '-' }):
		return fmt.Errorf("action command %q must be 1 to %d of a-z and -", a.Command, MaxActionCommand)
	case a.Event != "":
		return errors.New("an agent entry has no event")
	case a.DurationMS < 0:
		return errors.New("action duration must not be negative")
	}
	return nil
}

// validateActions checks an actions request.
func (r Request) validateActions() error {
	if r.Limit < 0 || r.Limit > MaxActions {
		return fmt.Errorf("limit must be 0 to %d", MaxActions)
	}
	if r.After < 0 {
		return errors.New("after must not be negative")
	}
	return nil
}
