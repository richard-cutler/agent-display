// Package rfbtest has a fake VNC server for tests outside package rfb:
// the dashboard's bridge and screenshot handlers, `shot`, and anything
// else that dials a vnc.sock. It is a minimal RFB 3.8 server like
// Xtigervnc with SecurityTypes None. It records the client messages it
// gets, answers each FramebufferUpdateRequest with one Raw update of the
// whole framebuffer in one colour, applies SetDesktopSize and tells every
// client the new size with a DesktopSize rectangle, and can send
// ServerCutText.
//
// With HoldIncremental it behaves like Xtigervnc towards an incremental
// client: an incremental FramebufferUpdateRequest is answered only once
// something changed (Paint, Copy, SetColour, SendCursor), with the
// rectangles that changed since that client's last update.
//
// Like Xtigervnc 1.15, it can't take SetDesktopSize from a client whose
// last SetEncodings didn't list ExtendedDesktopSize (-308): Xvnc crashes
// on that. The fake counts it (UnsafeResizes), ignores the size and
// drops the connection.
package rfbtest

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

// Client message types the fake understands.
const (
	MsgSetPixelFormat   = 0
	MsgSetEncodings     = 2
	MsgFBUpdateRequest  = 3
	MsgKeyEvent         = 4
	MsgPointerEvent     = 5
	MsgClientCutText    = 6
	MsgEnableContinuous = 150
	MsgSetDesktopSize   = 251
	MsgQEMU             = 255
)

const (
	version       = "RFB 003.008\n"
	encRaw        = 0
	encCopyRect   = 1
	encDesktopSiz = -223
	// EncCursor is the Cursor pseudo-encoding; SendCursor sends a shape
	// only to clients that listed it.
	EncCursor = -239
	// EncExtendedDesktopSize is the pseudo-encoding a client must list
	// in SetEncodings before it may send SetDesktopSize.
	EncExtendedDesktopSize = -308
)

// Message is one client message: its type byte and the bytes after it.
type Message struct {
	Type byte
	Body []byte
}

// Server is a running fake VNC server.
type Server struct {
	path string
	l    net.Listener

	mu       sync.Mutex
	w, h     int
	colour   [3]byte
	pix      []uint32
	hold     bool
	accepted int
	unsafe   int
	msgs     []Message
	conns    map[*conn]bool

	// Got receives every client message as it arrives; it is buffered and
	// drops messages when full.
	Got chan Message
}

type conn struct {
	c  net.Conn
	mu sync.Mutex
	w  *bufio.Writer

	// Guarded by Server.mu: the encodings the client listed, whether an
	// incremental request waits, and the rectangles queued for it.
	cursor, copyRect bool
	waiting          bool
	queued           [][]byte
}

func (c *conn) send(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.w.Write(b)
	c.w.Flush()
}

