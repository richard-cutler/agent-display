package cli

// The caller's variables that reach programs started by exec, run and
// shell: -e NAME[=VALUE] per call and session.forward_env.

import (
	"fmt"
	"strings"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// envFlags collects -e NAME and -e NAME=VALUE, in order.
type envFlags []string

func (e *envFlags) String() string { return strings.Join(*e, " ") }

func (e *envFlags) Set(v string) error {
	name, _, _ := strings.Cut(v, "=")
	if !config.ValidEnvName(name) {
		return fmt.Errorf("-e %q: want NAME or NAME=VALUE with NAME of letters, digits and _", v)
	}
	*e = append(*e, v)
	return nil
}

// envFlag registers -e on f.
func (f *flagSet) envFlag(p *envFlags) {
	f.Var(p, "e", "set `NAME=VALUE` for CMD, or pass the caller's NAME; repeatable")
}

// callerEnv returns the caller's part of a program's environment, which
// sessenv.Build then completes with the session's variables (so -e can't
// change DISPLAY or the other variables Build sets).
//
// On a local session (x11) it starts from the caller's whole
// environment, as run always has. Elsewhere (Docker) the program runs in
// another system, so only the variables named in forward (the
// session.forward_env list) are taken. Then each -e applies in order:
// NAME=VALUE sets NAME, and a bare NAME takes the caller's value, or
// removes NAME when the caller has none.
func callerEnv(s proto.SessionInfo, forward, environ []string, sets envFlags) []string {
	var base []string
	if launch.Local(s) {
		base = append(base, environ...)
	} else {
		for _, n := range forward {
			if v, ok := sessenv.Get(environ, n); ok {
				base = append(base, n+"="+v)
			}
		}
	}
	for _, e := range sets {
		name, val, ok := strings.Cut(e, "=")
		if !ok {
			if val, ok = sessenv.Get(environ, name); !ok {
				base = withoutVar(base, name)
				continue
			}
		}
		base = sessenv.Merge(withoutVar(base, name), []string{name + "=" + val})
	}
	return base
}

// withoutVar returns env without the entries for name.
func withoutVar(env []string, name string) []string {
	out := env[:0:0]
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k != name {
			out = append(out, e)
		}
	}
	return out
}
