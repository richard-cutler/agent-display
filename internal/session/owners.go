// This file is the session's owner set (the owner and the attach
// processes, which keep the session up) and the attach op.

package session

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// attachment is one running `agent-display attach`.
type attachment struct {
	// proc is the attach process, the peer of its control connection.
	proc proc.Identity
	// coOwner is the agent above proc (resolve.Owner from proc).
	coOwner proto.Owner
	// end is closed by teardown to close the connection.
	end chan struct{}
}

// ownerSet says what keeps a session up: its owner until it exits, and
// every attach process while it runs. The session stops when the set
// empties. The zero value is a set whose owner is running.
type ownerSet struct {
	owner     proc.Identity
	ownerGone bool
	// attached are the running attach processes, oldest first.
	attached []*attachment
	// ended are the attach processes and co-owners of the attachments
	// teardown ended (endAll), which holds still reports.
	ended []proc.Identity
}

// endAll returns the attachments and records their processes and
// co-owners in ended, for teardown.
func (o *ownerSet) endAll() []*attachment {
	for _, a := range o.attached {
		o.ended = append(o.ended, a.proc, a.coOwner.ID())
	}
	return slices.Clone(o.attached)
}

// alive reports whether anything still keeps the session up.
func (o *ownerSet) alive() bool { return !o.ownerGone || len(o.attached) > 0 }

// add adds a, unless the set has already emptied (the session is
// stopping then); it reports whether it did.
func (o *ownerSet) add(a *attachment) bool {
	if !o.alive() {
		return false
	}
	o.attached = append(o.attached, a)
	return true
}

// remove drops a. found says whether a was in the set; last that the set
// is empty now, so the session should stop.
func (o *ownerSet) remove(a *attachment) (found, last bool) {
	for i, x := range o.attached {
		if x == a {
			o.attached = append(o.attached[:i:i], o.attached[i+1:]...)
			return true, !o.alive()
		}
	}
	return false, false
}

// ownerExited records the owner's exit and reports whether the set is
// empty now.
func (o *ownerSet) ownerExited() (last bool) {
	o.ownerGone = true
	return !o.alive()
}

// isOwner reports whether id is the owner.
func (o *ownerSet) isOwner(id proc.Identity) bool { return id == o.owner }

// coOwners returns one entry per distinct co-owner, in the order they
// first attached, with the number of attach processes each has. The
// owner attaching (from another of its shells) is left out: it is the
// owner already.
func (o *ownerSet) coOwners() []proto.CoOwner {
	var out []proto.CoOwner
	idx := map[proc.Identity]int{}
	for _, a := range o.attached {
		id := a.coOwner.ID()
		if o.isOwner(id) {
			continue
		}
		if i, ok := idx[id]; ok {
			out[i].Attaches++
			continue
		}
		idx[id] = len(out)
		out = append(out, proto.CoOwner{Owner: a.coOwner, Attaches: 1})
	}
	return out
}

// attachCount returns how many attach processes have co-owner id.
func (o *ownerSet) attachCount(id proc.Identity) int {
	n := 0
	for _, a := range o.attached {
		if a.coOwner.ID() == id {
			n++
		}
	}
	return n
}

// holds reports whether id is an attach process or a co-owner. Teardown
// doesn't signal them, as it doesn't signal the owner.
func (o *ownerSet) holds(id proc.Identity) bool {
	for _, a := range o.attached {
		if a.proc == id || a.coOwner.ID() == id {
			return true
		}
	}
	return slices.Contains(o.ended, id)
}

// attachEndWait bounds teardown's wait for the attach connections to
// close.
const attachEndWait = 2 * time.Second

