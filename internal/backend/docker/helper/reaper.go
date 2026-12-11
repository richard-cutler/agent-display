package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
)

// The container stops a grace period after its last display ended:
// `helper container`, its first process, counts the live displays every
// reapPoll and exits once there were none for the whole grace period
// (at least StartAllowance before the first display).
// It decides under LockFile and leaves ClosingFile behind, and a display
// registers under the same lock and refuses when ClosingFile exists, so
// a display never starts in a container that is about to stop. The
// session then starts a new container.
var reapPoll = time.Second

// errClosing is a display refused because the container is stopping.
var errClosing = errors.New("the container is stopping")

// layout is where the reaper's files are: Root and its children in the
// container, a temporary directory in tests.
type layout struct{ root string }

// inContainer is the layout inside the container.
var inContainer = layout{root: Root}

func (l layout) displays() string          { return filepath.Join(l.root, "d") }
func (l layout) lock() string              { return filepath.Join(l.root, "lock") }
func (l layout) closing() string           { return filepath.Join(l.root, "closing") }
func (l layout) display(key string) string { return filepath.Join(l.displays(), key) }

// ensure creates the root and the displays directory, mode 0700.
func (l layout) ensure() error {
	if err := paths.MkdirPrivate(l.root); err != nil {
		return err
	}
	return paths.MkdirPrivate(l.displays())
}

// register makes the directory of display key and returns the flock on
// its live file, which says the display is in use until released.
func (l layout) register(key string) (*paths.Lock, error) {
	if err := l.ensure(); err != nil {
		return nil, err
	}
	lk, err := paths.LockFile(l.lock())
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	if _, err := os.Lstat(l.closing()); err == nil {
		return nil, errClosing
	}
	dir := l.display(key)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("making the display directory: %w", err)
	}
	live, err := paths.TryLock(filepath.Join(dir, liveFile))
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return live, nil
}

// count counts the displays whose live file is locked, and removes the
// directories of displays that died without cleaning up. The lock is
// held.
func (l layout) count() int {
	ents, err := os.ReadDir(l.displays())
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		dir := filepath.Join(l.displays(), e.Name())
		lk, err := paths.TryLock(filepath.Join(dir, liveFile))
		if errors.Is(err, paths.ErrLocked) {
			n++
			continue
		}
		if err == nil {
			lk.Unlock()
		}
		os.RemoveAll(dir)
	}
	return n
}

// StartAllowance is the least time a container that never had a display
// waits before it stops, whatever the grace: the session that created
// it registers its display only after probing the container's ports and
// starting `helper display`, and a shorter grace would stop the
// container under it, and under every retry.
const StartAllowance = time.Minute

// idleState is when the display count last dropped to zero (or the
// container started) and whether the container has had a display.
type idleState struct {
	since time.Time
	seen  bool
}

// reapOnce counts the displays and reports whether the container should
// stop now, having marked it closing.
func (l layout) reapOnce(idle *idleState, grace time.Duration, now time.Time) bool {
	lk, err := paths.LockFile(l.lock())
	if err != nil {
		return false
	}
	defer lk.Unlock()
	if l.count() > 0 {
		idle.since, idle.seen = now, true
		return false
	}
	wait := grace
	if !idle.seen {
		wait = max(grace, StartAllowance)
	}
	if now.Sub(idle.since) < wait {
		return false
	}
	f, err := paths.CreatePrivate(l.closing())
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// status is the displays in use and whether the container is closing.
func (l layout) status() Status {
	var st Status
	if _, err := os.Lstat(l.closing()); err == nil {
		st.Closing = true
	}
	if err := l.ensure(); err == nil {
		if lk, err := paths.LockFile(l.lock()); err == nil {
			st.Displays = l.count()
			lk.Unlock()
		}
	}
	return st
}

// container is `helper container --grace D`.
func (h *cmd) container(args []string) error {
	fs := h.flags("container")
	grace := fs.Duration("grace", time.Minute, "how long the container stays without displays")
	if err := fs.Parse(args); err != nil {
		return exitCode(2, nil)
	}
	if err := inContainer.ensure(); err != nil {
		return err
	}
	os.Remove(inContainer.closing())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	t := time.NewTicker(reapPoll)
	defer t.Stop()
	idle := idleState{since: time.Now()}
	for {
		select {
		case <-sig:
			return nil
		case <-h.ctx.Done():
			return nil
		case <-t.C:
		}
		if done := inContainer.reapOnce(&idle, *grace, time.Now()); done {
			return nil
		}
	}
}

// status is `helper status`.
func (h *cmd) status(args []string) error {
	return json.NewEncoder(h.stdout).Encode(inContainer.status())
}
