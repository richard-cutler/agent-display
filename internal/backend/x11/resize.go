package x11

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// RFB encodings and messages used by ResizeVNC.
const (
	encRaw                 = 0
	encDesktopSize         = -223
	encExtendedDesktopSize = -308

	msgFramebufferUpdate = 0
	msgSetColourMap      = 1
	msgBell              = 2
	msgServerCutText     = 3

	msgSetEncodings   = 2
	msgUpdateRequest  = 3
	msgSetDesktopSize = 251
)

// MaxResize is the largest side ResizeVNC asks for.
const MaxResize = 8192

// screenLayout is one screen of an ExtendedDesktopSize layout.
type screenLayout struct {
	id    uint32
	flags uint32
}

// ResizeVNC resizes the desktop behind an RFB connection the way a
// viewer does: it completes the handshake (security None, shared),
// learns the screen layout through the ExtendedDesktopSize
// pseudo-encoding and sends SetDesktopSize with one screen of w by h. It
// returns when the server confirms or refuses. c is used for this alone;
// the caller closes it.
func ResizeVNC(ctx context.Context, c net.Conn, w, h int) error {
	if w < 1 || h < 1 || w > MaxResize || h > MaxResize {
		return fmt.Errorf("size %dx%d is outside 1x1 to %dx%d", w, h, MaxResize, MaxResize)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Now()) })
	defer stop()
	r := bufio.NewReader(c)
	fbw, fbh, bpp, err := rfbHandshake(r, c)
	if err != nil {
		return err
	}
	if fbw == w && fbh == h {
		return nil
	}
	enc := []byte{msgSetEncodings, 0, 0, 2}
	enc = binary.BigEndian.AppendUint32(enc, encoding(encExtendedDesktopSize))
	enc = binary.BigEndian.AppendUint32(enc, encoding(encDesktopSize))
	if _, err := c.Write(enc); err != nil {
		return err
	}
	layout, err := waitLayout(r, c, bpp, -1)
	if err != nil {
		return err
	}
	msg := []byte{msgSetDesktopSize, 0}
	msg = binary.BigEndian.AppendUint16(msg, uint16(w))
	msg = binary.BigEndian.AppendUint16(msg, uint16(h))
	msg = append(msg, 1, 0)
	msg = binary.BigEndian.AppendUint32(msg, layout.id)
	msg = binary.BigEndian.AppendUint16(msg, 0)
	msg = binary.BigEndian.AppendUint16(msg, 0)
	msg = binary.BigEndian.AppendUint16(msg, uint16(w))
	msg = binary.BigEndian.AppendUint16(msg, uint16(h))
	msg = binary.BigEndian.AppendUint32(msg, layout.flags)
	if _, err := c.Write(msg); err != nil {
		return err
	}
	_, err = waitLayout(r, c, bpp, 1)
	return err
}

// rfbHandshake runs RFB 3.8 with security None and a shared ClientInit,
// and returns the framebuffer size and bytes per pixel from ServerInit.
func rfbHandshake(r *bufio.Reader, w io.Writer) (fbw, fbh, bpp int, err error) {
	var ver [12]byte
	if _, err = io.ReadFull(r, ver[:]); err != nil {
		return
	}
	if string(ver[:8]) != "RFB 003." {
		return 0, 0, 0, fmt.Errorf("not an RFB server (%q)", ver[:])
	}
	if string(ver[:]) == "RFB 003.003\n" {
		// A refusal before negotiation (TigerVNC's blacklist): security
		// type 0 and a reason.
		var st [4]byte
		if _, err = io.ReadFull(r, st[:]); err == nil && binary.BigEndian.Uint32(st[:]) == 0 {
			return 0, 0, 0, fmt.Errorf("RFB server refused: %s", readReason(r))
		}
		return 0, 0, 0, errors.New("RFB server speaks only RFB 3.3")
	}
	if _, err = w.Write([]byte("RFB 003.008\n")); err != nil {
		return
	}
	n, err := r.ReadByte()
	if err != nil {
		return
	}
	if n == 0 {
		return 0, 0, 0, fmt.Errorf("RFB server refused: %s", readReason(r))
	}
	types := make([]byte, n)
	if _, err = io.ReadFull(r, types); err != nil {
		return
	}
	none := false
	for _, t := range types {
		none = none || t == 1
	}
	if !none {
		return 0, 0, 0, errors.New("RFB server does not offer security type None")
	}
	if _, err = w.Write([]byte{1}); err != nil {
		return
	}
	var res [4]byte
	if _, err = io.ReadFull(r, res[:]); err != nil {
		return
	}
	if binary.BigEndian.Uint32(res[:]) != 0 {
		return 0, 0, 0, fmt.Errorf("RFB security failed: %s", readReason(r))
	}
	if _, err = w.Write([]byte{1}); err != nil { // ClientInit, shared
		return
	}
	var si [24]byte
	if _, err = io.ReadFull(r, si[:]); err != nil {
		return
	}
	fbw = int(binary.BigEndian.Uint16(si[0:]))
	fbh = int(binary.BigEndian.Uint16(si[2:]))
	bpp = int(si[4]) / 8
	nameLen := binary.BigEndian.Uint32(si[20:])
	if nameLen > 1<<16 || bpp < 1 {
		return 0, 0, 0, errors.New("bad RFB ServerInit")
	}
	_, err = io.CopyN(io.Discard, r, int64(nameLen))
	return
}

