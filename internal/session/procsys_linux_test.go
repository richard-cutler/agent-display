// This file is the sysOps implementation the tests give the session.

package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"golang.org/x/sys/unix"
)

// procSys is a small /proc reader the tests use to look at processes
// independently of package proc.
type procSys struct{}

func (procSys) Read(pid int) (proc.Process, error) {
	dir := "/proc/" + strconv.Itoa(pid)
	b, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return proc.Process{}, fmt.Errorf("pid %d: %w", pid, proc.ErrGone)
	}
	open, close := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || close < open {
		return proc.Process{}, fmt.Errorf("pid %d: bad stat", pid)
	}
	f := strings.Fields(string(b[close+2:]))
	if len(f) < 20 {
		return proc.Process{}, fmt.Errorf("pid %d: short stat", pid)
	}
	ppid, _ := strconv.Atoi(f[1])
	start, _ := strconv.ParseUint(f[19], 10, 64)
	p := proc.Process{Identity: proc.Identity{PID: pid, Start: start}, PPID: ppid, Comm: string(b[open+1 : close])}
	if c, err := os.ReadFile(dir + "/cmdline"); err == nil && len(c) > 0 {
		p.Argv = strings.Split(strings.TrimSuffix(string(c), "\x00"), "\x00")
	}
	if e, err := os.Readlink(dir + "/exe"); err == nil {
		p.Exe = strings.TrimSuffix(e, " (deleted)")
	}
	return p, nil
}

func (s procSys) Self() (proc.Identity, error) {
	p, err := s.Read(os.Getpid())
	return p.Identity, err
}

func (procSys) Children(pid int) ([]int, error) {
	files, _ := filepath.Glob("/proc/" + strconv.Itoa(pid) + "/task/*/children")
	var out []int
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for s := range strings.FieldsSeq(string(b)) {
			if n, err := strconv.Atoi(s); err == nil && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

func (s procSys) Descendants(pid int) ([]int, error) {
	var out []int
	queue := []int{pid}
	for len(queue) > 0 {
		kids, _ := s.Children(queue[0])
		queue = queue[1:]
		for _, k := range kids {
			if !slices.Contains(out, k) {
				out = append(out, k)
				queue = append(queue, k)
			}
		}
	}
	return out, nil
}

func (s procSys) OpenPidfd(id proc.Identity) (pidWaiter, error) {
	fd, err := unix.PidfdOpen(id.PID, 0)
	if err != nil {
		return nil, fmt.Errorf("pid %d: %w", id.PID, proc.ErrGone)
	}
	if p, err := s.Read(id.PID); err != nil || p.Start != id.Start {
		unix.Close(fd)
		return nil, fmt.Errorf("pid %d: %w", id.PID, proc.ErrGone)
	}
	return &procPidfd{fd: fd}, nil
}

func (procSys) SetChildSubreaper() error {
	return unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
}

func (s procSys) OwnerByPID(pid int) (proc.Process, error) { return s.Read(pid) }

func (s procSys) Owner(self int, rules resolve.Rules) (proc.Process, error) {
	p, err := s.Read(self)
	for err == nil && p.PPID > 1 {
		if p, err = s.Read(p.PPID); err != nil {
			break
		}
		name := p.Name()
		if slices.Contains(rules.Wrappers, name) || (slices.Contains(rules.Shells, name) && slices.Contains(p.Argv, "-c")) {
			continue
		}
		return p, nil
	}
	return proc.Process{}, errors.New("no owner below init")
}

type procPidfd struct{ fd int }

func (p *procPidfd) Wait(ctx context.Context) error {
	for ctx.Err() == nil {
		fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 100)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	return ctx.Err()
}

func (p *procPidfd) Close() error {
	if p.fd < 0 {
		return nil
	}
	err := unix.Close(p.fd)
	p.fd = -1
	return err
}
