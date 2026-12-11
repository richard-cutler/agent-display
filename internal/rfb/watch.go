package rfb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"time"
)

// The watcher is an RFB client that keeps a copy of the framebuffer and
// asks for incremental updates, for `wait --settle` and `wait --change`.
// It advertises the Cursor and VMware cursor position pseudo-encodings,
// which ask the server to send the pointer apart from the framebuffer.
// Xtigervnc 1.15 still draws the pointer into the framebuffer whenever
// it is not where this client's own last pointer event put it
// (VNCSConnectionST::needRenderedCursor), which for a client that sends
// no input is whenever xdotool or a person moved it. A pointer move is
// therefore a small change (about 200 pixels with the default cursor),
// which `wait`'s --min-pixels threshold absorbs.

// Pseudo-encodings for the pointer: Cursor (RFC 6143 7.8.1) and
// VMwareCursorPosition (rfbproto), a rectangle at the pointer's
// position with no size and no payload.
const (
	encCursor         = -239
	encCursorPosition = 0x574d5666
)

// Screen is a copy of a framebuffer that counts what each write changes.
// It holds pixels as 0x00RRGGBB. Counting is limited to a region, the
// whole screen unless SetRegion narrows it, and a baseline, when set,
// is compared with as pixels are written, so Differs costs nothing.
type Screen struct {
	w, h   int
	pix    []uint32
	region image.Rectangle
	// whole is set until SetRegion narrows the region.
	whole bool
	// base is the baseline the screen is compared with; nil for none.
	base []uint32
	// diff counts the pixels in region that differ from base.
	diff int
}

// NewScreen is a w by h screen of black pixels, counting over all of it.
func NewScreen(w, h int) *Screen {
	return &Screen{w: w, h: h, pix: make([]uint32, w*h), region: image.Rect(0, 0, w, h), whole: true}
}

// Size is the screen's size.
func (s *Screen) Size() (int, int) { return s.w, s.h }

// SetRegion limits counting to r, clipped to the screen. It recounts the
// pixels that differ from the baseline.
func (s *Screen) SetRegion(r image.Rectangle) {
	s.region = r.Intersect(image.Rect(0, 0, s.w, s.h))
	s.whole = false
	s.recount()
}

// Region is the part of the screen that is counted.
func (s *Screen) Region() image.Rectangle { return s.region }

// SetBaseline compares the screen with img from now on. img must have
// the screen's size; its alpha is ignored.
func (s *Screen) SetBaseline(img image.Image) error {
	b := img.Bounds()
	if b.Dx() != s.w || b.Dy() != s.h {
		return fmt.Errorf("the image is %dx%d and the screen %dx%d", b.Dx(), b.Dy(), s.w, s.h)
	}
	base := make([]uint32, s.w*s.h)
	if rgba, ok := img.(*image.RGBA); ok {
		for y := range s.h {
			o := rgba.PixOffset(b.Min.X, b.Min.Y+y)
			for x := range s.w {
				p := rgba.Pix[o+4*x : o+4*x+3]
				base[y*s.w+x] = uint32(p[0])<<16 | uint32(p[1])<<8 | uint32(p[2])
			}
		}
	} else {
		for y := range s.h {
			for x := range s.w {
				r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
				base[y*s.w+x] = (r>>8)<<16 | (g>>8)<<8 | bl>>8
			}
		}
	}
	s.base = base
	s.recount()
	return nil
}

// BaselineCurrent makes the screen as it is now the baseline.
func (s *Screen) BaselineCurrent() {
	s.base = append([]uint32(nil), s.pix...)
	s.diff = 0
}

// Differs is how many pixels in the region differ from the baseline; 0
// without one.
func (s *Screen) Differs() int { return s.diff }

func (s *Screen) recount() {
	s.diff = 0
	if s.base == nil {
		return
	}
	for y := s.region.Min.Y; y < s.region.Max.Y; y++ {
		for x := s.region.Min.X; x < s.region.Max.X; x++ {
			if i := y*s.w + x; s.pix[i] != s.base[i] {
				s.diff++
			}
		}
	}
}

