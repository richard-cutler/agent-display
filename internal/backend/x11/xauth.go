package x11

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
)

// The Xauthority file and the small part of the X11 protocol the backend
// speaks itself: the connection setup, for the screen size, and
// GetSelectionOwner, to see whether a window manager is running. Both
// run inside the session process, so they work without any X client
// program.

const cookieProto = "MIT-MAGIC-COOKIE-1"

// xauthEntry is one entry of the binary Xauthority format: family, then
// address, display number, protocol name and data, each a big-endian
// uint16 length and bytes.
func xauthEntry(display int, cookie []byte) []byte {
	var b []byte
	field := func(s []byte) {
		b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
		b = append(b, s...)
	}
	b = binary.BigEndian.AppendUint16(b, 0xffff) // FamilyWild: any host address
	field(nil)
	field([]byte(strconv.Itoa(display)))
	field([]byte(cookieProto))
	field(cookie)
	return b
}

// WriteXauthority writes the cookie for display as the only entry of
// path, mode 0600, without following a link. The Docker backend uses it
// for the host's copy of a container display's cookie.
func WriteXauthority(path string, display int, cookie []byte) error {
	return writeXauthority(path, display, cookie)
}

func writeXauthority(path string, display int, cookie []byte) error {
	f, err := paths.CreatePrivate(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(xauthEntry(display, cookie)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// querySize connects to the X server at sock with the cookie and returns
// the first screen's size from the connection setup reply.
func querySize(ctx context.Context, sock string, cookie []byte) (int, int, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return 0, 0, err
	}
	defer c.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	return xSetup(c, cookie)
}

// xSetup runs the X11 connection setup on c (little-endian, protocol
// 11.0, MIT-MAGIC-COOKIE-1) and reads the first screen's width and
// height in pixels.
func xSetup(c io.ReadWriter, cookie []byte) (int, int, error) {
	pad := func(n int) int { return (4 - n%4) % 4 }
	req := []byte{'l', 0}
	req = binary.LittleEndian.AppendUint16(req, 11)
	req = binary.LittleEndian.AppendUint16(req, 0)
	req = binary.LittleEndian.AppendUint16(req, uint16(len(cookieProto)))
	req = binary.LittleEndian.AppendUint16(req, uint16(len(cookie)))
	req = append(req, 0, 0)
	req = append(req, cookieProto...)
	req = append(req, make([]byte, pad(len(cookieProto)))...)
	req = append(req, cookie...)
	req = append(req, make([]byte, pad(len(cookie)))...)
	if _, err := c.Write(req); err != nil {
		return 0, 0, err
	}
	var hdr [8]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return 0, 0, fmt.Errorf("X setup: %w", err)
	}
	n := int(binary.LittleEndian.Uint16(hdr[6:])) * 4
	if n > 1<<20 {
		return 0, 0, errors.New("X setup reply too long")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return 0, 0, fmt.Errorf("X setup: %w", err)
	}
	if hdr[0] != 1 {
		reason := body
		if hdr[0] == 0 && int(hdr[1]) <= len(body) {
			reason = body[:hdr[1]]
		}
		return 0, 0, fmt.Errorf("X server refused the connection: %q", reason)
	}
	if len(body) < 32 {
		return 0, 0, errors.New("X setup reply too short")
	}
	vendor := int(binary.LittleEndian.Uint16(body[16:]))
	screens, formats := int(body[20]), int(body[21])
	off := 32 + vendor + pad(vendor) + 8*formats
	if screens < 1 || off+24 > len(body) {
		return 0, 0, errors.New("X setup reply has no screen")
	}
	w := int(binary.LittleEndian.Uint16(body[off+20:]))
	h := int(binary.LittleEndian.Uint16(body[off+22:]))
	return w, h, nil
}

// wmRunning reports whether a window manager owns the WM_S0 selection
// (ICCCM 2.8) on the X server at sock.
func wmRunning(ctx context.Context, sock string, cookie []byte) (bool, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return false, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := xSetup(c, cookie); err != nil {
		return false, err
	}
	return selectionOwned(c, "WM_S0")
}

// selectionOwned sends InternAtom and GetSelectionOwner on an X
// connection after setup and reports whether the selection has an owner.
func selectionOwned(c io.ReadWriter, name string) (bool, error) {
	p := (4 - len(name)%4) % 4
	req := []byte{16, 0}
	req = binary.LittleEndian.AppendUint16(req, uint16(2+(len(name)+p)/4))
	req = binary.LittleEndian.AppendUint16(req, uint16(len(name)))
	req = append(req, 0, 0)
	req = append(req, name...)
	req = append(req, make([]byte, p)...)
	if _, err := c.Write(req); err != nil {
		return false, err
	}
	atom, err := xReply32(c)
	if err != nil {
		return false, err
	}
	req = []byte{23, 0, 2, 0}
	req = binary.LittleEndian.AppendUint32(req, atom)
	if _, err := c.Write(req); err != nil {
		return false, err
	}
	owner, err := xReply32(c)
	return owner != 0, err
}

// xReply32 reads one 32-byte X reply and returns its first value field.
func xReply32(r io.Reader) (uint32, error) {
	var b [32]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	if b[0] != 1 {
		return 0, fmt.Errorf("X error %d", b[1])
	}
	if extra := binary.LittleEndian.Uint32(b[4:]); extra > 0 {
		if _, err := io.CopyN(io.Discard, r, int64(extra)*4); err != nil {
			return 0, err
		}
	}
	return binary.LittleEndian.Uint32(b[8:]), nil
}
