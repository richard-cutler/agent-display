// This file is the session's logging: session.log, the capped and
// rotated log files, and the pipes that carry program output into the
// run logs.

package session

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
)

// MaxLogBytes caps session.log and each run log. A log that would grow
// past it is renamed to <log>.1 (replacing an older one) and started
// again, so a log never takes more than twice this on disk and always
// keeps its newest part.
const MaxLogBytes = 10 << 20

// capFile is a log file that rotates at max bytes. After every Write the
// file at path holds at most max bytes, unless that one Write was larger
// on its own; it then goes whole into a fresh file.
//
// A failed rotation (or a log directory removed under the session)
// leaves the file closed; a later Write opens it again, at most once per
// reopenEvery, so a log comes back when the disk or directory does and
// never grows without bound while it can't rotate.
type capFile struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
	// closed is set by Close; Write then fails with os.ErrClosed.
	closed bool
	// failedAt is when the last open failed.
	failedAt time.Time
	// ended, when set and true, means the session has ended: Write then
	// drops everything (reporting success, so the pipe keeps draining)
	// and never opens, creates or renames anything, since the log
	// directory may now be a new same-name session's.
	ended *atomic.Bool
}

// reopenEvery spaces out attempts to open a log that couldn't be opened.
// A variable for tests.
var reopenEvery = time.Second

// openCapFile opens the log at path for appending (creating it 0600, not
// following a link) and rotates it at max bytes.
func openCapFile(path string, max int64) (*capFile, error) {
	f, err := paths.AppendPrivate(path)
	if err != nil {
		return nil, err
	}
	return newCapFile(f, path, max)
}

// newCapFile wraps f, open on path for appending.
func newCapFile(f *os.File, path string, max int64) (*capFile, error) {
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &capFile{path: path, max: max, f: f, size: fi.Size()}, nil
}

func (c *capFile) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, os.ErrClosed
	}
	if c.ended != nil && c.ended.Load() {
		if c.f != nil {
			c.f.Close()
			c.f = nil
		}
		return len(p), nil
	}
	if c.f == nil {
		if err := c.reopen(); err != nil {
			return 0, err
		}
	}
	if c.size > 0 && c.size+int64(len(p)) > c.max {
		if err := c.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := c.f.Write(p)
	c.size += int64(n)
	return n, err
}

// errLogDown is Write's error while the log can't be opened again yet.
var errLogDown = errors.New("the log file can't be written now")

// reopen opens the log again after a failure, recreating its directory.
func (c *capFile) reopen() error {
	if !c.failedAt.IsZero() && time.Since(c.failedAt) < reopenEvery {
		return errLogDown
	}
	f, err := func() (*os.File, error) {
		if err := paths.MkdirPrivate(filepath.Dir(c.path)); err != nil {
			return nil, err
		}
		return paths.AppendPrivate(c.path)
	}()
	if err == nil {
		var fi os.FileInfo
		if fi, err = f.Stat(); err == nil {
			c.f, c.size, c.failedAt = f, fi.Size(), time.Time{}
			return nil
		}
		f.Close()
	}
	c.failedAt = time.Now()
	return err
}

// rotate renames the log to <path>.1 and starts a new one. On failure
// the log stays closed until reopen succeeds, so it can't grow without
// bound.
func (c *capFile) rotate() error {
	c.f.Close()
	c.f = nil
	if err := os.Rename(c.path, c.path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.failedAt = time.Now()
		return err
	}
	f, err := paths.CreatePrivate(c.path)
	if err != nil {
		c.failedAt = time.Now()
		return err
	}
	c.f, c.size = f, 0
	return nil
}

func (c *capFile) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.f == nil {
		return nil
	}
	err := c.f.Close()
	c.f = nil
	return err
}

// logPipe returns the write end of a pipe for a program's stdout and
// stderr and copies what comes out of it into log, closing log once
// every writer has closed the pipe (the program and whatever inherited
// it). The caller closes w after starting the program. The copy runs in
// its own goroutine, never in exec.Cmd, so cmd.Wait doesn't wait for a
// daemonized child that keeps the pipe open. done is closed when the
// copy has ended.
//
// The read end stays open and drained until every writer has closed
// the pipe. A log that can't be written (disk full, its
// directory removed) loses that output, but the program never gets
// SIGPIPE or blocks on a full pipe because of it.
func logPipe(log *capFile) (w *os.File, done <-chan struct{}, err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		defer r.Close()
		defer log.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				log.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	return w, ch, nil
}

