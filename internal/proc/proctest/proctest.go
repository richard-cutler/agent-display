// Package proctest builds fake /proc trees on disk for tests, laid out as
// proc.FS reads them: <root>/<pid>/stat, cmdline, exe (a symlink, whose
// target need not exist) and task/<pid>/children.
package proctest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proc"
)

// Tree is a fake /proc directory.
type Tree struct {
	t    testing.TB
	Root string
	kids map[int][]int
}

// New makes an empty tree in a test temp directory.
func New(t testing.TB) *Tree {
	return &Tree{t: t, Root: t.TempDir(), kids: map[int][]int{}}
}

// FS is a proc.FS reading this tree.
func (tr *Tree) FS() proc.FS { return proc.FS{Root: tr.Root} }

// P describes one fake process.
type P struct {
	PID, PPID int
	Start     uint64
	// Exe is the exe link target; "" leaves the link out, as for another
	// user's process.
	Exe string
	// Comm defaults to the basename of Exe or Argv[0], cut to 15 bytes
	// as the kernel does.
	Comm string
	Argv []string
	// State is the stat state letter; 0 means S.
	State byte
}

// Add writes p, replacing any process with the same pid (a pid reuse
// when Start differs), and lists it in its parent's children file.
func (tr *Tree) Add(p P) {
	tr.t.Helper()
	dir := filepath.Join(tr.Root, strconv.Itoa(p.PID))
	if err := os.RemoveAll(dir); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "task", strconv.Itoa(p.PID)), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	comm := p.Comm
	if comm == "" {
		switch {
		case p.Exe != "":
			comm = filepath.Base(p.Exe)
		case len(p.Argv) > 0:
			comm = filepath.Base(p.Argv[0])
		}
		if len(comm) > 15 {
			comm = comm[:15]
		}
	}
	// Fields 3 to 52 as the kernel writes them; only ppid (4) and
	// starttime (22) matter to proc.FS.
	f := make([]string, 50)
	for i := range f {
		f[i] = "0"
	}
	f[0] = "S"
	if p.State != 0 {
		f[0] = string(p.State)
	}
	f[4-3] = strconv.Itoa(p.PPID)
	f[22-3] = strconv.FormatUint(p.Start, 10)
	stat := fmt.Sprintf("%d (%s) %s\n", p.PID, comm, strings.Join(f, " "))
	tr.write(filepath.Join(dir, "stat"), stat)
	var cmd string
	if len(p.Argv) > 0 {
		cmd = strings.Join(p.Argv, "\x00") + "\x00"
	}
	tr.write(filepath.Join(dir, "cmdline"), cmd)
	if p.Exe != "" {
		if err := os.Symlink(p.Exe, filepath.Join(dir, "exe")); err != nil {
			tr.t.Fatal(err)
		}
	}
	tr.writeChildren(p.PID)
	if p.PPID > 0 && !contains(tr.kids[p.PPID], p.PID) {
		tr.kids[p.PPID] = append(tr.kids[p.PPID], p.PID)
		tr.writeChildren(p.PPID)
	}
}

// Remove deletes a process, as when it exits.
func (tr *Tree) Remove(pid int) {
	tr.t.Helper()
	if err := os.RemoveAll(filepath.Join(tr.Root, strconv.Itoa(pid))); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *Tree) writeChildren(pid int) {
	task := filepath.Join(tr.Root, strconv.Itoa(pid), "task", strconv.Itoa(pid))
	if _, err := os.Stat(task); err != nil {
		return
	}
	var b strings.Builder
	for _, k := range tr.kids[pid] {
		fmt.Fprintf(&b, "%d ", k)
	}
	tr.write(filepath.Join(task, "children"), b.String())
}

func (tr *Tree) write(path, s string) {
	tr.t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		tr.t.Fatal(err)
	}
}

func contains(s []int, v int) bool {
	return slices.Contains(s, v)
}
