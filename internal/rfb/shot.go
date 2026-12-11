package rfb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"time"
)

// Screenshot limits.
const (
	ShotTimeout  = 5 * time.Second
	MaxShotBytes = 4 << 20
	// maxShots is how many screenshots the dashboard reads and encodes at
	// once.
	maxShots = 2
)

// shotLimits bound what one screenshot may cost: the largest framebuffer
// the server may announce, and the bytes it may send in all. Programs on
// the desktop are untrusted, so a misbehaving server must not make the
// reader allocate or read without end.
type shotLimits struct {
	maxW, maxH int
	budget     int64
}

// limitsFor allows a framebuffer up to w by h, and the bytes of two full
// Raw frames plus 1 MiB of other messages.
func limitsFor(w, h int) shotLimits {
	return shotLimits{maxW: w, maxH: h, budget: 2*4*int64(w)*int64(h) + 1<<20}
}

func (l shotLimits) check(w, h int) error {
	if w < 1 || h < 1 || w > l.maxW || h > l.maxH || w > maxFramebuffer || h > maxFramebuffer {
		return fmt.Errorf("framebuffer %dx%d is outside 1x1 to %dx%d", w, h, l.maxW, l.maxH)
	}
	return nil
}

// errBudget means the server sent more than a screenshot may read.
var errBudget = errors.New("the desktop sent more than a screenshot may read")

type budgetReader struct {
	r    io.Reader
	left int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errBudget
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}

