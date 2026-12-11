package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func writeExec(t *testing.T, dir, name, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func okHandler(context.Context, proto.Request) (any, error) { return proto.Empty{}, nil }

func TestRunUsage(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range [][]string{
		{"run"},
		{"run", "--"},
		{"run", "--json", "--", "true"},
		{"run", "--bogus", "--", "true"},
		{"run", "--cwd"},
	} {
		a, _, errb := e.app()
		if code := a.main(args); code != proto.ExitUsage {
			t.Errorf("%q: exit %d, want 2 (%s)", args, code, errb)
		}
	}
}

func TestRunLookupErrors(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, proto.SessionInfo{}, &resolve.LookupError{Reason: "no session belongs to this process tree"})
	a, _, errb := e.app()
	if code := a.main([]string{"run", "--", "true"}); code != proto.ExitNoSession {
		t.Errorf("lookup error: exit %d, want 4", code)
	}
	if !strings.Contains(errb.String(), "no session belongs") {
		t.Errorf("stderr %q", errb)
	}
	useSession(t, proto.SessionInfo{}, errors.New("broken"))
	a, _, _ = e.app()
	if code := a.main([]string{"run", "--", "true"}); code != proto.ExitRunFailed {
		t.Errorf("other error: exit %d, want 125", code)
	}
}

func TestRunCommandErrors(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	writeExec(t, bin, "plain", "#!/bin/sh\n", 0o644)
	os.Mkdir(filepath.Join(bin, "adir"), 0o755)
	e.vars["PATH"] = bin
	useSession(t, e.session("demo"), nil)
	fake := e.serve(t, "demo", okHandler)
	swap(t, &execve, func(string, []string, []string) error { t.Error("exec called"); return nil })
	for _, c := range []struct {
		argv []string
		code int
	}{
		{[]string{"missing-program"}, proto.ExitNotFound},
		{[]string{filepath.Join(bin, "nope")}, proto.ExitNotFound},
		{[]string{"plain"}, proto.ExitNotFound}, // not executable, so not found on PATH
		{[]string{filepath.Join(bin, "plain")}, proto.ExitNotExecutable},
		{[]string{filepath.Join(bin, "adir")}, proto.ExitNotExecutable},
	} {
		for _, detach := range []bool{false, true} {
			args := []string{"run"}
			if detach {
				args = append(args, "--detach")
			}
			a, _, errb := e.app()
			if code := a.main(append(append(args, "--"), c.argv...)); code != c.code {
				t.Errorf("%q detach=%v: exit %d, want %d (%s)", c.argv, detach, code, c.code, errb)
			}
		}
	}
	a, _, _ := e.app()
	if code := a.main([]string{"run", "--cwd", filepath.Join(e.root, "nodir"), "--", testutil.True(t)}); code != proto.ExitRunFailed {
		t.Errorf("bad --cwd: exit %d, want 125", code)
	}
	if n := len(fake.requests()); n != 0 {
		t.Errorf("%d requests reached the session for commands that can't run", n)
	}
}

func TestRunForegroundRegistersThenExecs(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	prog := writeExec(t, bin, "prog", "#!/bin/sh\n", 0o755)
	e.vars["PATH"] = bin
	e.vars["WAYLAND_DISPLAY"] = "wayland-1"
	e.vars["QT_QPA_PLATFORM"] = "wayland"
	e.vars["HYPRLAND_INSTANCE_SIGNATURE"] = "abc_1_2"
	e.vars["SWAYSOCK"] = "/run/user/1000/sway-ipc.sock"
	useSession(t, e.session("demo"), nil)
	fake := e.serve(t, "demo", okHandler)
	var dirs []string
	swap(t, &chdir, func(d string) error { dirs = append(dirs, d); return nil })
	var gotPath string
	var gotArgv, gotEnv []string
	var regsAtExec int
	swap(t, &execve, func(path string, argv, env []string) error {
		gotPath, gotArgv, gotEnv = path, argv, env
		regsAtExec = len(fake.requests())
		return syscall.ENOEXEC
	})
	a, _, errb := e.app()
	code := a.main([]string{"run", "-s", "demo", "--cwd", bin, "--", "prog", "--detach", "x"})
	if code != proto.ExitNotExecutable {
		t.Errorf("exit %d, want 126 from the faked ENOEXEC (%s)", code, errb)
	}
	reqs := fake.requests()
	if len(reqs) != 1 || regsAtExec != 1 {
		t.Fatalf("requests %+v, %d before exec", reqs, regsAtExec)
	}
	r := reqs[0]
	if r.Op != proto.OpRegister || r.PID != os.Getpid() || r.Cwd != bin || !slices.Equal(r.Argv, []string{"prog", "--detach", "x"}) {
		t.Errorf("register %+v", r)
	}
	if gotPath != prog || !slices.Equal(gotArgv, []string{"prog", "--detach", "x"}) || !slices.Equal(dirs, []string{bin}) {
		t.Errorf("exec %q %q in %q", gotPath, gotArgv, dirs)
	}
	want := map[string]string{"DISPLAY": ":101", "QT_QPA_PLATFORM": "xcb", "AGENT_DISPLAY_SESSION": "demo",
		// The URL opener shims come first in PATH.
		"XAUTHORITY": e.p.Xauthority("demo"), "PATH": e.p.ShimDir("demo", 4242, 99) + ":" + bin,
		// The run's own identity, as registered, marks CMD's descendants.
		sessenv.EnvRun: sessenv.RunToken(proto.Identity{PID: r.PID, Start: r.Start})}
	if r.Start == 0 {
		t.Error("register sent no start time")
	}
	for k, v := range want {
		if got, _ := sessenv.Get(gotEnv, k); got != v {
			t.Errorf("%s=%q, want %q", k, got, v)
		}
	}
	if got, _ := sessenv.Get(gotEnv, "WAYLAND_DISPLAY"); got != sessenv.NoWayland {
		t.Errorf("WAYLAND_DISPLAY=%q", got)
	}
	for _, k := range []string{"HYPRLAND_INSTANCE_SIGNATURE", "SWAYSOCK"} {
		if _, ok := sessenv.Get(gotEnv, k); ok {
			t.Errorf("%s kept", k)
		}
	}
}

