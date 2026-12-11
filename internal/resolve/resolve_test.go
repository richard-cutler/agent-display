package resolve_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proc/proctest"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

var rules = resolve.RulesFrom(config.Defaults().Owner)

// desktop adds the processes every chain on a desktop shares: init, the
// user's systemd and a terminal emulator, and returns the terminal's pid.
func desktop(tr *proctest.Tree) int {
	tr.Add(proctest.P{PID: 1, Start: 7, Argv: []string{"/sbin/init"}})
	tr.Add(proctest.P{PID: 1534, PPID: 1, Start: 668, Argv: []string{"/usr/lib/systemd/systemd", "--user"}})
	tr.Add(proctest.P{PID: 2000, PPID: 1534, Start: 900, Exe: "/usr/bin/kitty", Argv: []string{"kitty"}})
	return 2000
}

// claudeShell is the command shell Claude Code wraps every Bash tool
// call in.
func claudeShell(pid, ppid int, start uint64, cmd string) proctest.P {
	return proctest.P{PID: pid, PPID: ppid, Start: start, Exe: "/usr/bin/zsh",
		Argv: []string{"/usr/bin/zsh", "-c", "source ~/.claude/shell-snapshots/snapshot-zsh.sh 2>/dev/null || true && eval '" + cmd + "' < /dev/null"}}
}

func session(pid, ppid int, start uint64) proctest.P {
	return proctest.P{PID: pid, PPID: ppid, Start: start, Exe: "/usr/local/bin/agent-display", Argv: []string{"agent-display", "session"}}
}

func cmd(pid, ppid int, start uint64, args ...string) proctest.P {
	return proctest.P{PID: pid, PPID: ppid, Start: start, Exe: "/usr/local/bin/agent-display", Argv: append([]string{"agent-display"}, args...)}
}

