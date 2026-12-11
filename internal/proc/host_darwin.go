package proc

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Sysctl reads the macOS process table through sysctl: kern.proc.pid
// and kern.proc.all (struct kinfo_proc) for the pid, parent, start time,
// state and command name, and kern.procargs2 for the executable path
// and arguments. kern.procargs2 only answers for the calling user's
// processes, so another user's process has no Exe or Argv, as on Linux
// where its exe link can't be read.
type Sysctl struct{}

// Host is the running system's process table.
var Host Sysctl

// Read returns pid's process. The kinfo_proc is read again after the
// arguments; if the start time changed in between, the pid was reused
// while reading and Read returns ErrGone rather than mixing two
// processes.
func (Sysctl) Read(pid int) (Process, error) {
	p, err := Host.readStat(pid)
	if err != nil {
		return Process{}, err
	}
	if b, err := unix.SysctlRaw("kern.procargs2", pid); err == nil {
		if exe, argv, _, err := parseProcargs2(b); err == nil {
			p.Argv = argv
			// The path is the one given to execve (for a script, its
			// interpreter's), so a relative one says nothing reliable.
			if filepath.IsAbs(exe) {
				p.Exe = exe
			}
		}
	}
	again, err := Host.readStat(pid)
	if err != nil {
		return Process{}, err
	}
	if again.Start != p.Start {
		return Process{}, fmt.Errorf("pid %d was reused while reading: %w", pid, ErrGone)
	}
	return p, nil
}

// readStat reads pid's kinfo_proc: everything but Exe and Argv.
func (Sysctl) readStat(pid int) (Process, error) {
	if pid <= 0 {
		return Process{}, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// For a pid with no process the kernel returns no data, which
		// SysctlKinfoProc reports as EIO.
		if errors.Is(err, unix.EIO) || errors.Is(err, unix.ESRCH) {
			return Process{}, fmt.Errorf("pid %d: %w", pid, ErrGone)
		}
		return Process{}, fmt.Errorf("pid %d: sysctl kern.proc.pid: %w", pid, err)
	}
	if int(k.Proc.P_pid) != pid {
		return Process{}, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	return kinfoProcess(k), nil
}

func kinfoProcess(k *unix.KinfoProc) Process {
	return Process{
		Identity: Identity{PID: int(k.Proc.P_pid), Start: startFromTimeval(int64(k.Proc.P_starttime.Sec), int64(k.Proc.P_starttime.Usec))},
		PPID:     int(k.Eproc.Ppid),
		Comm:     cString(k.Proc.P_comm[:]),
		State:    darwinState(k.Proc.P_stat),
	}
}

// table reads every process's kinfo_proc.
func table() ([]unix.KinfoProc, error) {
	t, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("sysctl kern.proc.all: %w", err)
	}
	return t, nil
}

func childTableNow() (childTable, error) {
	t, err := table()
	if err != nil {
		return childTable{}, err
	}
	pids := make([]int, len(t))
	ppids := make([]int, len(t))
	for i := range t {
		pids[i] = int(t[i].Proc.P_pid)
		ppids[i] = int(t[i].Eproc.Ppid)
	}
	return newChildTable(pids, ppids), nil
}

// Children returns the pids of pid's direct children, sorted, from one
// read of the whole table.
func (Sysctl) Children(pid int) ([]int, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	t, err := childTableNow()
	if err != nil {
		return nil, err
	}
	return t.children(pid)
}

// Descendants returns every descendant of pid, children before their own
// children, not including pid, from one snapshot of the table.
func (Sysctl) Descendants(pid int) ([]int, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	t, err := childTableNow()
	if err != nil {
		return nil, err
	}
	return descendants(t.children, pid)
}
