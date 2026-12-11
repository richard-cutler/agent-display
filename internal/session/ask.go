// This file is the ask and answer ops: an agent's question to a person,
// held open on the asking command's control connection until someone
// answers it in the dashboard (or with the answer command).

package session

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// openAsk is the session's open ask (server.ask).
type openAsk struct {
	info proto.Ask
	// result gets the answer, once; holdAsk writes it to the asker.
	result chan proto.AskResult
	// end is closed by teardown to tell the asker the session stopped.
	end chan struct{}
}

// askState is the server's ask bookkeeping. ask is guarded by
// server.mu.
type askState struct {
	ask *openAsk
	// wg counts the ask connections being held.
	wg sync.WaitGroup
}

// askEndWait bounds teardown's wait for the ask connection to close.
const askEndWait = 2 * time.Second

// askWrite bounds writing the result to the asker.
const askWrite = 5 * time.Second

// askOp opens an ask (proto.OpAsk). The request was validated. The reply
// is proto.AskReply, and then the connection stays open (proto.Hold)
// until the ask is answered, the asker closes the connection (which
// withdraws the ask), or the session stops. A second ask while one is
// open is refused with proto.CodeAskOpen, naming the open one.
func (s *server) askOp(ctx context.Context, req proto.Request) (any, error) {
	if s.isStopping() {
		return nil, errStopping
	}
	a := &openAsk{
		info: proto.Ask{
			ID:      newAskID(),
			Message: req.Message,
			Choices: slices.Clone(proto.AskChoices(req.Choices)),
			Input:   req.Input,
			Since:   now().UTC(),
			Asker:   s.asker(peerFrom(ctx)),
		},
		result: make(chan proto.AskResult, 1),
		end:    make(chan struct{}),
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, errStopping
	}
	if open := s.asks.ask; open != nil {
		s.mu.Unlock()
		return nil, &proto.RemoteError{Code: proto.CodeAskOpen, Message: askOpenMessage(open.info, now())}
	}
	s.asks.ask = a
	info := a.info
	s.info.Ask = &info
	s.asks.wg.Add(1)
	s.mu.Unlock()
	s.log.Info("ask opened", "id", info.ID, "asker_pid", info.Asker.PID, "asker", info.Asker.Name, "choices", len(info.Choices), "input", info.Input)
	s.publishInfo()
	return proto.Hold(proto.AskReply{Ask: info}, func(c net.Conn) { s.holdAsk(c, a) }), nil
}

// holdAsk keeps an ask connection open until the ask is answered (it
// writes the proto.AskResult), the asker closes the connection (the ask
// is withdrawn) or teardown ends it (it writes a proto.CodeStopping
// error).
func (s *server) holdAsk(c net.Conn, a *openAsk) {
	defer s.asks.wg.Done()
	defer c.Close()
	closed := make(chan struct{})
	go func() {
		// The asker sends nothing after its request; a read returns when
		// it closes the connection or exits.
		io.Copy(io.Discard, c)
		close(closed)
	}()
	select {
	case res := <-a.result:
		_ = c.SetWriteDeadline(time.Now().Add(askWrite))
		if err := proto.WriteLine(c, res); err != nil {
			s.log.Warn("the asker did not get the answer", "id", a.info.ID, "err", err)
		}
	case <-a.end:
		_ = c.SetWriteDeadline(time.Now().Add(askWrite))
		_ = proto.WriteLine(c, proto.ErrorReply{Error: errStopping.Message, Code: proto.CodeStopping})
	case <-closed:
		s.withdrawAsk(a)
	}
}

// withdrawAsk removes a if it is still the open ask: its asker went
// away (a timeout, a signal, or the process died).
func (s *server) withdrawAsk(a *openAsk) {
	s.mu.Lock()
	if s.asks.ask != a {
		s.mu.Unlock()
		return
	}
	s.asks.ask = nil
	s.info.Ask = nil
	s.mu.Unlock()
	s.askEnded(a.info, askWithdrawn, nil, nil)
	s.publishInfo()
}

// answerOp answers the open ask (proto.OpAnswer). The request was
// validated. req.ID must be the open ask's (else proto.CodeNoAsk), and
// req.Choice one of its choices unless req.Decline. Reply text needs an
// ask with Input, except when declining.
func (s *server) answerOp(ctx context.Context, req proto.Request) (any, error) {
	bad := func(format string, args ...any) error {
		return &proto.RemoteError{Code: proto.CodeBadRequest, Message: fmt.Sprintf(format, args...)}
	}
	s.mu.Lock()
	a := s.asks.ask
	switch {
	case s.stopping:
		s.mu.Unlock()
		return nil, errStopping
	case a == nil:
		s.mu.Unlock()
		return nil, &proto.RemoteError{Code: proto.CodeNoAsk, Message: "no ask is open on this session; it was answered or withdrawn"}
	case a.info.ID != req.ID:
		s.mu.Unlock()
		return nil, &proto.RemoteError{Code: proto.CodeNoAsk, Message: fmt.Sprintf("ask %s is no longer open", fence.OneLine(req.ID))}
	case !req.Decline && !slices.Contains(a.info.Choices, req.Choice):
		s.mu.Unlock()
		return nil, bad("%q is not one of the ask's choices (%s)", req.Choice, quoteList(a.info.Choices))
	case !req.Decline && req.Text != "" && !a.info.Input:
		s.mu.Unlock()
		return nil, bad("this ask has no text field")
	}
	s.asks.ask = nil
	s.info.Ask = nil
	s.mu.Unlock()
	res := proto.AskResult{Choice: req.Choice, Text: req.Text, Declined: req.Decline}
	how := askAnswered
	if req.Decline {
		how = askDeclined
	}
	// A person answers in the dashboard; any other caller (the answer
	// command) is a program answering for them, and is named.
	var by *proto.ActionWho
	if peer := peerFrom(ctx); !s.peerIsDashboard(peer) {
		by = cmp.Or(s.who(peer), &proto.ActionWho{})
	}
	// The entry goes in before the asker gets the answer, so it comes
	// before the entry the ask command sends when it returns.
	s.askEnded(a.info, how, &res, by)
	a.result <- res
	s.publishInfo()
	return proto.Empty{}, nil
}

