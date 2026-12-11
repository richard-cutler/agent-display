package ctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/rfb"
)

// ShotOptions configure Shot.
type ShotOptions struct {
	// Output is the file to write; "" writes
	// <ShotsDir>/<UTC timestamp>.png (20060102T150405.000Z) and deletes
	// all but the newest KeepShots files there.
	Output string
	// MaxWidth scales the image down to at most this width; 0 keeps the
	// full resolution, so image pixels are click coordinates.
	MaxWidth int
}

// ShotResult is what `shot` prints.
type ShotResult struct {
	Path string `json:"path"`
	// Width and Height are the PNG's size.
	Width  int `json:"width"`
	Height int `json:"height"`
	// ScreenWidth and ScreenHeight are the desktop's size.
	ScreenWidth  int `json:"screen_width"`
	ScreenHeight int `json:"screen_height"`
	// Scale is screen pixels per image pixel (rfb.Shot.Scale): multiply
	// coordinates read from the image by it before `click`.
	Scale float64 `json:"scale"`
}

// shotMaxBytes is the PNG budget for `shot`. A 3840x2160 frame of noise
// encodes to about 33 MiB, so 64 MiB never shrinks a full-resolution
// shot within session.max_size.
const shotMaxBytes = 64 << 20

// shotTimeFormat names the files in ShotsDir; names sort by time.
const shotTimeFormat = "20060102T150405.000Z"

// shotName matches the files Shot writes in ShotsDir, so pruning never
// deletes anything else. A suffix -N separates shots taken in the same
// millisecond.
var shotName = regexp.MustCompile(`^\d{8}T\d{6}\.\d{3}Z(-\d+)?\.png$`)

// now is the clock for shot names; tests replace it.
var now = time.Now

// Shot connects to t.VNCSocket with rfb.DialSocket, takes a screenshot
// with rfb.Shoot (MaxScreenWidth/Height from t, a MaxBytes large enough
// that a full-resolution shot is never shrunk, e.g. 64 MiB) and writes
// the PNG to the output file with mode 0600.
//
// The PNG is written to a temporary file and renamed into place, so a
// reader never sees a partial image.
func Shot(ctx context.Context, t Target, o ShotOptions) (ShotResult, error) {
	if o.MaxWidth < 0 {
		return ShotResult{}, errors.New("max width must not be negative")
	}
	c, err := rfb.DialSocket(ctx, t.VNCSocket)
	if err != nil {
		return ShotResult{}, fmt.Errorf("connecting to the desktop: %w", err)
	}
	defer c.Close()
	s, err := rfb.Shoot(ctx, c, rfb.ShotOptions{
		MaxWidth:       o.MaxWidth,
		MaxScreenWidth: t.MaxWidth, MaxScreenHeight: t.MaxHeight,
		MaxBytes: shotMaxBytes,
	})
	if err != nil {
		return ShotResult{}, fmt.Errorf("screenshot: %w", err)
	}
	c.Close()
	path := o.Output
	if path == "" {
		if t.ShotsDir == "" {
			return ShotResult{}, errors.New("the session has no shots directory")
		}
		if err := paths.MkdirPrivate(t.ShotsDir); err != nil {
			return ShotResult{}, err
		}
		path = newShotPath(t.ShotsDir, now())
	} else if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if err := paths.WriteFileAtomic(path, s.PNG, 0o600); err != nil {
		// The error names the temporary file next to path; name path.
		if pe, ok := errors.AsType[*fs.PathError](err); ok {
			err = pe.Err
		}
		return ShotResult{}, fmt.Errorf("writing %s: %w", path, err)
	}
	if o.Output == "" {
		if err := pruneShots(t.ShotsDir, KeepShots); err != nil {
			return ShotResult{}, err
		}
	}
	return ShotResult{
		Path: path, Width: s.Width, Height: s.Height,
		ScreenWidth: s.ScreenWidth, ScreenHeight: s.ScreenHeight, Scale: s.Scale(),
	}, nil
}

// newShotPath names a new shot in dir after when, adding -2, -3 and so
// on when that name is taken.
func newShotPath(dir string, when time.Time) string {
	base := when.UTC().Format(shotTimeFormat)
	p := filepath.Join(dir, base+".png")
	for n := 2; ; n++ {
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			return p
		}
		p = filepath.Join(dir, base+"-"+strconv.Itoa(n)+".png")
	}
}

// pruneShots deletes all but the newest keep shots in dir. Only names
// Shot writes count; names sort by time.
func pruneShots(dir string, keep int) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range ents {
		if e.Type().IsRegular() && shotName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.SortFunc(names, compareShotNames)
	var errs []error
	for _, n := range names[:max(0, len(names)-keep)] {
		if err := os.Remove(filepath.Join(dir, n)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// compareShotNames orders shot names by timestamp, then by the -N
// suffix (none sorts first).
func compareShotNames(a, b string) int {
	ta, na := splitShotName(a)
	tb, nb := splitShotName(b)
	if ta != tb {
		if ta < tb {
			return -1
		}
		return 1
	}
	return na - nb
}

func splitShotName(s string) (string, int) {
	const tsLen = len(shotTimeFormat)
	ts := s[:tsLen]
	rest := s[tsLen : len(s)-len(".png")]
	n := 1
	if len(rest) > 1 {
		n, _ = strconv.Atoi(rest[1:])
	}
	return ts, n
}
