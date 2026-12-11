package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc/proctest"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

func whoamiFixture(t *testing.T, env map[string]string) (*app, func() string) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 1, Start: 7, Argv: []string{"/sbin/init"}})
	tr.Add(proctest.P{PID: 100, PPID: 1, Start: 50, Exe: "/usr/bin/zsh", Argv: []string{"/usr/bin/zsh", "-i"}})
	tr.Add(proctest.P{PID: 200, PPID: 100, Start: 60, Exe: "/opt/claude/versions/2.1.0", Argv: []string{"claude"}})
	tr.Add(proctest.P{PID: 300, PPID: 200, Start: 70, Exe: "/usr/bin/zsh", Argv: []string{"/usr/bin/zsh", "-c", "agent-display whoami\x1b[2J"}})
	tr.Add(proctest.P{PID: 400, PPID: 300, Start: 80, Exe: "/usr/bin/agent-display", Argv: []string{"agent-display", "whoami"}})
	tr.Add(proctest.P{PID: 500, PPID: 1, Start: 90, Argv: []string{"agent-display", "session"}})

	rt := t.TempDir()
	if env == nil {
		env = map[string]string{}
	}
	env[paths.EnvRuntimeDir] = rt
	env[paths.EnvHome] = rt
	a, out, _ := testApp()
	a.getenv = func(k string) string { return env[k] }
	p, err := a.paths()
	if err != nil {
		t.Fatal(err)
	}
	s := proto.SessionInfo{Schema: 1, Name: "demo", PID: 500, Start: 90, Display: ":100",
		Owner: proto.Owner{PID: 200, Start: 60, Exe: "/opt/claude/versions/2.1.0", Cmdline: []string{"claude"}}}
	b, _ := json.Marshal(s)
	os.MkdirAll(p.SessionDir("demo"), 0o700)
	os.WriteFile(p.SessionJSON("demo"), b, 0o600)

	oldR, oldC := whoamiReader, whoamiCaller
	whoamiReader, whoamiCaller = tr.FS(), func() int { return 400 }
	t.Cleanup(func() { whoamiReader, whoamiCaller = oldR, oldC })
	return a, func() string {
		return out.String()
	}
}

func TestWhoamiText(t *testing.T) {
	a, out := whoamiFixture(t, nil)
	if err := cmdWhoami(a, nil); err != nil {
		t.Fatal(err)
	}
	s := out()
	for _, want := range []string{
		"process chain",
		"400", "caller",
		"command shell, skipped",
		"2.1.0", "owner",
		"owner a session started here would get: pid 200 start 60 exe /opt/claude/versions/2.1.0",
		"demo", ":100", "yes",
		"lookup: session demo (via process tree)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "\x1b") {
		t.Errorf("raw escape in output:\n%s", s)
	}
}

func TestWhoamiJSONAndNames(t *testing.T) {
	a, out := whoamiFixture(t, map[string]string{sessenv.EnvSession: "gone"})
	if err := cmdWhoami(a, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	s := out()
	var j whoamiJSON
	if err := json.Unmarshal([]byte(s), &j); err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	if j.Caller != 400 || len(j.Chain) != 5 || j.Chain[1].Skip != "command shell" || j.Owner == nil || j.Owner.PID != 200 {
		t.Fatalf("%+v", j)
	}
	if j.Env != "gone" || j.Found != nil || !strings.Contains(j.FindErr, `no session named "gone"`) || len(j.Matches) != 1 {
		t.Fatalf("lookup %+v", j)
	}

	a, out = whoamiFixture(t, nil)
	if err := cmdWhoami(a, []string{"-s", "demo"}); err != nil {
		t.Fatal(err)
	}
	if s := out(); !strings.Contains(s, "lookup: session demo (via --session)") {
		t.Fatalf("%s", s)
	}
	if err := cmdWhoami(a, []string{"extra"}); ExitCode(err) != proto.ExitUsage {
		t.Fatalf("extra arg: %v", err)
	}
}

// A session found through a co-owner says so.
func TestWhoamiCoOwner(t *testing.T) {
	a, out := whoamiFixture(t, nil)
	p, _ := a.paths()
	s := proto.SessionInfo{Schema: 1, Name: "demo", PID: 500, Start: 90, Display: ":100",
		Owner:    proto.Owner{PID: 900, Start: 1, Exe: "/usr/bin/codex"},
		CoOwners: []proto.CoOwner{{Owner: proto.Owner{PID: 200, Start: 60, Exe: "/opt/claude/versions/2.1.0"}, Attaches: 1}}}
	b, _ := json.Marshal(s)
	os.WriteFile(p.SessionJSON("demo"), b, 0o600)
	if err := cmdWhoami(a, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"yes, through co-owner pid 200", "lookup: session demo (via process tree, through co-owner pid 200 exe /opt/claude/versions/2.1.0)"} {
		if !strings.Contains(out(), want) {
			t.Errorf("output lacks %q:\n%s", want, out())
		}
	}
	a, out = whoamiFixture(t, nil)
	p, _ = a.paths()
	os.WriteFile(p.SessionJSON("demo"), b, 0o600)
	if err := cmdWhoami(a, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	var j whoamiJSON
	if err := json.Unmarshal([]byte(out()), &j); err != nil {
		t.Fatal(err)
	}
	if j.FoundCoOwner == nil || j.FoundCoOwner.PID != 200 || j.CoOwned["demo"].PID != 200 {
		t.Fatalf("%+v", j)
	}
}
