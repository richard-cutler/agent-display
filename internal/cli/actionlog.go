package cli

// The action log, CLI side. Every command whose table entry takes
// --session and isn't marked unlogged sends one entry (op action) to the
// session it resolved, once it has finished: Main calls logAction after
// the handler returns, and foreground calls it just before a run, exec
// or shell replaces this process with CMD. The session found is the one
// a.lookup returned last, so a command that never got as far as a
// session logs nothing. A command's logArgs, when set, replaces secrets
// in its arguments.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// actionTimeout bounds sending the entry, so a wedged session delays a
// finished command by at most this much.
var actionTimeout = 2 * time.Second

// sendAction sends one entry to the control socket at sock; tests
// replace it.
var sendAction = func(ctx context.Context, sock string, e proto.Action) error {
	return proto.Call(ctx, sock, proto.Request{Op: proto.OpAction, Action: &e}, nil)
}

// logged reports whether c's runs go to the action log.
func (c command) logged() bool { return c.session && !c.unlogged }

// logAction sends the entry for the command that has just finished with
// err, or, with exec set, that is about to replace itself with CMD (its
// exit status is then never known). It runs at most once per command
// and never changes the command's outcome: a failure prints one warning
// line, and none when the session has ended (or for stop, which ends
// it).
func (a *app) logAction(err error, exec bool) {
	if a.actionDone || a.resolved == nil || !a.cmd.logged() {
		return
	}
	a.actionDone = true
	s := *a.resolved
	e := a.actionEntry(err, exec)
	p, perr := a.paths()
	if perr != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
	defer cancel()
	serr := sendAction(ctx, p.ControlSock(s.Name), e)
	if serr == nil || a.cmd.name == "stop" || actionQuiet(s, serr) {
		return
	}
	fmt.Fprintf(a.stderr, "agent-display: warning: session %s did not record this command in its action log: %s\n", s.Name, firstLine(serr))
}

// actionEntry builds the entry for the current command.
func (a *app) actionEntry(err error, exec bool) proto.Action {
	args := a.cmdArgs
	if a.cmd.logArgs != nil {
		args = a.cmd.logArgs(a, args)
	}
	e := proto.Action{
		Time: a.started, DurationMS: time.Since(a.started).Milliseconds(),
		Source: proto.ActionAgent, Command: a.cmd.name,
		Args: proto.CapArgv(args, proto.MaxActionArgBytes), Exec: exec,
	}
	if !exec {
		code := ExitCode(err)
		e.Exit = &code
		if err != nil {
			var ee *proto.ExitError
			if !errors.As(err, &ee) || ee.Err != nil {
				e.Error = proto.CutActionText(err.Error())
			}
		}
	}
	return e
}

// actionQuiet reports whether a failure to send an entry needs no
// warning: the session has ended or is stopping, or it is an older
// session without the action log.
func actionQuiet(s proto.SessionInfo, err error) bool {
	if re, ok := errors.AsType[*proto.RemoteError](err); ok {
		switch {
		case re.Code == proto.CodeStopping, re.Code == proto.CodeUnknownOp:
			return true
		case re.Code == proto.CodeBadRequest && strings.Contains(re.Message, "unknown field"):
			return true
		}
	}
	return !processAlive(s.ID())
}

// flagAt is one flag found by scanArgs: the index of the argument that
// names it, its name without dashes, and where its value is: inline
// after "=" (inline set), the next argument (val >= 0), or nowhere.
type flagAt struct {
	at        int
	name      string
	val       int
	inline    string
	hasInline bool
}