func mustOwner(t *testing.T, r proc.Reader, self int) proc.Process {
	t.Helper()
	o, err := resolve.Owner(r, self, rules)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// regs is a sessions directory in a temp XDG_RUNTIME_DIR.
type regs struct {
	t *testing.T
	p paths.Paths
}

func newRegs(t *testing.T) *regs {
	rt := t.TempDir()
	p, err := paths.FromEnv(func(k string) string {
		switch k {
		case paths.EnvRuntimeDir:
			return rt
		case paths.EnvHome:
			return rt
		}
		return ""
	}, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	return &regs{t: t, p: p}
}

// add writes session.json for a session with process sess and owner o.
func (g *regs) add(name string, sess proc.Identity, o proc.Process) proto.SessionInfo {
	g.t.Helper()
	s := proto.SessionInfo{
		Schema: proto.SessionSchema, Name: name, PID: sess.PID, Start: sess.Start,
		Owner: proto.Owner{PID: o.PID, Start: o.Start, Exe: o.Exe, Cmdline: o.Argv},
		Cwd:   "/home/u/" + name, Backend: "x11", Display: ":100", Width: 1280, Height: 800, State: "running",
	}
	b, err := json.Marshal(s)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(name, b)
	return s
}

func (g *regs) write(name string, b []byte) {
	g.t.Helper()
	if err := os.MkdirAll(g.p.SessionDir(name), 0o700); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(g.p.SessionJSON(name), b, 0o600); err != nil {
		g.t.Fatal(err)
	}
}

func id(pid int, start uint64) proc.Identity { return proc.Identity{PID: pid, Start: start} }

func names(ss []proto.SessionInfo) string {
	var n []string
	for _, s := range ss {
		n = append(n, s.Name)
	}
	return strings.Join(n, ",")
}

func lookupErr(t *testing.T, err error, reason string) *resolve.LookupError {
	t.Helper()
	var le *resolve.LookupError
	if !errors.As(err, &le) {
		t.Fatalf("got %v, want a LookupError %q", err, reason)
	}
	if !strings.Contains(le.Reason, reason) {
		t.Fatalf("reason %q, want %q", le.Reason, reason)
	}
	if le.ExitCode() != proto.ExitNoSession {
		t.Fatal("exit code")
	}
	return le
}

// Claude Code: terminal -> zsh -i -> claude -> zsh -c ... -> session.
// claude's exe is a versioned file, as the native installer leaves it.
// A later Bash tool call is another zsh -c under the same claude and
// finds the session; a second claude in another tab doesn't.
func TestClaudeCode(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/zsh", Argv: []string{"/usr/bin/zsh", "-i"}})
	tr.Add(proctest.P{PID: 3100, PPID: 3000, Start: 1100, Exe: "/home/u/.local/share/claude/versions/2.1.332", Argv: []string{"claude"}})
	tr.Add(claudeShell(3200, 3100, 1200, "agent-display session"))
	tr.Add(session(3201, 3200, 1201))
	// A second Claude Code in another tab.
	tr.Add(proctest.P{PID: 4000, PPID: term, Start: 1300, Exe: "/usr/bin/zsh", Argv: []string{"/usr/bin/zsh", "-i"}})
	tr.Add(proctest.P{PID: 4100, PPID: 4000, Start: 1400, Exe: "/home/u/.local/share/claude/versions/2.1.332", Argv: []string{"claude"}})
	tr.Add(claudeShell(4200, 4100, 1500, "agent-display session --name other"))
	tr.Add(session(4201, 4200, 1501))
	fs := tr.FS()

	o := mustOwner(t, fs, 3201)
	if o.PID != 3100 || o.Start != 1100 {
		t.Fatalf("owner %+v, want claude 3100", o)
	}
	o2 := mustOwner(t, fs, 4201)
	if o2.PID != 4100 {
		t.Fatalf("second owner %+v", o2)
	}
	g := newRegs(t)
	g.add("one", id(3201, 1201), o)
	g.add("other", id(4201, 1501), o2)

	// The next tool call, in each instance.
	tr.Add(claudeShell(3300, 3100, 2000, "agent-display shot"))
	tr.Add(cmd(3301, 3300, 2001, "shot"))
	tr.Add(claudeShell(4300, 4100, 2000, "agent-display shot"))
	tr.Add(cmd(4301, 4300, 2001, "shot"))

	for caller, want := range map[int]string{3301: "one", 4301: "other", 3201: "one"} {
		f, err := resolve.Find(fs, g.p, resolve.Query{Caller: caller})
		if err != nil {
			t.Fatalf("caller %d: %v", caller, err)
		}
		if f.Session.Name != want || f.Via != resolve.ViaTree {
			t.Fatalf("caller %d found %s via %s, want %s", caller, f.Session.Name, f.Via, want)
		}
	}
	// A shell in the first tab, outside claude, matches nothing.
	tr.Add(cmd(3400, 3000, 2100, "shot"))
	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 3400})
	lookupErr(t, err, "no session belongs to this process tree")
}

