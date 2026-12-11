package ctl

// Binding keysyms for Type before xdotool runs.
//
// xdotool types a character that no key produces by binding its keysym
// to a spare keycode, pressing that key and clearing the binding again,
// all within delay/2 (6 ms with --delay 12). A client such as xterm
// reads the new mapping only when it handles the key press after the
// MappingNotify, so a client that lags by more than those 6 ms finds the
// binding already cleared: the character is dropped, or comes out as
// the one bound before it. That happens on a loaded machine.
//
// Type avoids it by binding every keysym the text needs but the keymap
// lacks before it starts xdotool, and clearing them only after xdotool
// is done and the client has had typeSettle to catch up. xdotool reads
// the keymap at startup, finds the characters bound and presses those
// keys without remapping anything, and the mapping a client fetches
// while typing is the one with all the characters.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/paths"
)

const (
	xCookieProto = "MIT-MAGIC-COOKIE-1"
	// Spare keycodes Type leaves unbound. Xvnc binds a keysym a VNC
	// viewer sends that the keymap lacks to the highest empty keycode
	// and keeps it bound (seen with TigerVNC 1.15), so Type binds from
	// the lowest and leaves the highest keymapVNCKeep for Xvnc; the
	// lowest keymapXdoKeep stays free for xdotool, which binds a keysym
	// it can't find to the lowest empty keycode.
	keymapXdoKeep = 1
	keymapVNCKeep = 3
	// keymapTimeout bounds each keymap round trip.
	keymapTimeout = 5 * time.Second
)

// typeSettle is how long the bindings stay after xdotool exits, so a
// client that lags behind the typed keys still reads them. Each piece of
// text costs this much on top of its typing, so text with many distinct
// characters the keymap lacks types at about 25 characters a second
// (CJK, measured), against about 155 for ASCII. xterm kept up with
// 100 ms even with every core busy, but a GTK entry (zenity) dropped the
// characters at 200 ms. A variable for tests.
var typeSettle = 500 * time.Millisecond

// keysymFor is the keysym xdotool presses for r: Latin-1 keysyms are the
// code point, every other character is the Unicode keysym 0x01000000+r,
// as Xlib's XStringToKeysym("U<hex>") returns. Control characters have
// no keysym here (xdotool maps \n and \t to Return and Tab itself).
func keysymFor(r rune) (uint32, bool) {
	switch {
	case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
		return 0, false
	case r < 0x100:
		return uint32(r), true
	default:
		return 0x01000000 | uint32(r), true
	}
}

// keymap is an X connection for reading and changing the core keyboard
// mapping.
type keymap struct {
	c          net.Conn
	minKC      int
	maxKC      int
	perKeycode int
	syms       []uint32 // (maxKC-minKC+1) * perKeycode keysyms
	// seq is the sequence number of the last request sent (the low 16
	// bits, as the server reports it).
	seq uint16
	// root is the first screen's root window.
	root uint32
}

// openKeymap connects to t's X server with the cookie from
// t.XAuthority and reads its keyboard mapping. A variable so unit tests
// can replace it.
var openKeymap = func(ctx context.Context, t Target) (keymapper, error) {
	return dialKeymap(ctx, t)
}

// keymapper is what Type needs from a keymap.
type keymapper interface {
	// has reports whether a keycode produces sym.
	has(sym uint32) bool
	// spare is how many keycodes Type may bind.
	spare() int
	// reload reads the mapping again, to see what others bound since.
	reload(ctx context.Context) error
	// bind binds syms (at most spare()) to spare keycodes and returns
	// the keycodes used. It calls record with the keycodes it is about to
	// bind first, and binds nothing when record fails.
	bind(ctx context.Context, syms []uint32, record func([]binding) error) ([]int, error)
	// unbind clears keycodes again.
	unbind(ctx context.Context, kcs []int) error
	// reclaim clears the keycodes of bs that still hold exactly their
	// keysym, and returns how many it cleared.
	reclaim(ctx context.Context, bs []binding) (int, error)
	// releaseStuck releases every key and pointer button that is down,
	// as a tool killed between press and release leaves them, and
	// returns how many it released.
	releaseStuck(ctx context.Context) (int, error)
	Close() error
}

