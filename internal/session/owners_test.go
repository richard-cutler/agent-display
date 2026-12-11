package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

func coOwner(pid int, start uint64) proto.Owner {
	return proto.Owner{PID: pid, Start: start, Exe: "/usr/bin/agent" + strconv.Itoa(pid)}
}

func TestOwnerSet(t *testing.T) {
	owner := proc.Identity{PID: 10, Start: 1}
	o := ownerSet{owner: owner}
	if !o.alive() {
		t.Fatal("a set with a running owner is not alive")
	}
	a1 := &attachment{proc: proc.Identity{PID: 100, Start: 5}, coOwner: coOwner(20, 2)}
	a2 := &attachment{proc: proc.Identity{PID: 101, Start: 5}, coOwner: coOwner(20, 2)}
	a3 := &attachment{proc: proc.Identity{PID: 102, Start: 5}, coOwner: coOwner(30, 3)}
	// The owner attaching from another shell keeps the session up but is
	// no co-owner.
	a4 := &attachment{proc: proc.Identity{PID: 103, Start: 5}, coOwner: proto.Owner{PID: 10, Start: 1}}
	for _, a := range []*attachment{a1, a3, a2, a4} {
		if !o.add(a) {
			t.Fatal("add refused")
		}
	}
	co := o.coOwners()
	if len(co) != 2 || co[0].PID != 20 || co[0].Attaches != 2 || co[1].PID != 30 || co[1].Attaches != 1 {
		t.Fatalf("co-owners %+v", co)
	}
	if o.attachCount(proc.Identity{PID: 20, Start: 2}) != 2 || !o.isOwner(owner) {
		t.Fatal("counts")
	}
	if !o.holds(a1.proc) || !o.holds(proc.Identity{PID: 30, Start: 3}) || o.holds(proc.Identity{PID: 30, Start: 4}) {
		t.Fatal("holds")
	}

	if o.ownerExited() {
		t.Fatal("last with four attaches")
	}
	for _, a := range []*attachment{a1, a4, a3} {
		if found, last := o.remove(a); !found || last {
			t.Fatalf("remove %d: found %v last %v", a.proc.PID, found, last)
		}
	}
	if found, _ := o.remove(a1); found {
		t.Fatal("removed twice")
	}
	if co := o.coOwners(); len(co) != 1 || co[0].Attaches != 1 {
		t.Fatalf("co-owners %+v", co)
	}
	if found, last := o.remove(a2); !found || !last {
		t.Fatalf("last attach: found %v last %v", found, last)
	}
	if o.alive() || o.add(a1) {
		t.Fatal("an empty set took an attach")
	}
	if o.coOwners() != nil {
		t.Fatal("co-owners of an empty set")
	}

	// Without attaches, the owner's exit empties the set.
	o = ownerSet{owner: owner}
	if !o.ownerExited() {
		t.Fatal("owner exit with no attach is not last")
	}
	// Teardown's ended attaches stay held.
	o = ownerSet{owner: owner}
	o.add(a3)
	if got := o.endAll(); len(got) != 1 {
		t.Fatalf("endAll %v", got)
	}
	o.remove(a3)
	if !o.holds(a3.proc) || !o.holds(a3.coOwner.ID()) {
		t.Fatal("ended attach not held")
	}
}

// attachOptions configure an agent child and its attach children.
type attachOptions struct {
	Sock string
	// Out gets one line per event from every attach child:
	// "attached PID COOWNER", "error MSG", "ended" or "detached".
	Out string
	// Count is how many attach children the agent starts.
	Count int
}

// runAgentChild stands in for an agent: it starts Count attach children
// and waits until killed, so it is the attach children's co-owner.
func runAgentChild() int {
	var ao attachOptions
	if err := json.Unmarshal([]byte(os.Getenv(envOptions)), &ao); err != nil {
		return 2
	}
	exe, _ := os.Executable()
	for range ao.Count {
		c := exec.Command(exe)
		c.Env = append(os.Environ(), envRole+"=attach")
		if err := c.Start(); err != nil {
			return 1
		}
		go c.Wait()
	}
	time.Sleep(1000 * time.Second)
	return 0
}

