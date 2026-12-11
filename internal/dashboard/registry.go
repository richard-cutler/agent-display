// The dashboard's table of sessions: the registration
// connections on dashboard.sock, viewer counts and human input.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// pingInterval is proto.PingInterval; tests shorten it.
var pingInterval = proto.PingInterval

// regWriteTimeout bounds one write on a registration connection.
const regWriteTimeout = 10 * time.Second

// regQueue is how many messages may wait for a registration connection's
// writer. A session that falls this far behind is dropped; it reconnects
// and sends its full state again.
const regQueue = 64

var errSessionStopped = errors.New("the session stopped")

// entry is one session the dashboard knows about.
type entry struct {
	info proto.SessionInfo
	runs []proto.RunInfo
	// reg is the registration connection; nil for a session known only
	// from the scan.
	reg *regConn
	// unregAt is when reg last became nil.
	unregAt  time.Time
	stopping bool

	viewers int
	streams map[*stream]struct{}
	// resize tracks viewer resizes until the desktop size is restored.
	resize *resizeState
	// restoring is the restore being tried right now (resize is nil
	// meanwhile); a viewer that resizes during the attempt starts from
	// its size.
	restoring *resizeState

	// Human input relayed by interactive streams.
	lastInput   time.Time
	humanActive bool
	humanTimer  *time.Timer
	inputSent   time.Time
	inputTimer  *time.Timer
}

// stream is one open viewer WebSocket.
type stream struct {
	cancel context.CancelCauseFunc
	// tile streams (grid thumbnails) don't count as viewers.
	tile bool
	// viewOnly streams send no input (tiles are view only too).
	viewOnly bool
}

func newEntry(info proto.SessionInfo) *entry {
	return &entry{info: info, streams: map[*stream]struct{}{}, stopping: info.State == proto.StateStopping}
}

func (e *entry) api() proto.APISession {
	cmd := e.info.Owner.Cmdline
	if cmd == nil {
		cmd = []string{}
	}
	return proto.APISession{
		Name:        e.info.Name,
		Display:     e.info.Display,
		Width:       e.info.Width,
		Height:      e.info.Height,
		State:       e.info.State,
		Owner:       proto.APIOwner{PID: e.info.Owner.PID, Exe: e.info.Owner.Exe, Cmdline: cmd},
		Cwd:         e.info.Cwd,
		StartedAt:   e.info.StartedAt,
		Viewers:     e.viewers,
		HumanActive: e.humanActive,
		Registered:  e.reg != nil,
		Ask:         e.info.Ask,
	}
}

func (e *entry) detail() proto.APISessionDetail {
	runs := make([]proto.RunInfo, 0, len(e.runs))
	for _, r := range e.runs {
		if r.Argv == nil {
			r.Argv = []string{}
		}
		runs = append(runs, r)
	}
	return proto.APISessionDetail{APISession: e.api(), Runs: runs}
}

// upsertRun replaces the run with the same ID or appends it, keeping the
// newest proto.MaxRuns.
func upsertRun(runs []proto.RunInfo, r proto.RunInfo) []proto.RunInfo {
	for i := range runs {
		if runs[i].ID == r.ID {
			runs[i] = r
			return runs
		}
	}
	runs = append(runs, r)
	if len(runs) > proto.MaxRuns {
		runs = append([]proto.RunInfo(nil), runs[len(runs)-proto.MaxRuns:]...)
	}
	return runs
}

func trimRuns(runs []proto.RunInfo) []proto.RunInfo {
	if len(runs) > proto.MaxRuns {
		runs = runs[len(runs)-proto.MaxRuns:]
	}
	return append([]proto.RunInfo(nil), runs...)
}

// list returns every session sorted by name. s.mu must be held.
func (s *server) list() proto.APISessionList {
	out := proto.APISessionList{Sessions: make([]proto.APISession, 0, len(s.sessions))}
	for _, e := range s.sessions {
		out.Sessions = append(out.Sessions, e.api())
	}
	sort.Slice(out.Sessions, func(i, j int) bool { return out.Sessions[i].Name < out.Sessions[j].Name })
	return out
}

// regConn is the dashboard's end of one registration connection.
type regConn struct {
	c      net.Conn
	out    chan []byte
	done   chan struct{}
	once   sync.Once
	missed atomic.Int32
}

func newRegConn(c net.Conn) *regConn {
	return &regConn{c: c, out: make(chan []byte, regQueue), done: make(chan struct{})}
}

func (r *regConn) close() {
	r.once.Do(func() {
		close(r.done)
		r.c.Close()
	})
}

// send queues a message without blocking; a full queue drops the
// connection.
func (r *regConn) send(m proto.RegMsg) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	select {
	case <-r.done:
	case r.out <- append(b, '\n'):
	default:
		r.close()
	}
}

func (r *regConn) writer() {
	for {
		select {
		case <-r.done:
			return
		case b := <-r.out:
			_ = r.c.SetWriteDeadline(time.Now().Add(regWriteTimeout))
			if _, err := r.c.Write(b); err != nil {
				r.close()
				return
			}
		}
	}
}