func dialKeymap(ctx context.Context, t Target) (*keymap, error) {
	num, ok := displayNumber(t.Display)
	if !ok {
		return nil, fmt.Errorf("bad display %q", t.Display)
	}
	raw, err := paths.ReadFileNoFollow(t.XAuthority, 1<<16)
	if err != nil {
		return nil, err
	}
	cookie, ok := findCookie(raw, strconv.Itoa(num))
	if !ok {
		return nil, fmt.Errorf("%s has no cookie for display %d", t.XAuthority, num)
	}
	ctx, cancel := context.WithTimeout(ctx, keymapTimeout)
	defer cancel()
	var c net.Conn
	if t.inContainer() {
		c, err = launch.DialX(ctx, t.Session, os.Environ())
	} else {
		var d net.Dialer
		c, err = d.DialContext(ctx, "unix", "/tmp/.X11-unix/X"+strconv.Itoa(num))
	}
	if err != nil {
		return nil, err
	}
	k := &keymap{c: c}
	if err := k.setup(ctx, cookie); err != nil {
		c.Close()
		return nil, err
	}
	if err := k.load(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return k, nil
}

// displayNumber parses ":N" or ":N.S".
func displayNumber(d string) (int, bool) {
	s, ok := strings.CutPrefix(d, ":")
	if !ok {
		return 0, false
	}
	s, _, _ = strings.Cut(s, ".")
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0
}

// findCookie returns the MIT-MAGIC-COOKIE-1 data of the first entry of
// an Xauthority file for display number num (or for any display).
func findCookie(b []byte, num string) ([]byte, bool) {
	field := func() ([]byte, bool) {
		if len(b) < 2 {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(b))
		if len(b) < 2+n {
			return nil, false
		}
		f := b[2 : 2+n]
		b = b[2+n:]
		return f, true
	}
	for len(b) >= 2 {
		b = b[2:] // family
		var f [4][]byte
		for i := range f {
			var ok bool
			if f[i], ok = field(); !ok {
				return nil, false
			}
		}
		if (len(f[1]) == 0 || string(f[1]) == num) && string(f[2]) == xCookieProto {
			return f[3], true
		}
	}
	return nil, false
}

func (k *keymap) deadline(ctx context.Context) {
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(keymapTimeout)
	}
	_ = k.c.SetDeadline(dl)
}

func pad4(n int) int { return (4 - n%4) % 4 }

