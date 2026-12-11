package x11

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/richard-cutler/agent-display/internal/paths"
	"golang.org/x/sys/unix"
)

// allocator picks display numbers. Its fields name the directories and
// probes, so tests can use temporary directories and fake listeners.
type allocator struct {
	// tmpDir holds the X servers' .X<N>-lock files.
	tmpDir string
	// x11Dir holds their sockets X<N>.
	x11Dir string
	// listeners returns the names of listening Unix sockets, abstract
	// ones with a leading "@".
	listeners func() map[string]bool
	// alive reports whether a pid runs.
	alive func(pid int) bool
	// skip, if set, reports numbers not to use (TCP.Skip).
	skip func(n int) bool
	log  io.Writer
}

func hostAllocator() *allocator {
	return &allocator{tmpDir: "/tmp", x11Dir: X11Dir, listeners: readListeners, alive: pidAlive}
}

func (a *allocator) lockPath(n int) string {
	return filepath.Join(a.tmpDir, ".X"+strconv.Itoa(n)+"-lock")
}

func (a *allocator) sockPath(n int) string {
	return filepath.Join(a.x11Dir, "X"+strconv.Itoa(n))
}

// pick returns the first free display number from base on, skipping the
// numbers in skip, within MaxDisplayTries numbers.
func (a *allocator) pick(base int, skip map[int]bool) (int, error) {
	l := a.listeners()
	for n := base; n < base+MaxDisplayTries && n <= 65535; n++ {
		if skip[n] || (a.skip != nil && a.skip(n)) {
			continue
		}
		if a.free(n, l) {
			return n, nil
		}
	}
	return 0, fmt.Errorf("no free X display number from :%d to :%d", base, base+MaxDisplayTries-1)
}

// free reports whether nothing holds display n: no lock file, no socket
// file and no listener for the socket's path or abstract name. A lock
// file naming a dead pid is stale: free removes it, and the socket file
// with it, and then counts the number as free.
func (a *allocator) free(n int, l map[string]bool) bool {
	sock, lock := a.sockPath(n), a.lockPath(n)
	if l[sock] || l["@"+sock] {
		return false
	}
	_, err := os.Lstat(lock)
	switch {
	case err == nil:
		pid, ok := a.lockPID(lock)
		if !ok || a.alive(pid) {
			return false
		}
		if err := os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if a.log != nil {
			fmt.Fprintf(a.log, "agent-display: removed the stale lock of display :%d (pid %d is gone)\n", n, pid)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return false
	}
	_, err = os.Lstat(sock)
	return errors.Is(err, fs.ErrNotExist)
}

// lockPID reads the pid an X server wrote into its lock file. ok is
// false for anything that isn't a small regular file holding a pid, which
// counts as taken.
func (a *allocator) lockPID(path string) (int, bool) {
	b, err := paths.ReadFileNoFollow(path, 64)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// heldByOther reports whether display n's lock file names a live process
// other than pid.
func (a *allocator) heldByOther(n, pid int) bool {
	p, ok := a.lockPID(a.lockPath(n))
	return ok && p != pid && a.alive(p)
}

// removeOwnLock removes an X server's lock file and socket after it was
// killed, when the lock file names that server's pid and nothing listens
// on the socket.
func removeOwnLock(lock, sock string, pid int) {
	b, err := paths.ReadFileNoFollow(lock, 64)
	if err != nil {
		return
	}
	if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err != nil || p != pid {
		return
	}
	l := readListeners()
	if l[sock] || l["@"+sock] {
		return
	}
	os.Remove(lock)
	os.Remove(sock)
}

func pidAlive(pid int) bool {
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

// unixListeners reads the names of listening Unix sockets from
// /proc/net/unix: paths, and abstract names with a leading @.
func unixListeners(r io.Reader) map[string]bool {
	out := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Scan() // header
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		// Num RefCount Protocol Flags Type St Inode Path; flag 0x10000
		// is __SO_ACCEPTCON, a listening socket.
		if len(f) < 8 {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&0x10000 == 0 {
			continue
		}
		out[f[7]] = true
	}
	return out
}

func readListeners() map[string]bool {
	f, err := os.Open("/proc/net/unix")
	if err != nil {
		return map[string]bool{}
	}
	defer f.Close()
	return unixListeners(f)
}

// checkXListeners makes sure every listening socket named for the
// display, on the path or the abstract name, belongs to the X server.
// Another process could bind the abstract name first; X clients try it
// before the path and would hand that impostor their cookie.
func checkXListeners(pid int, xsock string) error {
	f, err := os.Open("/proc/net/unix")
	if err != nil {
		return err
	}
	defer f.Close()
	return checkListenerInodes(listenerInodes(f, xsock, "@"+xsock), "/proc/"+strconv.Itoa(pid)+"/fd", xsock)
}

func checkListenerInodes(inodes []string, fdDir, xsock string) error {
	if len(inodes) == 0 {
		return fmt.Errorf("no X listener for %s", xsock)
	}
	mine := map[string]bool{}
	fds, err := os.ReadDir(fdDir)
	if err != nil {
		return err
	}
	for _, fd := range fds {
		if t, err := os.Readlink(filepath.Join(fdDir, fd.Name())); err == nil {
			if s, ok := strings.CutPrefix(t, "socket:["); ok {
				mine[strings.TrimSuffix(s, "]")] = true
			}
		}
	}
	for _, ino := range inodes {
		if !mine[ino] {
			return fmt.Errorf("a listening socket for %s does not belong to Xvnc; another process holds the display", xsock)
		}
	}
	return nil
}

// listenerInodes returns the inodes of listening Unix sockets with one
// of the given names in /proc/net/unix format.
func listenerInodes(r io.Reader, names ...string) []string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var out []string
	sc := bufio.NewScanner(r)
	sc.Scan()
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 8 || !want[f[7]] {
			continue
		}
		if flags, err := strconv.ParseUint(f[3], 16, 32); err == nil && flags&0x10000 != 0 {
			out = append(out, f[6])
		}
	}
	return out
}
