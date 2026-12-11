package ctl

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
)

func shotTarget(t *testing.T, s *rfbtest.Server) Target {
	tg := tgt
	tg.VNCSocket = s.Path()
	tg.ShotsDir = filepath.Join(t.TempDir(), "shots")
	tg.MaxWidth, tg.MaxHeight = 3840, 2160
	return tg
}

func decodePNG(t *testing.T, path string) (int, int, [3]uint8) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r, g, bl, _ := img.At(0, 0).RGBA()
	return img.Bounds().Dx(), img.Bounds().Dy(), [3]uint8{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8)}
}

func TestShot(t *testing.T) {
	ctx := context.Background()
	s := rfbtest.Start(t, 1600, 900)
	s.SetColour(10, 200, 30)
	tg := shotTarget(t, s)
	now = func() time.Time { return time.Date(2026, 11, 27, 10, 4, 5, 123e6, time.FixedZone("x", 3600)) }
	t.Cleanup(func() { now = time.Now })

	r, err := Shot(ctx, tg, ShotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(tg.ShotsDir, "20261127T090405.123Z.png")
	if r.Path != want || r.Width != 1600 || r.Height != 900 || r.ScreenWidth != 1600 || r.ScreenHeight != 900 || r.Scale != 1 {
		t.Errorf("result %+v", r)
	}
	if FormatShot(r) != want+" 1600x900 scale=1" {
		t.Errorf("line %q", FormatShot(r))
	}
	if w, h, c := decodePNG(t, r.Path); w != 1600 || h != 900 || c != [3]uint8{10, 200, 30} {
		t.Errorf("png %dx%d %v", w, h, c)
	}
	for _, p := range []string{tg.ShotsDir, r.Path} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s mode: %v %v", p, fi.Mode(), err)
		}
	}
	// Same millisecond: a -2 name.
	r, err = Shot(ctx, tg, ShotOptions{MaxWidth: 1280})
	if err != nil {
		t.Fatal(err)
	}
	if r.Path != filepath.Join(tg.ShotsDir, "20261127T090405.123Z-2.png") || r.Width != 1280 || r.Height != 720 || r.Scale != 1.25 {
		t.Errorf("scaled %+v", r)
	}
	if FormatShot(r) != r.Path+" 1280x720 scale=1.25" {
		t.Errorf("scaled line %q", FormatShot(r))
	}
	if w, h, _ := decodePNG(t, r.Path); w != 1280 || h != 720 {
		t.Errorf("scaled png %dx%d", w, h)
	}
	// Wider than the screen: no upscaling.
	if r, err := Shot(ctx, tg, ShotOptions{MaxWidth: 4000}); err != nil || r.Width != 1600 || r.Scale != 1 {
		t.Errorf("max width above the screen: %+v %v", r, err)
	}

	out := filepath.Join(t.TempDir(), "out.png")
	r, err = Shot(ctx, tg, ShotOptions{Output: out})
	if err != nil || r.Path != out {
		t.Fatalf("-o: %+v %v", r, err)
	}
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("-o mode: %v", err)
	}
	if _, err := Shot(ctx, tg, ShotOptions{MaxWidth: -1}); err == nil {
		t.Error("negative max width accepted")
	}
	small := tg
	small.MaxWidth, small.MaxHeight = 800, 600
	if _, err := Shot(ctx, small, ShotOptions{Output: out}); err == nil {
		t.Error("framebuffer over max_size accepted")
	}
	bad := tg
	bad.VNCSocket = filepath.Join(t.TempDir(), "none.sock")
	if _, err := Shot(ctx, bad, ShotOptions{}); err == nil {
		t.Error("missing socket accepted")
	}
}

func TestShotRetention(t *testing.T) {
	ctx := context.Background()
	s := rfbtest.Start(t, 64, 48)
	tg := shotTarget(t, s)
	if err := os.MkdirAll(tg.ShotsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var names []string
	for i := range 25 {
		n := base.Add(time.Duration(i) * time.Second).Format(shotTimeFormat)
		if i == 24 {
			n += "-2"
		}
		names = append(names, n+".png")
	}
	for _, n := range append(slices.Clone(names), "keep-me.txt", "20260102T030405.000Z.png.tmp") {
		if err := os.WriteFile(filepath.Join(tg.ShotsDir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now = func() time.Time { return base.Add(time.Hour) }
	t.Cleanup(func() { now = time.Now })
	r, err := Shot(ctx, tg, ShotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(tg.ShotsDir)
	var left []string
	for _, e := range ents {
		left = append(left, e.Name())
	}
	want := append(slices.Clone(names[6:]), filepath.Base(r.Path), "keep-me.txt", "20260102T030405.000Z.png.tmp")
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf("left %d files:\n%v\nwant %d:\n%v", len(left), left, len(want), want)
	}
	// -o never prunes.
	for i := range 5 {
		os.WriteFile(filepath.Join(tg.ShotsDir, fmt.Sprintf("20200101T000000.00%dZ.png", i)), nil, 0o600)
	}
	if _, err := Shot(ctx, tg, ShotOptions{Output: filepath.Join(t.TempDir(), "x.png")}); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(tg.ShotsDir); len(ents) != len(want)+5 {
		t.Errorf("-o pruned: %d files", len(ents))
	}
}

func TestCompareShotNames(t *testing.T) {
	names := []string{"20260102T030405.000Z-10.png", "20260102T030405.000Z-2.png", "20260102T030406.000Z.png", "20260102T030405.000Z.png"}
	slices.SortFunc(names, compareShotNames)
	if !slices.Equal(names, []string{"20260102T030405.000Z.png", "20260102T030405.000Z-2.png", "20260102T030405.000Z-10.png", "20260102T030406.000Z.png"}) {
		t.Errorf("order %v", names)
	}
}
