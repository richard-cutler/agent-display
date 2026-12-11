// This file tracks the programs started through `run` and ends them, and
// everything they left behind, at shutdown.

package session

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"golang.org/x/sys/unix"
)

// runEntry is one program started through `run`: a detached child of
// the session, or a registered foreground process watched with a pidfd.
type runEntry struct {
	info proto.RunInfo
	id   proc.Identity
	// cmd is set for detached runs; the session's goroutine waits for it.
	cmd *exec.Cmd
	// remote, set for a detached run whose program runs elsewhere (the
	// Docker backend's launch.Cmd.Signal), signals the program where it
	// runs. cmd is then only the local client (docker exec), which a
	// signal doesn't pass on, so signalAll calls remote instead.
	remote func(syscall.Signal) error
	done   chan struct{}
}

func (e *runEntry) ended() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// addRunLocked records a new run and returns it. s.mu is held.
func (s *server) addRunLocked(info proto.RunInfo, id proc.Identity, cmd *exec.Cmd) *runEntry {
	e := &runEntry{info: info, id: id, cmd: cmd, done: make(chan struct{})}
	s.runs = append(s.runs, e)
	// Forget the runs that ended first, beyond MaxRuns; running ones stay
	// tracked for teardown. Going by end time keeps a long-running
	// program that just ended listed in info for `wait --exit` to see.
	if len(s.runs) > proto.MaxRuns {
		var ended []*runEntry
		for _, r := range s.runs {
			if r.ended() {
				ended = append(ended, r)
			}
		}
		slices.SortStableFunc(ended, func(a, b *runEntry) int { return endedTime(a).Compare(endedTime(b)) })
		drop := ended[:min(len(s.runs)-proto.MaxRuns, len(ended))]
		s.runs = slices.DeleteFunc(s.runs, func(r *runEntry) bool { return slices.Contains(drop, r) })
	}
	return e
}

// endedTime is when e ended, the zero time if it has no end time.
func endedTime(e *runEntry) time.Time {
	if e.info.EndedAt == nil {
		return time.Time{}
	}
	return *e.info.EndedAt
}

// runInfosLocked returns the newest MaxRuns runs, oldest first, for the
// registration, whose messages are bounded by proto.MaxRegLine. s.mu is
// held.
func (s *server) runInfosLocked() []proto.RunInfo {
	runs := s.runs
	if len(runs) > proto.MaxRuns {
		runs = runs[len(runs)-proto.MaxRuns:]
	}
	out := make([]proto.RunInfo, len(runs))
	for i, r := range runs {
		out[i] = r.info
	}
	return out
}

// infoRunsLocked returns every run the session remembers, for the info
// op, oldest first: the newest MaxRuns, and before them the older ones
// still running or among the MaxRuns that ended last (addRunLocked), so
// `wait --exit` finds a long-running program after many newer runs and
// sees it end. The older ones go without their argv and working
// directory, which keeps the reply far below proto.MaxReplyBytes however
// many programs run. s.mu is held.
func (s *server) infoRunsLocked() []proto.RunInfo {
	cut := max(len(s.runs)-proto.MaxRuns, 0)
	out := make([]proto.RunInfo, len(s.runs))
	for i, r := range s.runs {
		out[i] = r.info
		if i < cut {
			out[i].Argv, out[i].Cwd = []string{}, ""
		}
	}
	return out
}

// endRun marks e ended and tells the dashboard.
func (s *server) endRun(e *runEntry, ps *os.ProcessState) {
	t := now()
	s.mu.Lock()
	e.info.EndedAt = &t
	if ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			e.info.Signal = unix.SignalName(ws.Signal())
		} else {
			c := ps.ExitCode()
			e.info.ExitCode = &c
		}
	}
	info := e.info
	close(e.done)
	var drop []string
	if e.cmd != nil && info.Log != "" {
		drop = s.pruneRunLogsLocked(info.Log)
	}
	s.mu.Unlock()
	for _, p := range drop {
		os.Remove(p)
		os.Remove(p + ".1")
	}
	s.log.Info("program ended", "run", info.ID, "pid", info.PID, "exit_code", exitText(info.ExitCode), "signal", info.Signal)
	s.registration().Run(info)
	if info.Detached {
		s.logExited(info)
	}
}

