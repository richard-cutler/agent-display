package rfb

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net"
	"os"
	"syscall"
	"time"
)

// MaxConcurrentShots is how many screenshots the dashboard reads and
// encodes at once. The CLI's `shot` takes one and needs no limit.
const MaxConcurrentShots = maxShots

// MaxScreen is the largest framebuffer either side of a stream, or a
// screenshot, may announce. config refuses a session.max_size above it.
const MaxScreen = maxFramebuffer

// ShotOptions configure Shoot and Grab.
type ShotOptions struct {
	// MaxWidth scales the image down to at most this many pixels wide,
	// keeping the aspect ratio. 0 keeps the full resolution.
	MaxWidth int
	// MaxScreenWidth and MaxScreenHeight bound the framebuffer the VNC
	// server may announce. 0 means MaxScreen. Callers pass the session's
	// configured session.max_size.
	MaxScreenWidth, MaxScreenHeight int
	// MaxBytes bounds the encoded PNG: an image that encodes larger is
	// shrunk to 3/4 in each direction and encoded again, up to 6 times.
	// 0 means MaxShotBytes (4 MiB). The CLI's `shot` passes a larger
	// value so a full-resolution shot stays at full resolution.
	MaxBytes int
	// Settle, when above 0, makes Grab wait this long after the first
	// full frame and read a second one. Xvnc needs 0. It exists for VNC
	// servers whose first frame on a new connection is stale (wayvnc).
	Settle time.Duration
}

func (o ShotOptions) limits() shotLimits {
	w, h := o.MaxScreenWidth, o.MaxScreenHeight
	if w <= 0 || w > maxFramebuffer {
		w = maxFramebuffer
	}
	if h <= 0 || h > maxFramebuffer {
		h = maxFramebuffer
	}
	return limitsFor(w, h)
}

// Shot is one encoded screenshot.
type Shot struct {
	PNG []byte
	// Width and Height are the PNG's size.
	Width, Height int
	// ScreenWidth and ScreenHeight are the framebuffer's size when the
	// frame was read.
	ScreenWidth, ScreenHeight int
}

// Scale is screen pixels per image pixel along x: multiply a coordinate
// read from the image by it to get a screen coordinate for `click`. It is
// 1 for a full-resolution shot.
func (s Shot) Scale() float64 {
	if s.Width <= 0 {
		return 1
	}
	return float64(s.ScreenWidth) / float64(s.Width)
}

// Grab reads one full frame from the RFB server on c. It sets c's
// deadline from ctx, or ShotTimeout from now when ctx has none, and
// closes c if ctx ends first. It does not close c otherwise.
func Grab(ctx context.Context, c net.Conn, o ShotOptions) (*image.RGBA, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(ShotTimeout)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	img, err := grab(c, deadline, o.limits(), o.Settle)
	if err != nil && ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return img, err
}

// EncodePNG scales img to at most maxWidth wide (0 keeps it) and encodes
// it, shrinking further until it fits maxBytes (0 means MaxShotBytes).
// It returns the PNG and its size.
func EncodePNG(ctx context.Context, img *image.RGBA, maxWidth, maxBytes int) ([]byte, int, int, error) {
	return encodePNG(ctx, img, maxWidth, maxBytes)
}

// Shoot grabs one frame from c and encodes it as PNG. See Grab for how it
// treats c and ctx.
func Shoot(ctx context.Context, c net.Conn, o ShotOptions) (Shot, error) {
	img, err := Grab(ctx, c, o)
	if err != nil {
		return Shot{}, err
	}
	b, w, h, err := encodePNG(ctx, img, o.MaxWidth, o.MaxBytes)
	if err != nil {
		return Shot{}, err
	}
	return Shot{PNG: b, Width: w, Height: h, ScreenWidth: img.Bounds().Dx(), ScreenHeight: img.Bounds().Dy()}, nil
}

// Slots limits how many screenshots run at once.
type Slots struct{ ch chan struct{} }

// NewSlots allows n screenshots at once.
func NewSlots(n int) *Slots { return &Slots{ch: make(chan struct{}, max(n, 1))} }

// Acquire waits for a slot or for ctx to end.
func (s *Slots) Acquire(ctx context.Context) error {
	select {
	case s.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for a screenshot slot: %w", ctx.Err())
	}
}

// Release gives back a slot taken with Acquire.
func (s *Slots) Release() { <-s.ch }

// ErrNotOwnSocket is returned by DialSocket for a path that is not a Unix
// socket owned by the calling user.
var ErrNotOwnSocket = errors.New("not a socket owned by this user")

// DialSocket connects to a VNC Unix socket after checking, without
// following links, that path is a socket owned by the calling user.
// Sessions and the dashboard run as the same user, so ownership of the
// socket is the whole check and no peer credentials are compared.
func DialSocket(ctx context.Context, path string) (net.Conn, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if fi.Mode().Type() != os.ModeSocket || !ok || int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s: %w", path, ErrNotOwnSocket)
	}
	// A Unix socket's listen backlog is small (Xvnc's is 5), so many
	// connections at once (parallel `shot` calls, a grid of tiles) get
	// EAGAIN; a socket whose server is restarting gets ECONNREFUSED.
	// Both are retried with backoff for up to DialRetry or until ctx ends.
	deadline := time.Now().Add(DialRetry)
	wait := 5 * time.Millisecond
	for {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", path)
		if err == nil || !retryDial(err) || time.Now().Add(wait).After(deadline) {
			return c, err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
		wait = min(2*wait, 200*time.Millisecond)
	}
}

// DialRetry bounds how long DialSocket retries a busy or refusing socket.
const DialRetry = 3 * time.Second

func retryDial(err error) bool {
	return errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ECONNREFUSED)
}
