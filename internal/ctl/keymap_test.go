package ctl

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestKeysymFor(t *testing.T) {
	for r, want := range map[rune]uint32{'a': 'a', 'é': 0xe9, '½': 0xbd, '€': 0x010020ac, '日': 0x010065e5, '✓': 0x01002713} {
		if got, ok := keysymFor(r); !ok || got != want {
			t.Errorf("keysymFor(%q) = %#x %v, want %#x", r, got, ok, want)
		}
	}
	for _, r := range []rune{'\n', '\t', 0x7f, 0x85} {
		if _, ok := keysymFor(r); ok {
			t.Errorf("keysymFor(%q) has a keysym", r)
		}
	}
}

func TestDisplayNumber(t *testing.T) {
	for d, want := range map[string]int{":0": 0, ":101": 101, ":7.0": 7} {
		if n, ok := displayNumber(d); !ok || n != want {
			t.Errorf("%q: %d %v", d, n, ok)
		}
	}
	for _, d := range []string{"", "7", ":", ":x", "host:3"} {
		if _, ok := displayNumber(d); ok {
			t.Errorf("%q parsed", d)
		}
	}
}

func xauthEntryFor(family uint16, addr, num, name string, data []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, family)
	for _, f := range [][]byte{[]byte(addr), []byte(num), []byte(name), data} {
		b = binary.BigEndian.AppendUint16(b, uint16(len(f)))
		b = append(b, f...)
	}
	return b
}

func TestFindCookie(t *testing.T) {
	file := slices.Concat(
		xauthEntryFor(256, "host", "3", xCookieProto, []byte("three")),
		xauthEntryFor(256, "host", "5", "XDM-AUTHORIZATION-1", []byte("xdm")),
		xauthEntryFor(0xffff, "", "5", xCookieProto, []byte("five")),
	)
	if c, ok := findCookie(file, "5"); !ok || string(c) != "five" {
		t.Errorf("display 5: %q %v", c, ok)
	}
	if c, ok := findCookie(file, "3"); !ok || string(c) != "three" {
		t.Errorf("display 3: %q %v", c, ok)
	}
	if _, ok := findCookie(file, "4"); ok {
		t.Error("display 4 found")
	}
	if _, ok := findCookie(file[:len(file)-2], "5"); ok {
		t.Error("truncated entry accepted")
	}
}

// fakeKeymap is a keymapper over a set of keysyms and a spare count.
type fakeKeymap struct {
	syms   map[uint32]bool
	spares int
	log    *[]string
	next   int
	// reloads, if set, gives the spare count after each reload.
	reloads func() int
}

func (k *fakeKeymap) has(s uint32) bool { return k.syms[s] }
func (k *fakeKeymap) spare() int        { return k.spares }
func (k *fakeKeymap) reload(context.Context) error {
	if k.reloads != nil {
		k.spares = k.reloads()
	}
	return nil
}
func (k *fakeKeymap) bind(_ context.Context, syms []uint32, record func([]binding) error) ([]int, error) {
	var kcs []int
	var names []string
	var bs []binding
	for _, s := range syms {
		k.next++
		kcs = append(kcs, k.next)
		bs = append(bs, binding{k.next, s})
		names = append(names, fmt.Sprintf("%#x", s))
	}
	if err := record(bs); err != nil {
		return nil, err
	}
	*k.log = append(*k.log, "bind "+strings.Join(names, ","))
	return kcs, nil
}
func (k *fakeKeymap) reclaim(_ context.Context, bs []binding) (int, error) {
	*k.log = append(*k.log, fmt.Sprintf("reclaim %v", bs))
	return len(bs), nil
}
func (k *fakeKeymap) unbind(_ context.Context, kcs []int) error {
	*k.log = append(*k.log, fmt.Sprintf("unbind %d", len(kcs)))
	return nil
}
func (k *fakeKeymap) Close() error { *k.log = append(*k.log, "close"); return nil }
func (k *fakeKeymap) releaseStuck(context.Context) (int, error) {
	*k.log = append(*k.log, "release")
	return 0, nil
}

func TestTypeSegments(t *testing.T) {
	km := &fakeKeymap{syms: map[uint32]bool{0xe9: true}, spares: 2}
	segs, binds := typeSegments("aé€½é€ñ日z", km)
	wantSegs := []string{"aé€½é€", "ñ日z"}
	if !slices.Equal(segs, wantSegs) {
		t.Fatalf("segments %q, want %q", segs, wantSegs)
	}
	if fmt.Sprint(binds) != fmt.Sprint([][]uint32{{0x010020ac, 0xbd}, {0xf1, 0x010065e5}}) {
		t.Errorf("binds %x", binds)
	}
	// No spare keycode: one piece, and xdotool binds as before.
	segs, binds = typeSegments("€½", &fakeKeymap{spares: 0})
	if !slices.Equal(segs, []string{"€½"}) || len(binds[0]) != 0 {
		t.Errorf("no spares: %q %x", segs, binds)
	}
}

// A client that lags behind xdotool's own per-character remapping
// drops characters, so the keysyms are bound before xdotool starts and
// cleared after it exits.
func TestTypeBindsFirst(t *testing.T) {
	old, oldSettle := openKeymap, typeSettle
	t.Cleanup(func() { openKeymap, typeSettle = old, oldSettle })
	typeSettle = 0
	var log []string
	openKeymap = func(context.Context, Target) (keymapper, error) {
		return &fakeKeymap{syms: map[uint32]bool{}, spares: 1, log: &log}, nil
	}
	useFake(t, func(argv []string) ([]byte, error) {
		log = append(log, strings.Join(argv, " "))
		return nil, nil
	})
	if err := Type(context.Background(), tgt, "x€½"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bind 0x10020ac", "xdotool type --delay 12 -- x€", "unbind 1",
		"bind 0xbd", "xdotool type --delay 12 -- ½", "unbind 1", "close",
	}
	if !slices.Equal(log, want) {
		t.Errorf("calls\n%q\nwant\n%q", log, want)
	}

	// ASCII text never opens the keymap.
	log = nil
	if err := Type(context.Background(), tgt, "plain"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(log, []string{"xdotool type --delay 12 -- plain"}) {
		t.Errorf("ascii: %q", log)
	}
}
