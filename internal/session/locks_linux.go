package session

import (
	"bytes"
	"errors"
	"os"
	"strconv"

	"github.com/richard-cutler/agent-display/internal/proc"
)

// holdsFlock is proc.HoldsFlock; tests replace it.
var holdsFlock = proc.HoldsFlock

// holdsDashboardLock reports whether p holds the flock on a
// dashboard.lock (in any runtime directory), read from /proc.
func (s *server) holdsDashboardLock(p proc.Process) bool {
	_, ok := holdsFlock(p.PID, "dashboard.lock")
	return ok
}

// holdsFlockOn is proc.HoldsFlockOn.
var holdsFlockOn = proc.HoldsFlockOn

// isZombie reports whether /proc/<pid>/stat has state Z (or X).
func isZombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return false
	}
	return b[i+2] == 'Z' || b[i+2] == 'X'
}
