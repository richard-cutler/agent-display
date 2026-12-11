package rfb

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync/atomic"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// The bridge speaks RFB 3.8 (RFC 6143) with the extensions noVNC and
// TigerVNC use. It parses both directions: client messages are checked,
// filtered and sometimes rewritten; server messages are checked and
// passed through unchanged. Anything it can't size exactly ends the
// stream, because a message it mis-sized would let the bytes after it be
// read as something else on the other side.

const rfbVersion = "RFB 003.008\n"

// Limits on what either side may send.
const (
	maxCutText     = 1 << 20
	maxEncodings   = 1024
	maxFenceData   = 64
	maxNameBytes   = 4096
	maxReasonBytes = 4096
	// maxFramebuffer bounds the framebuffer either side may announce;
	// session.max_size may not go above it.
	maxFramebuffer = 8192
)

// Client message types.
const (
	msgSetPixelFormat     = 0
	msgSetEncodings       = 2
	msgFBUpdateRequest    = 3
	msgKeyEvent           = 4
	msgPointerEvent       = 5
	msgClientCutText      = 6
	msgEnableContinuous   = 150
	msgClientFence        = 248
	msgSetDesktopSize     = 251
	msgQEMU               = 255
	qemuExtendedKeyEvent  = 0
	pointerExtendedMarker = 0x80
)

// Server message types.
const (
	msgFramebufferUpdate = 0
	msgSetColourMap      = 1
	msgBell              = 2
	msgServerCutText     = 3
	msgEndOfContinuous   = 150
	msgServerFence       = 248
)

// Encodings.
const (
	encRaw                  = 0
	encCopyRect             = 1
	encRRE                  = 2
	encHextile              = 5
	encZlib                 = 6
	encZRLE                 = 16
	encDesktopSize          = -223
	encLastRect             = -224
	encCompressLevelLo      = -256
	encCompressLevelHi      = -247
	encQEMUExtendedKey      = -258
	encQEMULED              = -261
	encDesktopName          = -307
	encExtendedDesktopSize  = -308
	encFence                = -312
	encContinuousUpdates    = -313
	encExtendedMouseButtons = -316
	encExtendedClipboard    = int32(-1063131698) // 0xC0A1E5CE
)

// allowedEncoding is what SetEncodings keeps. Tight, TightPNG, JPEG,
// H.264, quality levels and cursor encodings are dropped: noVNC would
// build data: URLs for them, which the dashboard's CSP refuses, and the
// cursor is drawn into the framebuffer instead.
func allowedEncoding(e int32) bool {
	switch e {
	case encRaw, encCopyRect, encRRE, encHextile, encZlib, encZRLE,
		encDesktopSize, encLastRect, encQEMUExtendedKey, encQEMULED, encDesktopName,
		encExtendedDesktopSize, encFence, encContinuousUpdates, encExtendedMouseButtons, encExtendedClipboard:
		return true
	}
	return e >= encCompressLevelLo && e <= encCompressLevelHi
}

// ProtocolError is a message the bridge refuses to pass.
type ProtocolError struct{ Reason string }

func (e *ProtocolError) Error() string { return "rfb: " + e.Reason }

func refuse(format string, args ...any) error {
	return &ProtocolError{Reason: fmt.Sprintf(format, args...)}
}

// pipe reads one side's messages and writes what passes to the other.
type pipe struct {
	r       *bufio.Reader
	w       *bufio.Writer
	scratch [32]byte
}

func newPipe(r io.Reader, w io.Writer) *pipe {
	return &pipe{r: bufio.NewReaderSize(r, 64<<10), w: bufio.NewWriterSize(w, 64<<10)}
}

// read returns the next n (at most 32) bytes without forwarding them.
func (p *pipe) read(n int) ([]byte, error) {
	b := p.scratch[:n]
	_, err := io.ReadFull(p.r, b)
	return b, err
}