func TestRunRegisterFailure(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	swap(t, &execve, func(string, []string, []string) error { t.Error("exec after failed register"); return nil })
	a, _, errb := e.app()
	if code := a.main([]string{"run", "--", testutil.True(t)}); code != proto.ExitRunFailed {
		t.Errorf("no socket: exit %d, want 125 (%s)", code, errb)
	}
	e.serve(t, "demo", func(context.Context, proto.Request) (any, error) {
		return nil, &proto.RemoteError{Code: proto.CodeStopping, Message: "session is stopping"}
	})
	a, _, errb = e.app()
	if code := a.main([]string{"run", "--", testutil.True(t)}); code != proto.ExitRunFailed || !strings.Contains(errb.String(), "stopping") {
		t.Errorf("refused: exit %d, want 125 (%s)", code, errb)
	}
}

func TestRunDetach(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	writeExec(t, bin, "chromium", "#!/bin/sh\n", 0o755)
	e.vars["PATH"] = bin
	useSession(t, e.session("demo"), nil)
	fake := e.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		return proto.RunReply{PID: 777, Log: "/state/demo/1.log"}, nil
	})
	swap(t, &execve, func(string, []string, []string) error { t.Error("exec in detach mode"); return nil })
	a, out, errb := e.app()
	if code := a.main([]string{"run", "--detach", "--", "chromium", "https://example.org"}); code != 0 {
		t.Fatalf("exit %d (%s)", code, errb)
	}
	if out.String() != "pid 777 log /state/demo/1.log\n" {
		t.Errorf("stdout %q", out)
	}
	if !strings.Contains(errb.String(), "--user-data-dir") {
		t.Errorf("no Chrome warning: %q", errb)
	}
	wd, _ := os.Getwd()
	r := fake.requests()[0]
	if r.Op != proto.OpRun || r.Cwd != wd || !slices.Equal(r.Argv, []string{"chromium", "https://example.org"}) || !slices.Contains(r.Env, "PATH="+bin) {
		t.Errorf("run request %+v", r)
	}
	a, out, errb = e.app()
	if code := a.main([]string{"run", "--detach", "--json", "--", "chromium", "--user-data-dir=/tmp/p"}); code != 0 {
		t.Fatalf("json: exit %d (%s)", code, errb)
	}
	var rr proto.RunReply
	if err := json.Unmarshal(out.Bytes(), &rr); err != nil || rr.PID != 777 {
		t.Errorf("json %q %v", out, err)
	}
	if errb.Len() != 0 {
		t.Errorf("warning despite --user-data-dir: %q", errb)
	}
}

func TestRunDetachRefused(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	e.serve(t, "demo", func(context.Context, proto.Request) (any, error) { return nil, errors.New("spawn failed") })
	a, _, errb := e.app()
	if code := a.main([]string{"run", "--detach", "--", testutil.True(t)}); code != proto.ExitRunFailed || !strings.Contains(errb.String(), "spawn failed") {
		t.Errorf("exit %d (%s)", code, errb)
	}
}

func TestExecErrorCodes(t *testing.T) {
	for err, code := range map[error]int{
		syscall.ENOENT: 127, syscall.ENOTDIR: 127, syscall.EACCES: 126, syscall.ENOEXEC: 126,
		syscall.EISDIR: 126, syscall.E2BIG: 125, syscall.ENOMEM: 125,
	} {
		if got := ExitCode(execError("/x", err)); got != code {
			t.Errorf("%v: %d, want %d", err, got, code)
		}
	}
}