// setup runs the connection setup (little-endian, protocol 11.0) and
// reads the keycode range.
func (k *keymap) setup(ctx context.Context, cookie []byte) error {
	k.deadline(ctx)
	req := []byte{'l', 0}
	req = binary.LittleEndian.AppendUint16(req, 11)
	req = binary.LittleEndian.AppendUint16(req, 0)
	req = binary.LittleEndian.AppendUint16(req, uint16(len(xCookieProto)))
	req = binary.LittleEndian.AppendUint16(req, uint16(len(cookie)))
	req = append(req, 0, 0)
	req = append(req, xCookieProto...)
	req = append(req, make([]byte, pad4(len(xCookieProto)))...)
	req = append(req, cookie...)
	req = append(req, make([]byte, pad4(len(cookie)))...)
	if _, err := k.c.Write(req); err != nil {
		return err
	}
	var hdr [8]byte
	if _, err := io.ReadFull(k.c, hdr[:]); err != nil {
		return fmt.Errorf("X setup: %w", err)
	}
	n := int(binary.LittleEndian.Uint16(hdr[6:])) * 4
	if n > 1<<20 {
		return errors.New("X setup reply too long")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(k.c, body); err != nil {
		return fmt.Errorf("X setup: %w", err)
	}
	if hdr[0] != 1 {
		return errors.New("X server refused the connection")
	}
	if len(body) < 32 {
		return errors.New("X setup reply too short")
	}
	k.minKC, k.maxKC = int(body[26]), int(body[27])
	// The first screen follows the vendor string and the pixmap formats.
	vendor := int(binary.LittleEndian.Uint16(body[16:]))
	scr := 32 + vendor + pad4(vendor) + 8*int(body[21])
	if scr+4 <= len(body) {
		k.root = binary.LittleEndian.Uint32(body[scr:])
	}
	if k.minKC < 8 || k.maxKC < k.minKC {
		return fmt.Errorf("X setup: keycodes %d to %d", k.minKC, k.maxKC)
	}
	return nil
}

// send writes reqs, which hold n requests, and counts their sequence
// numbers.
func (k *keymap) send(reqs []byte, n int) error {
	k.seq += uint16(n)
	_, err := k.c.Write(reqs)
	return err
}

// reply reads up to the reply (or error) for the request with sequence
// number want, skipping events (MappingNotify goes to every client) and
// replies to earlier requests. An error for an earlier request is kept,
// and the first one is returned once want's reply has been read, so the
// connection never holds a stale reply for the next caller.
func (k *keymap) reply(want uint16) ([]byte, error) {
	var first error
	for {
		var b [32]byte
		if _, err := io.ReadFull(k.c, b[:]); err != nil {
			return nil, err
		}
		seq := binary.LittleEndian.Uint16(b[2:])
		switch b[0] {
		case 0:
			err := fmt.Errorf("X error %d for request %d", b[1], b[10])
			if first == nil {
				first = err
			}
			if seq == want {
				return nil, first
			}
		case 1:
			extra := int(binary.LittleEndian.Uint32(b[4:])) * 4
			if extra > 1<<20 {
				return nil, errors.New("X reply too long")
			}
			out := make([]byte, 32+extra)
			copy(out, b[:])
			if _, err := io.ReadFull(k.c, out[32:]); err != nil {
				return nil, err
			}
			if seq == want {
				return out, first
			}
		}
	}
}

// load reads the whole keyboard mapping (GetKeyboardMapping).
func (k *keymap) load(ctx context.Context) error {
	k.deadline(ctx)
	count := k.maxKC - k.minKC + 1
	req := []byte{101, 0, 2, 0, byte(k.minKC), byte(count), 0, 0}
	if err := k.send(req, 1); err != nil {
		return err
	}
	r, err := k.reply(k.seq)
	if err != nil {
		return err
	}
	k.perKeycode = int(r[1])
	if k.perKeycode < 1 || len(r)-32 < count*k.perKeycode*4 {
		return errors.New("short GetKeyboardMapping reply")
	}
	k.syms = make([]uint32, count*k.perKeycode)
	for i := range k.syms {
		k.syms[i] = binary.LittleEndian.Uint32(r[32+4*i:])
	}
	return nil
}

func (k *keymap) has(sym uint32) bool {
	return slices.Contains(k.syms, sym)
}

// spares lists the keycodes with no keysym, lowest first, leaving the
// lowest keymapXdoKeep and the highest keymapVNCKeep of them alone.
func (k *keymap) spares() []int {
	var out []int
	for kc := k.minKC; kc <= k.maxKC; kc++ {
		empty := true
		for _, s := range k.row(kc) {
			if s != 0 {
				empty = false
				break
			}
		}
		if empty {
			out = append(out, kc)
		}
	}
	if len(out) <= keymapXdoKeep+keymapVNCKeep {
		return nil
	}
	return out[keymapXdoKeep : len(out)-keymapVNCKeep]
}

func (k *keymap) spare() int { return len(k.spares()) }

// change sets keycode kc to sym (0 clears it) with ChangeKeyboardMapping,
// one keysym per keycode as xdotool binds them.
func (k *keymap) change(kc int, sym uint32) []byte {
	req := []byte{100, 1, 3, 0, byte(kc), 1, 0, 0}
	return binary.LittleEndian.AppendUint32(req, sym)
}

// roundTrip sends reqs, which hold n requests, followed by GetInputFocus
// and waits for its reply, so the server has applied them (or reports
// the first error).
func (k *keymap) roundTrip(ctx context.Context, reqs []byte, n int) error {
	k.deadline(ctx)
	reqs = append(reqs, 43, 0, 1, 0)
	if err := k.send(reqs, n+1); err != nil {
		return err
	}
	_, err := k.reply(k.seq)
	return err
}

func (k *keymap) reload(ctx context.Context) error { return k.load(ctx) }

// row returns keycode kc's keysyms.
func (k *keymap) row(kc int) []uint32 {
	return k.syms[(kc-k.minKC)*k.perKeycode:][:k.perKeycode]
}

// holds reports whether kc produces sym and nothing else (the server may
// repeat a one-keysym binding in other columns).
func (k *keymap) holds(kc int, sym uint32) bool {
	if kc < k.minKC || kc > k.maxKC || sym == 0 {
		return false
	}
	found := false
	for _, s := range k.row(kc) {
		switch s {
		case 0:
		case sym:
			found = true
		default:
			return false
		}
	}
	return found
}

func (k *keymap) reclaim(ctx context.Context, bs []binding) (int, error) {
	if err := k.load(ctx); err != nil {
		return 0, err
	}
	var kcs []int
	for _, b := range bs {
		if k.holds(b.Keycode, b.Keysym) {
			kcs = append(kcs, b.Keycode)
		}
	}
	return len(kcs), k.unbind(ctx, kcs)
}

func (k *keymap) set(kc int, sym uint32) {
	row := k.row(kc)
	for i := range row {
		row[i] = 0
	}
	row[0] = sym
}

func (k *keymap) bind(ctx context.Context, syms []uint32, record func([]binding) error) ([]int, error) {
	sp := k.spares()
	if len(syms) > len(sp) {
		return nil, fmt.Errorf("%d keysyms to bind, %d spare keycodes", len(syms), len(sp))
	}
	var reqs []byte
	kcs := sp[:len(syms)]
	bs := make([]binding, len(kcs))
	for i, kc := range kcs {
		reqs = append(reqs, k.change(kc, syms[i])...)
		bs[i] = binding{Keycode: kc, Keysym: syms[i]}
	}
	if err := record(bs); err != nil {
		return nil, err
	}
	if err := k.roundTrip(ctx, reqs, len(kcs)); err != nil {
		// Some may be bound; clear them all.
		_ = k.unbind(context.WithoutCancel(ctx), kcs)
		return nil, err
	}
	for i, kc := range kcs {
		k.set(kc, syms[i])
	}
	return kcs, nil
}

func (k *keymap) unbind(ctx context.Context, kcs []int) error {
	if len(kcs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, keymapTimeout)
	defer cancel()
	var reqs []byte
	for _, kc := range kcs {
		reqs = append(reqs, k.change(kc, 0)...)
	}
	err := k.roundTrip(ctx, reqs, len(kcs))
	for _, kc := range kcs {
		k.set(kc, 0)
	}
	return err
}

func (k *keymap) Close() error { return k.c.Close() }

// releaseStuck asks for the keys that are down (QueryKeymap) and the
// buttons (QueryPointer), and sends a release for each through XTEST
// FakeInput, the way xdotool sends them. An X server without XTEST has
// nothing xdotool could have left down.
func (k *keymap) releaseStuck(ctx context.Context) (int, error) {
	k.deadline(ctx)
	name := "XTEST"
	req := []byte{98, 0, 0, 0}
	binary.LittleEndian.PutUint16(req[2:], uint16(2+(len(name)+pad4(len(name)))/4))
	req = binary.LittleEndian.AppendUint16(req, uint16(len(name)))
	req = append(req, 0, 0)
	req = append(req, name...)
	req = append(req, make([]byte, pad4(len(name)))...)
	if err := k.send(req, 1); err != nil {
		return 0, err
	}
	r, err := k.reply(k.seq)
	if err != nil {
		return 0, err
	}
	if r[8] == 0 {
		return 0, nil
	}
	xtest := r[9]
	if err := k.send([]byte{44, 0, 1, 0}, 1); err != nil {
		return 0, err
	}
	km, err := k.reply(k.seq)
	if err != nil {
		return 0, err
	}
	if len(km) < 40 {
		return 0, errors.New("short QueryKeymap reply")
	}
	var mask uint16
	if k.root != 0 {
		q := binary.LittleEndian.AppendUint32([]byte{38, 0, 2, 0}, k.root)
		if err := k.send(q, 1); err != nil {
			return 0, err
		}
		qp, err := k.reply(k.seq)
		if err != nil {
			return 0, err
		}
		mask = binary.LittleEndian.Uint16(qp[24:])
	}
	fake := func(typ, detail byte) []byte {
		b := make([]byte, 36)
		b[0], b[1], b[2], b[4], b[5] = xtest, 2, 9, typ, detail
		return b
	}
	var reqs []byte
	n := 0
	for kc := 8; kc < 256; kc++ {
		if km[8+kc/8]&(1<<(kc%8)) != 0 {
			reqs = append(reqs, fake(3, byte(kc))...) // KeyRelease
			n++
		}
	}
	for b := 1; b <= 5; b++ {
		if mask&(1<<(7+b)) != 0 {
			reqs = append(reqs, fake(5, byte(b))...) // ButtonRelease
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, k.roundTrip(ctx, reqs, n)
}

// typeSegments splits text into pieces whose missing keysyms (those km
// lacks) fit in km's spare keycodes, and returns each piece with the
// keysyms to bind for it.
func typeSegments(text string, km keymapper) ([]string, [][]uint32) {
	limit := km.spare()
	var segs []string
	var binds [][]uint32
	start := 0
	var need []uint32
	seen := map[uint32]bool{}
	for i, r := range text {
		sym, ok := keysymFor(r)
		if !ok || r < 0x80 || seen[sym] || km.has(sym) {
			continue
		}
		if len(need) == limit {
			if limit == 0 || i == start {
				break
			}
			segs, binds = append(segs, text[start:i]), append(binds, need)
			start, need, seen = i, nil, map[uint32]bool{}
		}
		seen[sym] = true
		need = append(need, sym)
	}
	segs, binds = append(segs, text[start:]), append(binds, need)
	return segs, binds
}

// missing counts the distinct keysyms of text that km lacks.
func missing(text string, km keymapper) int {
	seen := map[uint32]bool{}
	for _, r := range text {
		if sym, ok := keysymFor(r); ok && r >= 0x80 && !seen[sym] && !km.has(sym) {
			seen[sym] = true
		}
	}
	return len(seen)
}

// needsKeymap reports whether text has a character an ASCII keymap
// lacks, so Type has to look at the keymap at all.
func needsKeymap(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}