// pinger sends ping every pingInterval and drops the connection after
// proto.MissedPings pings without any message in between.
func (r *regConn) pinger() {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-r.done:
			return
		case <-t.C:
			if r.missed.Load() >= proto.MissedPings {
				r.close()
				return
			}
			r.missed.Add(1)
			r.send(proto.RegMsg{Type: proto.RegPing})
		}
	}
}

// decodeReg decodes a registration line leniently: unknown fields are
// ignored, and so are unknown types (by the caller).
func decodeReg(line []byte) (proto.RegMsg, error) {
	var m proto.RegMsg
	err := json.Unmarshal(line, &m)
	return m, err
}

// serveReg handles one connection on dashboard.sock.
func (s *server) serveReg(c net.Conn) {
	defer c.Close()
	if err := proto.CheckPeerUID(c); err != nil {
		s.log.Warn("registration refused", "err", err)
		return
	}
	lr := proto.NewLineReader(c, proto.MaxRegLine)
	_ = c.SetReadDeadline(time.Now().Add(registerTimeout))
	line, err := lr.Next()
	if err != nil {
		return
	}
	m, err := decodeReg(line)
	if err != nil || m.Type != proto.RegRegister || m.Session == nil || !proto.ValidName(m.Session.Name) {
		s.log.Warn("registration refused: the first message must be register with a valid session")
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	name := m.Session.Name
	rc := newRegConn(c)

	s.mu.Lock()
	if s.shutting {
		s.mu.Unlock()
		return
	}
	e := s.sessions[name]
	if e == nil {
		e = newEntry(*m.Session)
		s.sessions[name] = e
	}
	old := e.reg
	e.reg = rc
	e.info = *m.Session
	e.runs = trimRuns(m.Runs)
	e.stopping = false
	if e.info.State == proto.StateStopping {
		s.markStopping(e)
	}
	s.updateGrace()
	s.broadcastSession(e)
	n := e.viewers
	rc.send(proto.RegMsg{Type: proto.RegViewers, Viewers: &n})
	s.mu.Unlock()
	if old != nil {
		old.close()
	}
	s.log.Info("session registered", "name", name, "pid", m.Session.PID)

	go rc.writer()
	go rc.pinger()
	for {
		line, err := lr.Next()
		if err != nil {
			break
		}
		rc.missed.Store(0)
		m, err := decodeReg(line)
		if err != nil {
			continue
		}
		if !s.handleReg(name, rc, m) {
			break
		}
	}
	rc.close()
	s.regClosed(name, rc)
}

// handleReg applies one message from a registered session. It returns
// false when rc is no longer the session's current connection.
func (s *server) handleReg(name string, rc *regConn, m proto.RegMsg) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[name]
	if e == nil || e.reg != rc {
		return false
	}
	switch m.Type {
	case proto.RegUpdate:
		if m.Session != nil && m.Session.Name == name {
			old := size{e.info.Width, e.info.Height}
			e.info = *m.Session
			s.sizeReported(name, e, old)
			if e.info.State == proto.StateStopping {
				s.markStopping(e)
			} else if e.stopping {
				e.info.State = proto.StateStopping
			}
			s.broadcastSession(e)
		}
		if m.Run != nil {
			run := *m.Run
			if run.Argv == nil {
				run.Argv = []string{}
			}
			e.runs = upsertRun(e.runs, run)
			s.broadcast(proto.EventRun, proto.APIRunEvent{Name: name, Run: run})
		}
	case proto.RegStopping:
		e.info.State = proto.StateStopping
		s.markStopping(e)
		s.broadcastSession(e)
	case proto.RegAction:
		if m.Action != nil {
			s.broadcast(proto.EventAction, proto.APIActionEvent{Name: name, Action: *m.Action})
		}
	}
	return true
}

// markStopping records that the session is shutting down and ends its
// viewer streams with 4000. s.mu must be held.
func (s *server) markStopping(e *entry) {
	e.stopping = true
	for st := range e.streams {
		st.cancel(errSessionStopped)
	}
}

// regClosed handles the end of a registration connection: a stopping or
// dead session is removed; a live one stays, unregistered, and waits for
// its reconnect.
func (s *server) regClosed(name string, rc *regConn) {
	s.mu.Lock()
	e := s.sessions[name]
	if e == nil || e.reg != rc {
		s.mu.Unlock()
		return
	}
	e.reg = nil
	e.unregAt = time.Now()
	info, stopping := e.info, e.stopping
	s.mu.Unlock()

	alive := !stopping && s.alive(info)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[name] != e || e.reg != nil {
		return
	}
	if alive {
		s.broadcastSession(e)
	} else {
		s.remove(name, e)
		s.log.Info("session gone", "name", name)
	}
	s.updateGrace()
}