// attach handles the attach op. The attach process is the connection's
// peer (proto.ConnPeerCred); the session never takes a pid from the
// request. Its co-owner is resolve.Owner from it under the session's
// owner rules. The reply is proto.AttachReply, and then the connection
// stays open (proto.Hold) until the attach process closes it or exits
// (watched with a pidfd, so a SIGKILL is noticed even if the connection
// lingers), or the session stops. Once shutdown has begun it refuses
// with proto.CodeStopping, and it refuses with proto.CodeBadRequest an
// attach process or co-owner that is the session or runs under it.
func (s *server) attach(ctx context.Context, req proto.Request) (any, error) {
	refuse := func(format string, args ...any) error {
		return &proto.RemoteError{Code: proto.CodeBadRequest, Message: fmt.Sprintf(format, args...)}
	}
	s.mu.Lock()
	ending := s.stopping || !s.owners.alive()
	s.mu.Unlock()
	if ending {
		return nil, errStopping
	}
	peer := peerFrom(ctx)
	switch {
	case peer <= 1:
		return nil, refuse("attach: can't tell which process connected")
	case peer == s.self.PID:
		return nil, refuse("attach: the session can't attach to itself")
	}
	// A program the session runs (by run or on its desktop) can't attach:
	// it would keep the session up after its owner and, as a protected
	// process, escape teardown's signals.
	chain, err := proc.Chain(s.sys, peer)
	if err != nil {
		return nil, fmt.Errorf("process %d: %w", peer, err)
	}
	p := chain[0]
	underSession := refuse("attach: process %d runs under the session itself (a program started by run or on its desktop); run attach from the agent's own shell", peer)
	if slices.ContainsFunc(chain[1:], func(q proc.Process) bool { return q.Identity == s.self }) {
		return nil, underSession
	}
	co, err := s.sys.Owner(peer, resolve.RulesFrom(s.o.Config.Owner))
	if err != nil {
		return nil, fmt.Errorf("attach: finding the agent above pid %d: %w", peer, err)
	}
	if co.Identity == s.self {
		return nil, underSession
	}
	fd, err := s.sys.OpenPidfd(p.Identity)
	if err != nil {
		return nil, fmt.Errorf("watching process %d: %w", peer, err)
	}
	a := &attachment{
		proc:    p.Identity,
		coOwner: proto.Owner{PID: co.PID, Start: co.Start, Exe: ownerExe(co), Cmdline: proto.CapArgv(co.Argv, proto.MaxStoredArgv)},
		end:     make(chan struct{}),
	}
	s.mu.Lock()
	if s.stopping || !s.owners.add(a) {
		s.mu.Unlock()
		fd.Close()
		return nil, errStopping
	}
	s.attachWG.Add(1)
	s.info.CoOwners = s.owners.coOwners()
	reply := proto.AttachReply{
		Name:    s.name,
		CoOwner: proto.CoOwner{Owner: a.coOwner, Attaches: s.owners.attachCount(co.Identity)},
		IsOwner: s.owners.isOwner(co.Identity),
	}
	n := len(s.owners.attached)
	s.mu.Unlock()
	s.log.Info("attached", "pid", peer, "co_owner_pid", co.PID, "co_owner", a.coOwner.Exe, "is_owner", reply.IsOwner, "attaches", n)
	s.publishInfo()
	return proto.Hold(reply, func(c net.Conn) { s.holdAttach(c, a, fd) }), nil
}

// holdAttach keeps an attach connection open until the attach process
// closes it or exits, or teardown ends it, then detaches.
func (s *server) holdAttach(c net.Conn, a *attachment, fd pidWaiter) {
	defer s.attachWG.Done()
	defer fd.Close()
	ctx, cancel := context.WithCancel(s.life)
	defer cancel()
	died := make(chan struct{})
	go func() {
		if fd.Wait(ctx) == nil {
			close(died)
		}
	}()
	closed := make(chan struct{})
	go func() {
		// The client sends nothing after its request; a read returns when
		// it closes the connection or exits.
		io.Copy(io.Discard, c)
		close(closed)
	}()
	why := ""
	select {
	case <-died:
		why = "the attach process exited"
	case <-closed:
		why = "the attach process closed its connection"
	case <-a.end:
	case <-ctx.Done():
	}
	c.Close()
	s.detach(a, why)
}

// detach removes a from the owner set and stops the session if nothing
// keeps it up any more. why goes to the log; "" means teardown ended it.
func (s *server) detach(a *attachment, why string) {
	s.mu.Lock()
	found, last := s.owners.remove(a)
	stopping := s.stopping
	if found && !stopping {
		s.info.CoOwners = s.owners.coOwners()
	}
	n := len(s.owners.attached)
	s.mu.Unlock()
	if !found {
		return
	}
	if why != "" {
		s.log.Info("detached", "pid", a.proc.PID, "co_owner_pid", a.coOwner.PID, "reason", why, "attaches", n)
	}
	if stopping {
		return
	}
	if last {
		s.requestStop(fmt.Sprintf("the owner (pid %d) and the last attach process (pid %d) exited", s.owner.PID, a.proc.PID))
		return
	}
	s.publishInfo()
}

// endAttaches closes every attach connection at teardown, so each
// attach process hears that the session ended, and waits up to
// attachEndWait for them to close. stopping must be set already, so no
// attach is added after.
func (s *server) endAttaches() {
	s.mu.Lock()
	for _, a := range s.owners.endAll() {
		close(a.end)
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.attachWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(attachEndWait):
		s.log.Warn("attach connections still open", "after", attachEndWait)
	}
}

// ownerGone handles the owner's exit: the session stops unless attach
// processes keep it up.
func (s *server) ownerGone() {
	s.mu.Lock()
	last := s.owners.ownerExited()
	if !last {
		s.info.OwnerExited = true
	}
	n := len(s.owners.attached)
	s.mu.Unlock()
	if last {
		s.requestStop(fmt.Sprintf("the owner (pid %d) exited", s.owner.PID))
		return
	}
	s.log.Info("the owner exited; the session stays up while attach processes run", "owner_pid", s.owner.PID, "attaches", n)
	s.publishInfo()
}

// publishInfo writes session.json and sends the dashboard an update,
// unless the session is stopping (teardown writes the last ones).
func (s *server) publishInfo() {
	s.mu.Lock()
	stopping := s.stopping
	info := s.info
	s.mu.Unlock()
	if stopping {
		return
	}
	if err := s.saveInfo(); err != nil {
		s.log.Error("writing session.json", "err", err)
	}
	s.registration().Update(info)
}