func readReason(r *bufio.Reader) string {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return "(no reason)"
	}
	n := min(binary.BigEndian.Uint32(l[:]), 4096)
	b := make([]byte, n)
	io.ReadFull(r, b)
	return string(b)
}

// waitLayout asks for 1x1 updates until an ExtendedDesktopSize rectangle
// arrives with the given reason (-1 for any) and returns its first
// screen. A non-zero status on a reason-1 reply (the answer to our
// SetDesktopSize) is an error.
func waitLayout(r *bufio.Reader, w io.Writer, bpp int, reason int) (screenLayout, error) {
	// Non-incremental, so the server answers every request at once; a
	// 1x1 region keeps the pixel data to one pixel.
	fbur := []byte{msgUpdateRequest, 0, 0, 0, 0, 0, 0, 1, 0, 1}
	for range 100 {
		if _, err := w.Write(fbur); err != nil {
			return screenLayout{}, err
		}
		for {
			t, err := r.ReadByte()
			if err != nil {
				return screenLayout{}, err
			}
			if t != msgFramebufferUpdate {
				if err := skipMessage(r, t); err != nil {
					return screenLayout{}, err
				}
				continue
			}
			var hdr [3]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return screenLayout{}, err
			}
			var found *screenLayout
			var status, why int
			for range int(binary.BigEndian.Uint16(hdr[1:])) {
				var rh [12]byte
				if _, err := io.ReadFull(r, rh[:]); err != nil {
					return screenLayout{}, err
				}
				x, y := int(binary.BigEndian.Uint16(rh[0:])), int(binary.BigEndian.Uint16(rh[2:]))
				rw, rhh := int(binary.BigEndian.Uint16(rh[4:])), int(binary.BigEndian.Uint16(rh[6:]))
				switch enc := int32(binary.BigEndian.Uint32(rh[8:])); enc {
				case encRaw:
					if _, err := io.CopyN(io.Discard, r, int64(rw)*int64(rhh)*int64(bpp)); err != nil {
						return screenLayout{}, err
					}
				case encDesktopSize:
				case encExtendedDesktopSize:
					var nb [4]byte
					if _, err := io.ReadFull(r, nb[:]); err != nil {
						return screenLayout{}, err
					}
					screens := make([]byte, 16*int(nb[0]))
					if _, err := io.ReadFull(r, screens); err != nil {
						return screenLayout{}, err
					}
					if reason == -1 || x == reason {
						l := screenLayout{}
						if len(screens) >= 16 {
							l.id = binary.BigEndian.Uint32(screens[0:])
							l.flags = binary.BigEndian.Uint32(screens[12:])
						}
						found, status, why = &l, y, x
					}
				default:
					return screenLayout{}, fmt.Errorf("RFB server sent unrequested encoding %d", enc)
				}
			}
			if found != nil {
				if why == 1 && status != 0 {
					return screenLayout{}, fmt.Errorf("the VNC server refused the resize (status %d)", status)
				}
				return *found, nil
			}
			break
		}
	}
	return screenLayout{}, errors.New("the VNC server never reported its screen layout")
}

// skipMessage reads past a server message other than a framebuffer
// update.
func skipMessage(r *bufio.Reader, t byte) error {
	switch t {
	case msgBell:
		return nil
	case msgSetColourMap:
		var h [5]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return err
		}
		_, err := io.CopyN(io.Discard, r, 6*int64(binary.BigEndian.Uint16(h[3:])))
		return err
	case msgServerCutText:
		var h [7]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return err
		}
		n := int32(binary.BigEndian.Uint32(h[3:]))
		if n < 0 {
			n = -n
		}
		if n > 16<<20 {
			return errors.New("RFB cut text too long")
		}
		_, err := io.CopyN(io.Discard, r, int64(n))
		return err
	}
	return fmt.Errorf("RFB server sent unknown message type %d", t)
}

// encoding is an RFB encoding number as its wire value.
func encoding(e int32) uint32 { return uint32(e) }