// Codex runs commands through `bash -lc`, so the cluster must count as
// -c.
func TestCodex(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/bin/bash", Argv: []string{"bash"}})
	tr.Add(proctest.P{PID: 3100, PPID: 3000, Start: 1100, Exe: "/usr/lib/node_modules/@openai/codex/bin/codex-x86_64-unknown-linux-musl", Argv: []string{"codex"}})
	tr.Add(proctest.P{PID: 3200, PPID: 3100, Start: 1200, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display session"}})
	tr.Add(session(3201, 3200, 1201))
	fs := tr.FS()
	o := mustOwner(t, fs, 3201)
	if o.PID != 3100 {
		t.Fatalf("owner %d %q, want codex", o.PID, o.Argv)
	}
	g := newRegs(t)
	g.add("codex", id(3201, 1201), o)
	tr.Add(proctest.P{PID: 3300, PPID: 3100, Start: 1300, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display click 1 2"}})
	tr.Add(cmd(3301, 3300, 1301, "click", "1", "2"))
	f, err := resolve.Find(fs, g.p, resolve.Query{Caller: 3301})
	if err != nil || f.Session.Name != "codex" {
		t.Fatalf("%+v %v", f, err)
	}
}

// A person types `agent-display session &` in an interactive shell: the
// shell is the owner, and later commands typed there match.
func TestInteractiveShell(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	// A login shell: argv[0] is "-zsh".
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/zsh", Argv: []string{"-zsh"}})
	tr.Add(session(3001, 3000, 1001))
	tr.Add(proctest.P{PID: 4000, PPID: term, Start: 1100, Exe: "/usr/bin/zsh", Argv: []string{"-zsh"}})
	fs := tr.FS()
	o := mustOwner(t, fs, 3001)
	if o.PID != 3000 {
		t.Fatalf("owner %d", o.PID)
	}
	g := newRegs(t)
	g.add("mine", id(3001, 1001), o)
	tr.Add(cmd(3002, 3000, 1002, "shot"))
	if f, err := resolve.Find(fs, g.p, resolve.Query{Caller: 3002}); err != nil || f.Session.Name != "mine" {
		t.Fatalf("%+v %v", f, err)
	}
	// The owner shell itself is the caller.
	if f, err := resolve.Find(fs, g.p, resolve.Query{Caller: 3000}); err != nil || f.Session.Name != "mine" {
		t.Fatalf("%+v %v", f, err)
	}
	// Another tab's shell doesn't match, though both share the terminal.
	tr.Add(cmd(4001, 4000, 1101, "shot"))
	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 4001})
	lookupErr(t, err, "no session belongs")
}

// tmux: the server is a daemon under systemd (not under the client's
// terminal); each pane has its own shell. A claude in one pane and a
// shell in another never match each other.
func TestTmux(t *testing.T) {
	tr := proctest.New(t)
	desktop(tr)
	tr.Add(proctest.P{PID: 2500, PPID: 1534, Start: 950, Exe: "/usr/bin/tmux", Argv: []string{"tmux", "new-session", "-s", "work"}, Comm: "tmux: server"})
	tr.Add(proctest.P{PID: 2600, PPID: 2500, Start: 960, Exe: "/usr/bin/zsh", Argv: []string{"-zsh"}})
	tr.Add(proctest.P{PID: 2700, PPID: 2500, Start: 970, Exe: "/usr/bin/zsh", Argv: []string{"-zsh"}})
	tr.Add(proctest.P{PID: 2610, PPID: 2600, Start: 1000, Exe: "/home/u/.local/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(2620, 2610, 1100, "agent-display session"))
	tr.Add(session(2621, 2620, 1101))
	tr.Add(session(2701, 2700, 1200))
	fs := tr.FS()

	oc := mustOwner(t, fs, 2621)
	op := mustOwner(t, fs, 2701)
	if oc.PID != 2610 || op.PID != 2700 {
		t.Fatalf("owners %d %d", oc.PID, op.PID)
	}
	g := newRegs(t)
	g.add("claude", id(2621, 1101), oc)
	g.add("pane", id(2701, 1200), op)

	tr.Add(claudeShell(2630, 2610, 1300, "agent-display shot"))
	tr.Add(cmd(2631, 2630, 1301, "shot"))
	tr.Add(cmd(2702, 2700, 1302, "shot"))
	tr.Add(cmd(2601, 2600, 1303, "shot")) // claude's pane shell, outside claude
	for caller, want := range map[int]string{2631: "claude", 2702: "pane"} {
		f, err := resolve.Find(fs, g.p, resolve.Query{Caller: caller})
		if err != nil || f.Session.Name != want {
			t.Fatalf("caller %d: %+v %v", caller, f, err)
		}
	}
	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 2601})
	lookupErr(t, err, "no session belongs")
}

// Wrappers and command shells in any order are skipped.
func TestWrapperChain(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/home/u/.local/bin/claude", Argv: []string{"claude"}})
	chain := []proctest.P{
		claudeShell(3001, 3000, 1001, "timeout 60 ..."),
		{Exe: "/usr/bin/timeout", Argv: []string{"timeout", "60", "env", "A=1", "nohup", "nice", "-n", "5", "stdbuf", "-oL", "setsid", "script", "-qc", "sh -c ...", "/dev/null"}},
		{Exe: "/usr/bin/env", Argv: []string{"env", "A=1", "nohup"}},
		{Exe: "/usr/bin/nohup", Argv: []string{"nohup", "nice"}},
		{Exe: "/usr/bin/nice", Argv: []string{"nice", "-n", "5"}},
		{Exe: "/usr/bin/stdbuf", Argv: []string{"stdbuf", "-oL"}},
		{Exe: "/usr/bin/setsid", Argv: []string{"setsid", "script"}},
		{Exe: "/usr/bin/script", Argv: []string{"script", "-qc", "sh -c ...", "/dev/null"}},
		// /bin/sh is dash on Debian: exe and argv[0] differ.
		{Exe: "/usr/bin/dash", Argv: []string{"sh", "-c", "bash -o pipefail -c 'agent-display session'"}},
		{Exe: "/usr/bin/bash", Argv: []string{"bash", "-o", "pipefail", "-c", "agent-display session"}},
		// A busybox shell: exe busybox, argv[0] sh.
		{Exe: "/usr/bin/busybox", Argv: []string{"sh", "-ec", "exec agent-display session"}},
		{Exe: "/usr/bin/ionice", Argv: []string{"ionice", "-c", "3"}},
		{Exe: "/usr/bin/taskset", Argv: []string{"taskset", "1"}},
		{Exe: "/usr/bin/chrt", Argv: []string{"chrt", "-o", "0"}},
		{Exe: "/usr/bin/time", Argv: []string{"time"}},
		{Exe: "/usr/bin/fish", Argv: []string{"fish", "--command=agent-display session"}},
	}
	pid, start := 3001, uint64(1001)
	tr.Add(chain[0])
	for _, p := range chain[1:] {
		p.PID, p.PPID, p.Start = pid+1, pid, start+1
		tr.Add(p)
		pid, start = p.PID, p.Start
	}
	tr.Add(session(pid+1, pid, start+1))
	fs := tr.FS()
	o := mustOwner(t, fs, pid+1)
	if o.PID != 3000 {
		t.Fatalf("owner %d %q", o.PID, o.Argv)
	}
	// Starting the walk anywhere inside the wrapper chain gives claude.
	for p := 3002; p <= pid; p++ {
		if o := mustOwner(t, fs, p); o.PID != 3000 {
			t.Fatalf("from %d: owner %d", p, o.PID)
		}
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		exe  string
		argv []string
		want string
	}{
		{"/usr/bin/bash", []string{"bash", "-c", "x"}, resolve.KindShell},
		{"/usr/bin/bash", []string{"bash", "-lc", "x"}, resolve.KindShell},
		{"/usr/bin/bash", []string{"bash", "--login", "-c", "x"}, resolve.KindShell},
		{"/usr/bin/bash", []string{"bash", "+O", "extglob", "-c", "x"}, resolve.KindShell},
		{"/usr/bin/fish", []string{"fish", "--command", "x"}, resolve.KindShell},
		{"/usr/bin/bash", []string{"bash"}, ""},
		{"/usr/bin/bash", []string{"-bash"}, ""},
		{"/usr/bin/bash", []string{"bash", "-i"}, ""},
		{"/usr/bin/bash", []string{"bash", "script.sh", "-c"}, ""},
		{"/usr/bin/bash", []string{"bash", "--", "-c"}, ""},
		{"/usr/bin/zsh", []string{"zsh", "-o", "c"}, ""},
		{"", []string{"/bin/zsh", "-c", "x"}, resolve.KindShell},
		{"/usr/bin/python3", []string{"python3", "-c", "x"}, ""},
		{"/usr/bin/env", []string{"env"}, resolve.KindWrapper},
		{"", []string{"timeout", "5"}, resolve.KindWrapper},
		{"/usr/bin/node", []string{"node", "/usr/bin/npx", "x"}, ""},
	}
	for _, c := range cases {
		got := rules.Classify(proc.Process{Exe: c.exe, Argv: c.argv})
		if got != c.want {
			t.Errorf("%s %q: %q, want %q", c.exe, c.argv, got, c.want)
		}
	}
	// Comm is the last resort, for a process with no exe and no argv.
	if got := rules.Classify(proc.Process{Comm: "env"}); got != resolve.KindWrapper {
		t.Errorf("comm env: %q", got)
	}
}

func TestOwnerErrors(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 1, Start: 7, Argv: []string{"/sbin/init"}})
	tr.Add(proctest.P{PID: 10, PPID: 1, Start: 8, Exe: "/usr/bin/sh", Argv: []string{"sh", "-c", "x"}})
	tr.Add(proctest.P{PID: 11, PPID: 10, Start: 9, Exe: "/usr/bin/env", Argv: []string{"env"}})
	tr.Add(session(12, 11, 10))
	// Parent unreadable (here: missing, as for a hidepid /proc).
	tr.Add(proctest.P{PID: 20, PPID: 19, Start: 8, Exe: "/usr/bin/sh", Argv: []string{"sh", "-c", "x"}})
	tr.Add(session(21, 20, 9))
	tr.Add(session(30, 1, 9))
	fs := tr.FS()

	if _, err := resolve.Owner(fs, 12, rules); err == nil || !strings.Contains(err.Error(), "pid 1") {
		t.Fatalf("only init above: %v", err)
	}
	if _, err := resolve.Owner(fs, 30, rules); err == nil {
		t.Fatal("parent is init: no error")
	}
	if _, err := resolve.Owner(fs, 21, rules); err == nil || !strings.Contains(err.Error(), "can't read") {
		t.Fatalf("unreadable parent: %v", err)
	}
	if _, err := resolve.Owner(fs, 99, rules); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("missing self: %v", err)
	}
	// With no rules, the parent is the owner.
	if o, err := resolve.Owner(fs, 12, resolve.Rules{}); err != nil || o.PID != 11 {
		t.Fatalf("no rules: %+v %v", o, err)
	}
}

