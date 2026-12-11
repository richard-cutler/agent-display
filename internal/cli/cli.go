// Package cli is the agent-display command line: command dispatch, flag
// parsing, output formats and exit codes.
//
// Where things are:
//
//	cli.go         Main, app, flag parsing, session lookup, errors
//	commands.go    the command table and help
//	session.go run.go env.go list.go stop.go open.go doctor.go
//	dashboard.go version.go whoami.go    one command each
//	control.go     shot click move type key scroll windows focus clip resize
//	wait.go        wait: windows, the screen settling or changing, a program's exit
//	ask.go         ask and answer: a question for the person in the dashboard
//	actionlog.go   the entry every session command sends to the action log
//	actions.go     actions, which prints the action log
//	hooks.go       the functions tests replace
//	openurl.go     open-url, the command behind the session's URL opener
//	               shims: arguments, classification, starting the browser
//	openurl_handler.go    which desktop handler runs, and running it
//	openurl_browser.go    telling browsers from other programs, browser
//	                      command lines and profiles
//	openurl_defaults.go   the xdg-settings and xdg-mime shims
//	desktopexec.go        a desktop file's Exec line: parsing and expanding
//	desktopexec_shell.go  keeping file names out of shell command strings
//	desktopexec_match.go  matching a command line back to its Exec line
//	wrappers.go    launch wrappers (env, nice, timeout) and their options
//
// A handler is func(a *app, args []string) error. It parses its own flags
// with a.flags, writes to a.stdout and a.stderr, and returns an error to
// fail: Main prints "agent-display: <err>" and exits with the code from
// ExitCode.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// app is one invocation's context. Handlers use its fields instead of
// os.Stdin, os.Getenv and so on, so tests can run commands in process.
type app struct {
	ctx    context.Context
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
	// environ is the caller's environment, the base for `run` and `env`.
	environ []string

	pathsCache *paths.Paths
	cfgCache   *config.Config

	// openSID is open-url's --session-id: the shim's session, PID-START.
	openSID string

	// For the action log (actionlog.go): the command being run, its
	// arguments and when it started; the session its lookup found last;
	// the text it read from stdin (textArg); and whether its entry has
	// been sent.
	cmd        command
	cmdArgs    []string
	started    time.Time
	resolved   *proto.SessionInfo
	stdinText  *string
	actionDone bool
}

// Main runs the command line args (without the program name) and returns
// the exit status.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals(args)...)
	defer stop()
	if isSession(args) {
		// A session's stdout or stderr is often a pipe its starter stops
		// reading (`session 2>&1 | grep -m1 ready &`). Without a handler
		// the next write to it would kill the session by SIGPIPE before
		// teardown. Notify rather than Ignore: an ignored signal stays
		// ignored in the programs the session starts, a caught one is
		// reset to the default by exec.
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		go func() {
			for range pipe {
			}
		}()
	}
	a := &app{ctx: ctx, stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv, environ: os.Environ()}
	return a.main(args)
}

// stopSignals are the signals that cancel the command's context. The
// session also tears down on SIGHUP (its terminal closed) and SIGQUIT,
// which would otherwise kill it with no teardown, and input commands
// catch them too, so `type` still clears the keycodes it bound.
func stopSignals(args []string) []os.Signal {
	sigs := []os.Signal{syscall.SIGTERM, syscall.SIGINT}
	if isSession(args) || isInput(args) {
		sigs = append(sigs, syscall.SIGHUP, syscall.SIGQUIT)
	}
	return sigs
}

// isInput reports whether args run an input command, with -s NAME
// before or after the command name.
func isInput(args []string) bool {
	if moved, err := sessionBefore(args); err == nil {
		args = moved
	}
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "type", "key", "click", "move", "scroll", "focus", "resize":
		return true
	}
	return false
}

func isSession(args []string) bool { return len(args) > 0 && args[0] == "session" }

