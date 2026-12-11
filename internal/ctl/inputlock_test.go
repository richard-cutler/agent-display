package ctl

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// fakeX answers keymap requests on a pipe: it counts sequence numbers,
// fails the first ChangeKeyboardMapping with an X error and answers each
// GetInputFocus.
func fakeX(t *testing.T) *keymap {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "x"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cli, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close(); srv.Close() })
	go func() {
		var seq uint16
		failed := false
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(srv, hdr[:]); err != nil {
				return
			}
			n := int(binary.LittleEndian.Uint16(hdr[2:]))*4 - 4
			if _, err := io.ReadFull(srv, make([]byte, n)); err != nil {
				return
			}
			seq++
			var b [32]byte
			binary.LittleEndian.PutUint16(b[2:], seq)
			switch hdr[0] {
			case 100:
				if failed {
					continue
				}
				failed = true
				b[0], b[1], b[10] = 0, 2, 100 // BadValue
			case 43:
				b[0] = 1
			default:
				continue
			}
			if _, err := srv.Write(b[:]); err != nil {
				return
			}
		}
	}()
	k := &keymap{c: cli, minKC: 8, maxKC: 15, perKeycode: 1, syms: make([]uint32, 8)}
	k.syms[0] = 'a'
	return k
}

// A round trip reads up to its own GetInputFocus reply. An X error for
// an early request must not leave that reply unread, or the next round
// trip would return on the stale reply before its own requests were
// applied.
func TestKeymapReadsToItsReply(t *testing.T) {
	k := fakeX(t)
	ctx := context.Background()
	_, err := k.bind(ctx, []uint32{0xe9, 0xfc}, func([]binding) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "X error 2 for request 100") {
		t.Fatalf("bind: %v", err)
	}
	// Nothing may be left to read: the clearing round trip read its own
	// reply (sequence 6), not the bind's (sequence 3).
	_ = k.c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var b [32]byte
	if n, err := k.c.Read(b[:]); err == nil {
		t.Fatalf("unread reply left on the connection: %d bytes, sequence %d", n, binary.LittleEndian.Uint16(b[2:]))
	}
	if k.seq != 6 {
		t.Errorf("sequence %d after 2 changes, a GetInputFocus, 2 clears and a GetInputFocus", k.seq)
	}
}

func TestKeymapHolds(t *testing.T) {
	k := &keymap{minKC: 8, maxKC: 10, perKeycode: 3, syms: []uint32{
		'a', 'A', 0, // 8
		0xe9, 0, 0xe9, // 9: bound by Type, repeated by the server
		0xe9, 0xfc, 0, // 10
	}}
	for kc, want := range map[int]bool{8: false, 9: true, 10: false, 11: false} {
		if got := k.holds(kc, 0xe9); got != want {
			t.Errorf("holds(%d) = %v", kc, got)
		}
	}
}

func lockTarget(t *testing.T) Target {
	tg := tgt
	tg.SessionDir = t.TempDir()
	return tg
}