// peerIsDashboard reports whether pid, a control connection's peer, is
// the dashboard this session is registered with: the process at the
// other end of the registration connection (registrar.Dashboard), with
// the same start time. Whatever binary it runs, only the dashboard
// serving dashboard.sock can be there. While the session isn't
// registered, no caller counts as the dashboard.
func (s *server) peerIsDashboard(pid int) bool {
	if pid <= 0 {
		return false
	}
	id, ok := s.registration().Dashboard()
	if !ok || id.PID != pid {
		return false
	}
	p, err := s.sys.Read(pid)
	return err == nil && p.Start == id.Start && !p.Dead()
}

// endAsk ends the open ask at teardown, telling its asker the session
// stopped, and waits up to askEndWait for the connection to close.
// stopping must be set already, so no ask opens after.
func (s *server) endAsk() {
	s.mu.Lock()
	a := s.asks.ask
	s.asks.ask = nil
	s.info.Ask = nil
	s.mu.Unlock()
	if a != nil {
		close(a.end)
		s.askEnded(a.info, askStopped, nil, nil)
	}
	done := make(chan struct{})
	go func() {
		s.asks.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(askEndWait):
		s.log.Warn("ask connection still open", "after", askEndWait)
	}
}

// How an ask closed, for askEnded.
const (
	askAnswered  = "answered"
	askDeclined  = "declined"
	askWithdrawn = "withdrawn"
	askStopped   = "ended by the session stopping"
)

// askEnded is called once for every ask that closes: answered, declined,
// withdrawn or ended by teardown (how is one of the ask* constants). res
// is the answer for the first two, and by the process that gave it when
// that wasn't the dashboard (nil for a person). It writes session.log
// and the action log.
func (s *server) askEnded(a proto.Ask, how string, res *proto.AskResult, by *proto.ActionWho) {
	attrs := []any{"id", a.ID, "how", how, "after", now().Sub(a.Since).Round(time.Millisecond)}
	if res != nil && res.Choice != "" {
		attrs = append(attrs, "choice", res.Choice)
	}
	if by != nil {
		attrs = append(attrs, "by_pid", by.PID, "by", by.Name)
	}
	s.log.Info("ask closed", attrs...)
	s.logAsk(a, how, res, by)
}

// asker names the agent behind the process that opened an ask: the
// process's computed owner (resolve.Owner, under the session's owner
// rules), else the process itself.
func (s *server) asker(peer int) proto.Asker {
	if peer <= 0 {
		return proto.Asker{}
	}
	if o, err := s.sys.Owner(peer, resolve.RulesFrom(s.o.Config.Owner)); err == nil && o.PID > 1 && o.Identity != s.self {
		return proto.Asker{PID: o.PID, Name: processLabel(o)}
	}
	p, err := s.sys.Read(peer)
	if err != nil {
		return proto.Asker{PID: peer}
	}
	return proto.Asker{PID: peer, Name: processLabel(p)}
}

// processLabel is the basename of p's argv[0], else of its executable,
// else its comm, as `list` names owners, cut to proto.MaxProcessName
// bytes.
func processLabel(p proc.Process) string {
	if len(p.Argv) > 0 && p.Argv[0] != "" {
		return proto.CutProcessName(filepath.Base(p.Argv[0]))
	}
	return proto.CutProcessName(p.Name())
}

// newAskID returns a random ask id.
func newAskID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// askOpenMessage refuses a second ask, naming the open one and its
// asker.
func askOpenMessage(a proto.Ask, at time.Time) string {
	who := fmt.Sprintf("pid %d", a.Asker.PID)
	if a.Asker.Name != "" {
		who = fmt.Sprintf("%s (pid %d)", fence.OneLine(a.Asker.Name), a.Asker.PID)
	}
	return fmt.Sprintf("another ask is open on this session: %s, asked by %s %s ago; wait for it to close", ctl.AskPreview(a.Message), who, at.Sub(a.Since).Round(time.Second))
}

// quoteList formats labels as "A", "B" and "C" for an error message.
func quoteList(labels []string) string {
	q := make([]string, len(labels))
	for i, l := range labels {
		q[i] = fmt.Sprintf("%q", l)
	}
	if len(q) == 1 {
		return q[0]
	}
	return strings.Join(q[:len(q)-1], ", ") + " or " + q[len(q)-1]
}
