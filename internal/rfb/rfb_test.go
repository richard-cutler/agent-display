package rfb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// msg builds a message from bytes and big-endian integers.
func msg(parts ...any) []byte {
	var b []byte
	for _, p := range parts {
		switch v := p.(type) {
		case byte:
			b = append(b, v)
		case int:
			b = append(b, byte(v))
		case uint16:
			b = binary.BigEndian.AppendUint16(b, v)
		case int32:
			b = binary.BigEndian.AppendUint32(b, uint32(v))
		case uint32:
			b = binary.BigEndian.AppendUint32(b, v)
		case []byte:
			b = append(b, v...)
		case string:
			b = append(b, v...)
		default:
			panic("msg: unsupported part")
		}
	}
	return b
}

var clientHello = msg(rfbVersion, 1, 0)

// clientOut is what the filter forwards for the handshake: the version,
// security None and a shared ClientInit.
var clientHelloOut = msg(rfbVersion, 1, 1)

func filterClient(t *testing.T, viewOnly bool, in ...[]byte) ([]byte, int, error) {
	t.Helper()
	inputs := 0
	f := &clientFilter{viewOnly: viewOnly, maxW: 3840, maxH: 2160, input: func() { inputs++ }}
	var out bytes.Buffer
	err := f.run(bytes.NewReader(bytes.Join(in, nil)), &out)
	return out.Bytes(), inputs, err
}

func wantProtocolError(t *testing.T, name string, err error) {
	t.Helper()
	if _, ok := errors.AsType[*ProtocolError](err); !ok {
		t.Errorf("%s: %v, want a protocol error", name, err)
	}
}

func wantEOF(t *testing.T, name string, err error) {
	t.Helper()
	if !errors.Is(err, io.EOF) {
		t.Errorf("%s: %v, want the end of the input", name, err)
	}
}

var pf32 = msg(32, 24, 0, 1, uint16(255), uint16(255), uint16(255), 16, 8, 0, 0, 0, 0)

func TestClientHandshake(t *testing.T) {
	out, _, err := filterClient(t, false, clientHello)
	wantEOF(t, "hello", err)
	if !bytes.Equal(out, clientHelloOut) {
		t.Errorf("handshake out %q, want %q (shared forced on)", out, clientHelloOut)
	}
	_, _, err = filterClient(t, false, msg("RFB 003.003\n", 1, 0))
	wantProtocolError(t, "version 3.3", err)
	_, _, err = filterClient(t, false, msg(rfbVersion, 2, 0))
	wantProtocolError(t, "VNC authentication", err)
	_, _, err = filterClient(t, false, msg(rfbVersion, 19, 0))
	wantProtocolError(t, "VeNCrypt", err)
}

func setEncodings(encs ...int32) []byte {
	b := msg(msgSetEncodings, 0, uint16(len(encs)))
	for _, e := range encs {
		b = binary.BigEndian.AppendUint32(b, uint32(e))
	}
	return b
}

func TestSetEncodingsFiltered(t *testing.T) {
	const (
		tight, tightPNG, jpegQ5, h264 = 7, -260, -27, 50
		cursor, xcursor, cursorAlpha  = -239, -240, -314
		vmwareCursor                  = 0x574d5664
		xvp                           = -309
		qualityHigh                   = -23
	)
	in := setEncodings(tight, encRaw, jpegQ5, cursor, encZRLE, encExtendedClipboard, h264, -250, tightPNG,
		vmwareCursor, xvp, xcursor, cursorAlpha, encCopyRect, encHextile, qualityHigh, encDesktopSize, encExtendedMouseButtons)
	out, _, err := filterClient(t, false, clientHello, in)
	wantEOF(t, "set encodings", err)
	want := msg(clientHelloOut, setEncodings(encRaw, encZRLE, encExtendedClipboard, -250, encCopyRect, encHextile,
		encDesktopSize, encExtendedMouseButtons))
	if !bytes.Equal(out, want) {
		t.Errorf("filtered\n got %x\nwant %x", out, want)
	}
	for _, e := range []int32{tight, tightPNG, jpegQ5, h264, cursor, xcursor, cursorAlpha, vmwareCursor, xvp, qualityHigh, 21, -32} {
		if allowedEncoding(e) {
			t.Errorf("encoding %d is allowed", e)
		}
	}
	_, _, err = filterClient(t, false, clientHello, msg(msgSetEncodings, 0, uint16(maxEncodings+1)))
	wantProtocolError(t, "too many encodings", err)
}