// sessionBefore moves "-s NAME" or "--session NAME" (also -s=NAME and
// --session=NAME) given before the command name to after it, so
// `agent-display -s demo click 10 10` works. Only commands that take
// --session accept it.
func sessionBefore(args []string) ([]string, error) {
	if len(args) == 0 {
		return args, nil
	}
	var flag []string
	switch a := args[0]; {
	case a == "-s" || a == "--session" || a == "-session":
		if len(args) < 3 {
			return nil, usageErrorf("%s NAME must be followed by a command", a)
		}
		flag, args = args[:2], args[2:]
	case strings.HasPrefix(a, "-s=") || strings.HasPrefix(a, "--session=") || strings.HasPrefix(a, "-session="):
		if len(args) < 2 {
			return nil, usageErrorf("%s must be followed by a command", a)
		}
		flag, args = args[:1], args[1:]
	default:
		return args, nil
	}
	if a := args[0]; a == "-s" || a == "--session" || a == "-session" || strings.HasPrefix(a, "-s=") || strings.HasPrefix(a, "--session=") || strings.HasPrefix(a, "-session=") {
		return nil, usageErrorf("give -s, --session NAME once")
	}
	if c, ok := lookupCommand(args[0]); ok && !c.session {
		return nil, usageErrorf("%s takes no --session", args[0])
	}
	return append([]string{args[0]}, append(append([]string(nil), flag...), args[1:]...)...), nil
}

func (a *app) main(args []string) int {
	args, err := sessionBefore(args)
	if err != nil {
		fmt.Fprintf(a.stderr, "agent-display: %v\n", err)
		return proto.ExitUsage
	}
	if len(args) == 0 {
		a.help(a.stderr)
		return proto.ExitUsage
	}
	name := args[0]
	switch name {
	case "-h", "--help", "help":
		a.help(a.stdout)
		return proto.ExitOK
	case "--version":
		name = "version"
	}
	cmd, ok := lookupCommand(name)
	if !ok {
		fmt.Fprintf(a.stderr, "agent-display: unknown command %q; run agent-display help\n", name)
		return proto.ExitUsage
	}
	a.cmd, a.cmdArgs, a.started = cmd, args[1:], time.Now()
	err = cmd.run(a, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return proto.ExitOK
	}
	err = signalled(a.ctx, name, err)
	a.logAction(err, false)
	if err != nil {
		var ee *proto.ExitError
		if !errors.As(err, &ee) || ee.Err != nil {
			fmt.Fprintf(a.stderr, "agent-display: %s\n", strings.TrimRight(err.Error(), "\n"))
		}
	}
	return ExitCode(err)
}

// signalled replaces an error that only says "context canceled", which
// is what most calls return when a signal cancelled the command's
// context, with one that says so. Errors that already explain what was
// done (an interrupted type, a cancelled wait for the input lock) are
// kept.
func signalled(ctx context.Context, cmd string, err error) error {
	if err == nil || ctx.Err() == nil || (!errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), context.Canceled.Error())) {
		return err
	}
	var ie *ctl.InterruptedError
	var we *ctl.WaitCancelledError
	if errors.As(err, &ie) || errors.As(err, &we) {
		return err
	}
	msg := cmd + " stopped by a signal before it finished"
	if isInput([]string{cmd}) {
		msg += "; some of its input may have been sent, so check the desktop before trying again"
	}
	return &proto.ExitError{Code: ExitCode(err), Err: errors.New(msg)}
}

// ExitCode maps an error to an exit status: 0 for nil, the code of a
// *proto.ExitError or of an error with an ExitCode() int method (such as
// *resolve.LookupError), else proto.ExitFailure.
func ExitCode(err error) int {
	if err == nil {
		return proto.ExitOK
	}
	if ee, ok := errors.AsType[*proto.ExitError](err); ok {
		return ee.Code
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return proto.ExitFailure
}

// usageErrorf is a usage error (exit 2).
func usageErrorf(format string, args ...any) error {
	return &proto.ExitError{Code: proto.ExitUsage, Err: fmt.Errorf(format, args...)}
}

// paths returns the user's paths, computed once. When the runtime
// directory exists it must be private (paths.CheckPrivateDir): a planted
// /tmp/agent-display-<uid> link or a directory open to others is an
// error, never read as "no sessions". An AGENT_DISPLAY_CONFIG that names
// a file that can't be read is an error here too, so every command that
// touches sessions refuses it, not only those that read the config.
func (a *app) paths() (paths.Paths, error) {
	p, err := a.rawPaths()
	if err != nil {
		return p, err
	}
	if err := a.checkConfigEnv(p); err != nil {
		return paths.Paths{}, err
	}
	if err := paths.CheckPrivateDir(p.Runtime); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return paths.Paths{}, fmt.Errorf("runtime directory: %w", err)
	}
	return p, nil
}

