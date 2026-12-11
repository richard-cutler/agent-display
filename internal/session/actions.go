// This file is the session's action log: the entries in memory, the
// actions.log file, the action and actions ops, and the entries the
// session writes itself (spans of a person's input, detached programs
// exiting, the start and the stop).

package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// actionLog holds the newest proto.MaxActions entries and the open span
// of a person's input. Its mutex is taken before server.mu, never while
// holding it.
type actionLog struct {
	mu   sync.Mutex
	seq  int64
	ring []proto.Action
	// file is actions.log; nil when it couldn't be opened, and the log
	// then lives in memory only.
	file *capFile
	// span is the person's current span of input: from spanStart to the
	// last input at spanLast. spanOpen is false between spans.
	spanOpen            bool
	spanStart, spanLast time.Time
}

// openActionLog opens actions.log in the log directory, which openLog
// has made. A failure leaves the log in memory only.
func (s *server) openActionLog() {
	f, err := openCapFile(s.o.Paths.ActionLog(s.name), MaxLogBytes)
	if err != nil {
		s.log.Warn("the action log is kept in memory only", "err", err)
		return
	}
	// Once the session has ended, writes must not recreate the log
	// directory, which may then be a new same-name session's.
	f.ended = &s.logsEnded
	s.acts.mu.Lock()
	s.acts.file = f
	s.acts.mu.Unlock()
}