func TestOwnerByPID(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 10, PPID: 1, Start: 8, Exe: "/usr/bin/sh", Argv: []string{"sh", "-c", "x"}})
	o, err := resolve.OwnerByPID(tr.FS(), 10)
	if err != nil || o.PID != 10 || o.Start != 8 || o.Exe != "/usr/bin/sh" {
		t.Fatalf("%+v %v", o, err)
	}
	if _, err := resolve.OwnerByPID(tr.FS(), 11); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("missing: %v", err)
	}
}

// pid reuse: the owner or the session process exits and its pid comes
// back with another start time.
func TestPidReuse(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(3001, 3000, 1001, "agent-display session"))
	tr.Add(session(3002, 3001, 1002))
	fs := tr.FS()
	g := newRegs(t)
	g.add("s", id(3002, 1002), mustOwner(t, fs, 3002))

	// The owner pid is reused by an unrelated process that runs a
	// command: it must not match the session, which still runs (its
	// owner watch hasn't fired yet).
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 5000, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(cmd(3010, 3000, 5001, "shot"))
	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 3010})
	le := lookupErr(t, err, "no session belongs")
	if names(le.Running) != "s" {
		t.Fatalf("running %q", names(le.Running))
	}

	// The session pid is reused: the session isn't live.
	tr.Add(proctest.P{PID: 3002, PPID: 1, Start: 6000, Argv: []string{"other"}})
	live, err := resolve.Live(fs, g.p)
	if err != nil || len(live) != 0 {
		t.Fatalf("live %v %v", names(live), err)
	}
	_, err = resolve.Find(fs, g.p, resolve.Query{Name: "s", Caller: 3010})
	lookupErr(t, err, `no session named "s"`)
}