// keepRunLogs is how many logs of ended detached runs a session keeps
// while it runs, the same as the runs it reports (the dashboard lists
// them with their logs).
const keepRunLogs = proto.MaxRuns

// pruneRunLogsLocked adds the log of a detached run that ended and
// returns the logs to remove: those of ended runs beyond the newest
// keepRunLogs. s.mu is held.
func (s *server) pruneRunLogsLocked(log string) []string {
	s.endedLogs = append(s.endedLogs, log)
	if len(s.endedLogs) <= keepRunLogs {
		return nil
	}
	n := len(s.endedLogs) - keepRunLogs
	drop := slices.Clone(s.endedLogs[:n])
	s.endedLogs = slices.Delete(s.endedLogs, 0, n)
	return drop
}

// helperLister is implemented by displays whose helper processes are
// children of the session (x11), so killPrograms leaves them to
// Display.Stop.
type helperLister interface {
	HelperPIDs() []int
}

// protected reports whether shutdown must never signal id: init, the
// session itself, its ancestors (as they were at start, and as they are
// now), its owner, and its attach processes and co-owners, whatever was
// registered.
func (s *server) protected(id proc.Identity) bool {
	if id.PID <= 1 || id.PID == s.self.PID {
		return true
	}
	if id.PID == s.owner.PID && id.Start == s.owner.Start {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.ancestors, id) || s.owners.holds(id)
}

// addAncestors adds the session's current ancestors to s.ancestors. A
// parent that exits changes them, so teardown calls it again.
func (s *server) addAncestors() {
	chain, err := proc.Chain(s.sys, s.self.PID)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range chain[1:] {
		if !slices.Contains(s.ancestors, p.Identity) {
			s.ancestors = append(s.ancestors, p.Identity)
		}
	}
}

// isDashboard reports whether p is a real agent-display dashboard: it
// runs this session's executable (sameExe, so a copy or another program
// named agent-display doesn't count), was started as `dashboard`, and
// holds the flock on a dashboard.lock, which only the dashboard serving
// that runtime directory does. Dashboards outlive the sessions that
// spawned them, including ones spawned by a nested session started on
// this session's desktop.
func (s *server) isDashboard(p proc.Process) bool {
	if len(p.Argv) < 2 || p.Argv[1] != "dashboard" {
		return false
	}
	if !s.sameExe(p.PID) {
		return false
	}
	return s.holdsDashboardLock(p)
}

// isNestedSession reports whether p is another agent-display session
// process (started as `session` from this session's executable), for
// example one started by a program on this desktop. Teardown signals it
// but not its descendants: it ends its own programs and helpers in
// order. A program that only pretends to be one (same binary, argv
// "session") gains nothing: it is still signalled, and its descendants
// reparent to the nearest subreaper when it dies.
func (s *server) isNestedSession(p proc.Process) bool {
	return p.PID != s.self.PID && len(p.Argv) >= 2 && p.Argv[1] == "session" && s.sameExe(p.PID)
}

// sameExe reports whether pid runs this session's binary: the file at
// s.exe (also when it was replaced on disk since pid started), or the
// file this process runs (also when it was replaced since).
func (s *server) sameExe(pid int) bool {
	return proc.SameExe(pid, s.exe) || proc.SameExeAsSelf(pid)
}

// maxTracked bounds the remembered descendants of runs and the tokens.
const maxTracked = 4096

// A process stuck in the kernel (a hung FUSE or NFS mapping) can block
// a read of its /proc files for good, so no scan runs on the session's
// main loop and every wait for one is bounded. trackTimeout bounds a
// track's scan; tests shorten it per server.
const trackTimeout = 10 * time.Second