// remove forgets a session. s.mu must be held.
func (s *server) remove(name string, e *entry) {
	for st := range e.streams {
		st.cancel(errSessionStopped)
	}
	if e.resize != nil {
		e.resize = nil
		s.dropRestoreFile(name)
	}
	s.stopTimers(e)
	delete(s.sessions, name)
	now := time.Now()
	for n, at := range s.removed {
		if now.Sub(at) > time.Minute {
			delete(s.removed, n)
		}
	}
	s.removed[name] = now
	s.broadcast(proto.EventRemoved, proto.APIRemoved{Name: name})
}

func (s *server) stopTimers(e *entry) {
	if e.humanTimer != nil {
		e.humanTimer.Stop()
		e.humanTimer = nil
	}
	if e.inputTimer != nil {
		e.inputTimer.Stop()
		e.inputTimer = nil
	}
}

// addStream counts a new viewer stream. It returns false when the
// session is gone or stopping. s.mu must not be held.
func (s *server) addStream(name string, e *entry, st *stream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[name] != e || e.stopping || s.shutting {
		return false
	}
	e.streams[st] = struct{}{}
	if !st.tile {
		e.viewers++
		s.viewersChanged(e)
	}
	return true
}

func (s *server) removeStream(name string, e *entry, st *stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := e.streams[st]; !ok {
		return
	}
	delete(e.streams, st)
	if st.tile {
		return
	}
	e.viewers--
	if s.sessions[name] == e {
		s.viewersChanged(e)
	}
}

// viewersChanged tells the session and the SSE subscribers. s.mu must be
// held.
func (s *server) viewersChanged(e *entry) {
	if e.reg != nil {
		n := e.viewers
		e.reg.send(proto.RegMsg{Type: proto.RegViewers, Viewers: &n})
	}
	s.broadcastSession(e)
}

// noteInput records human input on an interactive stream. The session
// gets an input message at most once per proto.InputInterval; input
// held back by the limit is sent when the interval ends, so the session
// always learns the latest time.
func (s *server) noteInput(name string, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[name] != e {
		return
	}
	now := time.Now()
	s.markHuman(name, e, now)
	if e.inputTimer != nil {
		// A late timer still sends the latest time; sending now as well
		// would put two messages within the interval.
		return
	}
	if since := now.Sub(e.inputSent); since >= proto.InputInterval {
		s.sendInput(e, now)
	} else {
		e.inputTimer = time.AfterFunc(proto.InputInterval-since, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			e.inputTimer = nil
			if s.sessions[name] == e {
				s.sendInput(e, e.lastInput)
			}
		})
	}
}

// noteAction records a person's action on the page that changes the
// desktop (a focus from the windows list) as human input. Unlike
// noteInput it tells the session at once, so an agent command right
// after it is refused; a person clicks far less often than the input
// interval limit is meant for.
func (s *server) noteAction(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[name]
	if e == nil {
		return
	}
	now := time.Now()
	s.markHuman(name, e, now)
	if e.inputTimer != nil {
		e.inputTimer.Stop()
		e.inputTimer = nil
	}
	s.sendInput(e, now)
}

// markHuman records input at now and turns human_active on. s.mu must
// be held.
func (s *server) markHuman(name string, e *entry, now time.Time) {
	e.lastInput = now
	idle := s.cfg.Session.HumanIdle.Duration
	if e.humanTimer == nil {
		e.humanTimer = time.AfterFunc(idle, func() { s.humanCheck(name, e) })
	} else {
		e.humanTimer.Reset(idle)
	}
	if !e.humanActive {
		e.humanActive = true
		s.broadcastSession(e)
	}
}

func (s *server) sendInput(e *entry, at time.Time) {
	e.inputSent = time.Now()
	if s.o.inputSent != nil {
		s.o.inputSent(at, e.inputSent)
	}
	if e.reg != nil {
		at := at
		e.reg.send(proto.RegMsg{Type: proto.RegInput, At: &at})
	}
}

// isHumanActive reports human_active. An interactive stream passes a
// hover to the desktop only while it is on, so a pointer crossing the
// viewer doesn't count as input until the person clicks, scrolls or
// presses a key, and again not once session.human_idle has passed.
func (s *server) isHumanActive(name string, e *entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[name] == e && e.humanActive
}

// humanCheck turns human_active off once session.human_idle has passed
// since the last input.
func (s *server) humanCheck(name string, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[name] != e || !e.humanActive {
		return
	}
	idle := s.cfg.Session.HumanIdle.Duration
	if left := idle - time.Since(e.lastInput); left > 0 {
		if e.humanTimer != nil {
			e.humanTimer.Reset(left)
		}
		return
	}
	e.humanActive = false
	s.broadcastSession(e)
}

// sendStop asks a session to stop: over its registration when it has
// one, else (nil returned with ok false) the caller uses control.sock.
func (s *server) sendStop(name string) (found, viaReg bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[name]
	if e == nil {
		return false, false
	}
	if e.reg != nil {
		e.reg.send(proto.RegMsg{Type: proto.RegStop})
		return true, true
	}
	return true, false
}