// One owner with two sessions: the tree can't choose.
func TestSeveralMatches(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(3001, 3000, 1001, "agent-display session --name a"))
	tr.Add(session(3002, 3001, 1002))
	tr.Add(claudeShell(3003, 3000, 1003, "agent-display session --name b"))
	tr.Add(session(3004, 3003, 1004))
	tr.Add(claudeShell(3005, 3000, 1005, "agent-display shot"))
	tr.Add(cmd(3006, 3005, 1006, "shot"))
	fs := tr.FS()
	o := mustOwner(t, fs, 3002)
	g := newRegs(t)
	g.add("b", id(3004, 1004), o)
	g.add("a", id(3002, 1002), o)

	if m := resolve.Matches(fs, 3006, []proto.SessionInfo{
		{Name: "b", Owner: proto.Owner{PID: 3000, Start: 1000}},
		{Name: "x", Owner: proto.Owner{PID: 3000, Start: 999}},
		{Name: "a", Owner: proto.Owner{PID: 3000, Start: 1000}},
	}); names(m) != "b,a" {
		t.Fatalf("matches %q", names(m))
	}

	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 3006})
	le := lookupErr(t, err, "2 sessions belong to this process tree (marked yours below); pick one with --session")
	if names(le.Running) != "a,b" {
		t.Fatalf("running %q", names(le.Running))
	}
	msg := le.Error()
	for _, want := range []string{"running sessions:", "a ", "b ", "owner /usr/bin/claude (pid 3000)", "/home/u/a"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message lacks %q:\n%s", want, msg)
		}
	}
	// The caller's sessions are marked.
	if strings.Count(msg, "(yours)") != 2 || !le.Yours["a"] || !le.Yours["b"] {
		t.Fatalf("marks: %v\n%s", le.Yours, msg)
	}
	le.Running = append(le.Running, proto.SessionInfo{Name: "c", Display: ":9"})
	if msg := le.Error(); strings.Count(msg, "(yours)") != 2 || strings.Contains(msg[strings.Index(msg, "  c "):], "yours") {
		t.Fatalf("someone else's session marked:\n%s", msg)
	}
	// --session settles it.
	f, err := resolve.Find(fs, g.p, resolve.Query{Name: "b", Caller: 3006})
	if err != nil || f.Session.Name != "b" || f.Via != resolve.ViaFlag {
		t.Fatalf("%+v %v", f, err)
	}
}