const (
	// teardownScanTimeout bounds each scan during teardown.
	teardownScanTimeout = 2 * time.Second
	// nestedGrace is how long teardown waits for a nested session to
	// finish its own teardown after SIGTERM (its programs get KillGrace,
	// each of its helpers x11.StopGrace) before it is killed.
	nestedGrace = 30 * time.Second
	// tokenMisses is how many complete scans in a row must find no
	// process carrying an ended run's token before it is dropped.
	tokenMisses = 2
)

// scanResult is one look at the processes teardown must end.
type scanResult struct {
	ids []proc.Identity
	// nested are the nested sessions among ids (isNestedSession).
	nested map[proc.Identity]bool
	// carried are the tokens some live process carries.
	carried map[string]bool
	// complete is false when the environ scan didn't finish or skipped a
	// process; carried may then lack tokens that are in use.
	complete bool
}

// targets returns the processes shutdown must end (see scan).
func (s *server) targets() []proc.Identity { return s.scan().ids }

// scan finds the processes shutdown must end: every descendant of the
// session except the display's helpers (detached programs, their
// children, reparented orphans), every live registered foreground
// process with its descendants, the remembered descendants of runs
// (s.tracked) that are still the same processes, with theirs, and the
// processes carrying a run token. Zombies, dashboards (isDashboard),
// protected processes and the descendants of nested sessions
// (isNestedSession) are left out; a dashboard's own children are not,
// and a nested session itself is in.
func (s *server) scan() scanResult {
	skip := map[int]bool{s.self.PID: true}
	if hl, ok := s.disp.(helperLister); ok {
		for _, p := range hl.HelperPIDs() {
			skip[p] = true
		}
	}
	// A dashboard this session spawned outlives it, with its children.
	for _, p := range spawnedDashboards() {
		skip[p] = true
		if ds, err := s.sys.Descendants(p); err == nil {
			for _, d := range ds {
				skip[d] = true
			}
		}
	}
	var found []proc.Identity
	res := scanResult{nested: map[proc.Identity]bool{}, carried: map[string]bool{}}
	seen := map[int]bool{}
	add := func(pid int) {
		if skip[pid] || seen[pid] {
			return
		}
		seen[pid] = true
		p, err := s.sys.Read(pid)
		if err != nil || p.Dead() || isZombie(pid) || s.protected(p.Identity) || s.isDashboard(p) {
			return
		}
		if s.isNestedSession(p) {
			res.nested[p.Identity] = true
		}
		found = append(found, p.Identity)
	}
	addTree := func(pid int) {
		add(pid)
		if ds, err := s.sys.Descendants(pid); err == nil {
			for _, d := range ds {
				add(d)
			}
		}
	}
	if ds, err := s.sys.Descendants(s.self.PID); err == nil {
		for _, pid := range ds {
			add(pid)
		}
	}
	s.mu.Lock()
	var roots []proc.Identity
	for _, r := range s.runs {
		if r.cmd == nil && !r.ended() {
			roots = append(roots, r.id)
		}
	}
	for id := range s.tracked {
		roots = append(roots, id)
	}
	tokens := make(map[string]bool, len(s.tokens))
	for t := range s.tokens {
		tokens[t] = true
	}
	s.mu.Unlock()
	// Programs started by runs carry sessenv.EnvRun, also after they
	// daemonize and reparent away from the run.
	matches, complete := s.withEnv(sessenv.EnvRun, tokens, envScanTimeout)
	res.complete = complete
	for _, m := range matches {
		roots = append(roots, m.Identity)
		res.carried[m.Value] = true
	}
	for _, id := range roots {
		// A protected process is never expanded either: its descendants
		// include the session and processes that aren't the session's.
		if s.protected(id) || !proc.Alive(s.sys, id) {
			continue
		}
		addTree(id.PID)
	}
	// What runs under a nested session is that session's to end.
	under := map[int]bool{}
	for id := range res.nested {
		if ds, err := s.sys.Descendants(id.PID); err == nil {
			for _, d := range ds {
				under[d] = true
			}
		}
	}
	for _, id := range found {
		if !under[id.PID] {
			res.ids = append(res.ids, id)
		}
	}
	for id := range res.nested {
		if under[id.PID] {
			// A session nested in a nested session is ended by the
			// one it runs under.
			delete(res.nested, id)
		}
	}
	return res
}

