package resolve_test

import (
	"encoding/json"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proc/proctest"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// addCoOwned writes session.json for a session with owner o and the
// given co-owners.
func (g *regs) addCoOwned(name string, sess proc.Identity, o proc.Process, co ...proc.Process) proto.SessionInfo {
	g.t.Helper()
	s := proto.SessionInfo{
		Schema: proto.SessionSchema, Name: name, PID: sess.PID, Start: sess.Start,
		Owner: proto.Owner{PID: o.PID, Start: o.Start, Exe: o.Exe, Cmdline: o.Argv},
		Cwd:   "/home/u/" + name, Backend: "x11", Display: ":100", Width: 1280, Height: 800, State: "ready",
	}
	for _, c := range co {
		s.CoOwners = append(s.CoOwners, proto.CoOwner{Owner: proto.Owner{PID: c.PID, Start: c.Start, Exe: c.Exe, Cmdline: c.Argv}, Attaches: 1})
	}
	b, err := json.Marshal(s)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(name, b)
	return s
}

// coOwnerTree is Claude Code owning session "one" and Codex in another
// tab, whose background `bash -lc` runs `agent-display attach -s one`.
// It returns the tree and Codex's attach process's co-owner.
func coOwnerTree(t *testing.T) (*proctest.Tree, proc.Process, proc.Process) {
	tr := proctest.New(t)
	term := desktop(tr)
	tr.Add(proctest.P{PID: 3000, PPID: term, Start: 1000, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(3001, 3000, 1001, "agent-display session --name one"))
	tr.Add(session(3002, 3001, 1002))
	tr.Add(proctest.P{PID: 4000, PPID: term, Start: 1100, Exe: "/bin/bash", Argv: []string{"bash"}})
	tr.Add(proctest.P{PID: 4100, PPID: 4000, Start: 1200, Exe: "/usr/lib/codex/codex", Argv: []string{"codex"}})
	tr.Add(proctest.P{PID: 4200, PPID: 4100, Start: 1300, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display attach -s one"}})
	tr.Add(cmd(4201, 4200, 1301, "attach", "-s", "one"))
	fs := tr.FS()
	return tr, mustOwner(t, fs, 3002), mustOwner(t, fs, 4201)
}

// The agent above an attach process is found with the owner rules, and
// its later commands find the session without --session, as the owner's
// do.
func TestCoOwnerLookup(t *testing.T) {
	tr, owner, co := coOwnerTree(t)
	if co.PID != 4100 {
		t.Fatalf("co-owner %+v, want codex 4100", co)
	}
	tr.Add(proctest.P{PID: 4300, PPID: 4100, Start: 1400, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display shot"}})
	tr.Add(cmd(4301, 4300, 1401, "shot"))
	tr.Add(claudeShell(3003, 3000, 1003, "agent-display shot"))
	tr.Add(cmd(3004, 3003, 1004, "shot"))
	// A third agent that never attached.
	tr.Add(proctest.P{PID: 5000, PPID: 2000, Start: 1500, Exe: "/usr/bin/claude", Argv: []string{"claude"}})
	tr.Add(claudeShell(5001, 5000, 1501, "agent-display shot"))
	tr.Add(cmd(5002, 5001, 1502, "shot"))
	fs := tr.FS()
	g := newRegs(t)
	g.addCoOwned("one", id(3002, 1002), owner, co)

	f, err := resolve.Find(fs, g.p, resolve.Query{Caller: 4301})
	if err != nil || f.Session.Name != "one" || f.Via != resolve.ViaTree {
		t.Fatalf("co-owner's command: %+v %v", f, err)
	}
	if f.CoOwner == nil || f.CoOwner.PID != 4100 {
		t.Fatalf("found through %+v, want co-owner 4100", f.CoOwner)
	}
	// The owner still finds it, through the owner.
	f, err = resolve.Find(fs, g.p, resolve.Query{Caller: 3004})
	if err != nil || f.Session.Name != "one" || f.CoOwner != nil {
		t.Fatalf("owner's command: %+v %v", f, err)
	}
	_, err = resolve.Find(fs, g.p, resolve.Query{Caller: 5002})
	lookupErr(t, err, "no session belongs to this process tree")

	rep := resolve.Explain(fs, g.p, resolve.Query{Caller: 4301}, rules)
	if names(rep.Matches) != "one" || rep.CoOwned["one"].PID != 4100 || rep.Found == nil || rep.Found.CoOwner == nil {
		t.Fatalf("explain: matches %q co-owned %v found %+v", names(rep.Matches), rep.CoOwned, rep.Found)
	}
	rep = resolve.Explain(fs, g.p, resolve.Query{Caller: 3004}, rules)
	if names(rep.Matches) != "one" || len(rep.CoOwned) != 0 {
		t.Fatalf("explain for the owner: matches %q co-owned %v", names(rep.Matches), rep.CoOwned)
	}
}

// A co-owner whose pid was reused (another start time) matches nothing.
func TestCoOwnerPidReuse(t *testing.T) {
	tr, owner, co := coOwnerTree(t)
	tr.Add(proctest.P{PID: 4300, PPID: 4100, Start: 1400, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display shot"}})
	tr.Add(cmd(4301, 4300, 1401, "shot"))
	fs := tr.FS()
	g := newRegs(t)
	co.Start++
	g.addCoOwned("one", id(3002, 1002), owner, co)
	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 4301})
	lookupErr(t, err, "no session belongs to this process tree")
}

// An agent that owns one session and is co-owner of another, or
// co-owner of two, gets the several-matches error.
func TestCoOwnerSeveralMatches(t *testing.T) {
	tr, owner, co := coOwnerTree(t)
	tr.Add(proctest.P{PID: 4400, PPID: 4100, Start: 1500, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display session --name two"}})
	tr.Add(session(4401, 4400, 1501))
	tr.Add(proctest.P{PID: 4300, PPID: 4100, Start: 1400, Exe: "/usr/bin/bash", Argv: []string{"/bin/bash", "-lc", "agent-display shot"}})
	tr.Add(cmd(4301, 4300, 1401, "shot"))
	fs := tr.FS()

	g := newRegs(t)
	g.addCoOwned("one", id(3002, 1002), owner, co)
	g.addCoOwned("two", id(4401, 1501), mustOwner(t, fs, 4401))
	_, err := resolve.Find(fs, g.p, resolve.Query{Caller: 4301})
	le := lookupErr(t, err, "2 sessions belong to this process tree")
	if !le.Yours["one"] || !le.Yours["two"] {
		t.Fatalf("yours %v", le.Yours)
	}

	g = newRegs(t)
	g.addCoOwned("one", id(3002, 1002), owner, co)
	g.addCoOwned("two", id(4401, 1501), owner, co)
	_, err = resolve.Find(fs, g.p, resolve.Query{Caller: 4301})
	lookupErr(t, err, "2 sessions belong to this process tree")
	// --session settles it.
	if f, err := resolve.Find(fs, g.p, resolve.Query{Name: "two", Caller: 4301}); err != nil || f.Session.Name != "two" {
		t.Fatalf("%+v %v", f, err)
	}
}

// session.json from before attach has no co_owners and reads as before;
// a newer one reads with them.
func TestCoOwnersJSON(t *testing.T) {
	old := `{"schema":1,"name":"a","pid":5,"start":6,"owner":{"pid":7,"start":8,"exe":"/usr/bin/claude"}}`
	s, err := proto.ParseSessionInfo([]byte(old))
	if err != nil || s.CoOwners != nil || s.OwnerExited {
		t.Fatalf("%+v %v", s, err)
	}
	b, _ := json.Marshal(s)
	var m map[string]any
	json.Unmarshal(b, &m)
	if _, ok := m["co_owners"]; ok {
		t.Fatalf("empty co_owners written: %s", b)
	}
	s.CoOwners = []proto.CoOwner{{Owner: proto.Owner{PID: 9, Start: 10, Exe: "/usr/bin/codex"}, Attaches: 2}}
	b, _ = json.Marshal(s)
	s2, err := proto.ParseSessionInfo(b)
	if err != nil || len(s2.CoOwners) != 1 || s2.CoOwners[0].PID != 9 || s2.CoOwners[0].Attaches != 2 {
		t.Fatalf("%s: %+v %v", b, s2, err)
	}
}