// A second input command waits for the first to finish, so their
// xdotool runs never overlap.
func TestInputLockSerialises(t *testing.T) {
	tg := lockTarget(t)
	var mu sync.Mutex
	var events []string
	var active int
	useFake(t, func(argv []string) ([]byte, error) {
		mu.Lock()
		active++
		bad := active > 1
		events = append(events, argv[len(argv)-1])
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		if bad {
			return nil, errors.New("two xdotool runs at once")
		}
		return nil, nil
	})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			if i%2 == 0 {
				errs <- Type(context.Background(), tg, "abc")
			} else {
				errs <- Key(context.Background(), tg, []string{"Return"})
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if len(events) != 8 {
		t.Errorf("events %q", events)
	}
}

func TestLockInputWaitsAndTimesOut(t *testing.T) {
	tg := lockTarget(t)
	l, err := LockInput(context.Background(), tg, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := InputLockWait
	t.Cleanup(func() { InputLockWait = old })
	InputLockWait = 100 * time.Millisecond
	waited := false
	_, err = LockInput(context.Background(), tg, func() { waited = true })
	if err == nil || !waited || !strings.Contains(err.Error(), "input lock") {
		t.Errorf("second lock: %v, waited %v", err, waited)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	InputLockWait = time.Minute
	if _, err := LockInput(ctx, tg, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	l.Unlock()
	l2, err := LockInput(context.Background(), tg, nil)
	if err != nil {
		t.Fatal(err)
	}
	l2.Unlock()
	if fi, err := os.Stat(filepath.Join(tg.SessionDir, InputLockFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("lock file %v %v", fi, err)
	}
}

func fakeKeymapFor(t *testing.T, km *fakeKeymap) {
	old, oldSettle, oldWait, oldPoll := openKeymap, typeSettle, spareWait, sparePoll
	t.Cleanup(func() { openKeymap, typeSettle, spareWait, sparePoll = old, oldSettle, oldWait, oldPoll })
	typeSettle, spareWait, sparePoll = 0, 50*time.Millisecond, 5*time.Millisecond
	openKeymap = func(context.Context, Target) (keymapper, error) { return km, nil }
}

// Bindings recorded by a Type that was killed are cleared by the next
// Type before it binds, and a finished Type leaves no record.
func TestTypeReclaimsLeftBindings(t *testing.T) {
	tg := lockTarget(t)
	var log []string
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 4, log: &log})
	l := &InputLock{dir: tg.SessionDir}
	if err := l.writeBound([]binding{{250, 0xe9}, {251, 0xfc}}); err != nil {
		t.Fatal(err)
	}
	var recorded []string
	useFake(t, func(argv []string) ([]byte, error) {
		b, _ := os.ReadFile(filepath.Join(tg.SessionDir, BoundFile))
		recorded = append(recorded, string(b))
		log = append(log, strings.Join(argv, " "))
		return nil, nil
	})
	if err := Type(context.Background(), tg, "ü"); err != nil {
		t.Fatal(err)
	}
	// The lock clears the leftovers (its own keymap connection), then
	// Type binds what it needs.
	want := []string{"reclaim [{250 233} {251 252}]", "close", "bind 0xfc", "xdotool type --delay 12 -- ü", "unbind 1", "close"}
	if !slices.Equal(log, want) {
		t.Errorf("calls %q, want %q", log, want)
	}
	if len(recorded) != 1 || !strings.Contains(recorded[0], `"keysym":252`) {
		t.Errorf("record while typing: %q", recorded)
	}
	if _, err := os.Stat(filepath.Join(tg.SessionDir, BoundFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("record left after type: %v", err)
	}
}

// With no spare keycode Type waits a little, then fails. Handing the
// characters to xdotool's own binding would drop them silently.
func TestTypeNoSpareFails(t *testing.T) {
	var log []string
	reloads := 0
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 0, log: &log, reloads: func() int { reloads++; return 0 }})
	f := useFake(t, func([]string) ([]byte, error) { return nil, nil })
	err := Type(context.Background(), lockTarget(t), "abc héllo")
	var ns *NoSpareError
	if !errors.As(err, &ns) || !strings.Contains(err.Error(), "nothing was typed") {
		t.Fatalf("type: %v", err)
	}
	if len(f.calls) != 0 || reloads < 2 {
		t.Errorf("xdotool calls %q, reloads %d", f.calls, reloads)
	}

	// A keycode that comes free while Type waits is used.
	log = nil
	reloads = 0
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 0, log: &log, reloads: func() int {
		reloads++
		if reloads > 2 {
			return 1
		}
		return 0
	}})
	if err := Type(context.Background(), lockTarget(t), "é"); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 {
		t.Errorf("calls %q", f.calls)
	}
}

// A cancelled Type says how far it got.
func TestTypeInterrupted(t *testing.T) {
	var log []string
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 1, log: &log})
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	useFake(t, func([]string) ([]byte, error) {
		n++
		if n == 2 {
			cancel()
			return nil, errors.New("xdotool: signal: killed")
		}
		return nil, nil
	})
	err := Type(ctx, lockTarget(t), "ab€cd½ef")
	var ie *InterruptedError
	if !errors.As(err, &ie) || ie.Done != 5 || ie.Upto != 8 || ie.Total != 8 {
		t.Fatalf("type: %#v", err)
	}
	if !strings.Contains(err.Error(), "type interrupted: the first 5 of 8 characters were sent and up to 8 may have been") {
		t.Errorf("message %q", err)
	}
	// ASCII text: one xdotool run, so nothing is known for certain.
	ctx, cancel = context.WithCancel(context.Background())
	useFake(t, func([]string) ([]byte, error) { cancel(); return nil, errors.New("killed") })
	err = Type(ctx, lockTarget(t), "hello")
	if !errors.As(err, &ie) || !strings.Contains(err.Error(), "some of the 5 characters may have been sent") {
		t.Errorf("ascii: %v", err)
	}
}

