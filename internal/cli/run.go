package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// cmdRun is `run [--detach] [--cwd DIR] [-e NAME[=VALUE]]... [--json]
// [-s NAME] -- CMD...`.
//
// Foreground: print sessenv.ChromeWarning to stderr if any, then
// foreground: register with the session and exec CMD through
// launch.Command, without the caller's stdin on a backend that would
// otherwise need it passed through (Docker).
//
// --detach: send op run with argv, the absolute cwd and the caller's
// environment (callerEnv), and print the pid and log path.
func cmdRun(a *app, args []string) error {
	f := a.flags("run", "[--detach] [--cwd DIR] [-e NAME[=VALUE]]... [--json] [-s NAME] -- CMD...")
	var name, cwd string
	var detach, asJSON bool
	var sets envFlags
	f.session(&name)
	f.BoolVar(&detach, "detach", false, "hand CMD to the session, which owns it and logs its output")
	f.StringVar(&cwd, "cwd", "", "run CMD in `DIR` (default the current directory)")
	f.BoolVar(&asJSON, "json", false, "with --detach, print the pid and log path as JSON")
	f.envFlag(&sets)
	argv, err := f.parseHead(args)
	if err != nil {
		return err
	}
	if len(argv) == 0 || argv[0] == "" {
		return usageErrorf("run: no command (usage: agent-display run [--detach] [--cwd DIR] -- CMD...)")
	}
	if detach && len(argv) > proto.MaxRunArgs {
		return usageErrorf("run: --detach takes at most %d arguments (the session starts the command from its request); without --detach there is no limit", proto.MaxRunArgs)
	}
	if asJSON && !detach {
		return usageErrorf("run: --json needs --detach")
	}

	t, err := prepareRun(a, "run", name, cwd, sets)
	if err != nil {
		return err
	}
	if !detach {
		return foreground(a, t, argv, launch.Options{}, true)
	}
	if _, err := t.resolve(argv); err != nil {
		return err
	}
	if w := sessenv.ChromeWarning(unwrapArgv(argv)); w != "" {
		fmt.Fprintln(a.stderr, "agent-display: "+w)
	}
	var r proto.RunReply
	err = proto.Call(a.ctx, t.p.ControlSock(t.s.Name), proto.Request{Op: proto.OpRun, Argv: argv, Cwd: t.dir, Env: t.base}, &r)
	if errors.Is(err, context.DeadlineExceeded) {
		return proto.Exitf(proto.ExitRunFailed, "run: session %q did not answer within %v, so CMD may or may not have started; agent-display list shows the session's state", t.s.Name, proto.RequestTimeout)
	}
	if err != nil {
		return proto.Exitf(proto.ExitRunFailed, "run: session %q: %v", t.s.Name, err)
	}
	if asJSON {
		return json.NewEncoder(a.stdout).Encode(r)
	}
	_, err = fmt.Fprintf(a.stdout, "pid %d log %s\n", r.PID, r.Log)
	return err
}

// runTarget is where run, exec and shell start a program: the session,
// the working directory and the caller's part of the environment.
type runTarget struct {
	verb string
	s    proto.SessionInfo
	p    paths.Paths
	dir  string
	base []string
}

// prepareRun finds the session and checks the working directory for
// verb. Errors exit 125, or the lookup's own code.
func prepareRun(a *app, verb, name, cwd string, sets envFlags) (runTarget, error) {
	s, err := findSession(a, name)
	if err != nil {
		return runTarget{}, runFailed(err)
	}
	dir, err := runDir(cwd)
	if err != nil {
		return runTarget{}, runFailed(err)
	}
	p, err := a.paths()
	if err != nil {
		return runTarget{}, runFailed(err)
	}
	c, err := a.config()
	if err != nil {
		return runTarget{}, runFailed(err)
	}
	return runTarget{verb: verb, s: s, p: p, dir: dir, base: callerEnv(s, c.Session.ForwardEnv, a.environ, sets)}, nil
}

// env is the program's environment, with run token run ("" for none).
func (t runTarget) env(run string) []string {
	d := sessenv.ForSession(t.s, t.p)
	d.Run = run
	return sessenv.Build(t.base, d)
}

// resolve returns argv with argv[0] resolved as the target runs it: on a
// local session through the session environment's PATH (exit 127 when
// not found, 126 when not executable), elsewhere unchanged, for the
// backend's own PATH.
func (t runTarget) resolve(argv []string) ([]string, error) {
	if !launch.Local(t.s) {
		return argv, nil
	}
	path, err := sessenv.LookPath(argv[0], t.env(""), t.dir)
	if err != nil {
		return nil, lookPathErrorFor(t.verb, err)
	}
	return append([]string{path}, argv[1:]...), nil
}

