package proc

import (
	"os"

	"golang.org/x/sys/unix"
)

// exePath is pid's executable path from kern.procargs2, "" when it
// can't be read or isn't absolute.
func exePath(pid int) string {
	p, err := Host.Read(pid)
	if err != nil {
		return ""
	}
	return p.Exe
}

// SameExe reports whether pid runs the executable file at path: the path
// the kernel recorded when pid started is path, or a file with the same
// device and inode. Unlike Linux, macOS doesn't tell which file a
// process runs once its path was replaced, so a binary replaced at path
// still counts and one replaced at a symlink's target is missed.
func SameExe(pid int, path string) bool {
	if path == "" {
		return false
	}
	exe := exePath(pid)
	if exe == "" {
		return false
	}
	return exe == path || sameFile(exe, path)
}

// SameExeAsSelf reports whether pid runs the same executable file as the
// calling process: the same recorded path, or files with the same device
// and inode.
func SameExeAsSelf(pid int) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	exe := exePath(pid)
	return exe != "" && (exe == self || sameFile(exe, self))
}

func sameFile(a, b string) bool {
	var sa, sb unix.Stat_t
	return unix.Stat(a, &sa) == nil && unix.Stat(b, &sb) == nil && sa.Dev == sb.Dev && sa.Ino == sb.Ino
}

// HoldsFlock always reports false on macOS: the kernel shows neither
// another process's open files nor who holds an flock without libproc,
// which needs cgo. Callers recognise lock holders another way there
// (the session uses the record a holder writes).
func HoldsFlock(pid int, base string) (string, bool) { return "", false }

// HoldsFlockOn always reports false on macOS; see HoldsFlock.
func HoldsFlockOn(pid int, path string) bool { return false }

// run scans the calling user's processes from one read of the table.
// macOS has no uninterruptible sleep state to skip, but the pid a
// timed-out scan was reading is skipped as on Linux.
func (sc *envScan) run() {
	procs, err := table()
	if err != nil {
		sc.skip()
		return
	}
	uid := uint32(os.Getuid())
	prefix := sc.key + "="
	for i := range procs {
		k := &procs[i]
		pid := int(k.Proc.P_pid)
		if pid <= 1 || k.Eproc.Ucred.Uid != uid {
			continue
		}
		before, err := Host.readStat(pid)
		if err != nil || before.Dead() {
			continue
		}
		if isStuck(pid) {
			sc.skip()
			continue
		}
		sc.mu.Lock()
		sc.cur = pid
		sc.mu.Unlock()
		b, err := unix.SysctlRaw("kern.procargs2", pid)
		sc.mu.Lock()
		sc.cur = 0
		sc.mu.Unlock()
		stuckMu.Lock()
		delete(stuck, pid)
		stuckMu.Unlock()
		if err != nil {
			continue
		}
		_, _, env, err := parseProcargs2(b)
		if err != nil {
			continue
		}
		v, ok := envLookup(env, prefix, sc.values)
		if !ok {
			continue
		}
		after, err := Host.readStat(pid)
		if err != nil || after.Start != before.Start {
			continue
		}
		sc.mu.Lock()
		sc.matches = append(sc.matches, EnvMatch{Identity: before.Identity, Value: v})
		sc.mu.Unlock()
	}
}
