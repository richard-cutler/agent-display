// Putting a desktop back to its size after viewers resized it, and
// keeping pending restores on disk for the next dashboard.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// The smallest desktop a viewer may ask for, session.MinWidth and
// session.MinHeight (the session package can't be imported here).
const (
	minDesktopWidth  = 320
	minDesktopHeight = 200
)

// maxAskedSizes bounds the sizes remembered for one restore. A viewer
// dragging its window edge asks for many; past the bound every size
// counts as asked.
const maxAskedSizes = 256

// restoreTimeout bounds the info and resize calls of one restore. It is
// longer than the session's wait for the input lock (3 s), so a busy
// desktop answers "busy" before the call gives up.
var restoreTimeout = 10 * time.Second

// restoreRetryFirst and restoreRetryMax are the first and the longest
// wait before a restore that found the session busy or not answering is
// tried again; tests shorten them.
var (
	restoreRetryFirst = time.Second
	restoreRetryMax   = 30 * time.Second
)

type size struct{ w, h int }

// resizeState is what the dashboard remembers about viewer resizes of
// one session: the size before the first SetDesktopSize from any viewer
// stream, the streams that sent one, and the sizes they asked for. When
// the last of those streams closes, for whatever reason, the desktop
// goes back to that size (restoreSize).
type resizeState struct {
	from     size
	streams  map[*stream]struct{}
	asked    map[size]struct{}
	overflow bool
	// loaded is set for a restore an earlier dashboard left in
	// restoreFiles: no stream of this dashboard resized the desktop yet.
	loaded bool
	// due is set once restoreGrace has passed for a loaded restore.
	due bool
	// retries counts the attempts that found the session busy or not
	// answering.
	retries int
}

// restoreGrace is how long a restore loaded at startup waits for the
// viewers of the previous dashboard to reconnect; tests shorten it.
var restoreGrace = 10 * time.Second

// record is the state restoreFiles keeps for the session with id.
func (r *resizeState) record(name string, id proto.Identity) restoreRecord {
	rec := restoreRecord{Name: name, PID: id.PID, Start: id.Start, From: [2]int{r.from.w, r.from.h}, Overflow: r.overflow}
	for z := range r.asked {
		rec.Asked = append(rec.Asked, [2]int{z.w, z.h})
	}
	sort.Slice(rec.Asked, func(i, j int) bool {
		a, b := rec.Asked[i], rec.Asked[j]
		return a[0] < b[0] || a[0] == b[0] && a[1] < b[1]
	})
	return rec
}

// noteResize is the bridge's Resize callback for an interactive stream:
// it runs before the SetDesktopSize is forwarded. s.mu must not be held.
func (s *server) noteResize(name string, e *entry, st *stream, w, h int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[name] != e {
		return
	}
	if e.resize == nil {
		// The size the session last reported. It trails the desktop by
		// up to a second (the session's size poll), which only matters
		// if something else resized it just before.
		e.resize = &resizeState{
			from:    size{e.info.Width, e.info.Height},
			streams: map[*stream]struct{}{},
			asked:   map[size]struct{}{},
		}
		if p := e.restoring; p != nil {
			// A restore is being tried: the desktop is still at a size a
			// viewer asked for, so keep the size from before the first
			// resize, and what was asked for (runRestore merges the
			// same when the attempt ends; this covers a dashboard killed
			// before then).
			e.resize.from = p.from
			for z := range p.asked {
				e.resize.asked[z] = struct{}{}
			}
			e.resize.overflow = p.overflow
		}
	}
	r := e.resize
	z := size{w, h}
	if z == r.from {
		// The viewer asks for the size from before the first resize: it
		// left Resize desktop in the page. It has nothing left to
		// restore.
		s.endResize(name, e, r, st)
		return
	}
	r.streams[st] = struct{}{}
	r.loaded = false
	if _, ok := r.asked[z]; ok || r.overflow && len(r.asked) >= maxAskedSizes {
		return
	}
	if len(r.asked) < maxAskedSizes {
		r.asked[z] = struct{}{}
	} else {
		r.overflow = true
	}
	s.persistRestore(name, e)
}