// PutRow writes src to the screen from x, y to the right and returns how
// many of the pixels it wrote inside the region changed. The row must
// fit the screen.
func (s *Screen) PutRow(x, y int, src []uint32) int {
	i := y*s.w + x
	if y < s.region.Min.Y || y >= s.region.Max.Y {
		copy(s.pix[i:i+len(src)], src)
		return 0
	}
	changed := 0
	for k, v := range src {
		old := s.pix[i+k]
		if old == v {
			continue
		}
		s.pix[i+k] = v
		if cx := x + k; cx < s.region.Min.X || cx >= s.region.Max.X {
			continue
		}
		changed++
		if s.base != nil {
			b := s.base[i+k]
			if old == b {
				s.diff++
			} else if v == b {
				s.diff--
			}
		}
	}
	return changed
}

// Put writes a w by h block of pixels, row by row, at x, y and returns
// how many pixels inside the region changed.
func (s *Screen) Put(x, y, w, h int, src []uint32) int {
	changed := 0
	for j := range h {
		changed += s.PutRow(x, y+j, src[j*w:(j+1)*w])
	}
	return changed
}

// Copy copies the w by h block at sx, sy to x, y, as an RFB CopyRect
// does, and returns how many pixels inside the region changed. Both
// blocks must fit the screen.
func (s *Screen) Copy(sx, sy, x, y, w, h int) int {
	block := make([]uint32, w*h)
	for j := range h {
		copy(block[j*w:(j+1)*w], s.pix[(sy+j)*s.w+sx:])
	}
	return s.Put(x, y, w, h, block)
}

// Image returns the screen as an image.
func (s *Screen) Image() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, s.w, s.h))
	for i, v := range s.pix {
		img.Pix[4*i], img.Pix[4*i+1], img.Pix[4*i+2], img.Pix[4*i+3] = byte(v>>16), byte(v>>8), byte(v), 255
	}
	return img
}

// WatchOptions configure Watch.
type WatchOptions struct {
	// MaxScreenWidth and MaxScreenHeight bound the framebuffer the VNC
	// server may announce, as in ShotOptions. 0 means MaxScreen.
	MaxScreenWidth, MaxScreenHeight int
}

// Update is what one FramebufferUpdate did to the screen.
type Update struct {
	// Changed is how many pixels inside the region now differ from what
	// they were before the update.
	Changed int
	// Resized is set when the desktop's size changed. The screen then
	// has the new size, the region is clipped to it and the baseline is
	// dropped.
	Resized bool
}

// Watcher keeps a Screen up to date over one RFB connection.
type Watcher struct {
	c      net.Conn
	r      *bufio.Reader
	lim    shotLimits
	screen *Screen
	row    []byte
	px     []uint32
}