func TestCheckTypeTextNUL(t *testing.T) {
	if err := CheckTypeText("a\x00b"); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("NUL: %v", err)
	}
}

// Xvnc binds a viewer's missing keysyms from the highest empty keycode,
// so Type binds from the lowest, past the one xdotool uses.
func TestSparesFromTheLowEnd(t *testing.T) {
	k := &keymap{minKC: 8, maxKC: 20, perKeycode: 1, syms: make([]uint32, 13)}
	for _, kc := range []int{9, 12, 13, 16} {
		k.syms[kc-8] = 'a'
	}
	// Empty: 8 10 11 14 15 17 18 19 20.
	if got := k.spares(); !slices.Equal(got, []int{10, 11, 14, 15, 17}) {
		t.Errorf("spares %v", got)
	}
	k = &keymap{minKC: 8, maxKC: 11, perKeycode: 1, syms: make([]uint32, 4)}
	if got := k.spares(); len(got) != 0 {
		t.Errorf("spares %v of 4 empty keycodes", got)
	}
}

// A keymap record left by a killed Type is cleared by the next input
// command of any kind, including one that never touches the keymap.
func TestEveryInputCommandReclaims(t *testing.T) {
	for name, do := range map[string]func(Target) error{
		"click": func(tg Target) error { return Click(context.Background(), tg, 1, 1, 1, false) },
		"key":   func(tg Target) error { return Key(context.Background(), tg, []string{"Return"}) },
		"type":  func(tg Target) error { return Type(context.Background(), tg, "ascii") },
	} {
		t.Run(name, func(t *testing.T) {
			tg := lockTarget(t)
			var log []string
			fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 4, log: &log})
			useFake(t, func([]string) ([]byte, error) { return nil, nil })
			if err := (&InputLock{dir: tg.SessionDir}).writeBound([]binding{{250, 0xe9}}); err != nil {
				t.Fatal(err)
			}
			if err := do(tg); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(log, []string{"reclaim [{250 233}]", "close"}) {
				t.Errorf("keymap calls %q", log)
			}
			if _, err := os.Stat(filepath.Join(tg.SessionDir, BoundFile)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("record left: %v", err)
			}
			// No record: no keymap connection at all.
			log = nil
			if err := do(tg); err != nil || len(log) != 0 {
				t.Errorf("second run: %v, keymap calls %q", err, log)
			}
		})
	}
}

// failingKeymap fails reclaim.
type failingKeymap struct{ fakeKeymap }

func (k *failingKeymap) reclaim(context.Context, []binding) (int, error) {
	return 0, errors.New("X went away")
}

