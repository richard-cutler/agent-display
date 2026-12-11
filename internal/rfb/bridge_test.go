package rfb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// browser drives the client end of a bridge.
type browser struct {
	t *testing.T
	c net.Conn
}

func (b browser) read(n int) []byte {
	b.t.Helper()
	buf := make([]byte, n)
	_ = b.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(b.c, buf); err != nil {
		b.t.Fatalf("reading %d bytes: %v", n, err)
	}
	return buf
}

func (b browser) write(p []byte) {
	b.t.Helper()
	_ = b.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := b.c.Write(p); err != nil {
		b.t.Fatal(err)
	}
}

// handshake runs the client side of the RFB handshake and returns the
// framebuffer size.
func (b browser) handshake() (int, int) {
	b.t.Helper()
	if v := b.read(12); string(v) != rfbVersion {
		b.t.Fatalf("version %q", v)
	}
	b.write([]byte(rfbVersion))
	if s := b.read(2); !bytes.Equal(s, []byte{1, 1}) {
		b.t.Fatalf("security types %v", s)
	}
	b.write([]byte{1})
	b.read(4)
	b.write([]byte{0})
	init := b.read(24)
	b.read(int(init[23]))
	return int(init[0])<<8 | int(init[1]), int(init[2])<<8 | int(init[3])
}

func startBridge(t *testing.T, f *fakeVNC, o BridgeOptions) (browser, context.CancelFunc, chan error) {
	t.Helper()
	vnc, err := net.Dial("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Bridge(ctx, server, nil, vnc, o) }()
	return browser{t, client}, cancel, done
}

func TestBridgeRelaysAndFilters(t *testing.T) {
	f := startFakeVNC(t, 20, 10)
	var inputs atomic.Int32
	b, cancel, done := startBridge(t, f, BridgeOptions{ViewOnly: true, MaxWidth: 3840, MaxHeight: 2160,
		Input: func() { inputs.Add(1) }})
	if w, h := b.handshake(); w != 20 || h != 10 {
		t.Fatalf("size %dx%d", w, h)
	}
	b.write(msg(msgKeyEvent, 1, uint16(0), uint32(0x61)))
	b.write(setEncodings(7, encRaw))
	b.write(msg(msgFBUpdateRequest, 0, uint16(0), uint16(0), uint16(20), uint16(10)))
	hdr := b.read(4 + 12)
	if hdr[0] != msgFramebufferUpdate {
		t.Fatalf("update %x", hdr)
	}
	b.read(20 * 10 * 4)
	f.mu.Lock()
	got := f.msgs
	f.mu.Unlock()
	if len(got) != 2 || !bytes.Equal(got[0], setEncodings(encRaw)) || got[1][0] != msgFBUpdateRequest {
		t.Errorf("server got %x", got)
	}
	if inputs.Load() != 0 {
		t.Error("view-only input counted")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled bridge: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not end on cancel")
	}
}

func TestBridgeEndsOnForbiddenServerData(t *testing.T) {
	f := startFakeVNC(t, 20, 10)
	// A rich cursor right after ServerInit.
	f.extra = fbu(rect(0, 0, 2, 2, -239, make([]byte, 2*2*4+2)))
	b, _, done := startBridge(t, f, BridgeOptions{MaxWidth: 3840, MaxHeight: 2160})
	go func() {
		_, _ = b.c.Write(clientHello)
	}()
	_ = b.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	seen, _ := io.ReadAll(b.c)
	select {
	case err := <-done:
		if _, ok := errors.AsType[*ProtocolError](err); !ok {
			t.Errorf("bridge: %v, want a protocol error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bridge kept going")
	}
	// At most the handshake reached the browser, nothing of the cursor.
	if len(seen) > 12+2+4+24+3 {
		t.Errorf("browser got %d bytes", len(seen))
	}
}

func TestBridgeHandshakeTimeout(t *testing.T) {
	f := startFakeVNC(t, 20, 10)
	vnc, err := net.Dial("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	defer client.Close()
	go io.Copy(io.Discard, client)
	done := make(chan error, 1)
	start := time.Now()
	defer func(d time.Duration) { handshakeTimeout = d }(handshakeTimeout)
	handshakeTimeout = 200 * time.Millisecond
	go func() { done <- Bridge(context.Background(), server, nil, vnc, BridgeOptions{}) }()
	select {
	case <-done:
		if time.Since(start) > 3*time.Second {
			t.Error("took too long")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled bridge never ended")
	}
}

// Update requests are clamped to the framebuffer: wayvnc crashes on one
// larger than the screen.
func TestBridgeClampsUpdateRequests(t *testing.T) {
	f := startFakeVNC(t, 20, 10)
	b, cancel, _ := startBridge(t, f, BridgeOptions{ViewOnly: true, MaxWidth: 3840, MaxHeight: 2160})
	defer cancel()
	b.handshake()
	b.write(setEncodings(encRaw))
	b.write(msg(msgFBUpdateRequest, 1, uint16(5), uint16(2), uint16(4096), uint16(4096)))
	b.read(4 + 12)
	b.read(15 * 8 * 4)
	b.write(msg(msgFBUpdateRequest, 0, uint16(30), uint16(0), uint16(1), uint16(1)))
	b.read(4 + 12)
	b.read(20 * 10 * 4)
	f.mu.Lock()
	got := f.msgs
	f.mu.Unlock()
	want := [][]byte{msg(msgFBUpdateRequest, 1, uint16(5), uint16(2), uint16(15), uint16(8)),
		msg(msgFBUpdateRequest, 0, uint16(0), uint16(0), uint16(20), uint16(10))}
	if len(got) != 3 || !bytes.Equal(got[1], want[0]) || !bytes.Equal(got[2], want[1]) {
		t.Errorf("server got %x, want the requests %x", got, want)
	}
}
