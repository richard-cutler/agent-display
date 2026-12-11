package rfb

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeVNC is a minimal RFB 3.8 server like Xtigervnc with SecurityTypes
// None: it records the client messages it gets and answers each
// FramebufferUpdateRequest with one Raw update of the whole screen in
// one colour.
type fakeVNC struct {
	path   string
	w, h   int
	colour [3]byte
	// extra is sent right after ServerInit.
	extra []byte

	mu       sync.Mutex
	accepted int
	msgs     [][]byte
	got      chan []byte
	raw      int // bytes received from all clients
}

func startFakeVNC(t *testing.T, w, h int) *fakeVNC {
	t.Helper()
	dir, err := os.MkdirTemp("", "vnc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeVNC{path: filepath.Join(dir, "vnc.sock"), w: w, h: h, colour: [3]byte{200, 100, 50}, got: make(chan []byte, 64)}
	l, err := net.Listen("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.accepted++
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	return f
}

type countReader struct {
	f *fakeVNC
	r io.Reader
}

func (c countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.f.mu.Lock()
	c.f.raw += n
	c.f.mu.Unlock()
	return n, err
}

func (f *fakeVNC) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(countReader{f, c})
	w := bufio.NewWriter(c)
	read := func(n int) []byte {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil
		}
		return b
	}
	w.WriteString(rfbVersion)
	w.Flush()
	if read(12) == nil {
		return
	}
	w.Write([]byte{1, 1})
	w.Flush()
	if read(1) == nil {
		return
	}
	w.Write([]byte{0, 0, 0, 0})
	w.Flush()
	if read(1) == nil {
		return
	}
	w.Write(serverHello(f.w, f.h)[18:])
	w.Write(f.extra)
	w.Flush()
	for {
		t, err := r.ReadByte()
		if err != nil {
			return
		}
		var body []byte
		switch t {
		case msgSetPixelFormat:
			body = read(19)
		case msgSetEncodings:
			hdr := read(3)
			if hdr == nil {
				return
			}
			body = append(hdr, read(4*int(binary.BigEndian.Uint16(hdr[1:])))...)
		case msgFBUpdateRequest, msgEnableContinuous:
			body = read(9)
		case msgKeyEvent:
			body = read(7)
		case msgPointerEvent:
			body = read(5)
		case msgClientCutText:
			hdr := read(7)
			if hdr == nil {
				return
			}
			n := int32(binary.BigEndian.Uint32(hdr[3:]))
			body = append(hdr, read(int(max(n, -n)))...)
		case msgSetDesktopSize:
			hdr := read(7)
			if hdr == nil {
				return
			}
			body = append(hdr, read(16*int(hdr[5]))...)
		case msgQEMU:
			body = read(11)
		default:
			return
		}
		m := append([]byte{t}, body...)
		f.mu.Lock()
		f.msgs = append(f.msgs, m)
		f.mu.Unlock()
		select {
		case f.got <- m:
		default:
		}
		if t == msgFBUpdateRequest {
			w.Write(fbu(rect(0, 0, f.w, f.h, encRaw, f.pixels())))
			w.Flush()
		}
	}
}

func (f *fakeVNC) pixels() []byte {
	px := make([]byte, 0, 4*f.w*f.h)
	for range f.w * f.h {
		px = append(px, f.colour[2], f.colour[1], f.colour[0], 0)
	}
	return px
}
