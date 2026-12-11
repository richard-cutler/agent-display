package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Pidfds, for waiting on and signalling a process that can't be confused
// with a later one of the same pid, and the child subreaper flag.

// Pidfd is an open pidfd (pidfd_open, Linux 5.3+) for one process.
type Pidfd struct {
	fd int
	id Identity

	mu     sync.Mutex
	closed bool
}

// OpenPidfd opens a pidfd for id.PID, then checks that the process still
// has id.Start, so the fd can't refer to a process that reused the pid.
// It returns an error wrapping ErrGone if the process is gone or isn't
// id.
//
// The check comes after the open on purpose: once the fd is open it pins
// one process, and if /proc then shows id.Start for the pid, that process
// is id. Checking first would leave a window in which the pid could be
// reused before the open.
func OpenPidfd(id Identity) (*Pidfd, error) {
	if id.PID <= 0 {
		return nil, fmt.Errorf("pid %d: %w", id.PID, ErrGone)
	}
	fd, err := unix.PidfdOpen(id.PID, 0)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil, fmt.Errorf("pid %d: %w", id.PID, ErrGone)
		}
		return nil, fmt.Errorf("pidfd_open %d: %w", id.PID, err)
	}
	p, err := Host.readStat(id.PID)
	if err != nil || p.Start != id.Start {
		unix.Close(fd)
		if err != nil && !errors.Is(err, ErrGone) {
			return nil, err
		}
		return nil, fmt.Errorf("pid %d with start %d: %w", id.PID, id.Start, ErrGone)
	}
	// Non-blocking so the dup made by Wait can join Go's poller (the
	// flag lives on the open file description, which dups share).
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("pidfd %d: %w", id.PID, err)
	}
	return &Pidfd{fd: fd, id: id}, nil
}

// ID is the process the pidfd refers to.
func (p *Pidfd) ID() Identity { return p.id }

// Wait blocks until the process exits (the pidfd polls readable) or ctx
// ends. It returns nil when the process exited and ctx's error
// otherwise. It works for processes that aren't the caller's children,
// which is the point: the session watches its owner and foreground `run`
// processes this way.
//
// Each call waits on its own duplicate of the fd through Go's poller, so
// several goroutines may wait at once, and Close during a Wait doesn't
// disturb it (the Wait still ends on exit or ctx).
func (p *Pidfd) Wait(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return os.ErrClosed
	}
	dup, err := unix.FcntlInt(uintptr(p.fd), unix.F_DUPFD_CLOEXEC, 0)
	p.mu.Unlock()
	if err != nil {
		return fmt.Errorf("pidfd dup: %w", err)
	}
	f := os.NewFile(uintptr(dup), fmt.Sprintf("pidfd:%d", p.id.PID))
	defer f.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	if exited(dup) {
		return nil
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { f.SetReadDeadline(time.Now()) })
	defer stop()
	var done bool
	err = rc.Read(func(fd uintptr) bool {
		done = exited(int(fd))
		return done
	})
	if done {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		err = errors.New("pidfd wait ended without exit")
	}
	return fmt.Errorf("pidfd wait %d: %w", p.id.PID, err)
}

// exited polls fd without blocking. A pidfd is readable once its process
// has exited.
func exited(fd int) bool {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n > 0 && fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0
	}
}

// Close closes the pidfd. Safe to call more than once.
func (p *Pidfd) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return unix.Close(p.fd)
}

// SetChildSubreaper marks the calling process a child subreaper
// (prctl PR_SET_CHILD_SUBREAPER), so orphaned descendants reparent to it.
func SetChildSubreaper() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl PR_SET_CHILD_SUBREAPER: %w", err)
	}
	return nil
}

// IsChildSubreaper reports whether the calling process is a child
// subreaper (prctl PR_GET_CHILD_SUBREAPER).
func IsChildSubreaper() (bool, error) {
	// A heap value, since Go never moves heap objects while the kernel
	// writes to the address.
	v := new(int32)
	err := unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(v)), 0, 0, 0)
	runtime.KeepAlive(v)
	if err != nil {
		return false, fmt.Errorf("prctl PR_GET_CHILD_SUBREAPER: %w", err)
	}
	return *v != 0, nil
}

// PidfdSupported reports whether pidfd_open works on this kernel, for
// `doctor`.
func PidfdSupported() bool {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return false
	}
	unix.Close(fd)
	return true
}

// Signal sends sig to the process through the pidfd, so it can't reach a
// process that reused the pid. A process that already exited gives an
// error wrapping ErrGone.
func (p *Pidfd) Signal(sig unix.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	if err := unix.PidfdSendSignal(p.fd, sig, nil, 0); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("pid %d: %w", p.id.PID, ErrGone)
		}
		return fmt.Errorf("pidfd_send_signal %d: %w", p.id.PID, err)
	}
	return nil
}