func TestNoneRunning(t *testing.T) {
	tr := proctest.New(t)
	desktop(tr)
	tr.Add(cmd(3000, 2000, 1000, "shot"))
	g := newRegs(t)
	_, err := resolve.Find(tr.FS(), g.p, resolve.Query{Caller: 3000})
	le := lookupErr(t, err, "no session belongs to this process tree")
	if le.Error() != "no session belongs to this process tree\nno sessions are running" {
		t.Fatalf("message %q", le.Error())
	}
}

// --session and AGENT_DISPLAY_SESSION: an unknown or invalid name is an
// error, never a fall through to the next step, even when the tree would
// match.
func TestNames(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(3001, 3000, 1001, "agent-display session"))
	tr.Add(session(3002, 3001, 1002))
	tr.Add(proctest.P{PID: 4000, PPID: term, Start: 1100, Exe: "/usr/bin/zsh", Argv: []string{"zsh"}})
	tr.Add(session(4001, 4000, 1101))
	tr.Add(claudeShell(3003, 3000, 1003, "agent-display shot"))
	tr.Add(cmd(3004, 3003, 1004, "shot"))
	fs := tr.FS()
	g := newRegs(t)
	g.add("mine", id(3002, 1002), mustOwner(t, fs, 3002))
	g.add("theirs", id(4001, 1101), mustOwner(t, fs, 4001))

	type want struct{ name, via, err string }
	cases := []struct {
		q    resolve.Query
		want want
	}{
		{resolve.Query{Caller: 3004}, want{"mine", resolve.ViaTree, ""}},
		{resolve.Query{Name: "theirs", Caller: 3004}, want{"theirs", resolve.ViaFlag, ""}},
		{resolve.Query{EnvName: "theirs", Caller: 3004}, want{"theirs", resolve.ViaEnv, ""}},
		{resolve.Query{Name: "mine", EnvName: "theirs", Caller: 3004}, want{"mine", resolve.ViaFlag, ""}},
		{resolve.Query{Name: "nope", Caller: 3004}, want{err: `no session named "nope"`}},
		{resolve.Query{Name: "nope", EnvName: "mine", Caller: 3004}, want{err: `no session named "nope"`}},
		{resolve.Query{EnvName: "gone", Caller: 3004}, want{err: `no session named "gone" (from AGENT_DISPLAY_SESSION)`}},
		{resolve.Query{Name: "Bad/Name", Caller: 3004}, want{err: `"Bad/Name" is not a valid session name`}},
		{resolve.Query{EnvName: "../x", Caller: 3004}, want{err: `"../x" (from AGENT_DISPLAY_SESSION) is not a valid session name`}},
	}
	for _, c := range cases {
		f, err := resolve.Find(fs, g.p, c.q)
		if c.want.err != "" {
			le := lookupErr(t, err, c.want.err)
			if names(le.Running) != "mine,theirs" {
				t.Fatalf("%+v: running %q", c.q, names(le.Running))
			}
			continue
		}
		if err != nil || f.Session.Name != c.want.name || f.Via != c.want.via {
			t.Fatalf("%+v: got %+v %v, want %+v", c.q, f, err, c.want)
		}
	}
}

