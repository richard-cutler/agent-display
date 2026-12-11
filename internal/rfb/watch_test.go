package rfb

import (
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"net"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
)

func fill(n int, v uint32) []uint32 {
	px := make([]uint32, n)
	for i := range px {
		px[i] = v
	}
	return px
}

func TestScreenCountsChangedPixels(t *testing.T) {
	s := NewScreen(10, 10)
	if got := s.Put(2, 2, 3, 3, fill(9, 0xff0000)); got != 9 {
		t.Errorf("first paint changed %d, want 9", got)
	}
	// The same pixels again change nothing: a server that redraws an
	// unchanged area is not a change.
	if got := s.Put(2, 2, 3, 3, fill(9, 0xff0000)); got != 0 {
		t.Errorf("repaint changed %d, want 0", got)
	}
	// Half new: a 2x3 block overlapping by one column.
	if got := s.Put(4, 2, 2, 3, fill(6, 0xff0000)); got != 3 {
		t.Errorf("overlapping paint changed %d, want 3", got)
	}
}

func TestScreenRegion(t *testing.T) {
	s := NewScreen(10, 10)
	s.SetRegion(image.Rect(5, 5, 8, 8))
	if got := s.Put(0, 0, 10, 10, fill(100, 1)); got != 9 {
		t.Errorf("changed %d inside a 3x3 region, want 9", got)
	}
	// Outside the region pixels are still kept, so a later write
	// counts from what is really there.
	if got := s.Put(0, 0, 5, 5, fill(25, 1)); got != 0 {
		t.Errorf("changed %d outside the region", got)
	}
	s.SetRegion(image.Rect(-5, -5, 50, 50))
	if r := s.Region(); r != image.Rect(0, 0, 10, 10) {
		t.Errorf("region %v not clipped to the screen", r)
	}
}

func TestScreenBaseline(t *testing.T) {
	s := NewScreen(4, 4)
	s.BaselineCurrent()
	s.Put(0, 0, 2, 1, []uint32{7, 7})
	if s.Differs() != 2 {
		t.Fatalf("differs %d, want 2", s.Differs())
	}
	// A caret that blinks back restores the baseline.
	s.Put(0, 0, 2, 1, []uint32{0, 0})
	if s.Differs() != 0 {
		t.Fatalf("differs %d after the pixels came back, want 0", s.Differs())
	}
	// Changing a pixel that already differs keeps the count.
	s.Put(1, 1, 1, 1, []uint32{5})
	s.Put(1, 1, 1, 1, []uint32{6})
	if s.Differs() != 1 {
		t.Fatalf("differs %d, want 1", s.Differs())
	}
	s.SetRegion(image.Rect(2, 2, 4, 4))
	if s.Differs() != 0 {
		t.Errorf("differs %d after narrowing the region away from the change", s.Differs())
	}
}

func TestScreenSetBaselineImage(t *testing.T) {
	s := NewScreen(3, 2)
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.Set(1, 1, color.RGBA{1, 2, 3, 255})
	if err := s.SetBaseline(img); err != nil {
		t.Fatal(err)
	}
	if s.Differs() != 1 {
		t.Errorf("differs %d from a baseline with one coloured pixel, want 1", s.Differs())
	}
	s.PutRow(1, 1, []uint32{0x010203})
	if s.Differs() != 0 {
		t.Errorf("differs %d after painting the baseline's pixel", s.Differs())
	}
	// Another image type goes through At.
	gray := image.NewGray(image.Rect(0, 0, 3, 2))
	if err := s.SetBaseline(gray); err != nil {
		t.Fatal(err)
	}
	if s.Differs() != 1 {
		t.Errorf("differs %d from a black baseline, want 1", s.Differs())
	}
	if err := s.SetBaseline(image.NewRGBA(image.Rect(0, 0, 4, 2))); err == nil {
		t.Error("a baseline of another size was accepted")
	}
}

func TestScreenCopy(t *testing.T) {
	s := NewScreen(6, 2)
	s.Put(0, 0, 2, 2, fill(4, 9))
	if got := s.Copy(0, 0, 3, 0, 2, 2); got != 4 {
		t.Errorf("copy changed %d, want 4", got)
	}
	img := s.Image()
	if r, _, b, _ := img.At(4, 1).RGBA(); r != 0 || b>>8 != 9 {
		t.Errorf("copied pixel %v", img.At(4, 1))
	}
	// Overlapping source and destination, as a scroll does.
	if got := s.Copy(3, 0, 4, 0, 2, 2); got != 2 {
		t.Errorf("overlapping copy changed %d, want 2", got)
	}
}