// pass forwards the next n (at most 32) bytes and returns them.
func (p *pipe) pass(n int) ([]byte, error) {
	b, err := p.read(n)
	if err != nil {
		return nil, err
	}
	_, err = p.w.Write(b)
	return b, err
}

func (p *pipe) u8() (byte, error) {
	b, err := p.pass(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (p *pipe) u32() (uint32, error) {
	b, err := p.pass(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

// copy forwards n bytes of payload.
func (p *pipe) copy(n int64) error {
	_, err := io.CopyN(p.w, p.r, n)
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (p *pipe) skip(n int64) error {
	_, err := io.CopyN(io.Discard, p.r, n)
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// flush sends what passed once nothing more is waiting, so small
// messages go out together and nothing waits behind a slow read.
func (p *pipe) flush() error {
	if p.r.Buffered() > 0 {
		return nil
	}
	return p.w.Flush()
}

// cutLength turns a cut text length field into a byte count: negative
// lengths are the extended clipboard's.
func cutLength(v uint32) (int64, error) {
	n := int64(int32(v))
	if n == math.MinInt32 {
		return 0, refuse("cut text length out of range")
	}
	if n < 0 {
		n = -n
	}
	if n > maxCutText {
		return 0, refuse("cut text of %d bytes is over %d", n, maxCutText)
	}
	return n, nil
}

// pixelFormatOK accepts only 32-bit true colour, the format noVNC asks
// for and Xtigervnc -depth 24 serves, so every pixel's size is known.
func pixelFormatOK(pf []byte) bool {
	bpp, depth, trueColour := pf[0], pf[1], pf[3]
	return bpp == 32 && (depth == 24 || depth == 32) && trueColour == 1
}

// clientFilter is the browser's side of one stream.
type clientFilter struct {
	viewOnly bool
	// noResize drops every SetDesktopSize.
	noResize bool
	// maxW and maxH bound SetDesktopSize.
	maxW, maxH int
	// minW and minH are the smallest SetDesktopSize passed (0 means 1).
	minW, minH int
	// resize, if set, gets the size of each SetDesktopSize passed.
	resize func(w, h int)
	// input is called for every key and pointer event that passes.
	input func()
	// interacting, if set, says whether a hover passes; see
	// BridgeOptions.Interacting.
	interacting func() bool
	// buttons is the button and wheel mask of the last pointer event
	// passed. While it is not 0 every pointer event passes, so a release
	// that comes after the person went idle (a button held still for
	// longer than human_idle) still reaches the server and no button is
	// left down.
	buttons byte
	// ready is called once the handshake is through.
	ready func()
	// fb is the framebuffer size the server side saw.
	fb *fbSize
	// extDesktop is whether the client's last SetEncodings listed
	// ExtendedDesktopSize. Invariant: SetDesktopSize reaches the server
	// only while it is true. Xvnc (TigerVNC 1.15) answers SetDesktopSize
	// with an ExtendedDesktopSize rectangle without checking that the
	// client asked for that encoding, and dereferences a null pointer
	// when it hasn't: one such message kills the desktop.
	extDesktop bool
}

// clampRequest keeps a FramebufferUpdateRequest (incremental flag, x, y,
// width, height) inside the framebuffer: wayvnc 0.9 crashes on a request
// whose area is larger than the desktop's, and any viewer, view-only
// included, sends requests.
func (f *clientFilter) clampRequest(b []byte) {
	fw, fh := f.fb.get()
	if fw == 0 || fh == 0 {
		return
	}
	x, y := int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:]))
	w, h := int(binary.BigEndian.Uint16(b[5:])), int(binary.BigEndian.Uint16(b[7:]))
	if x >= fw || y >= fh {
		x, y, w, h = 0, 0, fw, fh
	}
	w, h = min(w, fw-x), min(h, fh-y)
	binary.BigEndian.PutUint16(b[1:], uint16(x))
	binary.BigEndian.PutUint16(b[3:], uint16(y))
	binary.BigEndian.PutUint16(b[5:], uint16(w))
	binary.BigEndian.PutUint16(b[7:], uint16(h))
}

// run filters client bytes from r to w until either fails.
func (f *clientFilter) run(r io.Reader, w io.Writer) error {
	p := newPipe(r, w)
	v, err := p.read(12)
	if err != nil {
		return err
	}
	if string(v) != rfbVersion {
		return refuse("client protocol version %q, want %q", v, rfbVersion)
	}
	if _, err := p.w.WriteString(rfbVersion); err != nil {
		return err
	}
	if err := p.flush(); err != nil {
		return err
	}
	sec, err := p.pass(1)
	if err != nil {
		return err
	}
	if sec[0] != 1 {
		return refuse("client chose security type %d, only None (1) is offered", sec[0])
	}
	if err := p.flush(); err != nil {
		return err
	}
	if _, err := p.read(1); err != nil {
		return err
	}
	// ClientInit: always shared, so a viewer never disconnects the others.
	if err := p.w.WriteByte(1); err != nil {
		return err
	}
	if err := p.w.Flush(); err != nil {
		return err
	}
	if f.ready != nil {
		f.ready()
	}
	for {
		if err := f.message(p); err != nil {
			return err
		}
		if err := p.flush(); err != nil {
			return err
		}
	}
}

func (f *clientFilter) message(p *pipe) error {
	t, err := p.r.ReadByte()
	if err != nil {
		return err
	}
	switch t {
	case msgSetPixelFormat:
		b, err := p.read(19)
		if err != nil {
			return err
		}
		if !pixelFormatOK(b[3:]) {
			return refuse("pixel format must be 32-bit true colour")
		}
		return p.emit(t, b)
	case msgSetEncodings:
		return f.setEncodings(p)
	case msgFBUpdateRequest:
		b, err := p.read(9)
		if err != nil {
			return err
		}
		f.clampRequest(b)
		return p.emit(t, b)
	case msgKeyEvent:
		b, err := p.read(7)
		if err != nil || f.viewOnly {
			return err
		}
		return f.inputEvent(p, t, b)
	case msgPointerEvent:
		b, err := p.read(5)
		if err != nil {
			return err
		}
		mask := b[0]
		if mask&pointerExtendedMarker != 0 {
			// ExtendedMouseButtons: one more byte of buttons. It is
			// dropped and the marker cleared, so the server reads a plain
			// PointerEvent whatever it negotiated; buttons 8 and up are
			// lost.
			if _, err := p.read(1); err != nil {
				return err
			}
		}
		if f.viewOnly {
			return nil
		}
		mask &^= pointerExtendedMarker
		if mask == 0 && f.buttons == 0 && f.interacting != nil && !f.interacting() {
			// A hover before any click, scroll or key: the viewer stays
			// static, so a pointer passing over it doesn't take the
			// desktop from the agent.
			return nil
		}
		f.buttons = mask
		return f.inputEvent(p, t, []byte{mask, b[1], b[2], b[3], b[4]})
	case msgClientCutText:
		b, err := p.read(7)
		if err != nil {
			return err
		}
		v := binary.BigEndian.Uint32(b[3:])
		n, err := cutLength(v)
		if err != nil {
			return err
		}
		// Plain text has the clipboard limit of the page and the CLI. The
		// extended form is zlib-compressed, so its length keeps maxCutText.
		if int32(v) >= 0 && n > proto.MaxClipText {
			return refuse("cut text of %d bytes is over %d", n, proto.MaxClipText)
		}
		if f.viewOnly {
			return p.skip(n)
		}
		if err := p.emit(t, b); err != nil {
			return err
		}
		return p.copy(n)
	case msgEnableContinuous:
		b, err := p.read(9)
		if err != nil {
			return err
		}
		return p.emit(t, b)
	case msgClientFence:
		b, err := p.read(8)
		if err != nil {
			return err
		}
		n := int(b[7])
		if n > maxFenceData {
			return refuse("fence payload of %d bytes", n)
		}
		if err := p.emit(t, b); err != nil {
			return err
		}
		return p.copy(int64(n))
	case msgSetDesktopSize:
		b, err := p.read(7)
		if err != nil {
			return err
		}
		w, h, screens := int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:])), int(b[5])
		drop := !f.extDesktop || f.viewOnly || f.noResize || w < max(f.minW, 1) || h < max(f.minH, 1) || w > f.maxW || h > f.maxH
		if drop {
			return p.skip(int64(screens) * 16)
		}
		if f.resize != nil {
			f.resize(w, h)
		}
		if err := p.emit(t, b); err != nil {
			return err
		}
		return p.copy(int64(screens) * 16)
	case msgQEMU:
		sub, err := p.read(1)
		if err != nil {
			return err
		}
		if sub[0] != qemuExtendedKeyEvent {
			return refuse("QEMU client message subtype %d", sub[0])
		}
		b, err := p.read(10)
		if err != nil || f.viewOnly {
			return err
		}
		return f.inputEvent(p, t, append([]byte{qemuExtendedKeyEvent}, b...))
	}
	return refuse("client message type %d is not allowed", t)
}