// envScanTimeout bounds the environ scan inside one scan.
const envScanTimeout = 3 * time.Second

// scanCall is a scan in flight.
type scanCall struct {
	done chan struct{}
	res  scanResult
}

// scanWithin runs scan in its own goroutine and waits up to timeout for
// it. At most one scan runs at a time, so a scan stuck in the kernel
// never piles up more goroutines behind it. A result returned with ok
// true comes from a scan that started after the call, so it sees every
// run added before the call.
func (s *server) scanWithin(timeout time.Duration) (scanResult, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		s.scanMu.Lock()
		c := s.scanCur
		started := false
		if c == nil {
			c = &scanCall{done: make(chan struct{})}
			s.scanCur = c
			started = true
			go func() {
				c.res = s.scan()
				s.scanMu.Lock()
				s.scanCur = nil
				s.scanMu.Unlock()
				close(c.done)
			}()
		}
		s.scanMu.Unlock()
		select {
		case <-c.done:
			if started {
				return c.res, true
			}
			// That scan started before this call; run a fresh one.
		case <-deadline.C:
			return scanResult{}, false
		}
	}
}

// known returns what the session knows without a scan: the remembered
// targets and the live runs. Teardown falls back to it when scans time
// out.
func (s *server) known() []proc.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []proc.Identity
	for id := range s.tracked {
		out = append(out, id)
	}
	for _, r := range s.runs {
		if !r.ended() && r.id.Start != 0 {
			out = append(out, r.id)
		}
	}
	return out
}

// trackIfIdle runs track unless one is already running. The main loop
// calls it in a goroutine, so a slow scan never delays signals, stop or
// size polling.
func (s *server) trackIfIdle() {
	if !s.trackMu.TryLock() {
		return
	}
	defer s.trackMu.Unlock()
	s.trackLocked()
}

// track remembers the current targets (programs, their descendants and
// what was remembered before and is still running), so a descendant of
// a foreground run that daemonizes and reparents away from it is still
// ended at teardown. It also drops the tokens of ended runs that no
// process carries any more (pruneTokensLocked) and writes the pids file
// that the next session uses if this one is killed without a teardown.
// The session calls it every second; a process that starts and escapes
// within one interval is missed.
func (s *server) track() {
	s.trackMu.Lock()
	defer s.trackMu.Unlock()
	s.trackLocked()
}

func (s *server) trackLocked() {
	res, ok := s.scanWithin(s.trackTimeout)
	if !ok {
		s.log.Warn("a process scan did not finish in time; a process may be stuck in the kernel", "timeout", s.trackTimeout)
		return
	}
	s.mu.Lock()
	next := make(map[proc.Identity]bool, len(res.ids))
	for _, id := range res.ids {
		if len(next) >= maxTracked {
			break
		}
		next[id] = true
	}
	if res.complete {
		s.pruneTokensLocked(res.carried)
	}
	changed := len(next) != len(s.tracked) || s.tokensChanged
	for id := range next {
		if !s.tracked[id] {
			changed = true
		}
	}
	s.tracked = next
	s.tokensChanged = false
	s.mu.Unlock()
	if changed {
		s.savePIDs()
	}
}

