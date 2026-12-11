package cli

import (
	"github.com/richard-cutler/agent-display/internal/launch"
)

// cmdExec is `exec [--cwd DIR] [-e NAME[=VALUE]]... [-s NAME] -- CMD...`:
// CMD runs next to the session's X server with the session's
// environment, the caller's stdin, stdout and stderr, and exits with
// CMD's status. Like foreground run it registers with the session, so
// teardown ends it. With the x11 backend that is a local process; with
// Docker it runs in the container (launch.Command).
func cmdExec(a *app, args []string) error {
	f := a.flags("exec", "[--cwd DIR] [-e NAME[=VALUE]]... [-s NAME] -- CMD...")
	var name, cwd string
	var sets envFlags
	f.session(&name)
	f.StringVar(&cwd, "cwd", "", "run CMD in `DIR` (default the current directory)")
	f.envFlag(&sets)
	argv, err := f.parseHead(args)
	if err != nil {
		return err
	}
	if len(argv) == 0 || argv[0] == "" {
		return usageErrorf("exec: no command (usage: agent-display exec [--cwd DIR] [-e NAME[=VALUE]]... -- CMD...)")
	}
	t, err := prepareRun(a, "exec", name, cwd, sets)
	if err != nil {
		return err
	}
	return foreground(a, t, argv, launch.Options{Stdin: true}, true)
}
