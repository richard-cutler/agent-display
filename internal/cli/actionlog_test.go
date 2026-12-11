package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// entryFor builds the entry command name would log for args, with
// stdin as what textArg read (nil: nothing).
func entryFor(t *testing.T, name string, args []string, stdin *string, err error, exec bool) proto.Action {
	t.Helper()
	c, ok := lookupCommand(name)
	if !ok {
		t.Fatalf("no command %s", name)
	}
	a, _, _ := testApp()
	a.cmd, a.cmdArgs, a.started, a.stdinText = c, args, time.Now().Add(-25*time.Millisecond), stdin
	return a.actionEntry(err, exec)
}

func TestActionEntryRedaction(t *testing.T) {
	stdin := "from stdin"
	big := strings.Repeat("x", 5000)
	tests := []struct {
		name  string
		cmd   string
		args  []string
		stdin *string
		want  []string
	}{
		{"type logs its text", "type", []string{"hello world", "-s", "demo"}, nil, []string{"hello world", "-s", "demo"}},
		{"type --secret hides the text", "type", []string{"--secret", "hunter2"}, nil, []string{"--secret", "(7 characters, hidden)"}},
		{"type --secret after the text", "type", []string{"pässword", "--force", "--secret"}, nil, []string{"(8 characters, hidden)", "--force", "--secret"}},
		{"type --secret=false logs it", "type", []string{"--secret=false", "plain"}, nil, []string{"--secret=false", "plain"}},
		{"type text after --", "type", []string{"--secret", "--", "--x"}, nil, []string{"--secret", "--", "(3 characters, hidden)"}},
		{"type - logs stdin", "type", []string{"-"}, &stdin, []string{"from stdin"}},
		{"type - --secret", "type", []string{"-", "--secret"}, &stdin, []string{"(10 characters, hidden)", "--secret"}},
		{"type -s value is not the text", "type", []string{"-s", "demo", "--secret", "abc"}, nil, []string{"-s", "demo", "--secret", "(3 characters, hidden)"}},
		{"clip --set", "clip", []string{"--set", "s3cret"}, nil, []string{"--set", "(6 characters, hidden)"}},
		{"clip --set=", "clip", []string{"--set=s3cret", "--force"}, nil, []string{"--set=(6 characters, hidden)", "--force"}},
		{"clip -set -", "clip", []string{"-set", "-"}, &stdin, []string{"-set", "(10 characters, hidden)"}},
		{"clip read", "clip", []string{"--raw"}, nil, []string{"--raw"}},
		{"run -e", "run", []string{"-e", "TOKEN=abc", "-e", "HOME", "--detach", "--", "env", "-e", "X=1"}, nil, []string{"-e", "TOKEN", "-e", "HOME", "--detach", "--", "env", "-e", "X=1"}},
		{"exec -e=", "exec", []string{"--e=A=b=c", "--cwd", "/tmp", "sh", "-e", "Y=2"}, nil, []string{"--e=A", "--cwd", "/tmp", "sh", "-e", "Y=2"}},
		{"shell -e", "shell", []string{"-s", "x", "-e", "K=V"}, nil, []string{"-s", "x", "-e", "K"}},
		{"answer --text", "answer", []string{"Done", "--text", "123456"}, nil, []string{"Done", "--text", "(6 characters, hidden)"}},
		{"answer --text= --decline", "answer", []string{"--decline", "-text=no way", "-s", "demo"}, nil, []string{"--decline", "-text=(6 characters, hidden)", "-s", "demo"}},
		{"answer without text", "answer", []string{"Done"}, nil, []string{"Done"}},
		{"ask logs its message", "ask", []string{"--choice", "Done", "--timeout", "10m", "Log in,\nthen press Done"}, nil, []string{"--choice", "Done", "--timeout", "10m", "Log in,\nthen press Done"}},
		{"wait as given", "wait", []string{"--window", "(?i)firefox", "--timeout", "1m"}, nil, []string{"--window", "(?i)firefox", "--timeout", "1m"}},
		{"click as given", "click", []string{"640", "-1", "--button", "3"}, nil, []string{"640", "-1", "--button", "3"}},
		{"run argv is cut", "run", []string{"--", "echo", big}, nil, []string{"--", "echo", big[:proto.MaxActionArgBytes-6] + proto.TruncatedMark}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := entryFor(t, tt.cmd, tt.args, tt.stdin, nil, false)
			if !slices.Equal(e.Args, tt.want) {
				t.Errorf("args %q, want %q", e.Args, tt.want)
			}
			if e.Command != tt.cmd || e.Source != proto.ActionAgent || e.Exit == nil || *e.Exit != 0 || e.Error != "" || e.Exec {
				t.Errorf("entry %+v", e)
			}
			if e.DurationMS < 25 || e.Time.IsZero() {
				t.Errorf("time %v duration %d", e.Time, e.DurationMS)
			}
		})
	}
	// The command's own arguments are left alone.
	args := []string{"--secret", "hunter2"}
	entryFor(t, "type", args, nil, nil, false)
	if args[1] != "hunter2" {
		t.Error("redaction changed the command's arguments")
	}
}