func (p *pipe) emit(t byte, body []byte) error {
	if err := p.w.WriteByte(t); err != nil {
		return err
	}
	_, err := p.w.Write(body)
	return err
}

func (f *clientFilter) inputEvent(p *pipe, t byte, body []byte) error {
	if err := p.emit(t, body); err != nil {
		return err
	}
	if f.input != nil {
		f.input()
	}
	return nil
}

func (f *clientFilter) setEncodings(p *pipe) error {
	b, err := p.read(3)
	if err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(b[1:]))
	if n > maxEncodings {
		return refuse("%d encodings", n)
	}
	kept := make([]byte, 0, 4*n)
	ext := false
	for range n {
		e, err := p.read(4)
		if err != nil {
			return err
		}
		enc := int32(binary.BigEndian.Uint32(e))
		if allowedEncoding(enc) {
			kept = append(kept, e...)
			ext = ext || enc == encExtendedDesktopSize
		}
	}
	f.extDesktop = ext
	hdr := []byte{0, 0, 0}
	binary.BigEndian.PutUint16(hdr[1:], uint16(len(kept)/4))
	if err := p.emit(msgSetEncodings, hdr); err != nil {
		return err
	}
	_, err = p.w.Write(kept)
	return err
}

// serverCheck is the desktop's side of one stream: every message is
// sized and checked, then passed on unchanged.
type serverCheck struct {
	w, h int
	// fb, when set, publishes the framebuffer size to the client side.
	fb *fbSize
}

