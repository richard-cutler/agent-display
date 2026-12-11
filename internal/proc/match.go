package proc

import (
	"sync"
	"time"
)

// Checks that recognise a process by something other than its place in
// the process tree: the executable it runs, a flock it holds, or a
// variable in the environment it was started with.

// EnvMatch is a process whose environment has a key set to Value.
type EnvMatch struct {
	Identity
	Value string
}

// EnvScanTimeout is how long WithEnv waits for a scan.
const EnvScanTimeout = 3 * time.Second

// WithEnv returns the processes of the calling user whose environment
// (as the process was started: /proc/<pid>/environ on Linux,
// kern.procargs2 on macOS) has key set to one of values. It is
// WithEnvValues with EnvScanTimeout, without the values and the
// completeness flag.
func WithEnv(key string, values map[string]bool) []Identity {
	ms, _ := WithEnvValues(key, values, EnvScanTimeout)
	out := make([]Identity, len(ms))
	for i, m := range ms {
		out[i] = m.Identity
	}
	return out
}

// WithEnvValues scans the calling user's processes for key set to one
// of values and returns the matches found within timeout. complete is
// false when the scan didn't finish in time or skipped a process it
// couldn't safely read; a caller must then not conclude that no process
// carries a value.
//
// Reading another process's environment reads that process's memory
// (on Linux under its mmap lock), so a process stuck in uninterruptible
// sleep (state D, a hung FUSE or NFS mapping) can block the read for
// good. Invariants:
//   - processes in state D are skipped (and the scan marked incomplete);
//   - the scan runs in its own goroutine, and the caller never waits
//     longer than timeout;
//   - the pid a timed-out scan was blocked on is remembered, and later
//     scans skip it until that read returns, so a permanently stuck
//     process costs at most one blocked goroutine, not one per scan;
//   - a match is reported only if the process's start time is the same
//     before and after its environ was read, so a pid reused in between
//     never yields the new process's identity.
func WithEnvValues(key string, values map[string]bool, timeout time.Duration) (matches []EnvMatch, complete bool) {
	if len(values) == 0 {
		return nil, true
	}
	sc := &envScan{key: key, values: values}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc.run()
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return sc.result()
	case <-t.C:
		sc.mu.Lock()
		if sc.cur > 0 {
			stuckMu.Lock()
			stuck[sc.cur] = true
			stuckMu.Unlock()
		}
		sc.mu.Unlock()
		ms, _ := sc.result()
		return ms, false
	}
}

// stuck are pids whose environ read blocked past a scan's timeout.
var (
	stuckMu sync.Mutex
	stuck   = map[int]bool{}
)

func isStuck(pid int) bool {
	stuckMu.Lock()
	defer stuckMu.Unlock()
	return stuck[pid]
}

type envScan struct {
	key    string
	values map[string]bool

	mu         sync.Mutex
	cur        int
	matches    []EnvMatch
	incomplete bool
}

func (sc *envScan) result() ([]EnvMatch, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return append([]EnvMatch(nil), sc.matches...), !sc.incomplete
}

func (sc *envScan) skip() {
	sc.mu.Lock()
	sc.incomplete = true
	sc.mu.Unlock()
}