// endResize takes st out of r's streams. When none is left, the restore
// is done: the desktop is at the size it goes back to, or the agent
// resized it since. s.mu must be held.
func (s *server) endResize(name string, e *entry, r *resizeState, st *stream) {
	delete(r.streams, st)
	if len(r.streams) > 0 {
		return
	}
	e.resize = nil
	if e.restoring == nil {
		// While a restore is tried its file stays: runRestore removes
		// it, or saves it again when the attempt is to be retried.
		s.dropRestoreFile(name)
	}
}

// sizeReported runs when the session reports a new desktop size, old
// being the one before. A restore that waits with no stream in Resize
// desktop (to be retried, or left by the previous dashboard) ends when
// the new size is the one it goes back to, or one no viewer asked for
// (the agent resized the desktop, and restoreSize would leave it).
// s.mu must be held.
func (s *server) sizeReported(name string, e *entry, old size) {
	r := e.resize
	cur := size{e.info.Width, e.info.Height}
	if r == nil || len(r.streams) > 0 || cur == old {
		return
	}
	if _, ok := r.asked[cur]; cur != r.from && (ok || r.overflow) {
		return
	}
	s.log.Info("viewer resize: no restore needed, the desktop size changed", "name", name, "size", sizeString(cur), "before", sizeString(r.from))
	s.endResize(name, e, r, nil)
}

// persistRestore writes e's pending restore to restoreFiles, so a
// dashboard that is killed before the viewers close leaves it for the
// next one. The write happens on its own goroutine; sequence numbers
// keep the last state. s.mu must be held.
func (s *server) persistRestore(name string, e *entry) {
	if e.resize == nil {
		s.dropRestoreFile(name)
		return
	}
	s.restoreSeq++
	rec := e.resize.record(name, e.info.ID())
	seq := s.restoreSeq
	s.restores.pending.Add(1)
	go func() {
		defer s.restores.pending.Add(-1)
		s.restores.save(rec, seq)
	}()
}

// dropRestoreFile removes name's restore file. s.mu must be held.
func (s *server) dropRestoreFile(name string) {
	s.restoreSeq++
	seq := s.restoreSeq
	s.restores.pending.Add(1)
	go func() {
		defer s.restores.pending.Add(-1)
		s.restores.remove(name, seq)
	}()
}

// loadRestores picks up the restores an earlier dashboard left: one for
// a session that is still the same process becomes its pending
// restore, which runs after restoreGrace unless a viewer resizes again
// by then; the others are removed. It runs after the first scan.
func (s *server) loadRestores() {
	recs := s.restores.loadAll(s.log)
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, rec := range recs {
		e := s.sessions[name]
		if e == nil || e.info.ID() != (proto.Identity{PID: rec.PID, Start: rec.Start}) || e.resize != nil || e.stopping {
			s.dropRestoreFile(name)
			continue
		}
		r := &resizeState{
			from:     size{rec.From[0], rec.From[1]},
			streams:  map[*stream]struct{}{},
			asked:    map[size]struct{}{},
			overflow: rec.Overflow,
			loaded:   true,
		}
		for _, a := range rec.Asked {
			r.asked[size{a[0], a[1]}] = struct{}{}
		}
		e.resize = r
		s.log.Info("viewer resize: a restore is pending from the previous dashboard", "name", name, "size", sizeString(r.from))
		time.AfterFunc(restoreGrace, func() {
			s.mu.Lock()
			r.due = true
			s.mu.Unlock()
			s.loadedRestoreDue(name, e, r)
		})
	}
}