// scanArgs finds the flags and positional arguments in args the way
// flagSet.parse (or, with head set, flagSet.parseHead) reads them.
// valued names the flags that take a value. "--" ends the flags, and
// so, with head, does the first positional argument.
func scanArgs(args []string, valued map[string]bool, head bool) (flags []flagAt, pos []int) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			for j := i + 1; j < len(args); j++ {
				pos = append(pos, j)
			}
			return flags, pos
		}
		if len(arg) < 2 || arg[0] != '-' || isNegativeInt(arg) {
			pos = append(pos, i)
			if head {
				for j := i + 1; j < len(args); j++ {
					pos = append(pos, j)
				}
				return flags, pos
			}
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		f := flagAt{at: i, val: -1}
		f.name, f.inline, f.hasInline = strings.Cut(name, "=")
		if valued[f.name] && !f.hasInline && i+1 < len(args) {
			i++
			f.val = i
		}
		flags = append(flags, f)
	}
	return flags, pos
}

// boolSet reports whether the bool flag name is given and true.
func boolSet(flags []flagAt, name string) bool {
	on := false
	for _, f := range flags {
		if f.name != name {
			continue
		}
		on = true
		if f.hasInline {
			on, _ = strconv.ParseBool(f.inline)
		}
	}
	return on
}

// textArgLogged is the text a TEXT|- argument stands for: the argument,
// or for "-" the text read from stdin.
func textArgLogged(a *app, arg string) string {
	if arg == "-" && a.stdinText != nil {
		return *a.stdinText
	}
	return arg
}

// hiddenText is what the log shows in place of a secret text.
func hiddenText(s string) string {
	return fmt.Sprintf("(%d characters, hidden)", utf8.RuneCountInString(s))
}

// typeLogArgs logs `type` with its text, read from stdin for "-", or
// with --secret only the text's length.
func typeLogArgs(a *app, args []string) []string {
	flags, pos := scanArgs(args, map[string]bool{"s": true, "session": true}, false)
	out := append([]string(nil), args...)
	secret := boolSet(flags, "secret")
	for _, i := range pos {
		text := textArgLogged(a, args[i])
		if secret {
			out[i] = hiddenText(text)
		} else {
			out[i] = text
		}
	}
	return out
}

// clipLogArgs logs `clip --set TEXT` with only the text's length.
func clipLogArgs(a *app, args []string) []string {
	flags, _ := scanArgs(args, map[string]bool{"s": true, "session": true, "set": true}, false)
	out := append([]string(nil), args...)
	for _, f := range flags {
		if f.name != "set" {
			continue
		}
		switch {
		case f.hasInline:
			out[f.at] = args[f.at][:len(args[f.at])-len(f.inline)] + hiddenText(textArgLogged(a, f.inline))
		case f.val >= 0:
			out[f.val] = hiddenText(textArgLogged(a, args[f.val]))
		}
	}
	return out
}

// answerLogArgs logs `answer --text TEXT` with only the text's length:
// an ask with a text field often collects a code or a password.
func answerLogArgs(_ *app, args []string) []string {
	flags, _ := scanArgs(args, map[string]bool{"s": true, "session": true, "text": true}, false)
	out := append([]string(nil), args...)
	for _, f := range flags {
		if f.name != "text" {
			continue
		}
		switch {
		case f.hasInline:
			out[f.at] = args[f.at][:len(args[f.at])-len(f.inline)] + hiddenText(f.inline)
		case f.val >= 0:
			out[f.val] = hiddenText(args[f.val])
		}
	}
	return out
}

// envLogArgs logs run, exec and shell with -e NAME=VALUE cut to -e NAME,
// since values often carry tokens.
func envLogArgs(_ *app, args []string) []string {
	flags, _ := scanArgs(args, map[string]bool{"s": true, "session": true, "cwd": true, "e": true}, true)
	out := append([]string(nil), args...)
	for _, f := range flags {
		if f.name != "e" {
			continue
		}
		switch {
		case f.hasInline:
			name, _, _ := strings.Cut(f.inline, "=")
			out[f.at] = args[f.at][:len(args[f.at])-len(f.inline)] + name
		case f.val >= 0:
			out[f.val], _, _ = strings.Cut(args[f.val], "=")
		}
	}
	return out
}