// closeActionLog closes actions.log before the log directory goes.
func (s *server) closeActionLog() {
	s.acts.mu.Lock()
	f := s.acts.file
	s.acts.file = nil
	s.acts.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

// addAction numbers a, caps its texts, keeps it in memory, appends it to
// actions.log and sends it to the dashboard. s.mu must not be held.
func (s *server) addAction(a proto.Action) {
	a.Args = slices.Clone(proto.CapArgv(a.Args, proto.MaxActionArgBytes))
	a.Error = proto.CutActionText(a.Error)
	a.Detail = proto.CutActionText(a.Detail)
	if a.Who != nil {
		a.Who = &proto.ActionWho{PID: a.Who.PID, Name: proto.CutProcessName(a.Who.Name)}
	}
	if a.Time.IsZero() {
		a.Time = now()
	}
	reg := s.registration()
	s.acts.mu.Lock()
	defer s.acts.mu.Unlock()
	s.acts.seq++
	a.Seq = s.acts.seq
	s.acts.ring = append(s.acts.ring, a)
	if n := len(s.acts.ring) - proto.MaxActions; n > 0 {
		s.acts.ring = slices.Delete(s.acts.ring, 0, n)
	}
	if s.acts.file != nil {
		if b, err := json.Marshal(a); err == nil {
			// A full disk or a removed directory loses the line; capFile
			// tries again later, and the entry stays in memory.
			s.acts.file.Write(append(b, '\n'))
		}
	}
	// Sent under the lock, so the dashboard gets the entries in order.
	reg.Action(a)
}

// actionOp is op action: the CLI's entry for a command that targeted
// this session. The session decides who sent it, from the connection's
// peer, and numbers it.
func (s *server) actionOp(ctx context.Context, req proto.Request) (any, error) {
	a := *req.Action
	a.Source = proto.ActionAgent
	a.PID, a.Signal, a.Detail = 0, "", ""
	a.Who = s.who(peerFrom(ctx))
	s.addAction(a)
	return proto.Empty{}, nil
}

// actionsOp is op actions: the newest req.Limit entries after req.After,
// oldest first, within proto.MaxActionsReplyBytes.
func (s *server) actionsOp(req proto.Request) (any, error) {
	limit := req.Limit
	if limit <= 0 || limit > proto.MaxActions {
		limit = proto.MaxActions
	}
	s.acts.mu.Lock()
	defer s.acts.mu.Unlock()
	var out []proto.Action
	size := 0
	for i := len(s.acts.ring) - 1; i >= 0 && len(out) < limit; i-- {
		a := s.acts.ring[i]
		if a.Seq <= req.After {
			break
		}
		b, err := json.Marshal(a)
		if err != nil {
			continue
		}
		if size += len(b) + 1; size > proto.MaxActionsReplyBytes {
			break
		}
		out = append(out, a)
	}
	slices.Reverse(out)
	if out == nil {
		out = []proto.Action{}
	}
	return proto.ActionsReply{Actions: out, Session: new(s.self)}, nil
}

// who names the process behind a request from peer: the owner computed
// from it with the owner rules, so two agents sharing the desktop are
// told apart, or peer itself when that walk finds no owner.
func (s *server) who(peer int) *proto.ActionWho {
	if peer <= 0 {
		return nil
	}
	p, err := s.sys.Owner(peer, resolve.RulesFrom(s.o.Config.Owner))
	if err != nil {
		if p, err = s.sys.Read(peer); err != nil {
			return &proto.ActionWho{PID: peer}
		}
	}
	return &proto.ActionWho{PID: p.PID, Name: processLabel(p)}
}

// whoText is who as text for a log line or a reason: "pid N name".
func whoText(w *proto.ActionWho) string {
	switch {
	case w == nil:
		return "an unknown process"
	case w.Name == "":
		return fmt.Sprintf("pid %d", w.PID)
	}
	return fmt.Sprintf("pid %d %s", w.PID, w.Name)
}

// noteHumanInput records a person's input at at (the dashboard's input
// message) for the span entries: it opens a span, extends the open one,
// or, when session.human_idle has passed since the open span's last
// input, ends that span and opens a new one.
func (s *server) noteHumanInput(at time.Time) {
	idle := s.o.Config.Session.HumanIdle.Duration
	s.acts.mu.Lock()
	var ended *proto.Action
	if s.acts.spanOpen && at.Sub(s.acts.spanLast) >= idle {
		e := s.spanEntryLocked()
		ended = &e
	}
	if !s.acts.spanOpen {
		s.acts.spanOpen, s.acts.spanStart, s.acts.spanLast = true, at, at
	} else if at.After(s.acts.spanLast) {
		s.acts.spanLast = at
	}
	s.acts.mu.Unlock()
	if ended != nil {
		s.addAction(*ended)
	}
}

// endHumanSpan writes the entry for the open span of a person's input
// once session.human_idle has passed since its last input, or at once
// when force is set (teardown).
func (s *server) endHumanSpan(force bool) {
	idle := s.o.Config.Session.HumanIdle.Duration
	s.acts.mu.Lock()
	if !s.acts.spanOpen || (!force && now().Sub(s.acts.spanLast) < idle) {
		s.acts.mu.Unlock()
		return
	}
	e := s.spanEntryLocked()
	s.acts.mu.Unlock()
	s.addAction(e)
}

// spanEntryLocked closes the open span and returns its entry. acts.mu
// is held.
func (s *server) spanEntryLocked() proto.Action {
	s.acts.spanOpen = false
	return proto.Action{
		Time: s.acts.spanStart, DurationMS: s.acts.spanLast.Sub(s.acts.spanStart).Milliseconds(),
		Source: proto.ActionPerson, Event: proto.ActionEventDesktop,
	}
}

// logAsk adds the entry for an ask that closed, how being one of the
// ask* constants (askEnded calls it). A person answering or declining in
// the dashboard is a person entry with the chosen label; another process
// doing it (by set) is an agent entry naming that process. The reply
// text stays out of the log. An ask withdrawn by its asker or ended by
// teardown is a session entry naming the asker. Each spans the time the
// ask was open.
func (s *server) logAsk(a proto.Ask, how string, res *proto.AskResult, by *proto.ActionWho) {
	// Local like the other entries' times; the ask keeps UTC for session.json.
	e := proto.Action{Time: a.Since.Local(), DurationMS: max(0, now().Sub(a.Since).Milliseconds())}
	switch how {
	case askAnswered, askDeclined:
		e.Source, e.Event = proto.ActionPerson, proto.ActionEventAnswered
		if by != nil {
			e.Source = proto.ActionAgent
			if by.PID > 0 {
				e.Who = by
			}
		}
		if how == askDeclined {
			e.Event = proto.ActionEventDeclined
		} else if res != nil {
			e.Detail = proto.CutActionText(res.Choice)
		}
	default:
		e.Source, e.Event, e.Detail = proto.ActionSession, proto.ActionEventWithdrawn, proto.ActionWithdrawnAsker
		if how == askStopped {
			e.Detail = proto.ActionWithdrawnStopped
		}
		if a.Asker.PID > 0 {
			e.Who = &proto.ActionWho{PID: a.Asker.PID, Name: a.Asker.Name}
		}
	}
	s.addAction(e)
}

// logStarted adds the session entry for a ready session, naming its
// owner.
func (s *server) logStarted(display string, w, h int) {
	s.addAction(proto.Action{
		Source: proto.ActionSession, Event: proto.ActionEventStarted,
		Detail: fmt.Sprintf("%dx%d on %s", w, h, display),
		Who:    &proto.ActionWho{PID: s.owner.PID, Name: processLabel(s.owner)},
	})
}

// logStopping adds the session entry for the start of teardown, after
// the entry for a span of input still open.
func (s *server) logStopping(why string) {
	s.endHumanSpan(true)
	s.addAction(proto.Action{Source: proto.ActionSession, Event: proto.ActionEventStopping, Detail: why})
}

// logExited adds the session entry for a detached program that exited.
func (s *server) logExited(info proto.RunInfo) {
	a := proto.Action{
		Time: info.StartedAt, Source: proto.ActionSession, Event: proto.ActionEventExited,
		PID: info.PID, Args: info.Argv, Exit: info.ExitCode, Signal: info.Signal,
	}
	if info.EndedAt != nil {
		a.DurationMS = info.EndedAt.Sub(info.StartedAt).Milliseconds()
	}
	s.addAction(a)
}
