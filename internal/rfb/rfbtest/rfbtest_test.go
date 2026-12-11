package rfbtest_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/rfb"
	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
)

func TestShootFromFake(t *testing.T) {
	s := rfbtest.Start(t, 64, 48)
	s.SetColour(10, 20, 30)
	c, err := rfb.DialSocket(context.Background(), s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	img, err := rfb.Grab(context.Background(), c, rfb.ShotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := img.At(1, 1).RGBA(); r>>8 != 10 || g>>8 != 20 || b>>8 != 30 {
		t.Errorf("pixel %d %d %d", r>>8, g>>8, b>>8)
	}
	if s.Count(rfbtest.MsgFBUpdateRequest) != 1 || s.Accepted() != 1 {
		t.Errorf("messages %v", s.Messages())
	}
}

// The fake works behind the bridge: a resize from an interactive viewer
// reaches it and comes back as a DesktopSize the bridge accepts.
func TestBridgeResize(t *testing.T) {
	s := rfbtest.Start(t, 64, 48)
	vnc, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	ctx := t.Context()
	go rfb.Bridge(ctx, server, nil, vnc, rfb.BridgeOptions{MaxWidth: 3840, MaxHeight: 2160})
	client.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	read := func(n int) []byte {
		if _, err := io.ReadFull(client, buf[:n]); err != nil {
			t.Fatal(err)
		}
		return buf[:n]
	}
	read(12)
	client.Write([]byte("RFB 003.008\n"))
	read(2)
	client.Write([]byte{1})
	read(4)
	client.Write([]byte{0})
	init := read(24)
	read(int(binary.BigEndian.Uint32(init[20:])))
	resize := []byte{rfbtest.MsgSetDesktopSize, 0, 0x03, 0x20, 0x02, 0x58, 1, 0}
	resize = append(resize, make([]byte, 16)...)
	// Without ExtendedDesktopSize the bridge drops it; with it, it
	// reaches the fake.
	client.Write(resize)
	enc := []byte{rfbtest.MsgSetEncodings, 0, 0, 1}
	enc = binary.BigEndian.AppendUint32(enc, uint32(0xffffffff+rfbtest.EncExtendedDesktopSize+1))
	client.Write(enc)
	client.Write(resize)
	upd := read(16)
	if w, h := binary.BigEndian.Uint16(upd[8:]), binary.BigEndian.Uint16(upd[10:]); w != 800 || h != 600 {
		t.Errorf("resize answered %dx%d", w, h)
	}
	if w, h := s.Size(); w != 800 || h != 600 {
		t.Errorf("fake size %dx%d", w, h)
	}
	if n := s.UnsafeResizes(); n != 0 {
		t.Errorf("%d unsafe resizes reached the fake", n)
	}
}

// The fake refuses SetDesktopSize from a client that didn't ask for
// ExtendedDesktopSize, as Xvnc can't take it.
func TestFakeRefusesUnsafeResize(t *testing.T) {
	s := rfbtest.Start(t, 64, 48)
	c, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	read := func(n int) error { _, err := io.ReadFull(c, buf[:n]); return err }
	read(12)
	c.Write([]byte("RFB 003.008\n"))
	read(2)
	c.Write([]byte{1})
	read(4)
	c.Write([]byte{0})
	read(24)
	read(4)
	c.Write(append([]byte{rfbtest.MsgSetDesktopSize, 0, 0x03, 0x20, 0x02, 0x58, 1, 0}, make([]byte, 16)...))
	if err := read(1); err == nil {
		t.Error("the connection stayed open")
	}
	if s.UnsafeResizes() != 1 {
		t.Errorf("UnsafeResizes = %d", s.UnsafeResizes())
	}
	if w, h := s.Size(); w != 64 || h != 48 {
		t.Errorf("resized to %dx%d", w, h)
	}
}
