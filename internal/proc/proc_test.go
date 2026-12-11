package proc_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proc/proctest"
)

func TestReadFake(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 1, Start: 7, Argv: []string{"/sbin/init"}})
	tr.Add(proctest.P{PID: 40, PPID: 1, Start: 500, Exe: "/usr/bin/odd (deleted)", Comm: "a) (b c", Argv: []string{"odd", "x y", ""}})
	fs := tr.FS()

	p, err := fs.Read(40)
	if err != nil {
		t.Fatal(err)
	}
	want := proc.Process{Identity: proc.Identity{PID: 40, Start: 500}, PPID: 1, Exe: "/usr/bin/odd", Comm: "a) (b c", Argv: []string{"odd", "x y", ""}, State: 'S'}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("got %+v\nwant %+v", p, want)
	}
	if p.Name() != "odd" {
		t.Fatalf("Name = %q", p.Name())
	}

	init, err := fs.Read(1)
	if err != nil {
		t.Fatal(err)
	}
	if init.Exe != "" || init.Name() != "init" {
		t.Fatalf("pid 1: exe %q name %q", init.Exe, init.Name())
	}

	for _, pid := range []int{0, -1, 99} {
		if _, err := fs.Read(pid); !errors.Is(err, proc.ErrGone) {
			t.Fatalf("Read(%d) = %v, want ErrGone", pid, err)
		}
	}
}

func TestReadMalformed(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 5, PPID: 1, Start: 1, Argv: []string{"x"}})
	os.WriteFile(filepath.Join(tr.Root, "5", "stat"), []byte("5 (x S 1"), 0o644)
	if _, err := tr.FS().Read(5); err == nil || errors.Is(err, proc.ErrGone) {
		t.Fatalf("malformed stat: %v", err)
	}
}

func TestNameFallbacks(t *testing.T) {
	if n := (proc.Process{Argv: []string{"/bin/zsh", "-i"}}).Name(); n != "zsh" {
		t.Fatal(n)
	}
	if n := (proc.Process{Comm: "kworker/0:1"}).Name(); n != "kworker/0:1" {
		t.Fatal(n)
	}
}

func TestChainFake(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 1, Start: 1, Argv: []string{"init"}})
	tr.Add(proctest.P{PID: 10, PPID: 1, Start: 2, Argv: []string{"a"}})
	tr.Add(proctest.P{PID: 20, PPID: 10, Start: 3, Argv: []string{"b"}})
	tr.Add(proctest.P{PID: 30, PPID: 20, Start: 4, Argv: []string{"c"}})
	fs := tr.FS()

	c, err := proc.Chain(fs, 30)
	if err != nil {
		t.Fatal(err)
	}
	if got := pids(c); !reflect.DeepEqual(got, []int{30, 20, 10, 1}) {
		t.Fatalf("chain %v", got)
	}

	// An unreadable ancestor ends the chain without an error.
	tr.Remove(10)
	c, err = proc.Chain(fs, 30)
	if err != nil {
		t.Fatal(err)
	}
	if got := pids(c); !reflect.DeepEqual(got, []int{30, 20}) {
		t.Fatalf("chain %v", got)
	}

	if _, err := proc.Chain(fs, 77); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("chain of missing pid: %v", err)
	}
}

func TestChainCycle(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 10, PPID: 20, Start: 1, Argv: []string{"a"}})
	tr.Add(proctest.P{PID: 20, PPID: 10, Start: 1, Argv: []string{"b"}})
	c, err := proc.Chain(tr.FS(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := pids(c); !reflect.DeepEqual(got, []int{10, 20}) {
		t.Fatalf("chain %v", got)
	}
}

func TestAliveFake(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 10, PPID: 1, Start: 100, Argv: []string{"a"}})
	fs := tr.FS()
	if !proc.Alive(fs, proc.Identity{PID: 10, Start: 100}) {
		t.Fatal("not alive")
	}
	if proc.Alive(fs, proc.Identity{PID: 10, Start: 99}) {
		t.Fatal("alive with another start time")
	}
	if proc.Alive(fs, proc.Identity{PID: 11, Start: 100}) {
		t.Fatal("missing pid alive")
	}
}

func TestChildrenAndDescendantsFake(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 10, PPID: 1, Start: 1, Argv: []string{"root"}})
	tr.Add(proctest.P{PID: 11, PPID: 10, Start: 2, Argv: []string{"a"}})
	tr.Add(proctest.P{PID: 12, PPID: 10, Start: 2, Argv: []string{"b"}})
	tr.Add(proctest.P{PID: 13, PPID: 11, Start: 3, Argv: []string{"c"}})
	tr.Add(proctest.P{PID: 14, PPID: 13, Start: 4, Argv: []string{"d"}})
	// A second thread of 10 with its own child (a thread's children are
	// listed under that thread) and a duplicate entry.
	th := filepath.Join(tr.Root, "10", "task", "15")
	os.MkdirAll(th, 0o755)
	os.WriteFile(filepath.Join(th, "children"), []byte("16 11 "), 0o644)
	tr.Add(proctest.P{PID: 16, PPID: 10, Start: 5, Argv: []string{"e"}})
	fs := tr.FS()

	kids, err := fs.Children(10)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(kids, []int{11, 12, 16}) {
		t.Fatalf("children %v", kids)
	}
	d, err := fs.Descendants(10)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d, []int{11, 12, 16, 13, 14}) {
		t.Fatalf("descendants %v", d)
	}
	if k, err := fs.Children(14); err != nil || len(k) != 0 {
		t.Fatalf("leaf children %v %v", k, err)
	}
	if _, err := fs.Children(99); !errors.Is(err, proc.ErrGone) {
		t.Fatalf("children of missing pid: %v", err)
	}
}

func pids(ps []proc.Process) []int {
	var out []int
	for _, p := range ps {
		out = append(out, p.PID)
	}
	return out
}

func TestAliveZombie(t *testing.T) {
	tr := proctest.New(t)
	tr.Add(proctest.P{PID: 1, Start: 7, Argv: []string{"/sbin/init"}})
	tr.Add(proctest.P{PID: 50, PPID: 1, Start: 9, Argv: []string{"sleep"}})
	fs := tr.FS()
	if !proc.Alive(fs, proc.Identity{PID: 50, Start: 9}) {
		t.Fatal("running process not alive")
	}
	for _, st := range []byte{'Z', 'X'} {
		tr.Add(proctest.P{PID: 50, PPID: 1, Start: 9, State: st})
		if proc.Alive(fs, proc.Identity{PID: 50, Start: 9}) {
			t.Errorf("state %c counts as alive", st)
		}
		if p, err := fs.Read(50); err != nil || !p.Dead() {
			t.Errorf("state %c: %+v %v", st, p, err)
		}
	}
}