// loadedRestoreDue runs restoreGrace after loadRestores, and again when
// an interactive stream closes while a loaded restore waits. The
// restore runs once no stream that resized the desktop and no
// interactive stream is left: an interactive viewer may still be in
// Resize desktop without having asked for a new size.
func (s *server) loadedRestoreDue(name string, e *entry, r *resizeState) {
	s.mu.Lock()
	if s.sessions[name] != e || e.resize != r || !r.loaded || !r.due || len(r.streams) > 0 || s.shutting {
		s.mu.Unlock()
		return
	}
	for st := range e.streams {
		if !st.viewOnly {
			s.mu.Unlock()
			return
		}
	}
	e.resize = nil
	gone := e.stopping
	if !gone {
		e.restoring = r
	}
	last := size{e.info.Width, e.info.Height}
	s.mu.Unlock()
	if gone {
		s.finishRestore(name, e)
		return
	}
	s.runRestore(name, e, r, last)
}

// finishRestore removes the restore file once the session of that name
// (e, or one that replaced it) has no pending restore.
func (s *server) finishRestore(name string, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.sessions[name]; cur != nil && (cur.resize != nil || cur.restoring != nil) {
		return
	}
	s.dropRestoreFile(name)
}

// streamClosed runs after a viewer stream has ended. If it was the last
// stream that resized the desktop, the desktop goes back to the size it
// had before the first resize. s.mu must not be held.
func (s *server) streamClosed(name string, e *entry, st *stream) {
	s.mu.Lock()
	r := e.resize
	if r == nil {
		s.mu.Unlock()
		return
	}
	if _, ok := r.streams[st]; !ok {
		loaded := r.loaded
		s.mu.Unlock()
		if loaded && !st.viewOnly {
			s.loadedRestoreDue(name, e, r)
		}
		return
	}
	delete(r.streams, st)
	if len(r.streams) > 0 {
		s.mu.Unlock()
		return
	}
	e.resize = nil
	gone := s.sessions[name] != e || e.stopping
	if !gone && r.from.w >= 1 && r.from.h >= 1 {
		e.restoring = r
	}
	last := size{e.info.Width, e.info.Height}
	s.mu.Unlock()
	if gone || r.from.w < 1 || r.from.h < 1 {
		s.finishRestore(name, e)
		return
	}
	s.runRestore(name, e, r, last)
}

// runRestore runs r's restore. When it is done (or can't ever be done)
// the restore file goes. When the session answered busy or didn't
// answer, r becomes e's pending restore again, its file stays, and it
// is tried again after a backoff, unless a viewer resizes again by then
// (that stream's close restores) or the session ends. s.mu must not be
// held; the caller has set e.restoring to r.
func (s *server) runRestore(name string, e *entry, r *resizeState, last size) {
	done := s.restoreSize(name, r, last)
	s.mu.Lock()
	if e.restoring == r {
		e.restoring = nil
	}
	s.mu.Unlock()
	if done {
		s.finishRestore(name, e)
		return
	}
	s.mu.Lock()
	if s.shutting || s.ctx.Err() != nil {
		// Leave the file for the next dashboard.
		s.mu.Unlock()
		return
	}
	if s.sessions[name] != e || e.stopping {
		s.mu.Unlock()
		s.finishRestore(name, e)
		return
	}
	if cur := e.resize; cur != nil {
		// A viewer resized while the restore was tried: its state
		// takes over, with the size from before the first resize.
		cur.from = r.from
		for z := range r.asked {
			if len(cur.asked) >= maxAskedSizes {
				cur.overflow = true
				break
			}
			cur.asked[z] = struct{}{}
		}
		cur.overflow = cur.overflow || r.overflow
		s.persistRestore(name, e)
		s.mu.Unlock()
		return
	}
	e.resize = r
	// Saved again: another restore that finished meanwhile may have
	// removed the file.
	s.persistRestore(name, e)
	wait := min(restoreRetryFirst<<min(r.retries, 10), restoreRetryMax)
	r.retries++
	gen := r.retries
	s.mu.Unlock()
	time.AfterFunc(wait, func() { s.restoreRetryDue(name, e, r, gen) })
}

