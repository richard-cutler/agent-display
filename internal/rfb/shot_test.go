package rfb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestGrabAndEncode(t *testing.T) {
	f := startFakeVNC(t, 160, 90)
	c, err := net.Dial("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	img, err := grab(c, time.Now().Add(5*time.Second), limitsFor(3840, 2160), 0)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 160 || b.Dy() != 90 {
		t.Fatalf("size %v", b)
	}
	if r, g, b, _ := img.At(10, 10).RGBA(); r>>8 != 200 || g>>8 != 100 || b>>8 != 50 {
		t.Errorf("pixel %d %d %d", r>>8, g>>8, b>>8)
	}
	// The client asked for 32-bit true colour, Raw and DesktopSize only.
	f.mu.Lock()
	msgs := f.msgs
	f.mu.Unlock()
	if len(msgs) < 3 || msgs[0][0] != msgSetPixelFormat || !bytes.Equal(msgs[1], setEncodings(encRaw, encDesktopSize)) ||
		msgs[2][0] != msgFBUpdateRequest || msgs[2][1] != 0 {
		t.Errorf("client messages %x", msgs)
	}

	b, w, h, err := encodePNG(context.Background(), img, 64, 0)
	if err != nil || w != 64 || h != 36 {
		t.Fatalf("encode: %d %dx%d %v", len(b), w, h, err)
	}
	dec, err := png.Decode(bytes.NewReader(b))
	if err != nil || dec.Bounds() != image.Rect(0, 0, 64, 36) {
		t.Fatalf("decode %v %v", dec.Bounds(), err)
	}
	if r, _, _, _ := dec.At(5, 5).RGBA(); r>>8 != 200 {
		t.Errorf("scaled pixel red %d", r>>8)
	}
	if _, w, _, _ := encodePNG(context.Background(), img, 0, 0); w != 160 {
		t.Errorf("unscaled width %d", w)
	}
}

func TestScaleBoxFilter(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for x := range 4 {
		v := uint8(0)
		if x%2 == 1 {
			v = 200
		}
		for y := range 2 {
			o := img.PixOffset(x, y)
			img.Pix[o], img.Pix[o+3] = v, 255
		}
	}
	out := scale(img, 2, 1)
	if out.Pix[0] != 100 || out.Pix[4] != 100 {
		t.Errorf("averaged %v", out.Pix)
	}
}

// hostileVNC serves one connection: the handshake with a w by h
// ServerInit, then whatever body writes.
func hostileVNC(t *testing.T, w, h uint16, body func(c net.Conn)) string {
	t.Helper()
	dir := t.TempDir()
	p := dir + "/vnc.sock"
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 64)
		c.Write([]byte(rfbVersion))
		io.ReadFull(c, buf[:12])
		c.Write([]byte{1, 1})
		io.ReadFull(c, buf[:1])
		c.Write([]byte{0, 0, 0, 0})
		io.ReadFull(c, buf[:1])
		init := make([]byte, 24)
		binary.BigEndian.PutUint16(init, w)
		binary.BigEndian.PutUint16(init[2:], h)
		c.Write(init)
		go io.Copy(io.Discard, c)
		body(c)
	}()
	return p
}

func grabFrom(t *testing.T, p string, lim shotLimits) error {
	t.Helper()
	c, err := net.Dial("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = grab(c, time.Now().Add(2*time.Second), lim, 0)
	return err
}

func TestGrabRefusesHostileServers(t *testing.T) {
	lim := limitsFor(1600, 900)
	// A ServerInit bigger than the screen may be.
	if err := grabFrom(t, hostileVNC(t, 8000, 8000, func(net.Conn) {}), lim); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("huge ServerInit: %v", err)
	}
	// A DesktopSize to a huge size.
	resize := func(c net.Conn) {
		m := []byte{msgFramebufferUpdate, 0, 0, 1, 0, 0, 0, 0, 0x1f, 0x40, 0x1f, 0x40, 0xff, 0xff, 0xff, 0x21}
		c.Write(m)
		time.Sleep(time.Second)
	}
	if err := grabFrom(t, hostileVNC(t, 800, 600, resize), lim); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("huge DesktopSize: %v", err)
	}
	// Endless updates without pixels and bells run into the byte budget
	// (or the deadline) instead of allocating or spinning for ever.
	flood := func(c net.Conn) {
		chunk := bytes.Repeat([]byte{msgBell}, 64<<10)
		for {
			if _, err := c.Write(chunk); err != nil {
				return
			}
		}
	}
	small := shotLimits{maxW: 800, maxH: 600, budget: 1 << 20}
	if err := grabFrom(t, hostileVNC(t, 800, 600, flood), small); !errors.Is(err, errBudget) {
		t.Errorf("bell flood: %v", err)
	}
	// A rectangle outside the announced framebuffer.
	outside := func(c net.Conn) {
		m := []byte{msgFramebufferUpdate, 0, 0, 1, 0, 0, 0, 0, 0x03, 0x84, 0x00, 0x10, 0, 0, 0, 0}
		c.Write(m)
		time.Sleep(time.Second)
	}
	if err := grabFrom(t, hostileVNC(t, 800, 600, outside), lim); err == nil || !strings.Contains(err.Error(), "outside the framebuffer") {
		t.Errorf("rectangle outside: %v", err)
	}
}

func TestEncodePNGHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := encodePNG(ctx, image.NewRGBA(image.Rect(0, 0, 10, 10)), 0, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled encode: %v", err)
	}
}

func TestScreenshotSlots(t *testing.T) {
	m := NewSlots(maxShots)
	for range maxShots {
		if err := m.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := m.Acquire(ctx); err == nil {
		t.Error("a third screenshot got a slot")
	}
	m.Release()
	if err := m.Acquire(context.Background()); err != nil {
		t.Error(err)
	}
}

// With a settle time grab asks for a second full frame and returns that
// one (wayvnc's first frame may be a stale copy).
func TestGrabSettlesForAFreshFrame(t *testing.T) {
	f := startFakeVNC(t, 160, 90)
	c, err := net.Dial("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := grab(c, time.Now().Add(5*time.Second), limitsFor(3840, 2160), 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.msgs {
		if m[0] == msgFBUpdateRequest && m[1] == 0 {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d full update requests, want 2", n)
	}
}