// Start serves a w by h framebuffer on a Unix socket in a new temporary
// directory (short, so the path fits a sockaddr). It stops when the test
// ends.
func Start(t testing.TB, w, h int) *Server {
	t.Helper()
	dir, err := os.MkdirTemp("", "vnc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s, err := Listen(filepath.Join(dir, "vnc.sock"), w, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Listen serves a w by h framebuffer on a Unix socket at path, with mode
// 0600, until Close.
func Listen(path string, w, h int) (*Server, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	s := &Server{path: path, l: l, w: w, h: h, colour: [3]byte{200, 100, 50}, conns: map[*conn]bool{}, Got: make(chan Message, 256)}
	s.fillLocked()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.accepted++
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	return s, nil
}

// Path is the socket's path.
func (s *Server) Path() string { return s.path }

// Close stops accepting and closes every connection.
func (s *Server) Close() error {
	err := s.l.Close()
	s.mu.Lock()
	for c := range s.conns {
		c.c.Close()
	}
	s.mu.Unlock()
	return err
}

// SetColour fills the whole framebuffer with one colour, which later
// updates show.
func (s *Server) SetColour(r, g, b byte) {
	s.mu.Lock()
	s.colour = [3]byte{r, g, b}
	s.fillLocked()
	s.changedLocked(func(*conn) []byte { return s.rawLocked(0, 0, s.w, s.h) })
	s.mu.Unlock()
}

// fillLocked sets every pixel to the colour. s.mu is held.
func (s *Server) fillLocked() {
	s.pix = make([]uint32, s.w*s.h)
	v := uint32(s.colour[0])<<16 | uint32(s.colour[1])<<8 | uint32(s.colour[2])
	for i := range s.pix {
		s.pix[i] = v
	}
}

// HoldIncremental makes incremental update requests wait for a change,
// as Xtigervnc's do, instead of being answered at once with a full
// frame.
func (s *Server) HoldIncremental() {
	s.mu.Lock()
	s.hold = true
	s.mu.Unlock()
}

// Paint fills the w by h rectangle at x, y with a colour. Waiting
// incremental clients get it as a Raw rectangle.
func (s *Server) Paint(x, y, w, h int, r, g, b byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := uint32(r)<<16 | uint32(g)<<8 | uint32(b)
	for j := y; j < y+h; j++ {
		for i := x; i < x+w; i++ {
			s.pix[j*s.w+i] = v
		}
	}
	raw := s.rawLocked(x, y, w, h)
	s.changedLocked(func(*conn) []byte { return raw })
}

// Copy moves the w by h rectangle at sx, sy to x, y. Clients that
// listed CopyRect get a CopyRect rectangle, others the pixels.
func (s *Server) Copy(sx, sy, x, y, w, h int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	block := make([]uint32, 0, w*h)
	for j := range h {
		block = append(block, s.pix[(sy+j)*s.w+sx:(sy+j)*s.w+sx+w]...)
	}
	for j := range h {
		copy(s.pix[(y+j)*s.w+x:], block[j*w:(j+1)*w])
	}
	raw := s.rawLocked(x, y, w, h)
	src := binary.BigEndian.AppendUint16(nil, uint16(sx))
	src = binary.BigEndian.AppendUint16(src, uint16(sy))
	cr := rectBody(x, y, w, h, encCopyRect, src)
	s.changedLocked(func(c *conn) []byte {
		if c.copyRect {
			return cr
		}
		return raw
	})
}

// SendCursor sends a w by h pointer shape to waiting clients that listed
// the Cursor pseudo-encoding; others get nothing, since the framebuffer
// does not change.
func (s *Server) SendCursor(w, h int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	payload := make([]byte, w*h*4+(w+7)/8*h)
	for i := range payload {
		payload[i] = 0xff
	}
	cur := rectBody(1, 1, w, h, EncCursor, payload)
	s.changedLocked(func(c *conn) []byte {
		if c.cursor {
			return cur
		}
		return nil
	})
}

// changedLocked queues the rectangle body(c) for every client and sends
// what is queued to clients that wait. s.mu is held.
func (s *Server) changedLocked(body func(*conn) []byte) {
	for c := range s.conns {
		if b := body(c); b != nil {
			c.queued = append(c.queued, b)
		}
		if c.waiting && len(c.queued) > 0 {
			s.flushLocked(c)
		}
	}
}

// flushLocked sends c's queued rectangles as one update. s.mu is held.
func (s *Server) flushLocked(c *conn) {
	b := []byte{0, 0}
	b = binary.BigEndian.AppendUint16(b, uint16(len(c.queued)))
	for _, q := range c.queued {
		b = append(b, q...)
	}
	c.queued, c.waiting = nil, false
	go c.send(b)
}

// Size is the current framebuffer size.
func (s *Server) Size() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w, s.h
}

// Accepted is how many connections the server has accepted.
func (s *Server) Accepted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// Messages returns every client message received so far, from all
// connections, in arrival order.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.msgs...)
}

// Count returns how many received messages have type t.
func (s *Server) Count(t byte) int {
	n := 0
	for _, m := range s.Messages() {
		if m.Type == t {
			n++
		}
	}
	return n
}

// SendCutText sends ServerCutText with text to every connected client,
// as Xvnc does when the desktop's clipboard changes.
func (s *Server) SendCutText(text string) {
	b := []byte{3, 0, 0, 0}
	b = binary.BigEndian.AppendUint32(b, uint32(len(text)))
	b = append(b, text...)
	s.broadcast(b)
}

func (s *Server) broadcast(b []byte) {
	s.mu.Lock()
	cs := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		cs = append(cs, c)
	}
	s.mu.Unlock()
	for _, c := range cs {
		c.send(b)
	}
}

// UnsafeResizes counts SetDesktopSize messages from clients that had not
// asked for ExtendedDesktopSize, which would crash Xvnc.
func (s *Server) UnsafeResizes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsafe
}