// pruneTokensLocked drops the token of a foreground run once the run has
// ended (or was forgotten) and tokenMisses complete scans in a row found
// no live process carrying it. The session's own token (for detached
// programs) is never dropped. A token is dropped only after a complete
// scan, never one that skipped a process. s.mu is held.
//
// A process that forks a child carrying the token and exits between two
// scans' reads of /proc can be missed by both, so the requirement of
// several misses narrows that window without closing it.
func (s *server) pruneTokensLocked(carried map[string]bool) {
	live := map[string]bool{sessenv.RunToken(s.self): true}
	for _, r := range s.runs {
		if r.cmd == nil && !r.ended() {
			live[sessenv.RunToken(r.id)] = true
		}
	}
	if s.tokenMiss == nil {
		s.tokenMiss = map[string]int{}
	}
	for t := range s.tokens {
		if live[t] || carried[t] {
			delete(s.tokenMiss, t)
			continue
		}
		s.tokenMiss[t]++
		if s.tokenMiss[t] >= tokenMisses {
			delete(s.tokens, t)
			delete(s.tokenMiss, t)
			s.tokensChanged = true
		}
	}
	for t := range s.tokenMiss {
		if !s.tokens[t] {
			delete(s.tokenMiss, t)
		}
	}
}

// savePIDs writes paths.RunPIDs from what the session knows now: a
// "b <boot id>" line, a "t <token>" line per sessenv.EnvRun value given
// to runs, and a "p <pid> <start>" line per tracked process and per run
// that hasn't ended. run and register call it before they reply, so a
// session killed right after still leaves the record for the next
// session start (endSurvivors). Writes happen in the order of their
// snapshots, and none once teardown removes the session directory.
func (s *server) savePIDs() {
	s.pidsMu.Lock()
	defer s.pidsMu.Unlock()
	if s.pidsClosed {
		return
	}
	var b []byte
	if id := proto.BootID(); id != "" {
		b = fmt.Appendf(b, "b %s\n", id)
	}
	s.mu.Lock()
	for t := range s.tokens {
		b = fmt.Appendf(b, "t %s\n", t)
	}
	seen := map[proc.Identity]bool{}
	n := 0
	add := func(id proc.Identity) {
		if id.Start == 0 || seen[id] || n >= maxTracked {
			return
		}
		seen[id] = true
		n++
		b = fmt.Appendf(b, "p %d %d\n", id.PID, id.Start)
	}
	for _, r := range s.runs {
		if !r.ended() {
			add(r.id)
		}
	}
	for id := range s.tracked {
		add(id)
	}
	s.mu.Unlock()
	if err := paths.WriteFileAtomic(s.o.Paths.RunPIDs(s.name), b, 0o600); err != nil && s.life.Err() == nil {
		s.log.Warn("writing the pids file", "err", err)
	}
}

// readPIDs parses a pids file written by savePIDs, up to maxTracked
// processes and tokens; malformed lines are skipped. boot is the boot
// id it was written in, "" for a file without one.
func readPIDs(b []byte) (ids []proc.Identity, tokens map[string]bool, boot string) {
	tokens = map[string]bool{}
	for line := range strings.SplitSeq(string(b), "\n") {
		var id proc.Identity
		if v, ok := strings.CutPrefix(line, "b "); ok {
			boot = v
			continue
		}
		if t, ok := strings.CutPrefix(line, "t "); ok && len(tokens) < maxTracked {
			var tid proc.Identity
			if _, err := fmt.Sscanf(t, "%d:%d", &tid.PID, &tid.Start); err == nil && sessenv.RunToken(tid) == t {
				tokens[t] = true
			}
			continue
		}
		if _, err := fmt.Sscanf(line, "p %d %d", &id.PID, &id.Start); err != nil || id.PID <= 1 || id.Start == 0 || len(ids) >= maxTracked {
			continue
		}
		ids = append(ids, id)
	}
	return ids, tokens, boot
}

// signaler is a pidfd that can signal its process (*proc.Pidfd).
type signaler interface {
	Signal(sig unix.Signal) error
}