// logDrainWait is how long a detached run's end waits for its output to
// reach the log, so that a run reported ended has its log complete
// unless a child it left behind still holds the pipe.
const logDrainWait = time.Second

// openLog creates the log directory and adds session.log to the log.
//
// The log directory is keyed by name only, and two sessions with the
// same name can run at once under different runtime directories. Each
// session therefore puts a marker file .live-<pid>-<start> in it, and
// the directory is cleared at start and removed at the end (without
// session.keep_logs) only when no other live session's marker is there.
//
// paths.LogLock is held across the check, the cleanup and the marker's
// creation, so two same-name sessions starting together in different
// runtime directories can't remove each other's fresh directory.
func (s *server) openLog() error {
	dir := s.o.Paths.SessionLogDir(s.name)
	if l := s.lockLogs(); l != nil {
		defer l.Unlock()
	}
	if !s.logDirInUse(dir) {
		// Profiles left by a session that was killed.
		s.removeProfiles(nil)
		if !s.o.Config.Session.KeepLogs {
			os.RemoveAll(dir)
		}
	}
	if err := paths.MkdirPrivate(dir); err != nil {
		return err
	}
	marker := filepath.Join(dir, fmt.Sprintf("%s%d-%d", logMarkerPrefix, s.self.PID, s.self.Start))
	mf, err := paths.CreatePrivate(marker)
	if err != nil {
		return err
	}
	mf.Close()
	s.logMarker = marker
	f, err := openCapFile(s.o.Paths.SessionLog(s.name), MaxLogBytes)
	if err != nil {
		return err
	}
	s.logFile = f
	s.logw.add(f)
	s.openActionLog()
	return nil
}

const logMarkerPrefix = ".live-"

// lockLogs takes paths.LogLock, or returns nil when the state directory
// can't hold it (read-only, say); the log then works as without it.
func (s *server) lockLogs() *paths.Lock {
	if err := paths.MkdirPrivate(s.o.Paths.State); err != nil {
		return nil
	}
	l, err := paths.LockFile(s.o.Paths.LogLock())
	if err != nil {
		return nil
	}
	return l
}

// logDirInUse reports whether dir holds the marker of a live session
// other than this one.
func (s *server) logDirInUse(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		rest, ok := strings.CutPrefix(e.Name(), logMarkerPrefix)
		if !ok {
			continue
		}
		var id proc.Identity
		if _, err := fmt.Sscanf(rest, "%d-%d", &id.PID, &id.Start); err != nil || id == s.self {
			continue
		}
		if proc.Alive(s.sys, id) {
			return true
		}
	}
	return false
}

// openRunLog creates the log of a detached program: <n>.log with the
// first n from nextLog on for which neither <n>.log nor its rotated
// <n>.log.1 exists, so a kept log of an earlier session
// (session.keep_logs) or of a session with the same name is never
// appended to or rotated over. The log rotates at MaxLogBytes. It
// recreates the directory if it went away.
func (s *server) openRunLog() (string, *capFile, error) {
	if err := paths.MkdirPrivate(s.o.Paths.SessionLogDir(s.name)); err != nil {
		return "", nil, err
	}
	for range 10000 {
		s.mu.Lock()
		s.nextLog++
		n := s.nextLog
		s.mu.Unlock()
		p := s.o.Paths.RunLog(s.name, n)
		if _, err := os.Lstat(p + ".1"); err == nil {
			continue
		}
		f, err := paths.CreateExclPrivate(p)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		cf, err := newCapFile(f, p, MaxLogBytes)
		if cf != nil {
			cf.ended = &s.logsEnded
		}
		return p, cf, err
	}
	return "", nil, errors.New("no free log file name")
}

// logWriter copies the log to stderr and session.log. A writer that
// fails with an error that means its reader or terminal is gone (EPIPE
// once SIGPIPE is taken, EIO from a hung-up terminal, a closed file) is
// dropped, so the rest of the log still reaches session.log.
type logWriter struct {
	mu sync.Mutex
	ws []io.Writer
}

func (l *logWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.ws[:0]
	for _, w := range l.ws {
		if _, err := w.Write(p); err != nil && brokenWriter(err) {
			continue
		}
		kept = append(kept, w)
	}
	for i := len(kept); i < len(l.ws); i++ {
		l.ws[i] = nil
	}
	l.ws = kept
	return len(p), nil
}

func brokenWriter(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EBADF) ||
		errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}

func (l *logWriter) add(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ws = append(l.ws, w)
}

func (l *logWriter) remove(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, x := range l.ws {
		if x == w {
			l.ws = append(l.ws[:i], l.ws[i+1:]...)
			return
		}
	}
}
