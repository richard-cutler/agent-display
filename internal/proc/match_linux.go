package proc

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// SameExe reports whether pid runs the executable file at path: the
// file /proc/<pid>/exe refers to has the same device and inode as path,
// or it is a deleted file that was at path (the binary was replaced on
// disk after pid started; the kernel shows the link as "PATH (deleted)").
// A copy of the file at another path doesn't count.
func SameExe(pid int, path string) bool {
	if path == "" {
		return false
	}
	exe := fmt.Sprintf("/proc/%d/exe", pid)
	var a, b unix.Stat_t
	if unix.Stat(exe, &a) != nil {
		return false
	}
	if unix.Stat(path, &b) == nil && a.Dev == b.Dev && a.Ino == b.Ino {
		return true
	}
	link, err := os.Readlink(exe)
	return err == nil && link == path+" (deleted)"
}

// SameExeAsSelf reports whether pid runs the same executable file as the
// calling process, compared by the files /proc/<pid>/exe and
// /proc/self/exe refer to. It holds for two processes started from the
// same binary even after that binary was replaced on disk.
func SameExeAsSelf(pid int) bool {
	var a, b unix.Stat_t
	if unix.Stat(fmt.Sprintf("/proc/%d/exe", pid), &a) != nil || unix.Stat("/proc/self/exe", &b) != nil {
		return false
	}
	return a.Dev == b.Dev && a.Ino == b.Ino
}

// HoldsFlock reports whether pid holds an flock on a file it has open
// whose name is base (for example "dashboard.lock"), and returns that
// file's path as /proc/<pid>/fd shows it.
//
// The lock is found through the "lock:" lines of /proc/<pid>/fdinfo/<fd>,
// which list the locks held through that open file. That works on every
// file system; /proc/locks names files by a device number that on btrfs
// differs from what stat reports, so it is only the fallback for kernels
// without lock lines in fdinfo.
func HoldsFlock(pid int, base string) (string, bool) {
	for _, fd := range openFDs(pid) {
		if filepath.Base(fd.target) != base {
			continue
		}
		if fdHoldsFlock(pid, fd.n) {
			return fd.target, true
		}
	}
	return holdsFlockByLocks(pid, base)
}

// HoldsFlockOn reports whether pid holds an flock on the file at path,
// through one of its file descriptors that refers to that file (same
// device and inode by stat, which agree on every file system because
// both sides are stat calls).
func HoldsFlockOn(pid int, path string) bool {
	var want unix.Stat_t
	if unix.Stat(path, &want) != nil {
		return false
	}
	for _, fd := range openFDs(pid) {
		var st unix.Stat_t
		if unix.Stat(fmt.Sprintf("/proc/%d/fd/%d", pid, fd.n), &st) != nil || st.Dev != want.Dev || st.Ino != want.Ino {
			continue
		}
		if fdHoldsFlock(pid, fd.n) {
			return true
		}
	}
	return false
}

type openFD struct {
	n      int
	target string
}

func openFDs(pid int) []openFD {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []openFD
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		target, err := os.Readlink(dir + "/" + e.Name())
		if err != nil {
			continue
		}
		out = append(out, openFD{n, strings.TrimSuffix(target, " (deleted)")})
	}
	return out
}

// fdHoldsFlock reports whether /proc/<pid>/fdinfo/<fd> has a granted
// FLOCK lock line. The kernel lists there only the locks owned by that
// open file, and only granted ones; a "->" marks a blocked waiter in
// /proc/locks syntax and is skipped in case a kernel shows them.
func fdHoldsFlock(pid, fd int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/fdinfo/%d", pid, fd))
	if err != nil {
		return false
	}
	return fdinfoHasFlock(b)
}

func fdinfoHasFlock(b []byte) bool {
	for line := range strings.SplitSeq(string(b), "\n") {
		rest, ok := strings.CutPrefix(line, "lock:")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) >= 2 && f[1] == "FLOCK" {
			return true
		}
	}
	return false
}

// holdsFlockByLocks is HoldsFlock through /proc/locks.
func holdsFlockByLocks(pid int, base string) (string, bool) {
	locks, err := os.ReadFile("/proc/locks")
	if err != nil {
		return "", false
	}
	held := flockInodes(locks, pid)
	if len(held) == 0 {
		return "", false
	}
	for _, fd := range openFDs(pid) {
		if filepath.Base(fd.target) != base {
			continue
		}
		var st unix.Stat_t
		if unix.Stat(fmt.Sprintf("/proc/%d/fd/%d", pid, fd.n), &st) != nil {
			continue
		}
		if held[lockKey{unix.Major(st.Dev), unix.Minor(st.Dev), st.Ino}] {
			return fd.target, true
		}
	}
	return "", false
}

type lockKey struct {
	major, minor uint32
	ino          uint64
}

// flockInodes parses /proc/locks and returns the files pid holds an
// flock on. A line is "1: FLOCK  ADVISORY  WRITE 1234 fd:01:5678 0 EOF";
// lines for blocked waiters have "->" after the number and are skipped.
func flockInodes(b []byte, pid int) map[lockKey]bool {
	out := map[lockKey]bool{}
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[1] != "FLOCK" {
			continue
		}
		var p int
		if _, err := fmt.Sscanf(f[4], "%d", &p); err != nil || p != pid {
			continue
		}
		var k lockKey
		if _, err := fmt.Sscanf(f[5], "%x:%x:%d", &k.major, &k.minor, &k.ino); err != nil {
			continue
		}
		out[k] = true
	}
	return out
}

func (sc *envScan) run() {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		sc.skip()
		return
	}
	uid := uint32(os.Getuid())
	prefix := []byte(sc.key + "=")
	buf := make([]byte, 256<<10)
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || strconv.Itoa(pid) != e.Name() {
			continue
		}
		dir := "/proc/" + e.Name()
		var st unix.Stat_t
		if unix.Stat(dir, &st) != nil || st.Uid != uid {
			continue
		}
		before, err := Host.readStat(pid)
		if err != nil || before.Dead() {
			continue
		}
		if before.State == 'D' || isStuck(pid) {
			sc.skip()
			continue
		}
		sc.mu.Lock()
		sc.cur = pid
		sc.mu.Unlock()
		v, ok := envValue(dir+"/environ", buf, prefix, sc.values)
		sc.mu.Lock()
		sc.cur = 0
		sc.mu.Unlock()
		stuckMu.Lock()
		delete(stuck, pid)
		stuckMu.Unlock()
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

// envValue returns the value of the first prefix entry in the environ
// file at path that is one of values.
func envValue(path string, buf, prefix []byte, values map[string]bool) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	n, _ := io.ReadFull(f, buf)
	for kv := range bytes.SplitSeq(buf[:n], []byte{0}) {
		if v, ok := bytes.CutPrefix(kv, prefix); ok && values[string(v)] {
			return string(v), true
		}
	}
	return "", false
}
