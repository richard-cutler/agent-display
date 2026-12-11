package ctl

// The input lock serialises keyboard and pointer input on one display.
//
// Every input command (type, key, click, move, scroll, focus) holds an
// exclusive flock on <session dir>/input.lock for its whole run, so two
// agents driving the same desktop never interleave keystrokes or fight
// over spare keycodes. xdotool children inherit the locked file, so the
// lock stays held while an xdotool started by a command that was killed
// is still typing.
//
// Keysyms that Type binds to spare keycodes are recorded, under the
// lock, in <session dir>/keymap-bound.json before they are bound and
// removed after they are cleared. A record found by the next holder can
// only come from a command that died between bind and unbind (SIGKILL,
// or a failed unbind), since a live holder removes its record before it
// lets go of the lock: the next Type clears those keycodes again before
// it binds anything.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// File names in the session directory.
const (
	InputLockFile = "input.lock"
	BoundFile     = "keymap-bound.json"
)

// How long LockInput waits for another command's input to finish.
// InputLockWait is a little over the longest Type (MaxTypeBytes of text
// that needs a keycode per character); a Type waits that long.
// InputLockWaitShort is for every other caller (click, key, focus and
// the rest), which would rather fail and say who holds the lock than
// sit behind a long Type. Either wait also ends early when the holder
// has held the lock well past the time it said it needed
// (LockOptions.Expect), or when the holder has exited and the lock is
// still held after holderGoneWait. Variables for tests.
var (
	InputLockWait      = 10 * time.Minute
	InputLockWaitShort = 30 * time.Second
	holderGrace        = 5 * time.Second
	holderGoneWait     = 3 * time.Second
)

// inputLockPoll is how often LockInput retries the lock.
const inputLockPoll = 20 * time.Millisecond

// InputLock is a held input lock.
type InputLock struct {
	f   *os.File
	dir string
	t   Target
	// dirty is set when a tool was killed or failed while it held this
	// lock: it may have left a key or button down, so Unlock releases
	// them, and leaves the holder record (marked Dirty) for the next
	// holder or the session when that fails.
	dirty bool
	opts  LockOptions
}

type inputLockKey struct{}

// Holder is what a lock holder writes into input.lock once it has the
// lock, for the messages and decisions of those waiting for it.
type Holder struct {
	proto.Identity
	// Command is the holder's input command, such as "type" or "click".
	Command string `json:"command,omitempty"`
	// Since is when it took the lock; Until when it expects to be done.
	Since time.Time `json:"since"`
	Until time.Time `json:"until,omitzero"`
	// Dirty says the holder let go of the lock with keys or buttons
	// perhaps still down (a tool was killed and releasing them failed).
	// A record left by a holder that is gone means the same, set or not:
	// the holder was killed before it could clear the record.
	Dirty bool `json:"dirty,omitempty"`
}

// String names the holder for messages: "type (pid 123)".
func (h Holder) String() string {
	c := h.Command
	if c == "" {
		c = "another input command"
	}
	if h.PID <= 0 {
		return c
	}
	return fmt.Sprintf("%s (pid %d)", c, h.PID)
}

// LockOptions changes how LockInputWith waits and what it records.
type LockOptions struct {
	// Command names this holder for others ("type", "click").
	Command string
	// Expect is how long this holder expects to keep the lock (0: one
	// ToolTimeout). Waiters give up holderGrace after it runs out.
	Expect time.Duration
	// Wait bounds the wait for the lock (0: InputLockWaitShort).
	Wait time.Duration
	// Waiting, if not nil, is called once when the lock is not free at
	// once, with what is known of the holder.
	Waiting func(Holder)
}

// LockInput is LockInputWith waiting up to InputLockWait, recording no
// command name. waiting, if not nil, is called once when the lock is
// not free at once.
func LockInput(ctx context.Context, t Target, waiting func()) (*InputLock, error) {
	o := LockOptions{Wait: InputLockWait}
	if waiting != nil {
		o.Waiting = func(Holder) { waiting() }
	}
	return LockInputWith(ctx, t, o)
}

