package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/dashboard"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
)

// macOS doesn't show which process holds an flock (proc.HoldsFlock), so
// the session pairs a check that the lock is held by someone with the
// record its holder writes after taking it.

// holdsDashboardLock reports whether p is the dashboard named in this
// runtime directory's dashboard.pid while dashboard.lock is held. The
// dashboard writes that file after it takes the lock and removes it
// before letting go.
func (s *server) holdsDashboardLock(p proc.Process) bool {
	b, err := paths.ReadFileNoFollow(dashboard.PIDFile(s.o.Paths.Runtime), 256)
	if err != nil {
		return false
	}
	var id proc.Identity
	if _, err := fmt.Sscanf(string(b), "%d %d", &id.PID, &id.Start); err != nil || id != p.Identity {
		return false
	}
	return flockHeld(s.o.Paths.DashboardLock())
}

// holdsFlockOn reports whether pid holds the input lock at path: the
// lock is held, and the holder record in it (ctl.Holder) names pid with
// its current start time and isn't a record left behind (Dirty). A live
// holder writes its record right after taking the lock and clears it
// before letting go, so a record naming a live process while the lock
// is held is that process's.
func holdsFlockOn(pid int, path string) bool {
	b, err := paths.ReadFileNoFollow(path, 4<<10)
	if err != nil {
		return false
	}
	var h ctl.Holder
	if json.Unmarshal(b, &h) != nil || h.PID != pid || h.Dirty || !proc.Alive(proc.Host, h.Identity) {
		return false
	}
	return flockHeld(path)
}

// flockHeld reports whether some process holds an exclusive flock on
// path: a shared lock on a new open file can't be taken. A lock taken
// here is let go at once.
func flockHeld(path string) bool {
	f, err := paths.OpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	return errors.Is(err, unix.EWOULDBLOCK)
}

// isZombie reports whether pid has exited and waits to be reaped, or is
// gone.
func isZombie(pid int) bool {
	p, err := proc.Host.Read(pid)
	if err != nil {
		return errors.Is(err, proc.ErrGone)
	}
	return p.Dead()
}