func TestActionEntryOutcome(t *testing.T) {
	e := entryFor(t, "click", []string{"1", "2"}, nil, &proto.ExitError{Code: proto.ExitHumanActive, Err: errors.New(proto.HumanActiveMessage)}, false)
	if e.Exit == nil || *e.Exit != 3 || e.Error != proto.HumanActiveMessage {
		t.Errorf("human active: %+v", e)
	}
	e = entryFor(t, "exec", []string{"--", "false"}, nil, &proto.ExitError{Code: 1}, false)
	if e.Exit == nil || *e.Exit != 1 || e.Error != "" {
		t.Errorf("exit status without a message: %+v", e)
	}
	long := strings.Repeat("é", 300) + "\nsecond line"
	e = entryFor(t, "focus", []string{"0x1"}, nil, errors.New(long), false)
	if *e.Exit != 1 || e.Error != strings.Repeat("é", 197)+"..." {
		t.Errorf("long error: %q", e.Error)
	}
	e = entryFor(t, "run", []string{"--", "xterm"}, nil, nil, true)
	if !e.Exec || e.Exit != nil {
		t.Errorf("exec: %+v", e)
	}
}

// fakeActionSession is a live session named demo (this test process)
// whose control socket answers run and records action entries.
func fakeActionSession(t *testing.T, actionErr error) (*testEnv, *fakeSession) {
	t.Helper()
	te := newTestEnv(t)
	liveSession(t, te, te.session("demo"))
	fs := te.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		switch req.Op {
		case proto.OpAction:
			if actionErr != nil {
				return nil, actionErr
			}
			return proto.Empty{}, nil
		case proto.OpRun:
			if req.Argv[0] == testutil.False(t) {
				return nil, errors.New("no such thing")
			}
			return proto.RunReply{PID: 77, Log: "/x/1.log"}, nil
		case proto.OpActions:
			return proto.ActionsReply{Actions: []proto.Action{}}, nil
		case proto.OpRegister:
			return proto.Empty{}, nil
		}
		return nil, fmt.Errorf("unexpected op %s", req.Op)
	})
	return te, fs
}

func actionsSent(fs *fakeSession) []proto.Action {
	var out []proto.Action
	for _, r := range fs.requests() {
		if r.Op == proto.OpAction {
			out = append(out, *r.Action)
		}
	}
	return out
}