// fbSize is the framebuffer size the server announced last, shared by
// the two sides of a stream: 0 until ServerInit.
type fbSize struct{ v atomic.Uint32 }

func (f *fbSize) set(w, h int) {
	if f != nil {
		f.v.Store(uint32(w)<<16 | uint32(h))
	}
}

func (f *fbSize) get() (w, h int) {
	if f == nil {
		return 0, 0
	}
	v := f.v.Load()
	return int(v >> 16), int(v & 0xffff)
}

func (s *serverCheck) run(r io.Reader, w io.Writer) error {
	p := newPipe(r, w)
	v, err := p.pass(12)
	if err != nil {
		return err
	}
	if string(v) == rfb33 {
		return refuse("%v", refusal33(p.r))
	}
	if string(v) != rfbVersion {
		return refuse("server protocol version %q", v)
	}
	if err := p.flush(); err != nil {
		return err
	}
	n, err := p.u8()
	if err != nil {
		return err
	}
	if n == 0 {
		if err := s.reason(p); err != nil {
			return err
		}
		_ = p.w.Flush()
		return refuse("the desktop refused the connection")
	}
	types, err := p.pass(int(min(n, 32)))
	if err != nil {
		return err
	}
	none := false
	for _, t := range types {
		none = none || t == 1
	}
	if n > 32 || !none {
		return refuse("the desktop does not offer security type None")
	}
	if err := p.flush(); err != nil {
		return err
	}
	res, err := p.u32()
	if err != nil {
		return err
	}
	if res != 0 {
		if err := s.reason(p); err != nil {
			return err
		}
		_ = p.w.Flush()
		return refuse("the desktop failed the security handshake")
	}
	if err := p.flush(); err != nil {
		return err
	}
	init, err := p.pass(20)
	if err != nil {
		return err
	}
	s.w, s.h = int(binary.BigEndian.Uint16(init)), int(binary.BigEndian.Uint16(init[2:]))
	if !pixelFormatOK(init[4:]) {
		return refuse("the desktop's pixel format is not 32-bit true colour")
	}
	if s.w > maxFramebuffer || s.h > maxFramebuffer {
		return refuse("framebuffer %dx%d", s.w, s.h)
	}
	s.fb.set(s.w, s.h)
	nameLen, err := p.u32()
	if err != nil {
		return err
	}
	if nameLen > maxNameBytes {
		return refuse("desktop name of %d bytes", nameLen)
	}
	if err := p.copy(int64(nameLen)); err != nil {
		return err
	}
	for {
		if err := p.flush(); err != nil {
			return err
		}
		if err := s.message(p); err != nil {
			return err
		}
	}
}

