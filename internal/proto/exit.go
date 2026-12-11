// Package proto holds every type and constant that crosses a process or
// package boundary in agent-display:
//
//   - session.json (SessionInfo) and the ready line (Ready)
//   - the session's control socket: requests, replies, limits, a client
//     (Call) and a server helper (Serve)
//   - the session-to-dashboard registration messages (RegMsg)
//   - the dashboard's HTTP API, Server-Sent Events and WebSocket close
//     codes, mirrored in web/src/api.ts
//   - the CLI's exit codes
//   - session-name rules
//
// The CLI, the session process, the dashboard and the web frontend all
// depend on these definitions, so a change to anything exported here
// has to be made in every one of them together.
package proto

import "fmt"

// Exit codes.
const (
	ExitOK = 0
	// ExitFailure is any failure without a more specific code.
	ExitFailure = 1
	// ExitUsage is a bad command line.
	ExitUsage = 2
	// ExitHumanActive is an input command refused because the human used
	// the desktop within session.human_idle.
	ExitHumanActive = 3
	// ExitNoSession is a lookup that found no session or more than one.
	ExitNoSession = 4
	// ExitDesktopDied is `session` ending because Xvnc exited.
	ExitDesktopDied = 5
	// ExitTimeout is `wait` or `ask` giving up after its --timeout.
	ExitTimeout = 6
	// ExitDeclined is the person declining an `ask`.
	ExitDeclined = 7
	// ExitRunFailed is `run` failing before it could start CMD.
	ExitRunFailed = 125
	// ExitNotExecutable is `run` finding CMD but not being able to run it.
	ExitNotExecutable = 126
	// ExitNotFound is `run` not finding CMD.
	ExitNotFound = 127
)

// ExitError is an error that carries the process exit code the CLI should
// use. The CLI prints Err (when non-nil) to stderr as
// "agent-display: <Err>" and exits with Code.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// Exitf returns an *ExitError with a formatted message.
func Exitf(code int, format string, args ...any) error {
	return &ExitError{Code: code, Err: fmt.Errorf(format, args...)}
}

// HumanActiveMessage is the text input commands print with
// ExitHumanActive.
const HumanActiveMessage = "the human is using this desktop; wait a few seconds and retry (--force overrides)"

// AskOpenMessage is the text input commands print with ExitHumanActive
// while an ask is open; quoted is the ask's message, already passed
// through fence.OneLine and quoted.
func AskOpenMessage(quoted string) string {
	return "waiting for a person to answer " + quoted + "; input is refused until then (--force overrides)"
}