func TestViewOnlyDropsInput(t *testing.T) {
	fbur := msg(msgFBUpdateRequest, 1, uint16(0), uint16(0), uint16(100), uint16(100))
	ext := setEncodings(encExtendedDesktopSize)
	in := [][]byte{
		msg(clientHello, ext),
		msg(msgKeyEvent, 1, uint16(0), uint32(0x61)),
		msg(msgPointerEvent, 1, uint16(10), uint16(20)),
		msg(msgPointerEvent, 0x81, uint16(10), uint16(20), 2), // extended buttons
		msg(msgClientCutText, 0, 0, 0, int32(5), "hello"),
		msg(msgClientCutText, 0, 0, 0, int32(-4), "abcd"), // extended clipboard
		msg(msgSetDesktopSize, 0, uint16(800), uint16(600), 1, 0, make([]byte, 16)),
		msg(msgQEMU, qemuExtendedKeyEvent, uint16(1), uint32(0x61), uint32(30)),
		fbur,
	}
	out, inputs, err := filterClient(t, true, in...)
	wantEOF(t, "view-only", err)
	if want := msg(clientHelloOut, ext, fbur); !bytes.Equal(out, want) {
		t.Errorf("view-only passed\n got %x\nwant %x", out, want)
	}
	if inputs != 0 {
		t.Errorf("view-only reported %d inputs", inputs)
	}

	// The same stream interactive passes all of it, except the extended
	// pointer's extra byte.
	out, inputs, err = filterClient(t, false, in...)
	wantEOF(t, "interactive", err)
	want := msg(clientHelloOut, ext, in[1], in[2], msg(msgPointerEvent, 1, uint16(10), uint16(20)), in[4], in[5], in[6], in[7], fbur)
	if !bytes.Equal(out, want) {
		t.Errorf("interactive passed\n got %x\nwant %x", out, want)
	}
	if inputs != 4 {
		t.Errorf("interactive reported %d inputs, want 4 (key, two pointers, QEMU key)", inputs)
	}
}

// While the person is not interacting, a hover is dropped and not
// counted; a press, a wheel step and a key pass and count, and so does
// every pointer event while a button is down, so a release always
// reaches the server.
func TestHoverDroppedUntilInteracting(t *testing.T) {
	ptr := func(mask byte, x int) []byte { return msg(msgPointerEvent, mask, uint16(x), uint16(x)) }
	key := msg(msgKeyEvent, 1, uint16(0), uint32(0x61))
	cases := []struct {
		name        string
		interacting bool
		in          [][]byte
		want        [][]byte
		inputs      int
	}{
		{"hover while idle", false, [][]byte{ptr(0, 1), msg(ptr(0x80, 2), 2), ptr(0, 3)}, nil, 0},
		{"hover while interacting", true, [][]byte{ptr(0, 1), ptr(0, 2)}, [][]byte{ptr(0, 1), ptr(0, 2)}, 2},
		{"click while idle", false, [][]byte{ptr(0, 1), ptr(1, 2), ptr(1, 3), ptr(0, 4), ptr(0, 5)},
			[][]byte{ptr(1, 2), ptr(1, 3), ptr(0, 4)}, 3},
		{"wheel while idle", false, [][]byte{ptr(1<<4, 1), ptr(0, 1), ptr(0, 2)}, [][]byte{ptr(1<<4, 1), ptr(0, 1)}, 2},
		{"key while idle", false, [][]byte{key, ptr(0, 1)}, [][]byte{key}, 1},
	}
	for _, c := range cases {
		inputs := 0
		f := &clientFilter{maxW: 3840, maxH: 2160, input: func() { inputs++ }, interacting: func() bool { return c.interacting }}
		var out bytes.Buffer
		err := f.run(bytes.NewReader(msg(clientHello, bytes.Join(c.in, nil))), &out)
		wantEOF(t, c.name, err)
		if want := msg(clientHelloOut, bytes.Join(c.want, nil)); !bytes.Equal(out.Bytes(), want) {
			t.Errorf("%s: passed\n got %x\nwant %x", c.name, out.Bytes(), want)
		}
		if inputs != c.inputs {
			t.Errorf("%s: %d inputs, want %d", c.name, inputs, c.inputs)
		}
	}

	// Interaction that starts mid-stream lets hovers through from then on,
	// and ending it stops them again.
	on := false
	inputs := 0
	f := &clientFilter{maxW: 3840, maxH: 2160, input: func() { inputs++; on = true }, interacting: func() bool { return on }}
	var out bytes.Buffer
	in := msg(clientHello, ptr(0, 1), ptr(1, 2), ptr(0, 2), ptr(0, 3))
	wantEOF(t, "start", f.run(bytes.NewReader(in), &out))
	if want := msg(clientHelloOut, ptr(1, 2), ptr(0, 2), ptr(0, 3)); !bytes.Equal(out.Bytes(), want) || inputs != 3 {
		t.Errorf("after a click: passed %x (%d inputs), want %x", out.Bytes(), inputs, want)
	}
	on = false
	out.Reset()
	p := newPipe(bytes.NewReader(ptr(0, 4)), &out)
	if err := f.message(p); err != nil {
		t.Fatal(err)
	}
	if err := p.flush(); err != nil || out.Len() != 0 || inputs != 3 {
		t.Errorf("hover after idle passed %x (%d inputs)", out.Bytes(), inputs)
	}
}

