package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Pidfd is a handle for one process that tells when it exits. macOS has
// no pidfds, so it is a kqueue with an EVFILT_PROC/NOTE_EXIT filter on
// the process. It has the Linux type's name and methods so callers don't
// care which system they run on, with one difference: Signal checks the
// start time and then signals by pid, since the kernel has no way to
// signal through the handle.
type Pidfd struct {
	kq int
	id Identity

	mu       sync.Mutex
	closed   bool
	waiters  int
	watching bool
	exited   bool
	err      error
	done     chan struct{} // closed once exited or err is set
}

// kqueuePoll is how long the watcher blocks in kevent before it checks
// whether anyone still waits.
const kqueuePoll = 200 * time.Millisecond

// OpenPidfd adds a NOTE_EXIT filter for id.PID to a new kqueue, then
// checks that the process still has id.Start. It returns an error
// wrapping ErrGone if the process is gone (zombies included: the kernel
// refuses the filter for them) or isn't id.
//
// As on Linux the check comes after the filter is added: the filter is
// attached to one process, and if the table then shows id.Start for the
// pid, that process is id.
func OpenPidfd(id Identity) (*Pidfd, error) {
	if id.PID <= 0 {
		return nil, fmt.Errorf("pid %d: %w", id.PID, ErrGone)
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("kqueue: %w", err)
	}
	unix.CloseOnExec(kq)
	var ev unix.Kevent_t
	unix.SetKevent(&ev, id.PID, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ENABLE|unix.EV_ONESHOT)
	ev.Fflags = unix.NOTE_EXIT
	for {
		_, err = unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		unix.Close(kq)
		if errors.Is(err, unix.ESRCH) {
			return nil, fmt.Errorf("pid %d: %w", id.PID, ErrGone)
		}
		return nil, fmt.Errorf("kevent NOTE_EXIT %d: %w", id.PID, err)
	}
	p, err := Host.readStat(id.PID)
	if err != nil || p.Start != id.Start {
		unix.Close(kq)
		if err != nil && !errors.Is(err, ErrGone) {
			return nil, err
		}
		return nil, fmt.Errorf("pid %d with start %d: %w", id.PID, id.Start, ErrGone)
	}
	return &Pidfd{kq: kq, id: id, done: make(chan struct{})}, nil
}

// ID is the process the handle refers to.
func (p *Pidfd) ID() Identity { return p.id }

// Wait blocks until the process exits or ctx ends. It returns nil when
// the process exited and ctx's error otherwise. It works for processes
// that aren't the caller's children.
//
// One goroutine reads the kqueue while anyone waits, so several
// goroutines may wait at once, and Close during a Wait doesn't disturb
// it (the Wait still ends on exit or ctx).
func (p *Pidfd) Wait(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.waiters++
	if !p.watching && !p.exited && p.err == nil {
		p.watching = true
		go p.watch()
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.waiters--
		p.mu.Unlock()
	}()
	select {
	case <-p.done:
		p.mu.Lock()
		err := p.err
		p.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// watch reads the kqueue until the process exits, the read fails, or no
// one waits any more. Only watch reads the kqueue while p.watching is
// set, and Close leaves closing it to watch then.
func (p *Pidfd) watch() {
	ts := unix.NsecToTimespec(int64(kqueuePoll))
	for {
		exited, err := readExit(p.kq, &ts)
		p.mu.Lock()
		switch {
		case exited:
			p.finishLocked(nil)
		case err != nil:
			p.finishLocked(fmt.Errorf("kevent wait %d: %w", p.id.PID, err))
		}
		if p.exited || p.err != nil || p.waiters == 0 {
			p.watching = false
			if p.closed {
				unix.Close(p.kq)
			}
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
}

// readExit waits up to ts for the exit event on kq. EINTR counts as no
// event.
func readExit(kq int, ts *unix.Timespec) (bool, error) {
	evs := make([]unix.Kevent_t, 1)
	n, err := unix.Kevent(kq, nil, evs, ts)
	if errors.Is(err, unix.EINTR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n > 0 && evs[0].Filter == unix.EVFILT_PROC && evs[0].Fflags&unix.NOTE_EXIT != 0, nil
}

// finishLocked records the exit (err nil) or a failed read. p.mu is held.
func (p *Pidfd) finishLocked(err error) {
	if p.exited || p.err != nil {
		return
	}
	if err == nil {
		p.exited = true
	} else {
		p.err = err
	}
	close(p.done)
}

// Close releases the kqueue. Safe to call more than once.
func (p *Pidfd) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	if p.watching {
		return nil
	}
	return unix.Close(p.kq)
}

// Signal sends sig to the process. A process that already exited gives
// an error wrapping ErrGone. Without pidfds the signal goes by pid after
// the start time is checked, so a process that exits and has its pid
// reused in the moment between the check and the kill could get it;
// macOS hands out pids in increasing order up to 99999 before reusing
// one, which makes that unlikely.
func (p *Pidfd) Signal(sig unix.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	if !p.watching && !p.exited && p.err == nil {
		zero := unix.Timespec{}
		if exited, _ := readExit(p.kq, &zero); exited {
			p.finishLocked(nil)
		}
	}
	if p.exited {
		return fmt.Errorf("pid %d: %w", p.id.PID, ErrGone)
	}
	if !Alive(Host, p.id) {
		return fmt.Errorf("pid %d: %w", p.id.PID, ErrGone)
	}
	if err := unix.Kill(p.id.PID, sig); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("pid %d: %w", p.id.PID, ErrGone)
		}
		return fmt.Errorf("kill %d: %w", p.id.PID, err)
	}
	return nil
}

// SetChildSubreaper does nothing on macOS, which has no child subreaper:
// orphaned descendants of the session reparent to launchd. The session
// finds them anyway, through the descendants it remembers from earlier
// scans (pid and start time) and the run token in their environment,
// and signals them by process group and by identity at teardown.
func SetChildSubreaper() error { return nil }

// IsChildSubreaper is always false on macOS.
func IsChildSubreaper() (bool, error) { return false, nil }

// PidfdSupported reports whether a kqueue can watch a process, for
// `doctor`. It always can on macOS.
func PidfdSupported() bool { return true }