// watchFake connects a watcher to a fake that holds incremental
// requests.
func watchFake(t *testing.T, w, h int) (*rfbtest.Server, *Watcher) {
	t.Helper()
	s := rfbtest.Start(t, w, h)
	s.HoldIncremental()
	c, err := DialSocket(context.Background(), s.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wt, err := Watch(ctx, c, WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return s, wt
}

// next runs Next with a time limit.
func next(t *testing.T, w *Watcher) Update {
	t.Helper()
	type res struct {
		u   Update
		err error
	}
	ch := make(chan res, 1)
	go func() {
		u, err := w.Next()
		ch <- res{u, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.u
	case <-time.After(5 * time.Second):
		w.c.Close()
		t.Fatal("no update within 5 s")
	}
	return Update{}
}

func TestWatchFirstFrameAndEncodings(t *testing.T) {
	s, w := watchFake(t, 32, 24)
	if fw, fh := w.Screen().Size(); fw != 32 || fh != 24 {
		t.Fatalf("screen %dx%d", fw, fh)
	}
	if got := w.Screen().Image().RGBAAt(5, 5); got != (color.RGBA{200, 100, 50, 255}) {
		t.Errorf("first frame pixel %v", got)
	}
	var encs []int32
	for _, m := range s.Messages() {
		if m.Type == rfbtest.MsgSetEncodings {
			for i := 3; i+4 <= len(m.Body); i += 4 {
				encs = append(encs, int32(binary.BigEndian.Uint32(m.Body[i:])))
			}
		}
	}
	want := map[int32]bool{encRaw: true, encCopyRect: true, encCursor: true, encCursorPosition: true, encDesktopSize: true, encLastRect: true}
	if len(encs) != len(want) {
		t.Errorf("encodings %v", encs)
	}
	for _, e := range encs {
		if !want[e] {
			t.Errorf("unexpected encoding %d", e)
		}
	}
}

func TestWatchIncrementalUpdates(t *testing.T) {
	s, w := watchFake(t, 32, 24)
	w.Screen().BaselineCurrent()
	done := make(chan Update, 1)
	go func() { done <- next(t, w) }()
	// The request waits for a change.
	select {
	case u := <-done:
		t.Fatalf("update %+v before anything changed", u)
	case <-time.After(200 * time.Millisecond):
	}
	s.Paint(0, 0, 4, 2, 1, 2, 3)
	if u := <-done; u.Changed != 8 || u.Resized {
		t.Errorf("paint: %+v, want 8 changed", u)
	}
	if d := w.Screen().Differs(); d != 8 {
		t.Errorf("differs %d from the first frame, want 8", d)
	}
	// Painting the same colour again sends pixels that are no change.
	go func() { s.Paint(0, 0, 4, 2, 1, 2, 3) }()
	if u := next(t, w); u.Changed != 0 {
		t.Errorf("repaint: %+v, want 0 changed", u)
	}
	// CopyRect moves the block.
	go func() { s.Copy(0, 0, 10, 10, 4, 2) }()
	if u := next(t, w); u.Changed != 8 {
		t.Errorf("copy: %+v, want 8 changed", u)
	}
	if got := w.Screen().Image().RGBAAt(11, 11); got != (color.RGBA{1, 2, 3, 255}) {
		t.Errorf("copied pixel %v", got)
	}
	if s.Count(rfbtest.MsgFBUpdateRequest) < 4 {
		t.Errorf("%d update requests", s.Count(rfbtest.MsgFBUpdateRequest))
	}
}

func TestWatchCursorIsNoChange(t *testing.T) {
	s, w := watchFake(t, 32, 24)
	go func() { s.SendCursor(16, 16) }()
	if u := next(t, w); u.Changed != 0 || u.Resized {
		t.Errorf("cursor shape: %+v", u)
	}
	// The stream is still in step after the cursor's payload.
	go func() { s.Paint(1, 1, 1, 1, 0, 0, 0) }()
	if u := next(t, w); u.Changed != 1 {
		t.Errorf("paint after the cursor: %+v", u)
	}
}

func TestWatchResize(t *testing.T) {
	s, w := watchFake(t, 32, 24)
	w.Screen().SetRegion(image.Rect(0, 0, 8, 8))
	// A second client asks for a new size, as a dashboard viewer would.
	c, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		b := make([]byte, 64)
		c.Read(b[:12])
		c.Write([]byte("RFB 003.008\n"))
		c.Read(b[:2])
		c.Write([]byte{1})
		c.Read(b[:4])
		c.Write([]byte{1})
		c.Read(b[:28])
		msg := []byte{2, 0, 0, 1}
		ext := int32(rfbtest.EncExtendedDesktopSize)
		msg = binary.BigEndian.AppendUint32(msg, uint32(ext))
		msg = append(msg, 251, 0, 0, 48, 0, 40, 1, 0)
		msg = append(msg, make([]byte, 16)...)
		c.Write(msg)
	}()
	u := next(t, w)
	if !u.Resized {
		t.Fatalf("update %+v, want a resize", u)
	}
	if fw, fh := w.Screen().Size(); fw != 48 || fh != 40 {
		t.Errorf("screen %dx%d after the resize", fw, fh)
	}
	if r := w.Screen().Region(); r != image.Rect(0, 0, 8, 8) {
		t.Errorf("region %v after the resize", r)
	}
	if got := w.Screen().Image().RGBAAt(40, 30); got.A != 255 || got.R != 200 {
		t.Errorf("pixel %v after the resize: the full frame was not read", got)
	}
}

func TestWatchRefusesLargeFramebuffer(t *testing.T) {
	s := rfbtest.Start(t, 64, 48)
	c, err := DialSocket(context.Background(), s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := Watch(context.Background(), c, WatchOptions{MaxScreenWidth: 32, MaxScreenHeight: 32}); err == nil {
		t.Error("a framebuffer over the limit was accepted")
	}
}

func TestWatchStopsWhenClosed(t *testing.T) {
	_, w := watchFake(t, 16, 16)
	errc := make(chan error, 1)
	go func() {
		_, err := w.Next()
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	w.c.Close()
	select {
	case err := <-errc:
		if err == nil {
			t.Error("Next returned no error on a closed connection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next did not return after Close")
	}
}
