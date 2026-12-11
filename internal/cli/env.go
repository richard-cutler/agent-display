package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// cmdEnv is `env [--shell sh|fish|json] [-s NAME]`: the session's
// environment overrides (sessenv.Overrides, plus the unset variables) as
// `export K='v'` lines (sh), `set -gx K 'v'` lines (fish) or one JSON
// object (json).
func cmdEnv(a *app, args []string) error {
	f := a.flags("env", "[--shell sh|fish|json] [-s NAME]")
	var name, shell string
	f.session(&name)
	f.StringVar(&shell, "shell", "sh", "output format: sh (also bash, zsh, dash, ksh), fish or json")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	switch shell {
	case "bash", "zsh", "dash", "ksh", "mksh", "ash":
		// POSIX shells all read the sh form.
		shell = "sh"
	case "sh", "fish", "json":
	default:
		return usageErrorf("env: --shell must be sh (or bash, zsh, dash, ksh), fish or json, not %q", shell)
	}
	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	d := sessenv.ForSession(s, p)
	set, unset := envChanges(d)
	return writeEnv(a.stdout, shell, set, unset,
		pathChange{dir: sessenv.PathPrepend(d), full: sessenv.PathValue(d, a.getenv("PATH"))},
		pathChange{dir: sessenv.DataDirsPrepend(d), full: sessenv.DataDirsValue(d, a.getenv("XDG_DATA_DIRS"))})
}

// pathChange is how the session changes PATH or XDG_DATA_DIRS: dir goes
// in front (none when ""), and full is the result for the caller's
// value.
type pathChange struct{ dir, full string }

// envChanges returns what the session's environment sets (KEY=value, in
// sessenv.Overrides order) and the variables it removes that it doesn't
// also set. PATH and XDG_DATA_DIRS are separate (pathChange).
func envChanges(d sessenv.Display) (set, unset []string) {
	set = sessenv.Overrides(d)
	for _, k := range sessenv.Unset {
		if _, ok := sessenv.Get(set, k); !ok {
			unset = append(unset, k)
		}
	}
	return set, unset
}

// writeEnv prints set and unset for a shell. JSON is one object: each
// set variable maps to its value, each removed one to null.
// The shells get PATH as the shim directory in front of their own PATH
// and XDG_DATA_DIRS as the shim data directory in front of theirs (or of
// the XDG default when unset), JSON the full values for the caller's.
func writeEnv(w io.Writer, shell string, set, unset []string, path, data pathChange) error {
	var b strings.Builder
	switch shell {
	case "sh":
		for _, e := range set {
			k, v, _ := strings.Cut(e, "=")
			fmt.Fprintf(&b, "export %s=%s\n", k, shQuote(v))
		}
		if path.dir != "" {
			fmt.Fprintf(&b, "export PATH=%s:\"$PATH\"\n", shQuote(path.dir))
		}
		if data.dir != "" {
			fmt.Fprintf(&b, "export XDG_DATA_DIRS=%s:\"${XDG_DATA_DIRS:-%s}\"\n", shQuote(data.dir), sessenv.DefaultDataDirs)
		}
		if len(unset) > 0 {
			fmt.Fprintf(&b, "unset %s\n", strings.Join(unset, " "))
		}
	case "fish":
		for _, e := range set {
			k, v, _ := strings.Cut(e, "=")
			fmt.Fprintf(&b, "set -gx %s %s\n", k, fishQuote(v))
		}
		if path.dir != "" {
			fmt.Fprintf(&b, "set -gx PATH %s $PATH\n", fishQuote(path.dir))
		}
		if data.dir != "" {
			fmt.Fprintf(&b, "test -n \"$XDG_DATA_DIRS\"; or set -gx XDG_DATA_DIRS %s\n", strings.ReplaceAll(sessenv.DefaultDataDirs, ":", " "))
			fmt.Fprintf(&b, "set -gx --path XDG_DATA_DIRS %s $XDG_DATA_DIRS\n", fishQuote(data.dir))
		}
		for _, k := range unset {
			fmt.Fprintf(&b, "set -e %s\n", k)
		}
	case "json":
		m := map[string]*string{}
		for _, e := range set {
			k, v, _ := strings.Cut(e, "=")
			m[k] = &v
		}
		for _, k := range unset {
			m[k] = nil
		}
		if path.dir != "" {
			m["PATH"] = &path.full
		}
		if data.dir != "" {
			m["XDG_DATA_DIRS"] = &data.full
		}
		j, err := json.Marshal(m)
		if err != nil {
			return err
		}
		b.Write(j)
		b.WriteByte('\n')
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// shQuote quotes s for POSIX sh: in single quotes, with each ' inside
// closed, written as \' and opened again.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fishQuote quotes s for fish: inside single quotes only \ and ' are
// special, and both are escaped with a backslash.
func fishQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + r.Replace(s) + "'"
}