// runAttachChild is `agent-display attach` in miniature.
func runAttachChild() int {
	var ao attachOptions
	if err := json.Unmarshal([]byte(os.Getenv(envOptions)), &ao); err != nil {
		return 2
	}
	say := func(line string) {
		if f, err := os.OpenFile(ao.Out, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			fmt.Fprintln(f, line)
			f.Close()
		}
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	c, r, err := proto.Attach(context.Background(), ao.Sock)
	if err != nil {
		say("error " + err.Error())
		return 3
	}
	say(fmt.Sprintf("attached %d %d", os.Getpid(), r.CoOwner.PID))
	closed := make(chan struct{})
	go func() {
		io.Copy(io.Discard, c)
		close(closed)
	}()
	select {
	case <-closed:
		say("ended")
	case <-sig:
		c.Close()
		say("detached")
	}
	return 0
}

// argOutside marks an agent child. The harness's session runs in the
// test process, so the agent children are its children, and the session
// refuses attaches from below itself; outsideSys reports their parent as
// the test's parent, as if the agent ran beside the session.
const argOutside = "outside-session"

type outsideSys struct{ sysOps }

func (s outsideSys) Read(pid int) (proc.Process, error) {
	p, err := s.sysOps.Read(pid)
	if err == nil && p.PPID == os.Getpid() && len(p.Argv) > 1 && p.Argv[1] == argOutside {
		p.PPID = os.Getppid()
	}
	return p, err
}

// newAttachHarness is newHarness for a session that agent children
// attach to.
func newAttachHarness(t *testing.T) *harness {
	old := defaultSys
	defaultSys = outsideSys{old}
	t.Cleanup(func() { defaultSys = old })
	return newHarness(t, nil)
}

// agent starts an agent child with count attach children on h's session
// (made by newAttachHarness) and waits until all have attached. It
// returns the agent and the attach children's pids, and the events file.
func (h *harness) agent(count int) (*exec.Cmd, []int, string) {
	h.t.Helper()
	out := filepath.Join(h.t.TempDir(), "events")
	b, _ := json.Marshal(attachOptions{Sock: h.p.ControlSock(h.name), Out: out, Count: count})
	exe, _ := os.Executable()
	cmd := exec.Command(exe, argOutside)
	cmd.Env = append(os.Environ(), envRole+"=agent", envOptions+"="+string(b))
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	var pids []int
	h.t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
		for _, p := range pids {
			syscall.Kill(p, syscall.SIGKILL)
		}
	})
	eventually(h.t, "the attach children to attach", func() bool {
		pids = pids[:0]
		for _, l := range events(out) {
			if strings.HasPrefix(l, "error") {
				h.t.Fatalf("attach failed: %s", l)
			}
			var pid, co int
			if _, err := fmt.Sscanf(l, "attached %d %d", &pid, &co); err == nil {
				if co != cmd.Process.Pid {
					h.t.Fatalf("co-owner %d, want the agent %d", co, cmd.Process.Pid)
				}
				pids = append(pids, pid)
			}
		}
		return len(pids) == count
	})
	return cmd, pids, out
}

func events(path string) []string {
	b, _ := os.ReadFile(path)
	if s := strings.TrimSpace(string(b)); s != "" {
		return strings.Split(s, "\n")
	}
	return nil
}

// up fails the test if the session has stopped.
func (h *harness) up() {
	h.t.Helper()
	select {
	case c := <-h.code:
		h.t.Fatalf("the session stopped (exit %d):\n%s", c, h.stderr.String())
	default:
	}
}

// An attach keeps the session up after its owner exits, records its
// agent as a co-owner, and a SIGKILLed attach process is noticed: the
// last one gone stops the session normally.
func TestAttachOutlivesOwner(t *testing.T) {
	h := newAttachHarness(t)
	h.waitReady()
	agent, pids, _ := h.agent(1)
	agentP, _ := procSys{}.Read(agent.Process.Pid)

	info := h.sessionJSON()
	if len(info.CoOwners) != 1 || info.CoOwners[0].PID != agentP.PID || info.CoOwners[0].Start != agentP.Start || info.CoOwners[0].Attaches != 1 {
		t.Fatalf("co-owners %+v, want the agent %d", info.CoOwners, agentP.PID)
	}
	var r proto.InfoReply
	if err := h.call(proto.Request{Op: proto.OpInfo}, &r); err != nil || len(r.CoOwners) != 1 {
		t.Fatalf("info %+v %v", r.CoOwners, err)
	}

	h.owner.Process.Kill()
	eventually(t, "owner_exited in session.json", func() bool { return h.sessionJSON().OwnerExited })
	time.Sleep(300 * time.Millisecond)
	h.up()
	if !strings.Contains(h.stderr.String(), "stays up") {
		t.Errorf("log:\n%s", h.stderr.String())
	}

	syscall.Kill(pids[0], syscall.SIGKILL)
	if c := h.wait(); c != proto.ExitOK {
		t.Fatalf("exit %d", c)
	}
	if log := h.stderr.String(); !strings.Contains(log, "the last attach process") {
		t.Errorf("log:\n%s", log)
	}
}