// LockInputWith takes t's input lock, waiting while another input
// command holds it (see InputLockWait for how long), then records this
// process as the holder and clears keycodes that a killed Type left
// bound (keymap-bound.json). Unlock releases it. With an empty
// t.SessionDir (only unit tests build such a Target) it returns a lock
// that holds nothing.
func LockInputWith(ctx context.Context, t Target, o LockOptions) (*InputLock, error) {
	if t.SessionDir == "" {
		return &InputLock{}, nil
	}
	if o.Wait <= 0 {
		o.Wait = InputLockWaitShort
	}
	path := filepath.Join(t.SessionDir, InputLockFile)
	f, err := paths.OpenNoFollow(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("input lock: %w", err)
	}
	deadline := time.Now().Add(o.Wait)
	// A holder record is judged only after it has looked the same way
	// for a while: between taking the lock and writing its record a new
	// holder leaves the previous holder's record in the file.
	var seen Holder
	var goneSince, overdueSince time.Time
	for first := true; ; first = false {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			l := &InputLock{f: f, dir: t.SessionDir, t: t, opts: o}
			// A record left in the file means the last holder was killed,
			// or a tool of it was: keys may still be down.
			_, killed := readHolder(path)
			l.record(o)
			if err := l.reclaimLeftover(ctx, t, killed); err != nil {
				l.Unlock()
				return nil, err
			}
			return l, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, fmt.Errorf("input lock %s: %w", path, err)
		}
		h, known := readHolder(path)
		if first && o.Waiting != nil {
			o.Waiting(h)
		}
		now := time.Now()
		if h != seen {
			seen, goneSince, overdueSince = h, time.Time{}, time.Time{}
		}
		alive := known && proc.Alive(proc.Host, h.Identity)
		name := fence.Safe(t.Name)
		switch {
		case known && !alive:
			// The holder exited, and a child of it that is still running
			// holds the lock.
			if goneSince.IsZero() {
				goneSince = now
			} else if now.Sub(goneSince) > holderGoneWait {
				f.Close()
				return nil, fmt.Errorf("session %s: the input lock is still held by a process that %s started, though it exited; it should end within seconds, try again then", name, h)
			}
		case alive && !h.Until.IsZero() && now.After(h.Until.Add(holderGrace)):
			if overdueSince.IsZero() {
				overdueSince = now
			} else if now.Sub(overdueSince) > time.Second {
				f.Close()
				return nil, fmt.Errorf("session %s: %s has held the input lock since %s, longer than it said it needed; it may be hung (end pid %d if so, then try again)", name, h, h.Since.Format(time.TimeOnly), h.PID)
			}
		}
		if now.After(deadline) {
			f.Close()
			return nil, fmt.Errorf("session %s: %s has held the input lock for all of the %v this command waits; try again when it is done", name, h, o.Wait.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, &WaitCancelledError{Session: name, Holder: h, Err: ctx.Err()}
		case <-time.After(inputLockPoll):
		}
	}
}

// WaitCancelledError is a LockInputWith cancelled (by a signal) while it
// waited for another command's input: nothing was sent.
type WaitCancelledError struct {
	Session string
	Holder  Holder
	Err     error
}

func (e *WaitCancelledError) Error() string {
	return fmt.Sprintf("stopped while waiting for %s on session %s to finish its input; nothing was sent", e.Holder, e.Session)
}

func (e *WaitCancelledError) Unwrap() error { return e.Err }

// record writes this process into the lock file as its holder. A
// failure only costs waiters the details.
func (l *InputLock) record(o LockOptions) {
	l.writeRecord(o, false)
}

func (l *InputLock) writeRecord(o LockOptions, dirty bool) {
	self, _ := proc.Self()
	now := time.Now()
	expect := o.Expect
	if expect <= 0 {
		expect = ToolTimeout
	}
	b, err := json.Marshal(Holder{Identity: self, Command: o.Command, Since: now, Until: now.Add(expect), Dirty: dirty})
	if err != nil {
		return
	}
	if err := l.f.Truncate(0); err != nil {
		return
	}
	_, _ = l.f.WriteAt(b, 0)
}

// maxHolderFile bounds what readHolder reads.
const maxHolderFile = 4 << 10

// readHolder reads the holder record from the lock file at path. known
// is false when there is none or it can't be read (a holder that has not
// written it yet).
func readHolder(path string) (Holder, bool) {
	b, err := paths.ReadFileNoFollow(path, maxHolderFile)
	if err != nil || len(b) == 0 {
		return Holder{}, false
	}
	var h Holder
	if err := json.Unmarshal(b, &h); err != nil || h.PID <= 0 {
		return Holder{}, false
	}
	return h, true
}

// releaseTimeout bounds the release of stuck keys in Unlock, which
// runs after a signal too, when the command's own context is done.
var releaseTimeout = 3 * time.Second

// Unlock releases the lock (once xdotool children holding it have
// exited too). When a tool was killed or failed under the lock it first
// releases keys and buttons left down. Safe on nil and more than once.
func (l *InputLock) Unlock() {
	if l != nil && l.f != nil {
		if l.dirty && l.t.Display != "" {
			ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
			if err := releaseStuck(ctx, l.t); err == nil {
				l.dirty = false
			}
			cancel()
		}
		// Clear the holder record first, so no waiter reads it as the
		// next holder's, unless keys may still be down: then the record
		// stays, marked, for the next holder or the session to release.
		if l.dirty {
			l.writeRecord(l.opts, true)
		} else {
			_ = l.f.Truncate(0)
		}
		l.f.Close()
		l.f = nil
	}
}