// An extended pointer event's extra byte must never reach the server as
// the start of a message, whatever the server negotiated.
func TestExtendedPointerCantSmuggle(t *testing.T) {
	// The extra byte is 2 (SetEncodings); a filter that forwarded it
	// would let the following bytes through as an unfiltered
	// SetEncodings with Tight.
	fbur := msg(msgFBUpdateRequest, 0, uint16(0), uint16(0), uint16(1), uint16(1))
	in := msg(clientHello, msg(msgPointerEvent, 0x80, uint16(1), uint16(1), msgSetEncodings), fbur)
	out, _, err := filterClient(t, false, in)
	wantEOF(t, "extended pointer", err)
	if want := msg(clientHelloOut, msg(msgPointerEvent, 0, uint16(1), uint16(1)), fbur); !bytes.Equal(out, want) {
		t.Errorf("forwarded\n got %x\nwant %x", out, want)
	}
}

func TestClientRefusals(t *testing.T) {
	cases := map[string][]byte{
		"unknown type 7":           msg(7),
		"xvp":                      msg(250, 0, 1, 2),
		"gii":                      msg(253, 0),
		"QEMU audio":               msg(msgQEMU, 1, uint16(0)),
		"cut text over 1 MiB":      msg(msgClientCutText, 0, 0, 0, int32(maxCutText+1)),
		"cut text over MaxClip":    msg(msgClientCutText, 0, 0, 0, int32(proto.MaxClipText+1), bytes.Repeat([]byte("x"), proto.MaxClipText+1)),
		"extended cut over 1 MiB":  msg(msgClientCutText, 0, 0, 0, int32(-(maxCutText + 1))),
		"cut text min int":         msg(msgClientCutText, 0, 0, 0, uint32(0x80000000)),
		"fence over 64 bytes":      msg(msgClientFence, 0, 0, 0, uint32(0), 65),
		"8 bpp":                    msg(msgSetPixelFormat, 0, 0, 0, 8, 8, 0, 1, make([]byte, 12)),
		"colour map":               msg(msgSetPixelFormat, 0, 0, 0, 32, 24, 0, 0, make([]byte, 12)),
		"16 bpp true colour":       msg(msgSetPixelFormat, 0, 0, 0, 16, 16, 0, 1, make([]byte, 12)),
		"set colour map entries":   msg(1, 0, uint16(0), uint16(1)),
		"server-only message type": msg(msgEndOfContinuous + 1),
	}
	for name, m := range cases {
		_, _, err := filterClient(t, false, clientHello, m)
		wantProtocolError(t, name, err)
	}
	for name, m := range map[string][]byte{
		"truncated key":       msg(msgKeyEvent, 1),
		"truncated cut text":  msg(msgClientCutText, 0, 0, 0, int32(10), "abc"),
		"truncated encodings": msg(msgSetEncodings, 0, uint16(3), int32(0)),
	} {
		_, _, err := filterClient(t, false, clientHello, m)
		if err == nil || !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClientPassesTheRest(t *testing.T) {
	in := [][]byte{
		msg(msgSetPixelFormat, 0, 0, 0, pf32),
		msg(msgEnableContinuous, 1, uint16(0), uint16(0), uint16(100), uint16(100)),
		msg(msgClientFence, 0, 0, 0, uint32(0x80000003), 4, "abcd"),
		msg(msgClientCutText, 0, 0, 0, int32(proto.MaxClipText), bytes.Repeat([]byte("x"), proto.MaxClipText)),
		// The extended form keeps the 1 MiB bound.
		msg(msgClientCutText, 0, 0, 0, int32(-maxCutText), bytes.Repeat([]byte("x"), maxCutText)),
	}
	out, _, err := filterClient(t, false, append([][]byte{clientHello}, in...)...)
	wantEOF(t, "pass", err)
	if want := msg(clientHelloOut, bytes.Join(in, nil)); !bytes.Equal(out, want) {
		t.Errorf("changed messages it should pass (%d bytes, want %d)", len(out), len(want))
	}
	// A resize beyond the maximum size is dropped.
	big := msg(msgSetDesktopSize, 0, uint16(7680), uint16(4320), 1, 0, make([]byte, 16))
	fbur := msg(msgFBUpdateRequest, 0, uint16(0), uint16(0), uint16(1), uint16(1))
	out, _, err = filterClient(t, false, clientHello, big, fbur)
	wantEOF(t, "big resize", err)
	if !bytes.Equal(out, msg(clientHelloOut, fbur)) {
		t.Errorf("oversized SetDesktopSize passed: %x", out)
	}
}

// serverHello is a TigerVNC handshake with a w by h framebuffer.
func serverHello(w, h int) []byte {
	return msg(rfbVersion, 1, 1, uint32(0), uint16(w), uint16(h), pf32, uint32(3), "a/b")
}

func checkServer(in ...[]byte) ([]byte, error) {
	s := &serverCheck{}
	var out bytes.Buffer
	err := s.run(bytes.NewReader(bytes.Join(in, nil)), &out)
	return out.Bytes(), err
}

func rect(x, y, w, h int, enc int32, payload ...any) []byte {
	return msg(append([]any{uint16(x), uint16(y), uint16(w), uint16(h), enc}, payload...)...)
}

func fbu(rects ...[]byte) []byte {
	return msg(msgFramebufferUpdate, 0, uint16(len(rects)), bytes.Join(rects, nil))
}

func TestServerPassesAllowed(t *testing.T) {
	px := func(n int) []byte { return bytes.Repeat([]byte{1, 2, 3, 0}, n) }
	hextileTiles := msg(
		1, px(16*16), // raw tile
		2|4|8|16, px(1), px(1), 2, px(1), 0, 0x11, px(1), 0x22, 0x33, // coloured subrects
		2|8, px(1), 1, 0, 0, // plain subrect
	)
	in := [][]byte{
		serverHello(100, 50),
		fbu(rect(0, 0, 2, 2, encRaw, px(4)),
			rect(10, 10, 5, 5, encCopyRect, uint16(0), uint16(0)),
			rect(0, 0, 4, 4, encRRE, uint32(1), px(1), px(1), uint16(0), uint16(0), uint16(1), uint16(1)),
			rect(0, 0, 48, 16, encHextile, hextileTiles),
			rect(0, 0, 10, 10, encZRLE, uint32(3), "abc"),
			rect(0, 0, 10, 10, encZlib, uint32(2), "zz"),
			rect(0, 0, 0, 0, encQEMULED, 4),
			rect(0, 0, 0, 0, encDesktopName, uint32(2), "hi"),
			rect(0, 0, 0, 0, encQEMUExtendedKey),
			rect(0, 0, 0, 0, encExtendedMouseButtons)),
		// A resize, then a rectangle only the new size holds.
		fbu(rect(0, 0, 200, 100, encDesktopSize), rect(150, 80, 1, 1, encRaw, px(1))),
		fbu(rect(0, 0, 300, 200, encExtendedDesktopSize, 1, 0, 0, 0, make([]byte, 16)), rect(250, 150, 1, 1, encRaw, px(1))),
		// LastRect ends an update announced with 0xffff rectangles.
		msg(msgFramebufferUpdate, 0, uint16(0xffff), rect(0, 0, 1, 1, encRaw, px(1)), rect(0, 0, 0, 0, encLastRect)),
		msg(msgBell),
		msg(msgServerCutText, 0, 0, 0, int32(3), "abc"),
		msg(msgServerCutText, 0, 0, 0, int32(-3), "abc"),
		msg(msgEndOfContinuous),
		msg(msgServerFence, 0, 0, 0, uint32(1), 2, "ab"),
	}
	all := bytes.Join(in, nil)
	out, err := checkServer(in...)
	wantEOF(t, "server", err)
	if !bytes.Equal(out, all) {
		t.Errorf("server bytes changed or cut: %d of %d", len(out), len(all))
	}
}

func TestServerRefusals(t *testing.T) {
	hello := serverHello(100, 50)
	cases := map[string][][]byte{
		"tight rect":            {hello, fbu(rect(0, 0, 1, 1, 7, uint8(0)))},
		"tight png":             {hello, fbu(rect(0, 0, 1, 1, -260))},
		"jpeg":                  {hello, fbu(rect(0, 0, 1, 1, 21))},
		"h264":                  {hello, fbu(rect(0, 0, 1, 1, 50))},
		"rich cursor":           {hello, fbu(rect(0, 0, 1, 1, -239, make([]byte, 5)))},
		"vmware cursor":         {hello, fbu(rect(0, 0, 1, 1, 0x574d5664))},
		"cursor with alpha":     {hello, fbu(rect(0, 0, 1, 1, -314))},
		"raw outside":           {hello, fbu(rect(99, 0, 2, 1, encRaw, make([]byte, 8)))},
		"copyrect outside":      {hello, fbu(rect(0, 49, 1, 2, encCopyRect, uint32(0)))},
		"zrle too long":         {hello, fbu(rect(0, 0, 1, 1, encZRLE, uint32(64<<20)))},
		"rre too many":          {hello, fbu(rect(0, 0, 1, 1, encRRE, uint32(5)))},
		"hextile bad sub":       {hello, fbu(rect(0, 0, 16, 16, encHextile, 0x20))},
		"huge desktop":          {hello, fbu(rect(0, 0, 9000, 9000, encDesktopSize))},
		"long desktop name":     {hello, fbu(rect(0, 0, 0, 0, encDesktopName, uint32(maxNameBytes+1)))},
		"colour map":            {hello, msg(msgSetColourMap, 0, uint16(0), uint16(1))},
		"xvp":                   {hello, msg(250, 0, 1, 1)},
		"cut text over 1 MiB":   {hello, msg(msgServerCutText, 0, 0, 0, int32(maxCutText+1))},
		"fence over 64":         {hello, msg(msgServerFence, 0, 0, 0, uint32(0), 65)},
		"no None":               {msg(rfbVersion, 1, 2)},
		"version 3.3":           {msg("RFB 003.003\n", uint32(1))},
		"16 bpp":                {msg(rfbVersion, 1, 1, uint32(0), uint16(10), uint16(10), 16, 16, 0, 1, make([]byte, 12), uint32(0))},
		"long name":             {msg(rfbVersion, 1, 1, uint32(0), uint16(10), uint16(10), pf32, uint32(maxNameBytes+1))},
		"huge framebuffer":      {msg(rfbVersion, 1, 1, uint32(0), uint16(9000), uint16(10), pf32, uint32(0))},
		"refused":               {msg(rfbVersion, 0, uint32(2), "no")},
		"security failed":       {msg(rfbVersion, 1, 1, uint32(1), uint32(2), "no")},
		"rect after resize out": {hello, fbu(rect(0, 0, 10, 10, encDesktopSize), rect(20, 0, 1, 1, encRaw, make([]byte, 4)))},
	}
	for name, in := range cases {
		_, err := checkServer(in...)
		wantProtocolError(t, name, err)
	}
}