// foreground runs argv on the session in place of this process: it
// resolves argv[0] (resolve), prints sessenv.ChromeWarning to stderr when
// warn is set, registers os.Getpid() with the session (op register, with
// argv and cwd; failure exits 125) so that teardown ends the program,
// then execs what launch.Command gives for the backend, with o (exit
// 127 not found, 126 not executable, 125 for other failures before the
// exec). On success it doesn't return, and the exit status is the
// program's.
func foreground(a *app, t runTarget, argv []string, o launch.Options, warn bool) error {
	target, err := t.resolve(argv)
	if err != nil {
		return err
	}
	if w := sessenv.ChromeWarning(unwrapArgv(argv)); warn && w != "" {
		fmt.Fprintln(a.stderr, "agent-display: "+w)
	}
	// Register this process before exec: exec keeps the pid, so the
	// session tracks CMD from its first instruction and kills it at
	// teardown even though it is not the session's child.
	self, _ := selfIdentity()
	req := proto.Request{Op: proto.OpRegister, PID: os.Getpid(), Argv: registerArgv(argv), Cwd: t.dir}
	if self.PID == req.PID {
		req.Start = self.Start
	}
	// AGENT_DISPLAY_RUN=<pid>:<start> marks CMD and everything it
	// starts, so the session finds descendants that daemonized and
	// reparented away when it tears down.
	run := ""
	if req.Start != 0 {
		run = sessenv.RunToken(proto.Identity{PID: req.PID, Start: req.Start})
	}
	env := t.env(run)
	if err := proto.Call(a.ctx, t.p.ControlSock(t.s.Name), req, nil); err != nil {
		return proto.Exitf(proto.ExitRunFailed, "%s: registering with session %q: %v", t.verb, t.s.Name, err)
	}
	lc, err := launch.Command(t.s, target, env, t.dir, a.environ, o)
	if err != nil {
		return proto.Exitf(proto.ExitRunFailed, "%s: %v", t.verb, err)
	}
	args := lc.Args
	if launch.Local(t.s) {
		// The program sees the name it was given, as from a shell.
		args[0] = argv[0]
	}
	bin := lc.Path
	if !strings.Contains(bin, "/") {
		// The backend's launcher (docker), from the caller's PATH.
		if bin, err = sessenv.LookPath(lc.Path, lc.Env, t.dir); err != nil {
			return lookPathErrorFor(t.verb, err)
		}
	}
	if lc.Dir != "" {
		if err := chdir(lc.Dir); err != nil {
			return proto.Exitf(proto.ExitRunFailed, "%s: %v", t.verb, err)
		}
	}
	if lc.Signal != nil {
		return foregroundRemote(a, t.verb, bin, args, lc, o)
	}
	// This process becomes CMD, so its action log entry goes now,
	// without an exit status. The common reasons execve fails are
	// checked first, so such a failure is logged with its exit status
	// instead.
	if err := execCheck(bin); err != nil {
		return execErrorFor(t.verb, bin, err)
	}
	a.logAction(nil, true)
	err = execve(bin, args, lc.Env)
	// execve failed for a reason execCheck can't see (a format the kernel
	// doesn't run, an argument list over the limit): Main logs the exit
	// status too, as a second entry.
	a.actionDone = false
	return execErrorFor(t.verb, bin, err)
}

// execCheck returns the error execve would return for path when path is
// missing, a directory or not executable, or names a #! interpreter that
// is missing or not executable. Relative paths are resolved against the
// working directory, as execve does.
func execCheck(path string) error {
	fi, err := os.Stat(path)
	if pe, ok := errors.AsType[*os.PathError](err); ok {
		return pe.Err
	} else if err != nil {
		return err
	}
	if fi.IsDir() {
		return syscall.EISDIR
	}
	if err := syscall.Access(path, accessExecute); err != nil {
		return err
	}
	interp := shebangInterpreter(path)
	if interp == "" {
		return nil
	}
	if err := syscall.Access(interp, accessExecute); err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			return syscall.ENOENT
		}
		return err
	}
	return nil
}

// accessExecute is access(2)'s X_OK.
const accessExecute = 1