func TestMainLogsSessionCommands(t *testing.T) {
	te, fs := fakeActionSession(t, nil)
	code, out, errOut := runEnv(te, "-s", "demo", "run", "--detach", "-e", "TOKEN=abc", "--", testutil.True(t), "x")
	if code != 0 || !strings.Contains(out, "pid 77") || errOut != "" {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	code, _, _ = runEnv(te, "run", "-s", "demo", "--detach", "--", testutil.False(t))
	if code != proto.ExitRunFailed {
		t.Fatalf("failing run: %d", code)
	}
	got := actionsSent(fs)
	if len(got) != 2 {
		t.Fatalf("entries %+v", got)
	}
	want := []string{"-s", "demo", "--detach", "-e", "TOKEN", "--", testutil.True(t), "x"}
	if e := got[0]; e.Command != "run" || !slices.Equal(e.Args, want) || *e.Exit != 0 || e.Source != proto.ActionAgent || e.Who != nil {
		t.Errorf("first entry %+v", e)
	}
	if e := got[1]; *e.Exit != proto.ExitRunFailed || !strings.Contains(e.Error, "no such thing") {
		t.Errorf("second entry %+v", e)
	}

	// Not logged: commands without a session, unlogged commands, and a
	// usage error before the lookup.
	runEnv(te, "actions", "-s", "demo")
	runEnv(te, "run", "-s", "demo")
	runEnv(te, "list")
	if n := len(actionsSent(fs)); n != 2 {
		t.Errorf("%d entries, want still 2", n)
	}
}

// A foreground run whose CMD can't be exec'd logs the exit status it
// ends with, and not an entry that says CMD took over the process.
func TestForegroundExecFailureLogged(t *testing.T) {
	te, fs := fakeActionSession(t, nil)
	swap(t, &chdir, func(string) error { return nil })
	execs := 0
	var execErr error
	swap(t, &execve, func(string, []string, []string) error { execs++; return execErr })
	bin := filepath.Join(te.root, "bin")
	os.Mkdir(bin, 0o755)
	noInterp := writeExec(t, bin, "nointerp", "#!/no/such/interpreter -x\n", 0o755)
	badInterp := writeExec(t, bin, "badinterp", "#!"+writeExec(t, bin, "plain", "data\n", 0o644)+"\n", 0o755)
	for _, c := range []struct {
		cmd  string
		prog string
		code int
	}{{"run", noInterp, proto.ExitNotFound}, {"exec", badInterp, proto.ExitNotExecutable}} {
		before := len(actionsSent(fs))
		code, _, errOut := runEnv(te, c.cmd, "-s", "demo", "--", c.prog)
		if code != c.code {
			t.Fatalf("%s %s: exit %d, want %d (%s)", c.cmd, c.prog, code, c.code, errOut)
		}
		got := actionsSent(fs)[before:]
		if len(got) != 1 || got[0].Exec || got[0].Exit == nil || *got[0].Exit != c.code || got[0].Error == "" {
			t.Errorf("%s %s: entries %+v", c.cmd, c.prog, got)
		}
	}
	if execs != 0 {
		t.Errorf("execve called %d times for programs that can't run", execs)
	}

	// A failure only execve sees adds an entry with the status after the
	// one sent before execve.
	execErr = syscall.ENOEXEC
	ok := writeExec(t, bin, "ok", "#!/bin/sh\n", 0o755)
	before := len(actionsSent(fs))
	if code, _, errOut := runEnv(te, "run", "-s", "demo", "--", ok); code != proto.ExitNotExecutable {
		t.Fatalf("ENOEXEC: exit %d (%s)", code, errOut)
	}
	got := actionsSent(fs)[before:]
	if len(got) != 2 || !got[0].Exec || got[1].Exec || got[1].Exit == nil || *got[1].Exit != proto.ExitNotExecutable {
		t.Errorf("ENOEXEC: entries %+v", got)
	}
}

func TestMainActionLogFailure(t *testing.T) {
	te, fs := fakeActionSession(t, errors.New("disk on fire"))
	code, out, errOut := runEnv(te, "run", "-s", "demo", "--detach", "--", testutil.True(t))
	if code != 0 || !strings.Contains(out, "pid 77") {
		t.Fatalf("a failed log changed the command: %d %q", code, out)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, "warning: session demo did not record this command in its action log: disk on fire") {
		t.Errorf("stderr %q", errOut)
	}
	if len(actionsSent(fs)) != 1 {
		t.Error("no entry tried")
	}

	// An older session without the op, or one that is stopping, is not
	// worth a warning.
	for _, err := range []error{
		&proto.RemoteError{Code: proto.CodeUnknownOp, Message: "unknown op"},
		&proto.RemoteError{Code: proto.CodeBadRequest, Message: `bad request: json: unknown field "action"`},
		&proto.RemoteError{Code: proto.CodeStopping, Message: "the session is stopping"},
	} {
		te, _ := fakeActionSession(t, err)
		if _, _, errOut := runEnv(te, "run", "-s", "demo", "--detach", "--", testutil.True(t)); errOut != "" {
			t.Errorf("%v: stderr %q", err, errOut)
		}
	}
	// Nor is a session that has ended.
	gone := proto.SessionInfo{Name: "gone", PID: 1 << 30, Start: 1}
	if !actionQuiet(gone, errors.New("connection refused")) {
		t.Error("ended session")
	}
	if actionQuiet(fs0(t), errors.New("connection refused")) {
		t.Error("live session")
	}
}

// fs0 is a session whose process is this test.
func fs0(t *testing.T) proto.SessionInfo {
	t.Helper()
	te := newTestEnv(t)
	return liveSession(t, te, te.session("live"))
}

func TestCommandsLogged(t *testing.T) {
	want := []string{"run", "exec", "shell", "browser", "stop", "attach", "shot", "click", "move", "type", "key", "scroll", "resize", "windows", "focus", "clip", "wait", "ask", "answer"}
	var got []string
	for _, c := range commands {
		if c.logged() {
			got = append(got, c.name)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("logged commands %q, want %q", got, want)
	}
}

func TestScanArgs(t *testing.T) {
	valued := map[string]bool{"s": true, "e": true}
	flags, pos := scanArgs([]string{"a", "-s", "x", "--e=1", "-5", "-", "--force", "--", "-s"}, valued, false)
	if !slices.Equal(pos, []int{0, 4, 5, 8}) || len(flags) != 3 || flags[0].val != 2 || !flags[1].hasInline || flags[1].inline != "1" || flags[2].name != "force" {
		t.Errorf("flags %+v pos %v", flags, pos)
	}
	flags, pos = scanArgs([]string{"-e", "A=1", "cmd", "-e", "B"}, valued, true)
	if !slices.Equal(pos, []int{2, 3, 4}) || len(flags) != 1 {
		t.Errorf("head: flags %+v pos %v", flags, pos)
	}
	// A valued flag at the end has no value.
	if flags, _ := scanArgs([]string{"-s"}, valued, false); flags[0].val != -1 {
		t.Errorf("%+v", flags)
	}
}
