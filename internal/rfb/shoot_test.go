package rfb

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestShootScale(t *testing.T) {
	f := startFakeVNC(t, 160, 90)
	c, err := DialSocket(context.Background(), f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := Shoot(context.Background(), c, ShotOptions{MaxWidth: 64})
	if err != nil {
		t.Fatal(err)
	}
	if s.Width != 64 || s.Height != 36 || s.ScreenWidth != 160 || s.ScreenHeight != 90 || s.Scale() != 2.5 {
		t.Errorf("shot %dx%d of %dx%d scale %v", s.Width, s.Height, s.ScreenWidth, s.ScreenHeight, s.Scale())
	}
	if _, err := png.Decode(bytes.NewReader(s.PNG)); err != nil {
		t.Error(err)
	}
}

func TestShootRefusesOversizedScreen(t *testing.T) {
	f := startFakeVNC(t, 160, 90)
	c, err := net.Dial("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := Shoot(context.Background(), c, ShotOptions{MaxScreenWidth: 100, MaxScreenHeight: 100}); err == nil {
		t.Error("a 160x90 frame passed a 100x100 limit")
	}
}

func TestDialSocketChecksType(t *testing.T) {
	p := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DialSocket(context.Background(), p); !errors.Is(err, ErrNotOwnSocket) {
		t.Errorf("regular file: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	f := startFakeVNC(t, 10, 10)
	if err := os.Symlink(f.path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := DialSocket(context.Background(), link); !errors.Is(err, ErrNotOwnSocket) {
		t.Errorf("symlink to a socket: %v", err)
	}
}
