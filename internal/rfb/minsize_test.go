package rfb

import (
	"bytes"
	"sync"
	"testing"
	"time"
)

func setDesktopSize(w, h int) []byte {
	return msg(msgSetDesktopSize, 0, uint16(w), uint16(h), 1, 0, make([]byte, 16))
}

// SetDesktopSize below the minimum is dropped like one above the
// maximum, and Resize sees exactly the sizes that pass.
func TestSetDesktopSizeMinimumAndCallback(t *testing.T) {
	var got [][2]int
	f := &clientFilter{maxW: 3840, maxH: 2160, minW: 320, minH: 200, resize: func(w, h int) { got = append(got, [2]int{w, h}) }}
	fbur := msg(msgFBUpdateRequest, 0, uint16(0), uint16(0), uint16(1), uint16(1))
	ext := setEncodings(encExtendedDesktopSize)
	in := bytes.Join([][]byte{clientHello, ext, setDesktopSize(100, 80), setDesktopSize(319, 600), setDesktopSize(800, 199),
		setDesktopSize(320, 200), setDesktopSize(3841, 600), setDesktopSize(1024, 768), fbur}, nil)
	var out bytes.Buffer
	wantEOF(t, "resizes", f.run(bytes.NewReader(in), &out))
	want := msg(clientHelloOut, ext, setDesktopSize(320, 200), setDesktopSize(1024, 768), fbur)
	if !bytes.Equal(out.Bytes(), want) {
		t.Errorf("forwarded\n got %x\nwant %x", out.Bytes(), want)
	}
	if len(got) != 2 || got[0] != [2]int{320, 200} || got[1] != [2]int{1024, 768} {
		t.Errorf("Resize calls %v", got)
	}
	// Zero minimums mean 1: a 0x0 request is still dropped.
	f = &clientFilter{maxW: 3840, maxH: 2160}
	out.Reset()
	wantEOF(t, "zero", f.run(bytes.NewReader(msg(clientHello, ext, setDesktopSize(0, 0), setDesktopSize(1, 1))), &out))
	if !bytes.Equal(out.Bytes(), msg(clientHelloOut, ext, setDesktopSize(1, 1))) {
		t.Errorf("zero minimum forwarded %x", out.Bytes())
	}
}

// Bridge passes MinWidth, MinHeight and Resize to its filter.
func TestBridgeMinSizeAndResize(t *testing.T) {
	f := startFakeVNC(t, 20, 10)
	var mu sync.Mutex
	var got [][2]int
	b, _, _ := startBridge(t, f, BridgeOptions{MaxWidth: 3840, MaxHeight: 2160, MinWidth: 320, MinHeight: 200,
		Resize: func(w, h int) { mu.Lock(); got = append(got, [2]int{w, h}); mu.Unlock() }})
	b.handshake()
	b.write(setEncodings(encExtendedDesktopSize))
	b.write(setDesktopSize(100, 80))
	b.write(setDesktopSize(640, 480))
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.msgs)
		f.mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	msgs := f.msgs
	f.mu.Unlock()
	if len(msgs) != 2 || !bytes.Equal(msgs[1], setDesktopSize(640, 480)) {
		t.Errorf("desktop got %x", msgs)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != [2]int{640, 480} {
		t.Errorf("Resize calls %v", got)
	}
}

// SetDesktopSize is passed on only while the client's last SetEncodings
// listed ExtendedDesktopSize: Xvnc crashes on one from a client that
// didn't (one WebSocket message could kill a desktop).
func TestSetDesktopSizeNeedsExtendedDesktopSize(t *testing.T) {
	var got [][2]int
	f := &clientFilter{maxW: 3840, maxH: 2160, resize: func(w, h int) { got = append(got, [2]int{w, h}) }}
	with := setEncodings(encDesktopSize, encExtendedDesktopSize)
	without := setEncodings(encDesktopSize)
	in := bytes.Join([][]byte{clientHello,
		setDesktopSize(800, 600), // before any SetEncodings
		without, setDesktopSize(801, 600),
		with, setDesktopSize(802, 600),
		without, setDesktopSize(803, 600), // withdrawn again
		with, setDesktopSize(804, 600),
	}, nil)
	var out bytes.Buffer
	wantEOF(t, "resizes", f.run(bytes.NewReader(in), &out))
	want := msg(clientHelloOut, without, with, setDesktopSize(802, 600), without, with, setDesktopSize(804, 600))
	if !bytes.Equal(out.Bytes(), want) {
		t.Errorf("forwarded\n got %x\nwant %x", out.Bytes(), want)
	}
	if len(got) != 2 || got[0] != [2]int{802, 600} || got[1] != [2]int{804, 600} {
		t.Errorf("Resize calls %v", got)
	}
	// A dropped request with several screens is skipped whole, so the
	// stream stays in step.
	f = &clientFilter{maxW: 3840, maxH: 2160}
	out.Reset()
	two := msg(msgSetDesktopSize, 0, uint16(800), uint16(600), 2, 0, make([]byte, 32))
	fbur := msg(msgFBUpdateRequest, 0, uint16(0), uint16(0), uint16(1), uint16(1))
	wantEOF(t, "two screens", f.run(bytes.NewReader(msg(clientHello, two, fbur)), &out))
	if !bytes.Equal(out.Bytes(), msg(clientHelloOut, fbur)) {
		t.Errorf("forwarded %x", out.Bytes())
	}
}