func (s *serverCheck) reason(p *pipe) error {
	n, err := p.u32()
	if err != nil {
		return err
	}
	if n > maxReasonBytes {
		return refuse("reason of %d bytes", n)
	}
	return p.copy(int64(n))
}

func (s *serverCheck) message(p *pipe) error {
	t, err := p.u8()
	if err != nil {
		return err
	}
	switch t {
	case msgFramebufferUpdate:
		b, err := p.pass(3)
		if err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint16(b[1:]))
		for range n {
			last, err := s.rect(p)
			if err != nil {
				return err
			}
			if last {
				return nil
			}
		}
		return nil
	case msgBell, msgEndOfContinuous:
		return nil
	case msgServerCutText:
		b, err := p.pass(7)
		if err != nil {
			return err
		}
		n, err := cutLength(binary.BigEndian.Uint32(b[3:]))
		if err != nil {
			return err
		}
		return p.copy(n)
	case msgServerFence:
		b, err := p.pass(8)
		if err != nil {
			return err
		}
		if b[7] > maxFenceData {
			return refuse("fence payload of %d bytes", b[7])
		}
		return p.copy(int64(b[7]))
	}
	return refuse("server message type %d is not allowed", t)
}

// rect checks one rectangle of a FramebufferUpdate and reports whether
// it was LastRect.
func (s *serverCheck) rect(p *pipe) (bool, error) {
	b, err := p.pass(12)
	if err != nil {
		return false, err
	}
	x, y := int(binary.BigEndian.Uint16(b)), int(binary.BigEndian.Uint16(b[2:]))
	w, h := int(binary.BigEndian.Uint16(b[4:])), int(binary.BigEndian.Uint16(b[6:]))
	enc := int32(binary.BigEndian.Uint32(b[8:]))
	inside := func() error {
		if x+w > s.w || y+h > s.h {
			return refuse("rectangle %dx%d+%d+%d outside the %dx%d framebuffer", w, h, x, y, s.w, s.h)
		}
		return nil
	}
	pixels := int64(w) * int64(h)
	switch enc {
	case encRaw:
		if err := inside(); err != nil {
			return false, err
		}
		return false, p.copy(pixels * 4)
	case encCopyRect:
		if err := inside(); err != nil {
			return false, err
		}
		_, err := p.pass(4)
		return false, err
	case encRRE:
		if err := inside(); err != nil {
			return false, err
		}
		n, err := p.u32()
		if err != nil {
			return false, err
		}
		if int64(n) > pixels {
			return false, refuse("RRE with %d subrectangles for %d pixels", n, pixels)
		}
		return false, p.copy(4 + int64(n)*12)
	case encHextile:
		if err := inside(); err != nil {
			return false, err
		}
		return false, hextile(p, w, h)
	case encZlib, encZRLE:
		if err := inside(); err != nil {
			return false, err
		}
		n, err := p.u32()
		if err != nil {
			return false, err
		}
		if int64(n) > 2*pixels*4+1<<20 {
			return false, refuse("compressed rectangle of %d bytes for %d pixels", n, pixels)
		}
		return false, p.copy(int64(n))
	case encDesktopSize:
		return false, s.resize(w, h)
	case encLastRect:
		return true, nil
	case encQEMUExtendedKey, encExtendedMouseButtons:
		return false, nil
	case encQEMULED:
		_, err := p.pass(1)
		return false, err
	case encDesktopName:
		n, err := p.u32()
		if err != nil {
			return false, err
		}
		if n > maxNameBytes {
			return false, refuse("desktop name of %d bytes", n)
		}
		return false, p.copy(int64(n))
	case encExtendedDesktopSize:
		hdr, err := p.pass(4)
		if err != nil {
			return false, err
		}
		if err := p.copy(int64(hdr[0]) * 16); err != nil {
			return false, err
		}
		return false, s.resize(w, h)
	}
	return false, refuse("server encoding %d is not allowed", enc)
}