// A failed reclaim fails the command and releases the lock.
func TestReclaimFailureReleasesLock(t *testing.T) {
	tg := lockTarget(t)
	var log []string
	km := &failingKeymap{fakeKeymap{syms: map[uint32]bool{}, log: &log}}
	old := openKeymap
	t.Cleanup(func() { openKeymap = old })
	openKeymap = func(context.Context, Target) (keymapper, error) { return km, nil }
	if err := (&InputLock{dir: tg.SessionDir}).writeBound([]binding{{250, 0xe9}}); err != nil {
		t.Fatal(err)
	}
	if _, err := LockInputWith(context.Background(), tg, LockOptions{}); err == nil || !strings.Contains(err.Error(), "killed type left bound") {
		t.Fatalf("lock: %v", err)
	}
	openKeymap = func(context.Context, Target) (keymapper, error) {
		return &fakeKeymap{syms: map[uint32]bool{}, log: &log}, nil
	}
	l, err := LockInputWith(context.Background(), tg, LockOptions{Wait: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("lock after a failed reclaim: %v", err)
	}
	l.Unlock()
}

// holdWithRecord takes tg's lock through its own descriptor and writes
// h as the holder record, as another process would.
func holdWithRecord(t *testing.T, tg Target, h *Holder) func() {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(tg.SessionDir, InputLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if h != nil {
		b, _ := json.Marshal(h)
		if _, err := f.WriteAt(b, 0); err != nil {
			t.Fatal(err)
		}
	}
	return func() { f.Close() }
}

func shortWaits(t *testing.T) {
	oldW, oldS, oldG, oldGone := InputLockWait, InputLockWaitShort, holderGrace, holderGoneWait
	t.Cleanup(func() { InputLockWait, InputLockWaitShort, holderGrace, holderGoneWait = oldW, oldS, oldG, oldGone })
	InputLockWait, InputLockWaitShort, holderGrace, holderGoneWait = 5*time.Second, 300*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
}

// Waiters learn who holds the lock, a short wait names the holder, and
// the record is cleared on unlock.
func TestLockHolderRecord(t *testing.T) {
	shortWaits(t)
	tg := lockTarget(t)
	l, err := LockInputWith(context.Background(), tg, LockOptions{Command: "type", Expect: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var seen Holder
	start := time.Now()
	_, err = LockInputWith(context.Background(), tg, LockOptions{Command: "click", Waiting: func(h Holder) { seen = h }})
	want := fmt.Sprintf("type (pid %d)", os.Getpid())
	if err == nil || !strings.Contains(err.Error(), want+" has held the input lock for all of the") {
		t.Errorf("short wait: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("short wait took %v", time.Since(start))
	}
	if seen.PID != os.Getpid() || seen.Command != "type" || seen.Until.Sub(seen.Since) != time.Minute {
		t.Errorf("waiting saw %+v", seen)
	}
	l.Unlock()
	if b, err := os.ReadFile(filepath.Join(tg.SessionDir, InputLockFile)); err != nil || len(b) != 0 {
		t.Errorf("record after unlock: %q %v", b, err)
	}

	// Cancelled while waiting: says nothing was sent.
	l, err = LockInputWith(context.Background(), tg, LockOptions{Command: "key"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = LockInputWith(ctx, tg, LockOptions{Wait: time.Minute})
	var wc *WaitCancelledError
	if !errors.As(err, &wc) || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waiting for key (pid") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("cancelled: %v", err)
	}
	l.Unlock()
}

// A holder that is alive but well past the time it said it needed is
// reported as maybe hung, long before the waiter's own limit.
func TestLockHolderOverdue(t *testing.T) {
	shortWaits(t)
	tg := lockTarget(t)
	self, _ := proc.Self()
	past := time.Now().Add(-time.Minute)
	release := holdWithRecord(t, tg, &Holder{Identity: self, Command: "click", Since: past, Until: past.Add(time.Second)})
	defer release()
	start := time.Now()
	_, err := LockInputWith(context.Background(), tg, LockOptions{Wait: InputLockWait})
	if err == nil || !strings.Contains(err.Error(), "may be hung") || !strings.Contains(err.Error(), "end pid "+strconv.Itoa(os.Getpid())) {
		t.Errorf("overdue holder: %v", err)
	}
	if d := time.Since(start); d < time.Second || d > 3*time.Second {
		t.Errorf("gave up after %v", d)
	}
}

// A holder whose process is gone (its child holds the lock) is reported
// after holderGoneWait; a holder without a record (it has not written
// one yet) is waited for up to the limit.
func TestLockHolderGoneAndUnknown(t *testing.T) {
	shortWaits(t)
	tg := lockTarget(t)
	release := holdWithRecord(t, tg, &Holder{Identity: proto.Identity{PID: 1 << 30, Start: 1}, Command: "type", Since: time.Now()})
	start := time.Now()
	_, err := LockInputWith(context.Background(), tg, LockOptions{Wait: InputLockWait})
	if err == nil || !strings.Contains(err.Error(), "though it exited") {
		t.Errorf("gone holder: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("gave up after %v", d)
	}
	release()

	release = holdWithRecord(t, tg, nil)
	defer release()
	var seen Holder
	_, err = LockInputWith(context.Background(), tg, LockOptions{Waiting: func(h Holder) { seen = h }})
	if err == nil || !strings.Contains(err.Error(), "another input command has held the input lock") || seen.PID != 0 {
		t.Errorf("unknown holder: %v %+v", err, seen)
	}
}

// A holder killed with a tool part way (its record left in input.lock)
// makes the next holder release keys and buttons left down; a tool
// killed by its context marks the lock so Unlock leaves the record.
func TestKilledHolderReleasesKeys(t *testing.T) {
	tg := lockTarget(t)
	var log []string
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 4, log: &log})
	useFake(t, func([]string) ([]byte, error) { return nil, nil })
	b, _ := json.Marshal(Holder{Identity: proto.Identity{PID: 1 << 30, Start: 1}, Command: "type", Since: time.Now()})
	if err := os.WriteFile(filepath.Join(tg.SessionDir, InputLockFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Click(context.Background(), tg, 1, 1, 1, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(log, []string{"release", "close"}) {
		t.Errorf("keymap calls %q", log)
	}
	if b, _ := os.ReadFile(filepath.Join(tg.SessionDir, InputLockFile)); len(b) != 0 {
		t.Errorf("record after a clean click: %q", b)
	}

	// A real tool killed by its context.
	old := Tools["xdotool"]
	t.Cleanup(func() { Tools["xdotool"] = old })
	Tools["xdotool"] = "/bin/sleep"
	l, err := LockInputWith(context.Background(), tg, LockOptions{Command: "type"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(WithInputLock(context.Background(), l), 100*time.Millisecond)
	defer cancel()
	if _, err := Tool(ctx, tg, nil, "xdotool", "30"); err == nil {
		t.Fatal("sleep 30 finished")
	}
	log = nil
	l.Unlock()
	// The holder that survives releases the keys itself.
	if b, _ := os.ReadFile(filepath.Join(tg.SessionDir, InputLockFile)); len(b) != 0 || !slices.Equal(log, []string{"release", "close"}) {
		t.Errorf("after a killed tool: record %q, keymap calls %q", b, log)
	}

	// When that release fails, the record stays, marked dirty.
	old2 := openKeymap
	t.Cleanup(func() { openKeymap = old2 })
	openKeymap = func(context.Context, Target) (keymapper, error) { return nil, errors.New("no X") }
	l, err = LockInputWith(context.Background(), tg, LockOptions{Command: "type"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(WithInputLock(context.Background(), l), 100*time.Millisecond)
	defer cancel()
	if _, err := Tool(ctx, tg, nil, "xdotool", "30"); err == nil {
		t.Fatal("sleep 30 finished")
	}
	l.Unlock()
	h, ok := readHolder(filepath.Join(tg.SessionDir, InputLockFile))
	if !ok || !h.Dirty || h.Command != "type" {
		t.Errorf("record after a failed release: %+v %v", h, ok)
	}
}

// A record left by a dead holder with the lock free is released and
// cleared once; a live holder or a held lock is left alone.
func TestReleaseLeftInput(t *testing.T) {
	tg := lockTarget(t)
	var log []string
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 4, log: &log})
	path := filepath.Join(tg.SessionDir, InputLockFile)
	ctx := context.Background()

	if ok, err := ReleaseLeftInput(ctx, tg); ok || err != nil {
		t.Errorf("no file: %v %v", ok, err)
	}
	dead, _ := json.Marshal(Holder{Identity: proto.Identity{PID: 1 << 30, Start: 1}, Command: "key", Since: time.Now()})
	if err := os.WriteFile(path, dead, 0o600); err != nil {
		t.Fatal(err)
	}
	// Held by someone (a child of the dead holder, say): wait.
	release := holdWithRecord(t, tg, nil)
	os.WriteFile(path, dead, 0o600)
	if ok, err := ReleaseLeftInput(ctx, tg); ok || err != nil || len(log) != 0 {
		t.Errorf("held: %v %v %q", ok, err, log)
	}
	release()
	if ok, err := ReleaseLeftInput(ctx, tg); !ok || err != nil || !slices.Equal(log, []string{"release", "close"}) {
		t.Errorf("dead holder: %v %v %q", ok, err, log)
	}
	if b, _ := os.ReadFile(path); len(b) != 0 {
		t.Errorf("record left: %q", b)
	}
	log = nil
	if ok, _ := ReleaseLeftInput(ctx, tg); ok || len(log) != 0 {
		t.Errorf("second call: %v %q", ok, log)
	}
	// A live holder's record (this process) is not touched.
	self, _ := proc.Self()
	live, _ := json.Marshal(Holder{Identity: self, Command: "type", Since: time.Now(), Dirty: true})
	os.WriteFile(path, live, 0o600)
	if ok, _ := ReleaseLeftInput(ctx, tg); ok || len(log) != 0 {
		t.Errorf("live holder: %v %q", ok, log)
	}
	// The next input command releases after a dirty record too.
	useFake(t, func([]string) ([]byte, error) { return nil, nil })
	if err := Click(ctx, tg, 1, 1, 1, false); err != nil {
		t.Fatal(err)
	}
	if len(log) == 0 || log[0] != "release" {
		t.Errorf("click after a dirty record: %q", log)
	}
}