// rawPaths is paths without the runtime directory check, for the config
// file and doctor.
func (a *app) rawPaths() (paths.Paths, error) {
	if a.pathsCache == nil {
		p, err := paths.FromEnv(a.getenv, os.Getuid())
		if err != nil {
			return paths.Paths{}, err
		}
		a.pathsCache = &p
	}
	return *a.pathsCache, nil
}

// config loads the config file, once. A missing file means the
// defaults, except when AGENT_DISPLAY_CONFIG names it: then it is an
// error.
func (a *app) config() (config.Config, error) {
	if a.cfgCache == nil {
		p, err := a.rawPaths()
		if err != nil {
			return config.Config{}, err
		}
		if err := a.checkConfigEnv(p); err != nil {
			return config.Config{}, err
		}
		c, err := config.Load(p.ConfigPath, a.getenv)
		if err != nil {
			return config.Config{}, err
		}
		a.cfgCache = &c
	}
	return *a.cfgCache, nil
}

// checkConfigEnv fails when AGENT_DISPLAY_CONFIG is set and its file
// can't be found.
func (a *app) checkConfigEnv(p paths.Paths) error {
	if a.getenv(paths.EnvConfig) == "" {
		return nil
	}
	if _, err := os.Stat(p.ConfigPath); err != nil {
		return fmt.Errorf("%s names a config file that can't be read: %w", paths.EnvConfig, err)
	}
	return nil
}

// lookup finds the session a command targets: name is --session ("" if
// not given), then AGENT_DISPLAY_SESSION, then the process tree
// (resolve.Find). Errors are *resolve.LookupError (exit 4) or others.
func (a *app) lookup(name string) (proto.SessionInfo, error) {
	if name != "" && !proto.ValidName(name) {
		return proto.SessionInfo{}, usageErrorf("session name %q must match [a-z0-9][a-z0-9-]{0,31}", name)
	}
	p, err := a.paths()
	if err != nil {
		return proto.SessionInfo{}, err
	}
	f, err := resolve.Find(proc.Host, p, resolve.Query{Name: name, EnvName: a.getenv(sessenv.EnvSession), Caller: os.Getpid()})
	if err != nil {
		return proto.SessionInfo{}, err
	}
	s := f.Session
	a.resolved = &s
	return f.Session, nil
}

// How long commands wait for a session in state starting to become
// ready: an agent may background `session` and call `run` at once, and a
// session spends a few seconds starting Xvnc, openbox and the bus.
// readyWait is a little over the slowest start the session allows:
// Xvnc's 15 s ready timeout, 5 s for the bus and the wait for openbox.
var (
	readyWait = 30 * time.Second
	readyPoll = 100 * time.Millisecond
)

// lookupReady is lookup, then waits up to readyWait while the session is
// still starting (state starting, or no display yet). A session that is
// still starting after that is an error.
func (a *app) lookupReady(name string) (proto.SessionInfo, error) {
	s, err := a.lookup(name)
	if err != nil {
		return s, err
	}
	return awaitReady(a.ctx, s, func() (proto.SessionInfo, error) { return a.lookup(s.Name) })
}

// starting reports whether s can't be used yet.
func starting(s proto.SessionInfo) bool {
	return s.State == proto.StateStarting || s.Display == ""
}