// grab reads one full frame from a VNC server as an RFB client: shared,
// 32 bpp true colour, Raw and DesktopSize only, one non-incremental
// update of the whole framebuffer, within lim. With settle > 0 it waits
// that long after the first full frame and returns a second one, for VNC
// servers (wayvnc) whose first frame on a new connection is stale; Xvnc
// needs 0.
func grab(c net.Conn, deadline time.Time, lim shotLimits, settle time.Duration) (*image.RGBA, error) {
	if err := c.SetDeadline(deadline); err != nil {
		return nil, err
	}
	r := bufio.NewReaderSize(&budgetReader{r: c, left: lim.budget}, 64<<10)
	var b [24]byte
	if _, err := io.ReadFull(r, b[:12]); err != nil {
		return nil, err
	}
	if string(b[:12]) == rfb33 {
		return nil, refusal33(r)
	}
	if string(b[:12]) != rfbVersion {
		return nil, fmt.Errorf("server protocol version %q", b[:12])
	}
	if _, err := c.Write([]byte(rfbVersion)); err != nil {
		return nil, err
	}
	n, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	types := make([]byte, n)
	if _, err := io.ReadFull(r, types); err != nil {
		return nil, err
	}
	if !bytes.Contains(types, []byte{1}) {
		return nil, errors.New("the desktop does not offer security type None")
	}
	if _, err := c.Write([]byte{1}); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(r, b[:4]); err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint32(b[:4]) != 0 {
		return nil, errors.New("the desktop failed the security handshake")
	}
	if _, err := c.Write([]byte{1}); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(r, b[:24]); err != nil {
		return nil, err
	}
	w, h := int(binary.BigEndian.Uint16(b[:])), int(binary.BigEndian.Uint16(b[2:]))
	if err := lim.check(w, h); err != nil {
		return nil, err
	}
	nameLen := binary.BigEndian.Uint32(b[20:])
	if nameLen > maxNameBytes {
		return nil, fmt.Errorf("desktop name of %d bytes", nameLen)
	}
	if _, err := r.Discard(int(nameLen)); err != nil {
		return nil, err
	}
	// Little endian BGRX: red in bits 16-23, green 8-15, blue 0-7.
	setup := []byte{msgSetPixelFormat, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0,
		msgSetEncodings, 0, 0, 2, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0x21}
	if _, err := c.Write(setup); err != nil {
		return nil, err
	}
	request := func() error {
		m := []byte{msgFBUpdateRequest, 0, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint16(m[6:], uint16(w))
		binary.BigEndian.PutUint16(m[8:], uint16(h))
		_, err := c.Write(m)
		return err
	}
	if err := request(); err != nil {
		return nil, err
	}
	settled := settle <= 0
	for range 8 {
		img, resized, err := readUpdate(r, &w, &h, lim)
		if err != nil {
			return nil, err
		}
		if img != nil && !resized && settled {
			return img, nil
		}
		if img != nil && !resized {
			// wayvnc captures the compositor only while a client is
			// connected, so the first frame a new connection gets is the
			// one it kept from the last client. Ask again once it has
			// captured.
			settled = true
			time.Sleep(min(settle, time.Until(deadline)))
		}
		if err := request(); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("no complete frame after 8 updates")
}

// readUpdate reads server messages up to and including one
// FramebufferUpdate, drawing its Raw rectangles. The image is allocated
// with the first Raw rectangle, so updates without pixels cost nothing;
// it is nil when the update had none.
func readUpdate(r *bufio.Reader, w, h *int, lim shotLimits) (img *image.RGBA, resized bool, err error) {
	var b [12]byte
	for {
		t, err := r.ReadByte()
		if err != nil {
			return nil, false, err
		}
		switch t {
		case msgFramebufferUpdate:
		case msgBell, msgEndOfContinuous:
			continue
		case msgServerCutText:
			if _, err := io.ReadFull(r, b[:7]); err != nil {
				return nil, false, err
			}
			n, err := cutLength(binary.BigEndian.Uint32(b[3:]))
			if err != nil {
				return nil, false, err
			}
			if _, err := r.Discard(int(n)); err != nil {
				return nil, false, err
			}
			continue
		case msgServerFence:
			if _, err := io.ReadFull(r, b[:8]); err != nil {
				return nil, false, err
			}
			if _, err := r.Discard(int(b[7])); err != nil {
				return nil, false, err
			}
			continue
		default:
			return nil, false, fmt.Errorf("unexpected server message type %d", t)
		}
		if _, err := io.ReadFull(r, b[:3]); err != nil {
			return nil, false, err
		}
		if err := lim.check(*w, *h); err != nil {
			return nil, false, err
		}
		var row []byte
		for n := int(binary.BigEndian.Uint16(b[1:])); n > 0; n-- {
			if _, err := io.ReadFull(r, b[:12]); err != nil {
				return nil, false, err
			}
			x, y := int(binary.BigEndian.Uint16(b[:])), int(binary.BigEndian.Uint16(b[2:]))
			rw, rh := int(binary.BigEndian.Uint16(b[4:])), int(binary.BigEndian.Uint16(b[6:]))
			switch enc := int32(binary.BigEndian.Uint32(b[8:])); enc {
			case encRaw:
				if x+rw > *w || y+rh > *h {
					return nil, false, errors.New("rectangle outside the framebuffer")
				}
				if img == nil {
					img = image.NewRGBA(image.Rect(0, 0, *w, *h))
				}
				if cap(row) < 4*rw {
					row = make([]byte, 4*rw)
				}
				for j := range rh {
					row = row[:4*rw]
					if _, err := io.ReadFull(r, row); err != nil {
						return nil, false, err
					}
					o := img.PixOffset(x, y+j)
					for i := range rw {
						px := row[4*i : 4*i+4]
						img.Pix[o+4*i], img.Pix[o+4*i+1], img.Pix[o+4*i+2], img.Pix[o+4*i+3] = px[2], px[1], px[0], 255
					}
				}
			case encDesktopSize:
				if err := lim.check(rw, rh); err != nil {
					return nil, false, err
				}
				*w, *h, resized = rw, rh, true
				// Pixels drawn so far were for the old size.
				img = nil
			case encLastRect:
				n = 1
			default:
				return nil, false, fmt.Errorf("unexpected encoding %d", enc)
			}
		}
		return img, resized, nil
	}
}

// scale shrinks img to w by h with a box filter.
func scale(img *image.RGBA, w, h int) *image.RGBA {
	src := img.Bounds()
	sw, sh := src.Dx(), src.Dy()
	if w >= sw && h >= sh {
		return img
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
		for x := range w {
			x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
			var sum [4]int
			for sy := y0; sy < y1; sy++ {
				o := img.PixOffset(x0, sy)
				for sx := x0; sx < x1; sx++ {
					for k := range 4 {
						sum[k] += int(img.Pix[o+k])
					}
					o += 4
				}
			}
			n := (y1 - y0) * (x1 - x0)
			o := out.PixOffset(x, y)
			for k := range 4 {
				out.Pix[o+k] = uint8(sum[k] / n)
			}
		}
	}
	return out
}

// encodePNG scales img down to maxWidth (0 keeps it) and encodes it at
// BestSpeed, shrinking further until it fits maxBytes (MaxShotBytes when
// 0). It gives up when ctx ends before an attempt.
func encodePNG(ctx context.Context, img *image.RGBA, maxWidth int, maxBytes int) ([]byte, int, int, error) {
	if maxBytes <= 0 {
		maxBytes = MaxShotBytes
	}
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if maxWidth > 0 && w > maxWidth {
		h, w = max(1, h*maxWidth/w), maxWidth
	}
	for range 6 {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		var buf bytes.Buffer
		if err := enc.Encode(&buf, scale(img, w, h)); err != nil {
			return nil, 0, 0, err
		}
		if buf.Len() <= maxBytes {
			return buf.Bytes(), w, h, nil
		}
		w, h = max(1, w*3/4), max(1, h*3/4)
	}
	return nil, 0, 0, errors.New("screenshot too large")
}
