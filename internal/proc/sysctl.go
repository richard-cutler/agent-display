package proc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Decoding for what the macOS reader (Sysctl) gets from the kernel. It
// has no build tag, so its tests run on Linux too.

// parseProcargs2 decodes a KERN_PROCARGS2 buffer: a 32-bit argc in host
// byte order (little endian on every Mac Go supports), the executable
// path the kernel used, NUL padding, argc NUL-terminated arguments, then
// the environment strings up to an empty string. What follows (the
// "apple" strings the kernel passes to dyld) is ignored.
//
// The padding is skipped as a run of NULs, so an empty first argument
// is lost; later empty arguments are kept, since arguments are counted.
func parseProcargs2(b []byte) (exe string, argv, env []string, err error) {
	if len(b) < 4 {
		return "", nil, nil, errors.New("procargs2: short buffer")
	}
	argc := int(int32(binary.LittleEndian.Uint32(b)))
	if argc < 0 {
		return "", nil, nil, fmt.Errorf("procargs2: argc %d", argc)
	}
	rest := b[4:]
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return "", nil, nil, errors.New("procargs2: unterminated executable path")
	}
	exe = string(rest[:i])
	rest = rest[i:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	for len(argv) < argc && len(rest) > 0 {
		s, tail, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			break
		}
		argv = append(argv, string(s))
		rest = tail
	}
	for len(rest) > 0 {
		s, tail, ok := bytes.Cut(rest, []byte{0})
		if !ok || len(s) == 0 {
			break
		}
		env = append(env, string(s))
		rest = tail
	}
	return exe, argv, env, nil
}

// startFromTimeval turns kp_proc.p_starttime into Identity.Start:
// microseconds since the Unix epoch. The kernel sets p_starttime once,
// when the process is forked, so the value never changes for a process.
func startFromTimeval(sec, usec int64) uint64 {
	if sec < 0 || usec < 0 {
		return 0
	}
	return uint64(sec)*1_000_000 + uint64(usec)
}

// darwinState maps kp_proc.p_stat to the letters Process.State uses on
// Linux. macOS has no state for uninterruptible sleep, so a Mac process
// is never 'D'.
func darwinState(stat int8) byte {
	switch stat {
	case 1: // SIDL, being forked
		return 'I'
	case 2: // SRUN
		return 'R'
	case 3: // SSLEEP
		return 'S'
	case 4: // SSTOP
		return 'T'
	case 5: // SZOMB
		return 'Z'
	}
	return 0
}

// cString returns b up to its first NUL.
func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// childTable is the children of each pid in one snapshot of the process
// table. The macOS reader walks descendants with it, since there every
// look at a process's children reads the whole table.
type childTable struct {
	present map[int]bool
	kids    map[int][]int
}

// newChildTable indexes a table given as pids and their parent pids.
// Children come out sorted.
func newChildTable(pids, ppids []int) childTable {
	t := childTable{present: map[int]bool{}, kids: map[int][]int{}}
	for i, pid := range pids {
		if pid <= 0 || t.present[pid] {
			continue
		}
		t.present[pid] = true
		if pp := ppids[i]; pp > 0 && pp != pid {
			t.kids[pp] = append(t.kids[pp], pid)
		}
	}
	for _, k := range t.kids {
		sort.Ints(k)
	}
	return t
}

// children returns pid's children, or an error wrapping ErrGone when pid
// isn't in the table.
func (t childTable) children(pid int) ([]int, error) {
	if !t.present[pid] {
		return nil, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	return append([]int(nil), t.kids[pid]...), nil
}

// envLookup returns the value of the first prefix entry in env that is
// one of values.
func envLookup(env []string, prefix string, values map[string]bool) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok && values[v] {
			return v, true
		}
	}
	return "", false
}