// Watch connects as an RFB client on c and reads the whole framebuffer
// once. The handshake and that first frame must arrive before ctx's
// deadline, or ShotTimeout from now when ctx has none. Afterwards c has
// no deadline: close c to stop a Next that is waiting.
func Watch(ctx context.Context, c net.Conn, o WatchOptions) (*Watcher, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(ShotTimeout)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	w := &Watcher{c: c, r: bufio.NewReaderSize(c, 64<<10), lim: ShotOptions{MaxScreenWidth: o.MaxScreenWidth, MaxScreenHeight: o.MaxScreenHeight}.limits()}
	err := w.start(deadline)
	if err != nil && ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

// Close closes the watcher's connection, which ends a waiting Next.
func (w *Watcher) Close() error { return w.c.Close() }

// Screen is the watcher's copy of the framebuffer. Only the goroutine
// that calls Next may use it while Next can run.
func (w *Watcher) Screen() *Screen { return w.screen }

func (w *Watcher) start(deadline time.Time) error {
	if err := w.c.SetDeadline(deadline); err != nil {
		return err
	}
	r := w.r
	var b [24]byte
	if _, err := io.ReadFull(r, b[:12]); err != nil {
		return err
	}
	if string(b[:12]) == rfb33 {
		return refusal33(r)
	}
	if string(b[:12]) != rfbVersion {
		return fmt.Errorf("server protocol version %q", b[:12])
	}
	if _, err := w.c.Write([]byte(rfbVersion)); err != nil {
		return err
	}
	n, err := r.ReadByte()
	if err != nil {
		return err
	}
	types := make([]byte, n)
	if _, err := io.ReadFull(r, types); err != nil {
		return err
	}
	if !bytes.Contains(types, []byte{1}) {
		return errors.New("the desktop does not offer security type None")
	}
	if _, err := w.c.Write([]byte{1}); err != nil {
		return err
	}
	if _, err := io.ReadFull(r, b[:4]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(b[:4]) != 0 {
		return errors.New("the desktop failed the security handshake")
	}
	// Shared, so the dashboard's viewers stay connected.
	if _, err := w.c.Write([]byte{1}); err != nil {
		return err
	}
	if _, err := io.ReadFull(r, b[:24]); err != nil {
		return err
	}
	fw, fh := int(binary.BigEndian.Uint16(b[:])), int(binary.BigEndian.Uint16(b[2:]))
	if err := w.lim.check(fw, fh); err != nil {
		return err
	}
	nameLen := binary.BigEndian.Uint32(b[20:])
	if nameLen > maxNameBytes {
		return fmt.Errorf("desktop name of %d bytes", nameLen)
	}
	if _, err := r.Discard(int(nameLen)); err != nil {
		return err
	}
	w.screen = NewScreen(fw, fh)
	// Little endian BGRX as in grab.
	encs := []int32{encRaw, encCopyRect, encCursor, encCursorPosition, encDesktopSize, encLastRect}
	setup := []byte{msgSetPixelFormat, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0,
		msgSetEncodings, 0, 0, byte(len(encs))}
	for _, e := range encs {
		setup = binary.BigEndian.AppendUint32(setup, uint32(e))
	}
	if _, err := w.c.Write(setup); err != nil {
		return err
	}
	if err := w.request(false); err != nil {
		return err
	}
	// The first update with pixels is the whole framebuffer. An update
	// with only the cursor's shape or a new size comes before it.
	for range 8 {
		u, pixels, err := w.readUpdate()
		if err != nil {
			return err
		}
		if pixels && !u.Resized {
			return w.c.SetDeadline(time.Time{})
		}
		if err := w.request(false); err != nil {
			return err
		}
	}
	return errors.New("no complete frame after 8 updates")
}

// request asks for the whole framebuffer, incrementally or not.
func (w *Watcher) request(incremental bool) error {
	fw, fh := w.screen.Size()
	m := []byte{msgFBUpdateRequest, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if incremental {
		m[1] = 1
	}
	binary.BigEndian.PutUint16(m[6:], uint16(fw))
	binary.BigEndian.PutUint16(m[8:], uint16(fh))
	_, err := w.c.Write(m)
	return err
}

// Next asks for an incremental update and returns what it changed. The
// server answers when something changed on the screen, so Next can wait
// for a long time; close the connection to stop it. A resize is
// followed by a full frame, which Next reads before it returns.
func (w *Watcher) Next() (Update, error) {
	if err := w.request(true); err != nil {
		return Update{}, err
	}
	u, _, err := w.readUpdate()
	if err != nil || !u.Resized {
		return u, err
	}
	// The pixels after a resize are the new size's; read the whole
	// framebuffer before saying anything about them.
	for range 8 {
		if err := w.request(false); err != nil {
			return u, err
		}
		next, pixels, err := w.readUpdate()
		if err != nil {
			return u, err
		}
		if pixels && !next.Resized {
			return u, nil
		}
	}
	return u, errors.New("no complete frame after a resize")
}

// readUpdate reads server messages up to and including one
// FramebufferUpdate and applies its rectangles. pixels reports whether
// it held Raw or CopyRect rectangles.
func (w *Watcher) readUpdate() (u Update, pixels bool, err error) {
	r := w.r
	var b [12]byte
	for {
		t, err := r.ReadByte()
		if err != nil {
			return u, false, err
		}
		switch t {
		case msgFramebufferUpdate:
		case msgBell, msgEndOfContinuous:
			continue
		case msgServerCutText:
			if _, err := io.ReadFull(r, b[:7]); err != nil {
				return u, false, err
			}
			n, err := cutLength(binary.BigEndian.Uint32(b[3:]))
			if err != nil {
				return u, false, err
			}
			if _, err := r.Discard(int(n)); err != nil {
				return u, false, err
			}
			continue
		case msgServerFence:
			if _, err := io.ReadFull(r, b[:8]); err != nil {
				return u, false, err
			}
			if _, err := r.Discard(int(b[7])); err != nil {
				return u, false, err
			}
			continue
		default:
			return u, false, fmt.Errorf("unexpected server message type %d", t)
		}
		if _, err := io.ReadFull(r, b[:3]); err != nil {
			return u, false, err
		}
		for n := int(binary.BigEndian.Uint16(b[1:])); n > 0; n-- {
			last, px, err := w.rect(&u)
			if err != nil {
				return u, false, err
			}
			pixels = pixels || px
			if last {
				break
			}
		}
		return u, pixels, nil
	}
}

// rect reads one rectangle into the screen. It reports whether it was
// LastRect and whether it held pixels.
func (w *Watcher) rect(u *Update) (last, pixels bool, err error) {
	r := w.r
	var b [12]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return false, false, err
	}
	x, y := int(binary.BigEndian.Uint16(b[:])), int(binary.BigEndian.Uint16(b[2:]))
	rw, rh := int(binary.BigEndian.Uint16(b[4:])), int(binary.BigEndian.Uint16(b[6:]))
	fw, fh := w.screen.Size()
	inside := func() error {
		if x+rw > fw || y+rh > fh {
			return fmt.Errorf("rectangle %dx%d+%d+%d outside the %dx%d framebuffer", rw, rh, x, y, fw, fh)
		}
		return nil
	}
	switch enc := int32(binary.BigEndian.Uint32(b[8:])); enc {
	case encRaw:
		if err := inside(); err != nil {
			return false, false, err
		}
		if cap(w.row) < 4*rw {
			w.row, w.px = make([]byte, 4*rw), make([]uint32, rw)
		}
		row, px := w.row[:4*rw], w.px[:rw]
		for j := range rh {
			if _, err := io.ReadFull(r, row); err != nil {
				return false, false, err
			}
			for i := range px {
				// B, G, R, X.
				px[i] = uint32(row[4*i+2])<<16 | uint32(row[4*i+1])<<8 | uint32(row[4*i])
			}
			u.Changed += w.screen.PutRow(x, y+j, px)
		}
		return false, true, nil
	case encCopyRect:
		if err := inside(); err != nil {
			return false, false, err
		}
		if _, err := io.ReadFull(r, b[:4]); err != nil {
			return false, false, err
		}
		sx, sy := int(binary.BigEndian.Uint16(b[:])), int(binary.BigEndian.Uint16(b[2:]))
		if sx+rw > fw || sy+rh > fh {
			return false, false, fmt.Errorf("CopyRect source %dx%d+%d+%d outside the %dx%d framebuffer", rw, rh, sx, sy, fw, fh)
		}
		u.Changed += w.screen.Copy(sx, sy, x, y, rw, rh)
		return false, true, nil
	case encCursor:
		// The pointer's shape: w*h pixels and a bitmask of
		// ceil(w/8)*h bytes, which the watcher has no use for.
		if rw > maxFramebuffer || rh > maxFramebuffer {
			return false, false, fmt.Errorf("cursor of %dx%d", rw, rh)
		}
		n := int64(rw)*int64(rh)*4 + int64((rw+7)/8)*int64(rh)
		_, err := io.CopyN(io.Discard, r, n)
		return false, false, err
	case encCursorPosition:
		return false, false, nil
	case encDesktopSize:
		if err := w.lim.check(rw, rh); err != nil {
			return false, false, err
		}
		old := w.screen
		w.screen = NewScreen(rw, rh)
		if !old.whole {
			w.screen.SetRegion(old.region)
		}
		u.Resized = true
		return false, false, nil
	case encLastRect:
		return true, false, nil
	default:
		return false, false, fmt.Errorf("unexpected encoding %d", enc)
	}
}
