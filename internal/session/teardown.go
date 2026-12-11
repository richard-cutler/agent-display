// This file is the end of a session: the ordered shutdown, the cleanup
// after a failed start, and the removal of the session's files.

package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// teardown is the shutdown, in the numbered steps below. killPrograms
// and the comments elsewhere refer to them by number.
func (s *server) teardown() {
	s.addAncestors()
	// 1. stopping, in session.json and to the dashboard. Taking startMu
	// waits for run and register requests in flight, so every program
	// they start is in s.runs before the programs are ended.
	s.startMu.Lock()
	s.mu.Lock()
	s.stopping = true
	s.info.State = proto.StateStopping
	s.info.Ask = nil
	info := s.info
	s.mu.Unlock()
	s.startMu.Unlock()
	if err := s.saveInfo(); err != nil {
		s.log.Error("writing session.json", "err", err)
	}
	why := s.endWhy
	if why == "" {
		why = s.stopReason()
	}
	s.logStopping(why)
	reg := s.registration()
	reg.Update(info)
	reg.Stopping()
	// The attach processes and the asker hear that the session ended.
	s.endAttaches()
	s.endAsk()

	// 2 and 3. The programs, the managed browser among them; one the
	// display runs itself is stopped through the display.
	s.killPrograms()
	s.stopHostBrowser()

	// 4. The control socket, then openbox, Xvnc and the bus.
	s.serveStop()
	<-s.serveDone
	os.Remove(s.ctlSock)
	if err := s.disp.Stop(context.Background()); err != nil {
		s.log.Error("stopping the desktop", "err", err)
	}
	reg.Close()
	s.regCancel()

	// 5. The session directory and the logs. The shim root's bin/ stays
	// as a tombstone (see paths.Paths.ShimRoot); its mtime says when the
	// session ended.
	s.endLife()
	s.ownerFd.Close()
	s.removeFiles()
	s.endShims()
	s.log.Info("stopped")
}

// undoStart cleans up after a failed start.
func (s *server) undoStart() {
	if s.serveStop != nil {
		s.serveStop()
		<-s.serveDone
	}
	if s.ctlSock != "" {
		os.Remove(s.ctlSock)
	}
	if s.disp != nil {
		s.killPrograms()
		s.disp.Stop(context.Background())
	}
	if r := s.registration(); r != nil {
		r.Close()
	}
	if s.regCancel != nil {
		s.regCancel()
	}
	s.endLife()
	if s.ownerFd != nil {
		s.ownerFd.Close()
	}
	s.removeFiles()
	if s.shimsMade {
		// Nothing outside the session saw these shims: env and run
		// need a ready session.
		os.RemoveAll(s.shimRoot())
	}
}

func (s *server) removeFiles() {
	// A track in flight must not write the pids file into a session
	// directory that is being removed (or into a new one of the same
	// name).
	s.pidsMu.Lock()
	s.pidsClosed = true
	s.pidsMu.Unlock()
	// Output of programs still holding a log pipe is dropped from now
	// on, so it can't recreate the log directory or rotate a log of a
	// new session with this name.
	s.logsEnded.Store(true)
	var recorded []string
	if s.dirCreated {
		recorded = s.recordedProfiles()
		s.removeSessionDir()
	}
	s.closeActionLog()
	if s.logFile != nil {
		s.logw.remove(s.logFile)
		s.logFile.Close()
		dir := s.o.Paths.SessionLogDir(s.name)
		l := s.lockLogs()
		if s.logMarker != "" {
			os.Remove(s.logMarker)
		}
		if !s.logDirInUse(dir) {
			// The browser profiles hold cookies and history of what the
			// agent browsed; session.keep_logs keeps logs only.
			s.removeProfiles(recorded)
			if !s.o.Config.Session.KeepLogs {
				os.RemoveAll(dir)
			}
		}
		if l != nil {
			l.Unlock()
		}
	}
}

// recordedProfiles reads the browser profiles open-url recorded in the
// session directory (paths.RecordBrowserProfile).
func (s *server) recordedProfiles() []string {
	b, err := paths.ReadFileNoFollow(s.o.Paths.BrowserProfilesRecord(s.name), 1<<20)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// removeProfiles removes the session's browser profiles: BrowserProfile,
// every snap profile of this session name
// (~/snap/*/common/agent-display/<name>) and the recorded ones.
//
// Whatever the record says, it removes only paths that
// paths.RemovableProfile accepts for this session's name.
func (s *server) removeProfiles(recorded []string) {
	p := s.o.Paths
	dirs := []string{p.BrowserProfile(s.name)}
	if g := p.SnapProfileGlob(s.name); g != "" {
		m, _ := filepath.Glob(g)
		dirs = append(dirs, m...)
	}
	dirs = append(dirs, recorded...)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if !p.RemovableProfile(s.name, d) {
			s.log.Warn("not removing a recorded browser profile outside the profile directories", "dir", d)
			continue
		}
		if err := os.RemoveAll(d); err != nil {
			s.log.Warn("removing the browser profile", "dir", d, "err", err)
		}
	}
}