func TestLive(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 10, PPID: 1, Start: 5, Argv: []string{"agent-display", "session"}})
	tr.Add(proctest.P{PID: 11, PPID: 1, Start: 5, Argv: []string{"agent-display", "session"}})
	fs := tr.FS()
	g := newRegs(t)

	// No sessions directory at all.
	if live, err := resolve.Live(fs, g.p); err != nil || live != nil {
		t.Fatalf("%v %v", live, err)
	}

	o := proc.Process{Identity: id(1, 7)}
	g.add("zeta", id(10, 5), o)
	g.add("alpha", id(11, 5), o)
	g.add("stale", id(12, 5), o)     // pid gone
	g.add("restarted", id(10, 4), o) // pid alive with another start
	g.write("broken", []byte("{"))
	g.write("bad-pid", []byte(`{"name":"bad-pid","pid":0}`))
	// session.json names another session than its directory.
	b, _ := json.Marshal(proto.SessionInfo{Name: "alpha", PID: 11, Start: 5})
	g.write("liar", b)
	// A symlinked session.json is refused.
	os.MkdirAll(g.p.SessionDir("link"), 0o700)
	os.Symlink(g.p.SessionJSON("alpha"), g.p.SessionJSON("link"))
	// Oversized.
	big, _ := json.Marshal(map[string]any{"name": "big", "pid": 10, "start": 5, "pad": strings.Repeat("x", proto.MaxSessionJSON)})
	g.write("big", big)
	// Not a directory, and a directory without session.json.
	os.WriteFile(filepath.Join(g.p.SessionsDir(), "file"), nil, 0o600)
	os.MkdirAll(g.p.SessionDir("empty"), 0o700)

	live, err := resolve.Live(fs, g.p)
	if err != nil {
		t.Fatal(err)
	}
	if names(live) != "alpha,zeta" {
		t.Fatalf("live %q", names(live))
	}
	// Nothing is removed.
	if _, err := os.Stat(g.p.SessionJSON("stale")); err != nil {
		t.Fatal(err)
	}
}