// restoreRetryDue tries r again, if it is still e's pending restore and
// no viewer has resized the desktop since and no later attempt was
// scheduled (gen).
func (s *server) restoreRetryDue(name string, e *entry, r *resizeState, gen int) {
	s.mu.Lock()
	if s.shutting || s.sessions[name] != e || e.resize != r || r.retries != gen || len(r.streams) > 0 {
		s.mu.Unlock()
		return
	}
	e.resize = nil
	gone := e.stopping
	if !gone {
		e.restoring = r
	}
	last := size{e.info.Width, e.info.Height}
	s.mu.Unlock()
	if gone {
		s.finishRestore(name, e)
		return
	}
	s.runRestore(name, e, r, last)
}

// pendingRestore is the size the dashboard will put e's desktop back to
// once the viewers that resized it have closed, if any. s.mu must be
// held.
func (e *entry) pendingRestore() (size, bool) {
	r := e.resize
	if r == nil {
		r = e.restoring
	}
	if r == nil || r.from.w < 1 || r.from.h < 1 {
		return size{}, false
	}
	return r.from, true
}

// restoreSize puts the desktop back to r.from, unless something other
// than the viewers changed its size since (the agent's own resize): the
// live size must be r.from (nothing to do), or one the viewers asked
// for. last is the size the session last reported, used when it can't
// be asked.
// It returns false when the restore should be tried again: the session
// answered busy (an input command holds the desktop) or didn't answer.
func (s *server) restoreSize(name string, r *resizeState, last size) bool {
	ctx, cancel := context.WithTimeout(context.Background(), restoreTimeout)
	defer cancel()
	cur := last
	var info proto.InfoReply
	if err := proto.Call(ctx, s.p.ControlSock(name), proto.Request{Op: proto.OpInfo}, &info); err == nil && info.Width > 0 && info.Height > 0 {
		cur = size{info.Width, info.Height}
	}
	if cur == r.from {
		return true
	}
	if _, ok := r.asked[cur]; !ok && !r.overflow {
		s.log.Info("viewer resize: not restoring, the desktop was resized by something else",
			"name", name, "size", sizeString(cur), "before", sizeString(r.from))
		return true
	}
	err := proto.Call(ctx, s.p.ControlSock(name), proto.Request{Op: proto.OpResize, Width: r.from.w, Height: r.from.h}, &proto.Empty{})
	if err != nil {
		var re *proto.RemoteError
		if errors.As(err, &re) && re.Code != proto.CodeBusy {
			s.log.Warn("viewer resize: restoring the desktop size", "name", name, "size", sizeString(r.from), "err", err)
			return true
		}
		if r.retries == 0 {
			s.log.Info("viewer resize: restoring the desktop size later", "name", name, "size", sizeString(r.from), "err", err)
		}
		return false
	}
	s.log.Info("viewer resize: restored the desktop size", "name", name, "size", sizeString(r.from), "was", sizeString(cur))
	return true
}

func sizeString(z size) string { return fmt.Sprintf("%dx%d", z.w, z.h) }

// restoreFiles keeps pending restores on disk, one file per session in
// <runtime>/dashboard-restore/<name>.json (0600, in a 0700 directory),
// so a dashboard that is killed or crashes while a viewer has the
// desktop resized leaves the restore to the next dashboard.
type restoreFiles struct {
	dir string
	mu  sync.Mutex
	// seq is the newest write or remove done per name; older ones that
	// arrive later are skipped.
	seq map[string]uint64
	// pending counts the writes and removes in flight; the dashboard
	// waits for them before it returns.
	pending atomic.Int32
}

// RestoreDir is where pending restores are kept.
func RestoreDir(runtime string) string { return filepath.Join(runtime, "dashboard-restore") }