func (s *Server) serve(nc net.Conn) {
	c := &conn{c: nc, w: bufio.NewWriter(nc)}
	defer nc.Close()
	r := bufio.NewReader(nc)
	read := func(n int) []byte {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil
		}
		return b
	}
	c.send([]byte(version))
	if read(12) == nil {
		return
	}
	c.send([]byte{1, 1})
	if read(1) == nil {
		return
	}
	c.send([]byte{0, 0, 0, 0})
	if read(1) == nil {
		return
	}
	s.mu.Lock()
	w, h := s.w, s.h
	s.conns[c] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	init := binary.BigEndian.AppendUint16(nil, uint16(w))
	init = binary.BigEndian.AppendUint16(init, uint16(h))
	init = append(init, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	init = binary.BigEndian.AppendUint32(init, 4)
	init = append(init, "fake"...)
	c.send(init)
	ext := false
	for {
		t, err := r.ReadByte()
		if err != nil {
			return
		}
		var body []byte
		switch t {
		case MsgSetPixelFormat:
			body = read(19)
		case MsgSetEncodings:
			hdr := read(3)
			if hdr == nil {
				return
			}
			body = append(hdr, read(4*int(binary.BigEndian.Uint16(hdr[1:])))...)
			ext = false
			cursor, copyRect := false, false
			for i := 3; i+4 <= len(body); i += 4 {
				switch int32(binary.BigEndian.Uint32(body[i:])) {
				case EncExtendedDesktopSize:
					ext = true
				case EncCursor:
					cursor = true
				case encCopyRect:
					copyRect = true
				}
			}
			s.mu.Lock()
			c.cursor, c.copyRect = cursor, copyRect
			s.mu.Unlock()
		case MsgFBUpdateRequest, MsgEnableContinuous:
			body = read(9)
		case MsgKeyEvent:
			body = read(7)
		case MsgPointerEvent:
			body = read(5)
		case MsgClientCutText:
			hdr := read(7)
			if hdr == nil {
				return
			}
			n := int32(binary.BigEndian.Uint32(hdr[3:]))
			body = append(hdr, read(int(max(n, -n)))...)
		case MsgSetDesktopSize:
			hdr := read(7)
			if hdr == nil {
				return
			}
			body = append(hdr, read(16*int(hdr[5]))...)
		case MsgQEMU:
			body = read(11)
		default:
			return
		}
		if body == nil {
			return
		}
		m := Message{Type: t, Body: body}
		s.mu.Lock()
		s.msgs = append(s.msgs, m)
		s.mu.Unlock()
		select {
		case s.Got <- m:
		default:
		}
		switch t {
		case MsgFBUpdateRequest:
			var full []byte
			s.mu.Lock()
			switch {
			case !s.hold || body[0] == 0:
				c.queued, c.waiting = nil, false
				full = s.frameLocked()
			case len(c.queued) > 0:
				c.waiting = true
				s.flushLocked(c)
			default:
				c.waiting = true
			}
			s.mu.Unlock()
			if full != nil {
				c.send(full)
			}
		case MsgSetDesktopSize:
			if !ext {
				s.mu.Lock()
				s.unsafe++
				s.mu.Unlock()
				return
			}
			nw, nh := int(binary.BigEndian.Uint16(body[1:])), int(binary.BigEndian.Uint16(body[3:]))
			if nw >= 1 && nh >= 1 && nw <= 8192 && nh <= 8192 {
				s.mu.Lock()
				s.w, s.h = nw, nh
				s.fillLocked()
				for c := range s.conns {
					c.queued, c.waiting = nil, false
				}
				s.mu.Unlock()
				s.broadcast(rect(0, 0, nw, nh, encDesktopSiz, nil))
			}
		}
	}
}

// rect builds a FramebufferUpdate with one rectangle.
func rect(x, y, w, h int, enc int32, payload []byte) []byte {
	return append([]byte{0, 0, 0, 1}, rectBody(x, y, w, h, enc, payload)...)
}

// rectBody is one rectangle of a FramebufferUpdate.
func rectBody(x, y, w, h int, enc int32, payload []byte) []byte {
	var b []byte
	for _, v := range []int{x, y, w, h} {
		b = binary.BigEndian.AppendUint16(b, uint16(v))
	}
	b = binary.BigEndian.AppendUint32(b, uint32(enc))
	return append(b, payload...)
}

// rawLocked is a Raw rectangle of the framebuffer's pixels. s.mu is
// held.
func (s *Server) rawLocked(x, y, w, h int) []byte {
	px := make([]byte, 0, 4*w*h)
	for j := y; j < y+h; j++ {
		for i := x; i < x+w; i++ {
			v := s.pix[j*s.w+i]
			px = append(px, byte(v), byte(v>>8), byte(v>>16), 0)
		}
	}
	return rectBody(x, y, w, h, encRaw, px)
}

// frameLocked is an update with the whole framebuffer. s.mu is held.
func (s *Server) frameLocked() []byte {
	return append([]byte{0, 0, 0, 1}, s.rawLocked(0, 0, s.w, s.h)...)
}
