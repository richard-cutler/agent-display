// Package proc reads the process table: one process's parent, start
// time and command line, ancestor chains, children and descendants. On
// Linux it reads /proc (FS); on macOS it asks the kernel through sysctl
// (Sysctl). Host is the reader for the running system. It also has the
// process primitives the session needs: a handle that waits for a
// process to exit (Pidfd: a pidfd on Linux, a kqueue on macOS) and the
// Linux child subreaper flag.
//
// Every process is identified by pid plus start time (Identity), so a
// reused pid never passes for the process that had it before.
//
// Reading goes through an FS rooted at a directory, so tests can build
// fake /proc trees (package proctest) for the cases owner resolution
// has to get right: Claude Code, Codex, interactive shells, tmux,
// wrapper chains and pid reuse.
package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// ErrGone is returned for a pid that doesn't exist, or exists with a
// different start time than asked for.
var ErrGone = errors.New("process gone")

// Identity is a pid plus its start time.
type Identity = proto.Identity

// Process is one process as read from /proc/<pid>.
type Process struct {
	Identity
	// PPID is field 4 of /proc/<pid>/stat.
	PPID int
	// Exe is the target of /proc/<pid>/exe, "" when it can't be read
	// (another user's process, a kernel thread). A " (deleted)" suffix is
	// removed.
	Exe string
	// Comm is field 2 of /proc/<pid>/stat without the parentheses.
	Comm string
	// Argv is /proc/<pid>/cmdline split on NUL; empty for kernel threads
	// and zombies.
	Argv []string
	// State is field 3 of /proc/<pid>/stat: R, S, D, Z (zombie), X (dead)
	// and so on; 0 when the Reader doesn't know it.
	State byte
}

// Dead reports whether the process has exited and only waits to be
// reaped (state Z or X).
func (p Process) Dead() bool { return p.State == 'Z' || p.State == 'X' }

// Name returns the basename used for shell and wrapper matching: the
// basename of Exe, else of Argv[0], else Comm.
func (p Process) Name() string {
	switch {
	case p.Exe != "":
		return filepath.Base(p.Exe)
	case len(p.Argv) > 0 && p.Argv[0] != "":
		return filepath.Base(p.Argv[0])
	}
	return p.Comm
}

// Reader reads processes. FS implements it over a /proc directory;
// package resolve takes a Reader so its tests can use fakes.
type Reader interface {
	// Read returns the process with this pid, or an error wrapping
	// ErrGone if there is none.
	Read(pid int) (Process, error)
}

// FS reads a proc filesystem at Root.
type FS struct {
	// Root is "/proc" for the host, or a test directory laid out the
	// same way: <Root>/<pid>/stat, <Root>/<pid>/cmdline, <Root>/<pid>/exe
	// (a symlink), <Root>/<pid>/task/<tid>/children.
	Root string
}

// maxDepth bounds ancestor and descendant walks, so a corrupt or fake
// tree with a cycle can't loop forever. Real chains are a few dozen deep
// at most.
const maxDepth = 4096

func (f FS) dir(pid int) string { return filepath.Join(f.Root, strconv.Itoa(pid)) }

// gone maps a missing /proc entry to ErrGone.
func gone(pid int, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	return fmt.Errorf("pid %d: %w", pid, err)
}