// shebangInterpreter returns the interpreter named on path's #! line,
// or "" when path doesn't start with one or can't be read.
func shebangInterpreter(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 256)
	n, _ := io.ReadFull(f, buf)
	line, ok := strings.CutPrefix(string(buf[:n]), "#!")
	if !ok {
		return ""
	}
	line, _, _ = strings.Cut(line, "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// forwardedSignals are the signals a foreground run passes on to a
// command that runs elsewhere: an interrupt from the terminal, teardown's
// SIGTERM, and a closed terminal.
var forwardedSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// foregroundRemote runs bin (docker exec) as a child instead of in place
// of this process, because a signal to the docker client doesn't reach
// the command in the container: this process catches forwardedSignals
// and passes each on through lc.Signal, then exits with the command's
// status. Without a terminal the client gets its own process group, so
// the terminal's ctrl-C reaches the command only through lc.Signal and
// its output isn't cut short; an interactive shell (o.TTY) stays in the
// terminal's foreground group, where docker passes keys, ctrl-C among
// them, to the container's terminal.
func foregroundRemote(a *app, verb, bin string, args []string, lc launch.Cmd, o launch.Options) error {
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, forwardedSignals...)
	defer signal.Stop(sigs)
	cmd := exec.Command(bin, args[1:]...)
	cmd.Args, cmd.Env, cmd.ExtraFiles = args, lc.Env, lc.Files
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, a.stdout, a.stderr
	if !o.TTY {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	err := cmd.Start()
	lc.Close()
	if err != nil {
		return execErrorFor(verb, bin, err)
	}
	code := forwardSignals(cmd, sigs, lc.Signal, a.stderr)
	if code == 0 {
		return nil
	}
	return &proto.ExitError{Code: code}
}

// forwardSignals waits for the started cmd, passing each signal from
// sigs on through remote. When remote fails the signal goes to cmd
// itself, so the client at least ends. It returns the exit status as a
// shell reports it (128+n for signal n).
func forwardSignals(cmd *exec.Cmd, sigs <-chan os.Signal, remote func(syscall.Signal) error, stderr io.Writer) int {
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	for {
		select {
		case s := <-sigs:
			sig, ok := s.(syscall.Signal)
			if !ok {
				continue
			}
			if err := remote(sig); err != nil {
				fmt.Fprintf(stderr, "agent-display: passing %v on to the command: %v\n", sig, err)
				cmd.Process.Signal(sig)
			}
		case <-done:
			ps := cmd.ProcessState
			if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			return ps.ExitCode()
		}
	}
}

// registerArgv is the command line a foreground run registers, for
// list and the dashboard only: capped to proto.MaxStoredArgv bytes and
// proto.MaxRunArgs elements, so a long command line never fails the run.
// exec gets the whole argv.
func registerArgv(argv []string) []string {
	out := proto.CapArgv(argv, proto.MaxStoredArgv)
	if len(out) > proto.MaxRunArgs {
		out = slices.Clone(out[:proto.MaxRunArgs])
		out[len(out)-1] += proto.TruncatedMark
	}
	return out
}

// runFailed gives an error from before CMD could start exit 125, keeping
// the code of errors that carry one (exit 4 for a failed lookup, 2 for
// usage).
func runFailed(err error) error {
	var ec interface{ ExitCode() int }
	var ee *proto.ExitError
	if errors.As(err, &ee) || errors.As(err, &ec) {
		return err
	}
	return &proto.ExitError{Code: proto.ExitRunFailed, Err: err}
}

// runDir returns the absolute working directory for CMD: dir made
// absolute against the current directory, or the current directory.
func runDir(dir string) (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if dir == "" {
		return wd, nil
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(wd, dir)
	}
	dir = filepath.Clean(dir)
	fi, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("--cwd: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("--cwd: %s is not a directory", dir)
	}
	return dir, nil
}

// lookPathErrorFor maps sessenv.LookPath's error for verb: not found is
// 127, anything else (a directory, no execute bit) 126.
func lookPathErrorFor(verb string, err error) error {
	if errors.Is(err, sessenv.ErrNotFound) {
		return &proto.ExitError{Code: proto.ExitNotFound, Err: fmt.Errorf("%s: %w", verb, err)}
	}
	return &proto.ExitError{Code: proto.ExitNotExecutable, Err: fmt.Errorf("%s: %w", verb, err)}
}

// execError is execErrorFor run.
func execError(path string, err error) error { return execErrorFor("run", path, err) }

// execErrorFor maps a failed execve for verb. ENOENT here means the file
// vanished or its interpreter (the #! line) doesn't exist, which shells
// also report as 127.
func execErrorFor(verb, path string, err error) error {
	code := proto.ExitRunFailed
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENOTDIR):
		code = proto.ExitNotFound
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.ENOEXEC), errors.Is(err, syscall.EISDIR),
		errors.Is(err, syscall.EPERM), errors.Is(err, syscall.ETXTBSY), errors.Is(err, syscall.ELOOP),
		badExecutable(err):
		code = proto.ExitNotExecutable
	}
	if code == proto.ExitNotFound {
		if _, serr := os.Stat(path); serr == nil {
			return &proto.ExitError{Code: code, Err: fmt.Errorf("%s: %s: interpreter named on its #! line not found", verb, path)}
		}
	}
	return &proto.ExitError{Code: code, Err: fmt.Errorf("%s: %s: %w", verb, path, err)}
}