// releaseStuck releases every key and button down on t's display.
func releaseStuck(ctx context.Context, t Target) error {
	km, err := openKeymap(ctx, t)
	if err != nil {
		return err
	}
	defer km.Close()
	_, err = km.releaseStuck(ctx)
	return err
}

// ReleaseLeftInput is for the session process: when input.lock holds
// the record of a holder that is gone (killed before it could clear it)
// and nobody holds the lock, it takes the lock without waiting, releases
// keys and buttons left down, clears keycodes a killed Type left bound,
// clears the record and unlocks. released is false when there was
// nothing to do or the lock is held. A failure leaves the record for the
// next try or the next input command.
func ReleaseLeftInput(ctx context.Context, t Target) (released bool, err error) {
	if t.SessionDir == "" {
		return false, nil
	}
	path := filepath.Join(t.SessionDir, InputLockFile)
	h, known := readHolder(path)
	if !known || proc.Alive(proc.Host, h.Identity) {
		return false, nil
	}
	f, err := paths.OpenNoFollow(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	// Read again under the lock: a holder may have come and gone.
	h, known = readHolder(path)
	if !known || proc.Alive(proc.Host, h.Identity) {
		return false, nil
	}
	l := &InputLock{f: f, dir: t.SessionDir, t: t}
	if err := l.reclaimLeftover(ctx, t, true); err != nil {
		return false, err
	}
	_ = f.Truncate(0)
	return true, nil
}

// reclaimLeftover clears the keycodes recorded in keymap-bound.json,
// which only a Type killed between bind and unbind leaves, and removes
// the record; after a killed holder (killed) it also releases the keys
// and buttons left down, which X would otherwise repeat into whatever
// window has focus. Every input command does it when it takes the lock,
// so a killed Type's leftovers don't last until the next Type. Without
// either it costs one failed open.
func (l *InputLock) reclaimLeftover(ctx context.Context, t Target, killed bool) error {
	bs, err := l.readBound()
	if err != nil {
		bs = nil
	}
	if len(bs) == 0 && !killed {
		return nil
	}
	km, err := openKeymap(ctx, t)
	if err != nil {
		return fmt.Errorf("clearing what a killed input command left behind: %w", err)
	}
	defer km.Close()
	if killed {
		// A record of a holder that is gone, or of a live one that marked
		// it dirty: keys may still be down.
		if _, err := km.releaseStuck(ctx); err != nil {
			return fmt.Errorf("releasing keys a killed input command left down: %w", err)
		}
	}
	if len(bs) == 0 {
		return nil
	}
	if _, err := km.reclaim(ctx, bs); err != nil {
		return fmt.Errorf("clearing keys a killed type left bound: %w", err)
	}
	return l.writeBound(nil)
}

// WithInputLock returns ctx carrying l, so the ctl functions called with
// it use the held lock instead of taking it again.
func WithInputLock(ctx context.Context, l *InputLock) context.Context {
	return context.WithValue(ctx, inputLockKey{}, l)
}

func lockFrom(ctx context.Context) *InputLock {
	l, _ := ctx.Value(inputLockKey{}).(*InputLock)
	return l
}

// holdInput returns ctx with t's input lock: the one ctx already carries,
// or a newly taken one that done releases.
func holdInput(ctx context.Context, t Target) (context.Context, func(), error) {
	if l := lockFrom(ctx); l != nil {
		return ctx, func() {}, nil
	}
	l, err := LockInput(ctx, t, nil)
	if err != nil {
		return ctx, nil, err
	}
	return WithInputLock(ctx, l), l.Unlock, nil
}

// binding is one keycode bound by Type.
type binding struct {
	Keycode int    `json:"keycode"`
	Keysym  uint32 `json:"keysym"`
}

// boundRecord is the content of BoundFile.
type boundRecord struct {
	Owner    proto.Identity `json:"owner"`
	Bindings []binding      `json:"bindings"`
}

// maxBoundFile bounds BoundFile; a keymap has at most 248 keycodes.
const maxBoundFile = 64 << 10

// readBound returns the bindings recorded in the lock's directory.
func (l *InputLock) readBound() ([]binding, error) {
	if l == nil || l.dir == "" {
		return nil, nil
	}
	b, err := paths.ReadFileNoFollow(filepath.Join(l.dir, BoundFile), maxBoundFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r boundRecord
	if err := json.Unmarshal(b, &r); err != nil {
		// A torn or foreign file: nothing to reclaim from it.
		return nil, nil
	}
	return r.Bindings, nil
}

// writeBound records bs (none removes the file).
func (l *InputLock) writeBound(bs []binding) error {
	if l == nil || l.dir == "" {
		return nil
	}
	path := filepath.Join(l.dir, BoundFile)
	if len(bs) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	self, _ := proc.Self()
	b, err := json.Marshal(boundRecord{Owner: self, Bindings: bs})
	if err != nil {
		return err
	}
	return paths.WriteFileAtomic(path, b, 0o600)
}