func (s *serverCheck) resize(w, h int) error {
	if w > maxFramebuffer || h > maxFramebuffer {
		return refuse("framebuffer %dx%d", w, h)
	}
	s.w, s.h = w, h
	s.fb.set(w, h)
	return nil
}

// hextile walks the 16x16 tiles of a Hextile rectangle at 32 bpp.
func hextile(p *pipe, w, h int) error {
	for ty := 0; ty < h; ty += 16 {
		th := min(16, h-ty)
		for tx := 0; tx < w; tx += 16 {
			tw := min(16, w-tx)
			sub, err := p.u8()
			if err != nil {
				return err
			}
			if sub > 31 {
				return refuse("hextile subencoding %d", sub)
			}
			if sub&1 != 0 {
				if err := p.copy(int64(tw * th * 4)); err != nil {
					return err
				}
				continue
			}
			var n int64
			if sub&2 != 0 {
				n += 4
			}
			if sub&4 != 0 {
				n += 4
			}
			if err := p.copy(n); err != nil {
				return err
			}
			if sub&8 == 0 {
				continue
			}
			count, err := p.u8()
			if err != nil {
				return err
			}
			size := int64(2)
			if sub&16 != 0 {
				size = 6
			}
			if err := p.copy(int64(count) * size); err != nil {
				return err
			}
		}
	}
	return nil
}

// rfb33 is the version an RFB server sends when it refuses a client
// before the version negotiation, TigerVNC's blacklist for example.
const rfb33 = "RFB 003.003\n"

// refusal33 reads what follows an RFB 3.3 version from a server: a
// 32-bit security type, and for type 0 (failure) a reason string. It
// returns an error stating the reason, or that the server speaks only
// RFB 3.3.
func refusal33(r io.Reader) error {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return errors.New("the desktop answered with RFB 3.3 and closed the connection")
	}
	if binary.BigEndian.Uint32(b[:]) != 0 {
		return errors.New("the desktop speaks only RFB 3.3, which is not supported")
	}
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return errors.New("the desktop refused the connection")
	}
	n := min(binary.BigEndian.Uint32(b[:]), 1024)
	reason := make([]byte, n)
	n2, _ := io.ReadFull(r, reason)
	return fmt.Errorf("the desktop refused the connection: %s", sanitizeReason(reason[:n2]))
}

// sanitizeReason keeps printable ASCII of a server's reason string.
func sanitizeReason(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return "no reason given"
	}
	return string(out)
}