// maxRestoreFile bounds a restore file (256 sizes are about 4 KiB).
const maxRestoreFile = 64 << 10

// restoreRecord is one file's content.
type restoreRecord struct {
	Name     string   `json:"name"`
	PID      int      `json:"pid"`
	Start    uint64   `json:"start"`
	From     [2]int   `json:"from"`
	Asked    [][2]int `json:"asked"`
	Overflow bool     `json:"overflow,omitempty"`
}

func newRestoreFiles(runtime string) *restoreFiles {
	return &restoreFiles{dir: RestoreDir(runtime), seq: map[string]uint64{}}
}

func (f *restoreFiles) path(name string) string { return filepath.Join(f.dir, name+".json") }

// finish waits up to d for the writes and removes in flight, then
// removes the directory if it is empty.
func (f *restoreFiles) finish(d time.Duration) {
	for deadline := time.Now().Add(d); f.pending.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = os.Remove(f.dir)
}

// fresh reports whether seq is newer than what was last done for name,
// and records it. f.mu must be held.
func (f *restoreFiles) fresh(name string, seq uint64) bool {
	if seq <= f.seq[name] {
		return false
	}
	f.seq[name] = seq
	return true
}

func (f *restoreFiles) save(rec restoreRecord, seq uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fresh(rec.Name, seq) || !proto.ValidName(rec.Name) {
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := paths.MkdirPrivate(f.dir); err != nil {
		return
	}
	_ = paths.WriteFileAtomic(f.path(rec.Name), b, 0o600)
}

func (f *restoreFiles) remove(name string, seq uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fresh(name, seq) || !proto.ValidName(name) {
		return
	}
	_ = os.Remove(f.path(name))
}

// loadAll reads every valid restore file. Files that aren't valid are
// removed (a stray temporary file of a killed write included); nothing
// is followed through a symlink.
func (f *restoreFiles) loadAll(log *slog.Logger) map[string]restoreRecord {
	out := map[string]restoreRecord{}
	if err := paths.CheckPrivateDir(f.dir); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Warn("viewer resize: ignoring the restore directory", "err", err)
		}
		return out
	}
	ents, err := os.ReadDir(f.dir)
	if err != nil {
		return out
	}
	for _, d := range ents {
		p := filepath.Join(f.dir, d.Name())
		name, ok := strings.CutSuffix(d.Name(), ".json")
		if !ok || !proto.ValidName(name) {
			_ = os.Remove(p)
			continue
		}
		rec, err := readRestore(p)
		if err == nil && rec.Name != name {
			err = fmt.Errorf("it names session %q", rec.Name)
		}
		if err != nil {
			log.Warn("viewer resize: removing a restore file that isn't valid", "file", p, "err", err)
			_ = os.Remove(p)
			continue
		}
		out[name] = rec
	}
	return out
}

// readRestore reads and checks one restore file: a regular file owned
// by this user, opened without following a symlink or blocking on a
// FIFO, with sizes in range.
func readRestore(path string) (restoreRecord, error) {
	var rec restoreRecord
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if err != nil {
		return rec, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return rec, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Getuid()) || st.Mode&0o077 != 0 {
		return rec, errors.New("not a private regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRestoreFile+1))
	if err != nil {
		return rec, err
	}
	if len(b) > maxRestoreFile {
		return rec, errors.New("too large")
	}
	if err := proto.DecodeStrict(b, &rec); err != nil {
		return rec, err
	}
	ok := func(z [2]int) bool {
		return z[0] >= minDesktopWidth && z[1] >= minDesktopHeight && z[0] <= proto.MaxScreen && z[1] <= proto.MaxScreen
	}
	if rec.PID < 1 || rec.Start == 0 || !ok(rec.From) || len(rec.Asked) > maxAskedSizes {
		return rec, errors.New("bad values")
	}
	for _, a := range rec.Asked {
		if !ok(a) {
			return rec, errors.New("bad size")
		}
	}
	return rec, nil
}
