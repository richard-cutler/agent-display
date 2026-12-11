package cli

import (
	"fmt"
	"io"
)

// command is one subcommand.
type command struct {
	name    string
	args    string
	summary string
	// hidden commands are left out of help.
	hidden bool
	// session is set for commands that take -s, --session NAME, which
	// may then also come before the command name. Their runs go to the
	// session's action log (actionlog.go) unless unlogged is set.
	session  bool
	unlogged bool
	// logArgs, if set, returns the arguments as the action log records
	// them, with secrets replaced.
	logArgs func(a *app, args []string) []string
	run     func(a *app, args []string) error
}

// commands is every command, in help order.
var commands = []command{
	{name: "session", args: "[--name N] [--size WxH] [--owner-pid PID] [--json]", summary: "start a desktop and block until it ends", run: cmdSession},
	{name: "run", session: true, logArgs: envLogArgs, args: "[--detach] [--cwd DIR] [-e NAME[=VALUE]]... [--json] [-s NAME] -- CMD...", summary: "run a GUI program on the session's desktop", run: cmdRun},
	{name: "exec", session: true, logArgs: envLogArgs, args: "[--cwd DIR] [-e NAME[=VALUE]]... [-s NAME] -- CMD...", summary: "run CMD next to the desktop with stdio and its exit status", run: cmdExec},
	{name: "shell", session: true, logArgs: envLogArgs, args: "[--cwd DIR] [-e NAME[=VALUE]]... [-s NAME] [-- CMD...]", summary: "an interactive shell with the session's environment", run: cmdShell},
	{name: "browser", session: true, args: "[--fresh] [--json] [--stop] [-s NAME] [-- FLAGS...] [URL]", summary: "start or reuse the session's Chromium and print its CDP endpoint", run: cmdBrowser},
	{name: "env", session: true, unlogged: true, args: "[--shell sh|fish|json] [-s NAME]", summary: "print the session's environment", run: cmdEnv},
	{name: "list", args: "[--json]", summary: "list running sessions", run: cmdList},
	{name: "stop", session: true, args: "[NAME] [-s NAME]", summary: "stop a session", run: cmdStop},
	{name: "attach", session: true, args: "[--json] [-s NAME]", summary: "share a session: keep it up and let the agent above find it", run: cmdAttach},
	{name: "shot", session: true, args: "[-o FILE] [--max-width N] [--json] [-s NAME]", summary: "screenshot to a PNG file", run: cmdShot},
	{name: "click", session: true, args: "X Y [--button 1|2|3] [--double] [--force] [-s NAME]", summary: "click at screen coordinates", run: cmdClick},
	{name: "move", session: true, args: "X Y [--force] [-s NAME]", summary: "move the pointer", run: cmdMove},
	{name: "type", session: true, logArgs: typeLogArgs, args: "TEXT|- [--secret] [--force] [-s NAME]", summary: "type text into the focused window", run: cmdType},
	{name: "key", session: true, args: "COMBO... [--force] [-s NAME]", summary: "press keys (xdotool syntax)", run: cmdKey},
	{name: "scroll", session: true, args: "X Y [--dy N] [--dx N] [--force] [-s NAME]", summary: "scroll at a point; positive dy is down", run: cmdScroll},
	{name: "resize", session: true, args: "WxH [--force] [-s NAME]", summary: "set the desktop size", run: cmdResize},
	{name: "windows", session: true, args: "[--json] [--raw] [-s NAME]", summary: "list top-level windows", run: cmdWindows},
	{name: "focus", session: true, args: "ID [--force] [-s NAME]", summary: "raise and focus a window", run: cmdFocus},
	{name: "wait", session: true, args: "(--window REGEX | --class REGEX | --settle DUR | --change | --exit PID) [--timeout DUR] [--json] [-s NAME]", summary: "wait for a window, a still or changed screen, or a program's exit", run: cmdWait},
	{name: "clip", session: true, logArgs: clipLogArgs, args: "[--set TEXT|-] [--raw] [--force] [-s NAME]", summary: "read or set the clipboard", run: cmdClip},
	{name: "ask", session: true, args: "[--choice LABEL]... [--input] [--timeout DUR] [--json] [-s NAME] MESSAGE", summary: "ask the person in the dashboard and wait for the answer", run: cmdAsk},
	{name: "answer", session: true, logArgs: answerLogArgs, args: "[CHOICE] [--text TEXT] [--decline] [-s NAME]", summary: "answer the session's open ask", run: cmdAnswer},
	{name: "actions", session: true, unlogged: true, args: "[-n N] [--follow] [--json] [-s NAME]", summary: "show what agents, people and the session did on the desktop", run: cmdActions},
	{name: "open", session: true, unlogged: true, args: "[NAME] [--browser | --url] [-s NAME]", summary: "print the dashboard URL for a session", run: cmdOpen},
	{name: "whoami", session: true, unlogged: true, args: "[--json] [-s NAME]", summary: "show how the session lookup resolves from here", run: cmdWhoami},
	{name: "doctor", args: "", summary: "check dependencies and environment", run: cmdDoctor},
	{name: "image", args: "path | diff | reset [--yes] | build [--no-cache] | status [--json]", summary: "the Docker backend's desktop image and its Dockerfile", run: cmdImage},
	{name: "dashboard", args: "", summary: "the dashboard singleton (started by sessions)", hidden: true, run: cmdDashboard},
	{name: "open-url", args: "--as NAME -- ARGS...", summary: "open a link from a program on the session in the session's browser (run by the xdg-open shims)", hidden: true, run: cmdOpenURL},
	{name: "helper", args: "SUBCOMMAND ...", summary: "the Docker backend's helper inside its container", hidden: true, run: cmdHelper},
	{name: "version", args: "[--json]", summary: "print version, commit and noVNC version", run: cmdVersion},
}

func lookupCommand(name string) (command, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

func (a *app) help(w io.Writer) {
	fmt.Fprintln(w, "usage: agent-display COMMAND [ARGS]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	for _, c := range commands {
		if !c.hidden {
			fmt.Fprintf(w, "  %-9s %s\n", c.name, c.summary)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands that target a session take -s, --session NAME, after the command")
	fmt.Fprintln(w, "or before it; without it the session comes from AGENT_DISPLAY_SESSION, then")
	fmt.Fprintln(w, "from the process tree.")
	fmt.Fprintln(w, "Run agent-display COMMAND -h for a command's flags.")
}