// awaitReady returns s once again(), which looks the session up afresh,
// reports it past starting.
func awaitReady(ctx context.Context, s proto.SessionInfo, again func() (proto.SessionInfo, error)) (proto.SessionInfo, error) {
	deadline := time.Now().Add(readyWait)
	for starting(s) {
		if time.Now().After(deadline) {
			return s, fmt.Errorf("session %q is still starting after %v; wait for its ready line, then try again", s.Name, readyWait)
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(readyPoll):
		}
		n, err := again()
		if err != nil {
			if _, ok := errors.AsType[*resolve.LookupError](err); ok {
				return s, fmt.Errorf("session %q ended while starting", s.Name)
			}
			return s, err
		}
		s = n
	}
	return s, nil
}

// target is lookupReady plus the ctl.Target for the session.
func (a *app) target(name string) (ctl.Target, proto.SessionInfo, error) {
	s, err := a.lookupReady(name)
	if err != nil {
		return ctl.Target{}, s, err
	}
	p, _ := a.paths()
	c, err := a.config()
	if err != nil {
		return ctl.Target{}, s, err
	}
	return ctl.TargetFor(s, p, c.Session.MaxSize), s, nil
}

// flagSet is a command's flags. Flags and positional arguments may be
// mixed (`click 10 20 --button 3`); "--" ends the flags. Both -name and
// --name spellings work, as with package flag.
type flagSet struct {
	*flag.FlagSet
	a     *app
	usage string
	// note, if set, is printed under the usage line on -h.
	note string
}

// flags starts a flag set for a command. usage is the argument synopsis
// shown on errors and -h, e.g. "X Y [--button 1|2|3] [--double]".
func (a *app) flags(name, usage string) *flagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := &flagSet{FlagSet: fs, a: a, usage: usage}
	return f
}

// session registers -s and --session.
func (f *flagSet) session(p *string) {
	f.StringVar(p, "s", "", "session `NAME`")
	f.StringVar(p, "session", "", "session `NAME`")
}

// force registers --force for input commands.
func (f *flagSet) force(p *bool) {
	f.BoolVar(p, "force", false, "send input even while the human is using the desktop")
}

func (f *flagSet) printUsage(w io.Writer) {
	fmt.Fprintln(w, strings.TrimSpace("usage: agent-display "+f.Name()+" "+f.usage))
	if f.note != "" {
		fmt.Fprintln(w, f.note)
	}
	f.SetOutput(w)
	f.PrintDefaults()
	f.SetOutput(io.Discard)
}

func (f *flagSet) fail(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		f.printUsage(f.a.stdout)
		return flag.ErrHelp
	}
	return usageErrorf("%s: %v (usage: agent-display %s %s)", f.Name(), err, f.Name(), f.usage)
}

// parse parses flags anywhere in args and returns the positional
// arguments. An argument that reads as a negative integer ("-5") is a
// positional argument, not a flag, so `move -1 5` reaches the
// coordinate check instead of failing as an unknown flag; a flag's value
// ("--dy -3") is consumed by its flag as usual.
func (f *flagSet) parse(args []string) ([]string, error) {
	var pos []string
	for {
		if len(args) > 0 && isNegativeInt(args[0]) {
			pos = append(pos, args[0])
			args = args[1:]
			continue
		}
		if err := f.FlagSet.Parse(args); err != nil {
			return nil, f.fail(err)
		}
		rest := f.Args()
		used := len(args) - len(rest)
		if used > 0 && args[used-1] == "--" {
			return append(pos, rest...), nil
		}
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

func isNegativeInt(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	for _, c := range s[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// parseHead parses flags up to the first positional argument or "--" and
// returns everything after them untouched, for `run -- CMD...`.
func (f *flagSet) parseHead(args []string) ([]string, error) {
	if err := f.FlagSet.Parse(args); err != nil {
		return nil, f.fail(err)
	}
	return f.Args(), nil
}

// nargs checks the number of positional arguments.
func (f *flagSet) nargs(pos []string, min, max int) error {
	if len(pos) < min || (max >= 0 && len(pos) > max) {
		return usageErrorf("%s: wrong number of arguments (usage: agent-display %s %s)", f.Name(), f.Name(), f.usage)
	}
	return nil
}
