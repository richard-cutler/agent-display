package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// The shim root (paths.Paths.ShimRoot) outlives the session as a
// tombstone, so a shell which took the session's PATH from `env` keeps
// running shims, which refuse once the session is gone, instead of the
// real opener further down its PATH. A session touches its root every
// shimTouchEvery and when it ends, and then removes the shadow desktop
// files from its share/, so a tombstone is only the few small shim
// scripts and the OpenDesktopID file (see endShims). A starting session
// removes the roots of sessions that are gone and weren't touched for
// shimTombstoneAge, and of gone sessions beyond the newest
// shimTombstonesKept, so tombstones can't fill the runtime tmpfs. A live
// session's root is never removed.
const (
	shimTouchEvery     = time.Hour
	shimTombstoneAge   = 24 * time.Hour
	shimTombstonesKept = 50
)

// shimDataBudget bounds the time writeShims spends on shadow desktop
// files; the session starts with what was written by then. A variable
// for tests.
var shimDataBudget = 2 * time.Second

func (s *server) shimRoot() string {
	return s.o.Paths.ShimRoot(s.name, s.self.PID, s.self.Start)
}

func (s *server) shimDir() string {
	return s.o.Paths.ShimDir(s.name, s.self.PID, s.self.Start)
}

func (s *server) shimData() string {
	return s.o.Paths.ShimData(s.name, s.self.PID, s.self.Start)
}

// writeShimData is sessenv.WriteShimData; tests replace it.
var writeShimData = sessenv.WriteShimData

// writeShims prunes old tombstones, then writes the session's shims and
// its shim data directory (sessenv.WriteShims, sessenv.WriteShimData).
//
// Nothing in the user's mime lists or desktop files may make the start
// fail or wait more than shimDataBudget (plus a moment). The shadow
// files are written in a goroutine with that deadline, and writeShims
// stops waiting for it at the deadline even if a read is stuck in the
// kernel (a hung network mount, say). Only failing to create the shim
// directories themselves fails the start.
func (s *server) writeShims() error {
	s.pruneShims(now())
	if err := paths.MkdirPrivate(s.shimRoot()); err != nil {
		return err
	}
	s.shimsMade = true
	if err := sessenv.WriteShims(s.shimDir(), s.exe, sessenv.SessionID(s.self.PID, s.self.Start)); err != nil {
		return err
	}
	type result struct {
		rep sessenv.ShimDataReport
		err error
	}
	done := make(chan result, 1)
	deadline := time.Now().Add(shimDataBudget)
	data, shims, env, write := s.shimData(), s.shimDir(), s.o.Env, writeShimData
	go func() {
		rep, err := write(data, shims, env, deadline)
		done <- result{rep, err}
	}()
	t := time.NewTimer(shimDataBudget + 250*time.Millisecond)
	defer t.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			s.log.Warn("writing the shadow desktop files; links from copies of xdg-open run by absolute path may reach the real desktop", "err", r.err)
			return nil
		}
		if r.rep.TimedOut {
			s.log.Warn("writing the shadow desktop files took too long; started with those written so far", "written", r.rep.Written, "budget", shimDataBudget)
		}
		if r.rep.Capped {
			s.log.Warn("the mime lists name more handlers than get shadow desktop files", "max", sessenv.MaxShadows)
		}
		for _, f := range r.rep.TooLarge {
			s.log.Warn("skipped a mime list over the size cap; its handlers get no shadow desktop files", "file", f)
		}
		if r.rep.BareExec {
			s.log.Warn("the shim directory's path can't be written in a desktop file's Exec, so the shadow desktop files run the shims by name through PATH; a program with its own PATH may reach the real handler", "dir", shims)
		}
	case <-t.C:
		s.log.Warn("writing the shadow desktop files did not finish in time; started without waiting for it", "budget", shimDataBudget)
	}
	return nil
}

// touchShims sets the shim root's mtime to now.
func (s *server) touchShims() {
	if !s.shimsMade {
		return
	}
	t := now()
	if err := os.Chtimes(s.shimRoot(), t, t); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("touching the shim directory", "err", err)
	}
}

// endShims turns the shim root into a tombstone at teardown: bin/ stays,
// and so does share/applications/OpenDesktopID, whose Exec runs the
// tombstone's xdg-open shim. The xdg-mime shim of an ended session
// still names that id, and a copy of xdg-open that can't find it goes on
// to run-mailcap and mimeopen instead of getting the shim's refusal.
// Everything else in share/ (the per-app shadows and their aliases)
// goes. The mtime records when the session ended.
func (s *server) endShims() {
	if !s.shimsMade {
		return
	}
	if err := clearExcept(s.shimData(), "applications"); err != nil {
		s.log.Warn("removing the shadow desktop files", "err", err)
	}
	if err := clearExcept(filepath.Join(s.shimData(), "applications"), sessenv.OpenDesktopID); err != nil {
		s.log.Warn("removing the shadow desktop files", "err", err)
	}
	s.touchShims()
}