// Read parses <Root>/<pid>/stat (taking care that comm may hold spaces
// and parentheses: the fields after comm start after the last ")"),
// cmdline and exe.
//
// stat is read again after cmdline and exe; if the start time changed in
// between, the pid was reused while reading and Read returns ErrGone
// rather than mixing two processes.
func (f FS) Read(pid int) (Process, error) {
	if pid <= 0 {
		return Process{}, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	p, err := f.readStat(pid)
	if err != nil {
		return Process{}, err
	}
	d := f.dir(pid)
	if b, err := os.ReadFile(filepath.Join(d, "cmdline")); err == nil {
		p.Argv = splitCmdline(b)
	}
	if exe, err := os.Readlink(filepath.Join(d, "exe")); err == nil {
		p.Exe = strings.TrimSuffix(exe, " (deleted)")
	}
	again, err := f.readStat(pid)
	if err != nil {
		return Process{}, err
	}
	if again.Start != p.Start {
		return Process{}, fmt.Errorf("pid %d was reused while reading: %w", pid, ErrGone)
	}
	return p, nil
}

func (f FS) readStat(pid int) (Process, error) {
	b, err := os.ReadFile(filepath.Join(f.dir(pid), "stat"))
	if err != nil {
		return Process{}, gone(pid, err)
	}
	p, err := parseStat(b)
	if err != nil {
		return Process{}, fmt.Errorf("pid %d: %w", pid, err)
	}
	p.PID = pid
	return p, nil
}

// parseStat parses /proc/<pid>/stat. comm is everything between the
// first "(" and the last ")", since a process can put spaces and
// parentheses in its name.
func parseStat(b []byte) (Process, error) {
	s := string(bytes.TrimRight(b, "\n"))
	open := strings.IndexByte(s, '(')
	end := strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return Process{}, errors.New("malformed stat")
	}
	fields := strings.Fields(s[end+1:])
	// fields[0] is field 3 (state), so field n is fields[n-3].
	if len(fields) < 22-2 {
		return Process{}, errors.New("short stat")
	}
	ppid, err := strconv.Atoi(fields[4-3])
	if err != nil {
		return Process{}, fmt.Errorf("stat ppid: %w", err)
	}
	start, err := strconv.ParseUint(fields[22-3], 10, 64)
	if err != nil {
		return Process{}, fmt.Errorf("stat starttime: %w", err)
	}
	st := byte(0)
	if len(fields[0]) == 1 {
		st = fields[0][0]
	}
	return Process{Identity: Identity{Start: start}, PPID: ppid, Comm: s[open+1 : end], State: st}, nil
}

// splitCmdline splits on NUL. The kernel ends every argument with a NUL,
// so only the final one is dropped: a trailing empty argument survives.
// A process that rewrote its command line (Electron does) may leave one
// string holding spaces.
func splitCmdline(b []byte) []string {
	b = bytes.TrimSuffix(b, []byte{0})
	if len(b) == 0 {
		return nil
	}
	return strings.Split(string(b), "\x00")
}

// Children returns the pids of pid's direct children, from
// <Root>/<pid>/task/*/children (every thread's).
//
// The children files need CONFIG_PROC_CHILDREN, which Debian's and most
// distribution kernels have. A thread that exits during the scan is
// skipped.
func (f FS) Children(pid int) ([]int, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	taskDir := filepath.Join(f.dir(pid), "task")
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		return nil, gone(pid, err)
	}
	seen := map[int]bool{}
	var out []int
	for _, t := range tasks {
		b, err := os.ReadFile(filepath.Join(taskDir, t.Name(), "children"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return nil, fmt.Errorf("pid %d: %w", pid, err)
		}
		for w := range strings.FieldsSeq(string(b)) {
			c, err := strconv.Atoi(w)
			if err != nil || c <= 0 || seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Ints(out)
	return out, nil
}

// Descendants returns every descendant of pid, children before their own
// children, not including pid.
//
// The walk is breadth first. A child that exits during the walk is still
// listed but contributes no children of its own; the caller should treat
// the result as a snapshot.
func (f FS) Descendants(pid int) ([]int, error) { return descendants(f.Children, pid) }

// descendants walks the tree below pid breadth first through children.
func descendants(children func(int) ([]int, error), pid int) ([]int, error) {
	kids, err := children(pid)
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{pid: true}
	var out []int
	queue := kids
	for len(queue) > 0 && len(out) < maxDepth*16 {
		c := queue[0]
		queue = queue[1:]
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
		more, err := children(c)
		if err != nil {
			continue
		}
		queue = append(queue, more...)
	}
	return out, nil
}

// Chain returns pid's process and its ancestors, nearest first, ending
// with the last process whose parent is 0 (normally pid 1). It stops
// early, without error, at an ancestor it can't read.
//
// The error is for pid itself being unreadable.
func Chain(r Reader, pid int) ([]Process, error) {
	p, err := r.Read(pid)
	if err != nil {
		return nil, err
	}
	chain := []Process{p}
	seen := map[int]bool{pid: true}
	for p.PPID > 0 && len(chain) < maxDepth && !seen[p.PPID] {
		seen[p.PPID] = true
		parent, err := r.Read(p.PPID)
		if err != nil {
			break
		}
		chain = append(chain, parent)
		p = parent
	}
	return chain, nil
}

// Alive reports whether id's pid is running with id's start time. A
// zombie (Process.Dead) counts as gone: it has exited and its pid only
// waits for its parent to reap it.
func Alive(r Reader, id Identity) bool {
	p, err := r.Read(id.PID)
	return err == nil && p.Start == id.Start && !p.Dead()
}

// Self returns the calling process's identity.
func Self() (Identity, error) {
	p, err := Host.readStat(os.Getpid())
	if err != nil {
		return Identity{}, err
	}
	return p.Identity, nil
}