// Several attaches from one agent count once as a co-owner, but each
// keeps the session up; one detaching by SIGTERM leaves the other.
func TestAttachSeveral(t *testing.T) {
	h := newAttachHarness(t)
	h.waitReady()
	_, pids, out := h.agent(2)
	if co := h.sessionJSON().CoOwners; len(co) != 1 || co[0].Attaches != 2 {
		t.Fatalf("co-owners %+v", co)
	}
	h.owner.Process.Kill()
	eventually(t, "owner_exited", func() bool { return h.sessionJSON().OwnerExited })

	syscall.Kill(pids[0], syscall.SIGTERM)
	eventually(t, "the first attach to detach", func() bool {
		co := h.sessionJSON().CoOwners
		return len(co) == 1 && co[0].Attaches == 1
	})
	h.up()
	syscall.Kill(pids[1], syscall.SIGTERM)
	if c := h.wait(); c != proto.ExitOK {
		t.Fatalf("exit %d", c)
	}
	if ev := strings.Join(events(out), " "); strings.Count(ev, "detached") != 2 {
		t.Errorf("events %q", ev)
	}
}

// With the owner alive, attaches coming and going don't stop the
// session, and a stopping session tells its attach processes.
func TestAttachSessionEnds(t *testing.T) {
	h := newAttachHarness(t)
	h.waitReady()
	_, pids, out := h.agent(1)
	syscall.Kill(pids[0], syscall.SIGKILL)
	eventually(t, "the attach to go", func() bool { return len(h.sessionJSON().CoOwners) == 0 })
	time.Sleep(200 * time.Millisecond)
	h.up()

	_, _, out = h.agent(1)
	if err := h.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if c := h.wait(); c != proto.ExitOK {
		t.Fatalf("exit %d", c)
	}
	if ev := events(out); len(ev) != 2 || ev[1] != "ended" {
		t.Errorf("events %q", ev)
	}
}

// An attach once nothing keeps the session up, or from the session
// itself, is refused.
func TestAttachRefuses(t *testing.T) {
	s := newServer(Options{})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	ctx := context.WithValue(context.Background(), peerKey{}, os.Getpid())
	if _, err := s.attach(ctx, proto.Request{Op: proto.OpAttach}); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("self: %v", err)
	}
	if _, err := s.attach(context.Background(), proto.Request{Op: proto.OpAttach}); err == nil || !strings.Contains(err.Error(), "which process") {
		t.Fatalf("no peer: %v", err)
	}
	s.owners.ownerGone = true
	_, err := s.attach(ctx, proto.Request{Op: proto.OpAttach})
	if re, ok := err.(*proto.RemoteError); !ok || re.Code != proto.CodeStopping {
		t.Fatalf("after the owner exited: %v", err)
	}
}

// selfOwnerSys resolves every co-owner to the session (the test process).
type selfOwnerSys struct{ procSys }

func (s selfOwnerSys) Owner(int, resolve.Rules) (proc.Process, error) {
	return s.Read(os.Getpid())
}

// An attach from a program running under the session, or whose co-owner
// is the session, is refused: it would keep the session up and escape
// teardown.
func TestAttachRefusesUnderSession(t *testing.T) {
	s := newServer(Options{})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		child.Process.Kill()
		child.Wait()
	})
	ctx := context.WithValue(context.Background(), peerKey{}, child.Process.Pid)
	_, err := s.attach(ctx, proto.Request{Op: proto.OpAttach})
	if re, ok := err.(*proto.RemoteError); !ok || re.Code != proto.CodeBadRequest || !strings.Contains(re.Message, "runs under the session") {
		t.Fatalf("descendant: %v", err)
	}

	// The test's parent is no descendant, but its co-owner resolves to
	// the session.
	s.sys = selfOwnerSys{}
	ctx = context.WithValue(context.Background(), peerKey{}, os.Getppid())
	_, err = s.attach(ctx, proto.Request{Op: proto.OpAttach})
	if re, ok := err.(*proto.RemoteError); !ok || re.Code != proto.CodeBadRequest || !strings.Contains(re.Message, "runs under the session") {
		t.Fatalf("co-owner is the session: %v", err)
	}
	if len(s.owners.attached) != 0 {
		t.Fatalf("attached %v", s.owners.attached)
	}
}
