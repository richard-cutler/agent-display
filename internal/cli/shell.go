package cli

import (
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// cmdShell is `shell [--cwd DIR] [-e NAME[=VALUE]]... [-s NAME] [-- CMD...]`:
// an interactive shell with the session's environment, registered like
// exec. With -- CMD it is exec. Without, stdin must be a terminal.
func cmdShell(a *app, args []string) error {
	f := a.flags("shell", "[--cwd DIR] [-e NAME[=VALUE]]... [-s NAME] [-- CMD...]")
	var name, cwd string
	var sets envFlags
	f.session(&name)
	f.StringVar(&cwd, "cwd", "", "start in `DIR` (default the current directory)")
	f.envFlag(&sets)
	argv, err := f.parseHead(args)
	if err != nil {
		return err
	}
	if len(argv) > 0 && argv[0] == "" {
		return usageErrorf("shell: empty command")
	}
	if len(argv) == 0 && !terminal(a.stdin) {
		return usageErrorf("shell: stdin is not a terminal; for scripts and single commands use agent-display exec -- CMD (or shell -- CMD)")
	}
	t, err := prepareRun(a, "shell", name, cwd, sets)
	if err != nil {
		return err
	}
	if len(argv) > 0 {
		t.verb = "exec"
		return foreground(a, t, argv, launch.Options{Stdin: true}, true)
	}
	return foreground(a, t, []string{shellProgram(t, a.getenv("SHELL"))}, launch.Options{Stdin: true, TTY: true}, false)
}

// shellProgram is the shell for an interactive session: on a local
// session the caller's $SHELL if the session's PATH finds it, else bash,
// else sh; in a container bash, which the image has.
func shellProgram(t runTarget, userShell string) string {
	if !launch.Local(t.s) {
		return "bash"
	}
	env := t.env("")
	for _, sh := range []string{userShell, "bash", "sh"} {
		if sh == "" {
			continue
		}
		if _, err := sessenv.LookPath(sh, env, t.dir); err == nil {
			return sh
		}
	}
	return "sh"
}