func TestExplain(t *testing.T) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(3001, 3000, 1001, "agent-display session"))
	tr.Add(session(3002, 3001, 1002))
	tr.Add(claudeShell(3003, 3000, 1003, "agent-display whoami"))
	tr.Add(cmd(3004, 3003, 1004, "whoami"))
	fs := tr.FS()
	g := newRegs(t)
	g.add("s", id(3002, 1002), mustOwner(t, fs, 3002))

	rep := resolve.Explain(fs, g.p, resolve.Query{Caller: 3004}, rules)
	if len(rep.Chain) != 6 || rep.Chain[0].PID != 3004 || rep.Chain[5].PID != 1 {
		t.Fatalf("chain %+v", rep.Chain)
	}
	if rep.Owner == nil || rep.Owner.PID != 3000 || rep.OwnerErr != "" {
		t.Fatalf("owner %+v %q", rep.Owner, rep.OwnerErr)
	}
	if names(rep.Live) != "s" || names(rep.Matches) != "s" {
		t.Fatalf("live %q matches %q", names(rep.Live), names(rep.Matches))
	}
	if rep.Found == nil || rep.Found.Session.Name != "s" || rep.FindErr != nil {
		t.Fatalf("found %+v %v", rep.Found, rep.FindErr)
	}

	rep = resolve.Explain(fs, g.p, resolve.Query{Name: "x", Caller: 2000}, rules)
	if rep.Owner == nil || rep.Owner.PID != 1534 {
		t.Fatalf("owner from the terminal: %+v", rep.Owner)
	}
	if rep.Found != nil || len(rep.Matches) != 0 {
		t.Fatalf("found %+v matches %v", rep.Found, rep.Matches)
	}
	lookupErr(t, rep.FindErr, `no session named "x"`)

	rep = resolve.Explain(fs, g.p, resolve.Query{Caller: 99}, rules)
	if rep.Chain != nil || rep.Owner != nil || rep.OwnerErr == "" || rep.FindErr == nil {
		t.Fatalf("missing caller: %+v", rep)
	}
}

type protoSession = proto.SessionInfo

func (g *regs) read(name string) proto.SessionInfo {
	g.t.Helper()
	b, err := os.ReadFile(g.p.SessionJSON(name))
	if err != nil {
		g.t.Fatal(err)
	}
	s, err := proto.ParseSessionInfo(b)
	if err != nil {
		g.t.Fatal(err)
	}
	return s
}

// A session.json from another boot or pid namespace is not live here,
// even when its pid and start time match a process.
func TestForeignNotLive(t *testing.T) {
	if proto.BootID() == "" || proto.PIDNamespace() == "" {
		t.Skip("no boot id or pid namespace here")
	}
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(session(3002, term, 1002))
	tr.Add(session(3003, term, 1003))
	tr.Add(session(3004, term, 1004))
	g := newRegs(t)
	o := proc.Process{Identity: id(term, 900)}
	for name, s := range map[string]proto.SessionInfo{
		"here":  {BootID: proto.BootID(), PIDNS: proto.PIDNamespace(), PID: 3002, Start: 1002},
		"boot":  {BootID: "another-boot", PIDNS: proto.PIDNamespace(), PID: 3003, Start: 1003},
		"pidns": {BootID: proto.BootID(), PIDNS: "pid:[1]", PID: 3004, Start: 1004},
	} {
		base := g.add(name, id(s.PID, s.Start), o)
		base.BootID, base.PIDNS = s.BootID, s.PIDNS
		b, _ := json.Marshal(base)
		g.write(name, b)
	}
	live, err := resolve.Live(tr.FS(), g.p)
	if err != nil || names(live) != "here" {
		t.Fatalf("live %q %v", names(live), err)
	}
}