// signalAll sends sig to each target through a pidfd opened for its
// identity (so a pid reused since targets read it is never hit), and to
// the process group of each detached program whose leader the session
// hasn't reaped yet (so the group id can't have been reused).
//
// A detached run with a remote signal (a command in the Docker
// backend's container) gets sig through it, before the display stops.
// Its local docker exec client is left alone unless sig is SIGKILL or
// the remote signal failed: the client exits with the command, and
// killing it first would cut the command's output.
func (s *server) signalAll(ids []proc.Identity, sig syscall.Signal) {
	s.mu.Lock()
	var groups []int
	type remoteRun struct {
		pid    int
		signal func(syscall.Signal) error
	}
	var remote []remoteRun
	for _, r := range s.runs {
		if r.cmd == nil || r.ended() {
			continue
		}
		if r.remote != nil {
			remote = append(remote, remoteRun{r.id.PID, r.remote})
			if sig != syscall.SIGKILL {
				continue
			}
		}
		groups = append(groups, r.id.PID)
	}
	s.mu.Unlock()
	clients := map[int]bool{}
	var wg sync.WaitGroup
	var failedMu sync.Mutex
	for _, r := range remote {
		clients[r.pid] = true
		wg.Go(func() {
			if err := r.signal(sig); err != nil {
				s.log.Warn("signalling a program in the container", "pid", r.pid, "signal", unix.SignalName(sig), "err", err)
				failedMu.Lock()
				groups = append(groups, r.pid)
				failedMu.Unlock()
			}
		})
	}
	wg.Wait()
	for _, g := range slices.Compact(slices.Sorted(slices.Values(groups))) {
		unix.Kill(-g, sig)
		delete(clients, g)
	}
	for _, id := range ids {
		if clients[id.PID] {
			continue
		}
		if !s.protected(id) {
			signalID(s.sys, id, sig)
		}
	}
}

// signalID sends sig to id through a pidfd when the sysOps gives one
// that can signal, else by pid after checking the start time.
func signalID(sys sysOps, id proc.Identity, sig syscall.Signal) {
	fd, err := sys.OpenPidfd(id)
	if err != nil {
		return
	}
	defer fd.Close()
	if sg, ok := fd.(signaler); ok {
		sg.Signal(sig)
		return
	}
	if p, err := sys.Read(id.PID); err == nil && p.Start == id.Start {
		unix.Kill(id.PID, sig)
	}
}

// detachedRunning reports whether a detached program hasn't been reaped.
func (s *server) detachedRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.cmd != nil && !r.ended() {
			return true
		}
	}
	return false
}

// teardownScan is a bounded scan for teardown. When the scan doesn't
// finish in time it falls back to what the session already knows
// (known), so a process stuck in the kernel can't stall the teardown.
func (s *server) teardownScan() scanResult {
	if res, ok := s.scanWithin(teardownScanTimeout); ok {
		return res
	}
	s.log.Warn("a process scan did not finish in time; using the processes already known", "timeout", teardownScanTimeout)
	var res scanResult
	for _, id := range s.known() {
		if proc.Alive(s.sys, id) && !s.protected(id) {
			res.ids = append(res.ids, id)
		}
	}
	return res
}

// killPrograms is steps 2 and 3 of the shutdown: SIGTERM to every
// program, up to KillGrace for them to exit, then SIGKILL. A nested
// session gets up to nestedGrace to finish its own teardown before it
// is killed, so its helpers are never killed ahead of it.
func (s *server) killPrograms() {
	res := s.teardownScan()
	if len(res.ids) == 0 && !s.detachedRunning() {
		return
	}
	s.log.Info("ending programs", "count", len(res.ids), "nested_sessions", len(res.nested))
	s.signalAll(res.ids, syscall.SIGTERM)
	start := time.Now()
	if s.waitGone(KillGrace) {
		return
	}
	res = s.teardownScan()
	var plain []proc.Identity
	for _, id := range res.ids {
		if !res.nested[id] {
			plain = append(plain, id)
		}
	}
	if len(plain) > 0 || s.detachedRunning() {
		s.log.Warn("killing programs left after SIGTERM", "count", len(plain))
		s.signalAll(plain, syscall.SIGKILL)
	}
	if len(res.nested) > 0 {
		if s.waitGone(nestedGrace - time.Since(start)) {
			return
		}
		res = s.teardownScan()
		s.log.Warn("killing nested sessions left after their grace", "count", len(res.nested))
		s.signalAll(res.ids, syscall.SIGKILL)
	}
	if !s.waitGone(2 * time.Second) {
		s.log.Error("programs still running after SIGKILL", "count", len(s.teardownScan().ids))
	}
}

