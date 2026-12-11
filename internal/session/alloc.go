// This file allocates session names and directories, and removes the
// directories of sessions that are gone.

package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// maxNameTries bounds the -2, -3... suffixes tried for a default name.
const maxNameTries = 1000

// allocName picks the session name and creates its directory with a
// first session.json (state starting), all under alloc.lock, so two
// sessions never get the same name. A directory is stale, and reused,
// only when its session.json is missing or parses and names a dead
// process. One whose session.json can't be read or parsed (too large, a
// newer schema, garbage) is left alone: it may belong to a live session.
// It also enforces session.max_sessions.
//
// An explicit name whose session is stopping is waited for, up to
// stoppingWait, so a stop followed at once by a start of the same name
// works.
func (s *server) allocName() (string, error) {
	deadline := time.Now().Add(stoppingWait)
	for {
		name, err := s.allocNameOnce()
		if !errors.Is(err, errNameStopping) || time.Now().After(deadline) {
			return name, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stoppingWait is how long allocName waits for a stopping session of an
// explicitly requested name to end.
const stoppingWait = 5 * time.Second

// errNameStopping wraps the error for an explicit name whose session is
// stopping.
var errNameStopping = errors.New("stopping")

func (s *server) allocNameOnce() (string, error) {
	p := s.o.Paths
	lock, err := paths.LockFile(p.AllocLock())
	if err != nil {
		return "", err
	}
	defer lock.Unlock()

	s.pruneStale()
	s.pruneGone()
	live, err := s.liveSessions()
	if err != nil {
		return "", err
	}
	if max := s.o.Config.Session.MaxSessions; live >= max {
		return "", fmt.Errorf("%d sessions are running, the most session.max_sessions allows", live)
	}
	base := s.o.Name
	if base == "" {
		base = proto.DefaultName(s.o.Cwd)
	}
	for n := 1; n <= maxNameTries; n++ {
		name := proto.NameCandidate(base, n)
		switch st := s.dirState(name); st {
		case dirLive:
			if s.o.Name != "" {
				if s.stateOf(name) == proto.StateStopping {
					return "", fmt.Errorf("a session named %q is still stopping: %w", name, errNameStopping)
				}
				return "", fmt.Errorf("a session named %q is already running", name)
			}
			continue
		case dirUnknown:
			if s.o.Name != "" {
				return "", fmt.Errorf("the session directory %s exists and its session.json can't be read; remove it if no session uses it", p.SessionDir(name))
			}
			continue
		case dirOtherNS:
			if s.o.Name != "" {
				return "", fmt.Errorf("the session directory %s belongs to a session in another pid namespace; remove it if no session uses it", p.SessionDir(name))
			}
			continue
		case dirStale, dirOtherBoot:
			if st == dirStale {
				s.endSurvivors(name)
			}
			if err := os.RemoveAll(p.SessionDir(name)); err != nil {
				return "", fmt.Errorf("removing the stale session directory: %w", err)
			}
		}
		if err := paths.CheckSocketPath(p.ControlSock(name)); err != nil {
			return "", err
		}
		if err := os.Mkdir(p.SessionDir(name), 0o700); err != nil {
			return "", err
		}
		s.dirCreated = true
		if err := paths.CheckPrivateDir(p.SessionDir(name)); err != nil {
			return "", err
		}
		s.mu.Lock()
		s.info.Name = name
		s.mu.Unlock()
		if err := s.saveInfo(); err != nil {
			return "", err
		}
		return name, nil
	}
	return "", fmt.Errorf("no free session name for %q", base)
}

type dirState int

const (
	dirFree dirState = iota
	dirLive
	dirStale
	// dirUnknown: session.json is there but can't be read or parsed.
	dirUnknown
	// dirOtherBoot: stale, from before a reboot. Removed without
	// signalling anything (endSurvivors is skipped).
	dirOtherBoot
	// dirOtherNS: written by a session in another pid namespace; treated
	// like dirUnknown.
	dirOtherNS
)

func (s *server) dirState(name string) dirState {
	p := s.o.Paths
	if _, err := os.Lstat(p.SessionDir(name)); errors.Is(err, fs.ErrNotExist) {
		return dirFree
	}
	b, err := paths.ReadFileNoFollow(p.SessionJSON(name), proto.MaxSessionJSON)
	if errors.Is(err, fs.ErrNotExist) {
		// allocName writes session.json under alloc.lock right after
		// creating the directory, so a directory without one is left
		// from a session that died in between.
		return dirStale
	}
	if err != nil {
		return dirUnknown
	}
	info, err := proto.ParseSessionInfo(b)
	if err != nil || info.Name != name || info.PID <= 0 {
		return dirUnknown
	}
	switch info.Foreign() {
	case proto.ForeignBoot:
		// Written before a reboot: nothing it names can be running,
		// and a pid with a matching start time is another process.
		return dirOtherBoot
	case proto.ForeignPIDNS:
		// A session in another pid namespace sharing this runtime
		// directory: its pid means nothing here, so it can't be told
		// dead and is left alone.
		return dirOtherNS
	}
	if !proc.Alive(s.sys, info.ID()) {
		return dirStale
	}
	return dirLive
}

// stateOf returns the state in name's session.json, or "".
func (s *server) stateOf(name string) string {
	b, err := paths.ReadFileNoFollow(s.o.Paths.SessionJSON(name), proto.MaxSessionJSON)
	if err != nil {
		return ""
	}
	info, err := proto.ParseSessionInfo(b)
	if err != nil {
		return ""
	}
	return info.State
}

// goneDirPrefix starts the name a session directory is renamed to before
// it is removed (removeSessionDir): ".gone-<pid>-<start>". It is not a
// valid session name, so nothing looks for a session there.
const goneDirPrefix = ".gone-"

// removeSessionDir removes this session's directory. Under alloc.lock
// it checks that the directory is still this session's and renames it
// out of the way, and only then removes it, outside the lock: a new
// session of the same name that starts meanwhile creates a fresh
// directory and never loses it to this removal.
func (s *server) removeSessionDir() {
	p := s.o.Paths
	dir := p.SessionDir(s.name)
	// Without the lock (an unwritable runtime directory) the removal
	// goes ahead unlocked; Unlock is a no-op on a nil Lock.
	lock, _ := paths.LockFile(p.AllocLock())
	if b, err := paths.ReadFileNoFollow(p.SessionJSON(s.name), proto.MaxSessionJSON); err == nil {
		if info, err := proto.ParseSessionInfo(b); err == nil && info.ID() != s.self {
			lock.Unlock()
			s.log.Warn("the session directory belongs to another session now; leaving it", "dir", dir, "pid", info.PID)
			return
		}
	}
	gone := filepath.Join(p.SessionsDir(), fmt.Sprintf("%s%d-%d", goneDirPrefix, s.self.PID, s.self.Start))
	switch err := os.Rename(dir, gone); {
	case err == nil:
		lock.Unlock()
		if err := os.RemoveAll(gone); err != nil {
			s.log.Error("removing the session directory", "err", err)
		}
	case errors.Is(err, fs.ErrNotExist):
		lock.Unlock()
	default:
		// Not renamed: remove it in place, still under the lock.
		if err := os.RemoveAll(dir); err != nil {
			s.log.Error("removing the session directory", "err", err)
		}
		lock.Unlock()
	}
}

// pruneGone removes directories left by removeSessionDir when their
// session died between the rename and the removal. alloc.lock is held.
func (s *server) pruneGone() {
	ents, err := os.ReadDir(s.o.Paths.SessionsDir())
	if err != nil {
		return
	}
	for _, e := range ents {
		rest, ok := strings.CutPrefix(e.Name(), goneDirPrefix)
		if !ok {
			continue
		}
		var id proc.Identity
		if _, err := fmt.Sscanf(rest, "%d-%d", &id.PID, &id.Start); err != nil || proc.Alive(s.sys, id) {
			continue
		}
		os.RemoveAll(filepath.Join(s.o.Paths.SessionsDir(), e.Name()))
	}
}

// liveSessions counts the session directories with a live session.
func (s *server) liveSessions() (int, error) {
	ents, err := os.ReadDir(s.o.Paths.SessionsDir())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		// A directory that can't be read may be a live session; it
		// counts against session.max_sessions.
		if !proto.ValidName(e.Name()) {
			continue
		}
		if st := s.dirState(e.Name()); st == dirLive || st == dirUnknown || st == dirOtherNS {
			n++
		}
	}
	return n, nil
}

// pruneStale removes the directories of sessions that ended without a
// teardown (SIGKILL, a crash), and their log directories unless
// session.keep_logs is set or another live session with the same name
// uses it. alloc.lock is held, so no session is being created meanwhile.
func (s *server) pruneStale() {
	p := s.o.Paths
	ents, err := os.ReadDir(p.SessionsDir())
	if err != nil {
		return
	}
	for _, e := range ents {
		name := e.Name()
		if !proto.ValidName(name) {
			continue
		}
		switch s.dirState(name) {
		case dirStale:
			s.endSurvivors(name)
		case dirOtherBoot:
		default:
			continue
		}
		if err := os.RemoveAll(p.SessionDir(name)); err != nil {
			s.log.Warn("removing a stale session directory", "dir", p.SessionDir(name), "err", err)
			continue
		}
		s.log.Info("removed the directory of a session that is gone", "name", name)
		if dir := p.SessionLogDir(name); !s.o.Config.Session.KeepLogs {
			l := s.lockLogs()
			if !s.logDirInUse(dir) {
				os.RemoveAll(dir)
			}
			if l != nil {
				l.Unlock()
			}
		}
	}
}