// The helper process for TestRunRealExec: it runs `agent-display run`
// against the fake session named in the environment, so the real
// syscall.Exec replaces it.
func TestRunHelperProcess(t *testing.T) {
	if os.Getenv("AGENT_DISPLAY_RUN_HELPER") != "1" {
		t.Skip("helper process")
	}
	var s proto.SessionInfo
	if err := json.Unmarshal([]byte(os.Getenv("AGENT_DISPLAY_RUN_HELPER_SESSION")), &s); err != nil {
		os.Exit(99)
	}
	findSession = func(*app, string) (proto.SessionInfo, error) { return s, nil }
	args := os.Args[slices.Index(os.Args, "--")+1:]
	a := &app{ctx: context.Background(), stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv, environ: os.Environ()}
	os.Exit(a.main(args))
}

func TestRunRealExec(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	writeExec(t, bin, "show", "#!/bin/sh\necho \"$$ $DISPLAY $AGENT_DISPLAY_SESSION $PWD ${WAYLAND_DISPLAY-unset} $*\"\nexit 7\n", 0o755)
	writeExec(t, bin, "badinterp", "#!/nonexistent/interpreter\n", 0o755)
	writeExec(t, bin, "garbage", "\x7fELF garbage that is not a program", 0o755)
	s := e.session("demo")
	fake := e.serve(t, "demo", okHandler)
	sj, _ := json.Marshal(s)

	run := func(args ...string) (string, int, int) {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestRunHelperProcess$", "--"}, args...)...)
		cmd.Env = append(e.environ(), "AGENT_DISPLAY_RUN_HELPER=1", "AGENT_DISPLAY_RUN_HELPER_SESSION="+string(sj),
			"PATH="+bin+":/usr/bin:/bin", "WAYLAND_DISPLAY=wayland-0")
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		if errb.Len() > 0 {
			t.Logf("stderr: %s", errb.String())
		}
		return out.String(), cmd.ProcessState.ExitCode(), cmd.Process.Pid
	}

	out, code, pid := run("run", "--cwd", bin, "--", "show", "a", "b")
	if code != 7 {
		t.Fatalf("exit %d, want the command's 7; output %q", code, out)
	}
	want := strconv.Itoa(pid) + " :101 demo " + bin + " " + sessenv.NoWayland + " a b\n"
	if out != want {
		t.Errorf("output %q, want %q", out, want)
	}
	reqs := fake.requests()
	if len(reqs) != 1 || reqs[0].Op != proto.OpRegister || reqs[0].PID != pid {
		t.Errorf("registration %+v, want pid %d", reqs, pid)
	}
	if _, code, _ := run("run", "--", "badinterp"); code != proto.ExitNotFound {
		t.Errorf("missing interpreter: exit %d, want 127", code)
	}
	if _, code, _ := run("run", "--", "garbage"); code != proto.ExitNotExecutable {
		t.Errorf("not a program: exit %d, want 126", code)
	}
	if _, code, _ := run("run", "--", "no-such-program"); code != proto.ExitNotFound {
		t.Errorf("not found: exit %d, want 127", code)
	}
}

// TestRunLongArgv: a foreground run with more than 256 arguments or a
// huge one registers a capped copy and execs all of it.
func TestRunLongArgv(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	writeExec(t, bin, "prog", "#!/bin/sh\n", 0o755)
	e.vars["PATH"] = bin
	useSession(t, e.session("demo"), nil)
	fake := e.serve(t, "demo", okHandler)
	swap(t, &chdir, func(string) error { return nil })
	var gotArgv []string
	swap(t, &execve, func(path string, argv, env []string) error {
		gotArgv = argv
		return syscall.ENOEXEC
	})
	many := []string{"prog"}
	for i := range 400 {
		many = append(many, fmt.Sprint(i))
	}
	big := []string{"prog", strings.Repeat("x", 70000), "tail"}
	for _, argv := range [][]string{many, big} {
		a, _, errb := e.app()
		if code := a.main(append([]string{"run", "-s", "demo", "--"}, argv...)); code != proto.ExitNotExecutable {
			t.Errorf("%d args: exit %d (%s)", len(argv), code, errb)
		}
		if !slices.Equal(gotArgv, argv) {
			t.Errorf("%d args: exec got %d", len(argv), len(gotArgv))
		}
		reqs := fake.requests()
		r := reqs[len(reqs)-1]
		total := 0
		for _, s := range r.Argv {
			total += len(s)
		}
		if r.Op != proto.OpRegister || len(r.Argv) > proto.MaxRunArgs || total > proto.MaxStoredArgv+len(proto.TruncatedMark) ||
			!strings.HasSuffix(r.Argv[len(r.Argv)-1], proto.TruncatedMark) || r.Argv[0] != "prog" {
			t.Errorf("%d args: registered %d elements, %d bytes", len(argv), len(r.Argv), total)
		}
	}
	// --detach still has the session's limit.
	a, _, _ := e.app()
	if code := a.main(append([]string{"run", "--detach", "-s", "demo", "--"}, many...)); code != proto.ExitUsage {
		t.Errorf("--detach with %d args: exit %d", len(many), code)
	}
}