// clearExcept removes every entry of dir but keep. A missing dir is
// not an error.
func clearExcept(dir, keep string) error {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var first error
	for _, e := range ents {
		if e.Name() == keep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// pruneShims removes the shim roots of sessions whose process is gone
// and that weren't touched for shimTombstoneAge, and those of gone
// sessions beyond the newest shimTombstonesKept. Entries it can't parse,
// links and this session's own root are left alone.
func (s *server) pruneShims(t time.Time) {
	dir := s.o.Paths.ShimsDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type tomb struct {
		name  string
		mtime time.Time
	}
	var dead []tomb
	for _, e := range ents {
		id, ok := shimRootID(e.Name())
		if !ok || id == s.self {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil || !fi.IsDir() || proc.Alive(s.sys, id) {
			continue
		}
		dead = append(dead, tomb{e.Name(), fi.ModTime()})
	}
	slices.SortFunc(dead, func(a, b tomb) int { return b.mtime.Compare(a.mtime) })
	for i, d := range dead {
		if i < shimTombstonesKept && t.Sub(d.mtime) < shimTombstoneAge {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, d.name)); err != nil {
			s.log.Warn("removing an old shim directory", "dir", d.name, "err", err)
		}
	}
}

// shimRootID parses "<name>-<pid>-<start>".
func shimRootID(base string) (proc.Identity, bool) {
	i := strings.LastIndexByte(base, '-')
	if i <= 0 {
		return proc.Identity{}, false
	}
	j := strings.LastIndexByte(base[:i], '-')
	if j <= 0 {
		return proc.Identity{}, false
	}
	pid, err1 := strconv.Atoi(base[j+1 : i])
	start, err2 := strconv.ParseUint(base[i+1:], 10, 64)
	if err1 != nil || err2 != nil || pid <= 0 || start == 0 {
		return proc.Identity{}, false
	}
	return proc.Identity{PID: pid, Start: start}, true
}

// An input command killed with SIGKILL while xdotool held a key or
// button down leaves its holder record in input.lock (ctl clears it on
// every other path), and X repeats the key into the focused window
// until someone releases it. The session checks every inputWatchEvery
// and, when the record's process is gone, releases what is down
// (ctl.ReleaseLeftInput) instead of leaving that to the next input
// command.
const (
	inputWatchEvery = 250 * time.Millisecond
	// inputRetryAfter spaces out attempts that failed (no X tools, say).
	inputRetryAfter = 5 * time.Second
)

// releaseLeftInput is ctl.ReleaseLeftInput; tests replace it.
var releaseLeftInput = ctl.ReleaseLeftInput

// watchInputLock runs until the session's life ends.
func (s *server) watchInputLock() {
	tick := time.NewTicker(inputWatchEvery)
	defer tick.Stop()
	var failedAt time.Time
	for {
		select {
		case <-s.life.Done():
			return
		case <-tick.C:
		}
		if s.isStopping() || (!failedAt.IsZero() && time.Since(failedAt) < inputRetryAfter) {
			continue
		}
		t := s.target()
		if t.SessionDir == "" {
			continue
		}
		h, ok := leftHolder(filepath.Join(t.SessionDir, ctl.InputLockFile))
		if !ok || proc.Alive(s.sys, h.Identity) {
			continue
		}
		ctx, cancel := context.WithTimeout(s.life, 5*time.Second)
		released, err := releaseLeftInput(ctx, t)
		cancel()
		if err != nil {
			if failedAt.IsZero() {
				s.log.Warn("releasing input left by a killed input command", "holder", h.String(), "err", err)
			}
			failedAt = time.Now()
			continue
		}
		failedAt = time.Time{}
		if released {
			s.log.Info("released keys and buttons left by a killed input command", "holder", h.String())
		}
	}
}

// leftHolder reads the holder record in the input lock file at path.
func leftHolder(path string) (ctl.Holder, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return ctl.Holder{}, false
	}
	b, err := paths.ReadFileNoFollow(path, 4<<10)
	if err != nil {
		return ctl.Holder{}, false
	}
	var h ctl.Holder
	if json.Unmarshal(b, &h) != nil || h.PID <= 0 {
		return ctl.Holder{}, false
	}
	return h, true
}