// waitGone waits up to limit for every target to exit, reaping orphans
// as they do.
func (s *server) waitGone(limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		s.reapOrphans(true)
		if len(s.teardownScan().ids) == 0 && !s.detachedRunning() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// reapOrphans waits for zombie children of the session that nothing else
// waits for: orphans reparented to the subreaper. The session's own
// children (helpers, detached programs, tools run by package ctl) are
// waited for by their exec.Cmd, which does so as soon as they exit, so
// a zombie child is only reaped here once it has stayed a zombie for a
// second. immediate skips that delay, during shutdown.
func (s *server) reapOrphans(immediate bool) {
	kids, err := s.sys.Children(s.self.PID)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mine := map[int]bool{}
	for _, r := range s.runs {
		if r.cmd != nil && !r.ended() {
			mine[r.id.PID] = true
		}
	}
	if hl, ok := s.disp.(helperLister); ok {
		for _, p := range hl.HelperPIDs() {
			mine[p] = true
		}
	}
	for _, p := range spawnedDashboards() {
		mine[p] = true
	}
	t := now()
	present := map[int]bool{}
	for _, pid := range kids {
		present[pid] = true
		if mine[pid] || !isZombie(pid) {
			continue
		}
		first, ok := s.zombies[pid]
		if !ok {
			s.zombies[pid] = t
			if !immediate {
				continue
			}
		}
		if immediate || t.Sub(first) >= time.Second {
			var ws unix.WaitStatus
			unix.Wait4(pid, &ws, unix.WNOHANG, nil)
			delete(s.zombies, pid)
		}
	}
	for pid := range s.zombies {
		if !present[pid] {
			delete(s.zombies, pid)
		}
	}
}

func exitText(c *int) string {
	if c == nil {
		return ""
	}
	return strconv.Itoa(*c)
}

// endSurvivors ends the processes listed in the pids file of a stale
// session directory that are still the same processes (pid and start
// time): SIGTERM, up to 2 s, then SIGKILL. It leaves out what teardown
// would: protected processes and dashboards.
func (s *server) endSurvivors(name string) {
	b, err := paths.ReadFileNoFollow(s.o.Paths.RunPIDs(name), 1<<20)
	if err != nil {
		return
	}
	ids, tokens, boot := readPIDs(b)
	if boot != "" && proto.BootID() != "" && boot != proto.BootID() {
		// Written before a reboot: its pids and tokens name nothing
		// that is running now.
		return
	}
	ms, _ := s.withEnv(sessenv.EnvRun, tokens, envScanTimeout)
	for _, m := range ms {
		ids = append(ids, m.Identity)
	}
	var live []proc.Identity
	seen := map[proc.Identity]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		p, err := s.sys.Read(id.PID)
		if err != nil || p.Start != id.Start || p.Dead() || s.protected(id) || s.isDashboard(p) {
			continue
		}
		live = append(live, id)
	}
	if len(live) == 0 {
		return
	}
	s.log.Info("ending programs left by a session that was killed", "name", name, "count", len(live))
	for _, id := range live {
		signalID(s.sys, id, syscall.SIGTERM)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		left := live[:0]
		for _, id := range live {
			if proc.Alive(s.sys, id) && !isZombie(id.PID) {
				left = append(left, id)
			}
		}
		live = left
		if len(live) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, id := range live {
		signalID(s.sys, id, syscall.SIGKILL)
	}
}
