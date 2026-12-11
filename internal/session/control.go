// This file serves control.sock: the listener and one handler per op.

package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// handle dispatches one validated control request (proto.Request has
// been checked by Request.Validate already) to the op's handler.
func (s *server) handle(ctx context.Context, req proto.Request) (any, error) {
	switch req.Op {
	case proto.OpInfo:
		return s.infoOp(ctx)
	case proto.OpRun:
		return s.run(ctx, req)
	case proto.OpRegister:
		return s.register(ctx, req)
	case proto.OpClipSet:
		return s.clipSet(ctx, req)
	case proto.OpFocus:
		return s.focus(ctx, req)
	case proto.OpWindows:
		return s.windows(ctx)
	case proto.OpStop:
		return s.stop(ctx)
	case proto.OpResize:
		return s.resize(ctx, req)
	case proto.OpAttach:
		return s.attach(ctx, req)
	case proto.OpBrowser:
		return s.browserOp(ctx, req)
	case proto.OpBrowserStop:
		return s.browserStopOp(ctx)
	case proto.OpAsk:
		return s.askOp(ctx, req)
	case proto.OpAnswer:
		return s.answerOp(ctx, req)
	case proto.OpAction:
		return s.actionOp(ctx, req)
	case proto.OpActions:
		return s.actionsOp(req)
	}
	return nil, &proto.RemoteError{Code: proto.CodeUnknownOp, Message: "unknown op " + req.Op}
}

var errStopping = &proto.RemoteError{Code: proto.CodeStopping, Message: "the session is stopping"}

// infoOp returns proto.InfoReply: session.json plus human_active,
// human_input_at, viewers and the recent runs.
//
// The size is read from the display, not the last poll, so a client
// checking coordinates right after a viewer resized the desktop sees the
// new size.
func (s *server) infoOp(ctx context.Context) (any, error) {
	if !s.isStopping() {
		sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		s.refreshSize(sctx)
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := proto.InfoReply{SessionInfo: s.info, Viewers: s.viewers, Runs: s.infoRunsLocked()}
	if s.humanAt != nil {
		t := *s.humanAt
		r.HumanInputAt = &t
		r.HumanActive = now().Sub(t) < s.o.Config.Session.HumanIdle.Duration
	}
	return r, nil
}

// run starts req.Argv detached (startDetached) with the environment from
// Display.Env plus the session's own variables (runEnv), cwd req.Cwd,
// through launch.Command, so that each backend runs it where its desktop
// is. With a local backend argv[0] is resolved by sessenv.LookPath in
// that environment first; otherwise the backend's PATH finds it. It
// returns proto.RunReply.
func (s *server) run(ctx context.Context, req proto.Request) (any, error) {
	env := s.runEnv(req.Env)
	info := s.sessionInfo()
	argv := req.Argv
	if launch.Local(info) {
		prog, err := sessenv.LookPath(req.Argv[0], env, req.Cwd)
		if err != nil {
			return nil, err
		}
		if fi, err := os.Stat(req.Cwd); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("cwd %s is not a directory", req.Cwd)
		}
		argv = append([]string{prog}, req.Argv[1:]...)
	}
	lc, err := launch.Command(info, argv, env, req.Cwd, s.o.Env, launch.Options{})
	if err != nil {
		return nil, err
	}
	cmd := lc.Exec()
	if launch.Local(info) {
		cmd.Args[0] = req.Argv[0]
	}
	e, err := s.startDetached(req.Argv, req.Cwd, cmd, lc.Signal, nil, nil)
	lc.Close()
	if err != nil {
		return nil, err
	}
	return proto.RunReply{PID: e.info.PID, Log: e.info.Log}, nil
}

func (s *server) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

// register tracks a foreground `run` process (req.PID, req.Start) until
// it exits (proc.OpenPidfd), records it as a proto.RunInfo with
// req.Argv and req.Cwd, and returns proto.Empty. Shutdown kills it and
// its descendants.
//
// Since shutdown signals what is registered, only a process registering
// itself is accepted: req.PID must be the connection's peer pid (proto.PeerCred)
// and req.Start its start time, and it can't be init, the session, one
// of the session's ancestors or the owner.
func (s *server) register(ctx context.Context, req proto.Request) (any, error) {
	refuse := func(format string, args ...any) error {
		return &proto.RemoteError{Code: proto.CodeBadRequest, Message: fmt.Sprintf(format, args...)}
	}
	switch peer := peerFrom(ctx); {
	case req.PID <= 1:
		return nil, refuse("register: pid %d can't be registered", req.PID)
	case peer != req.PID:
		return nil, refuse("register: pid %d is not the connecting process (%d); a process can register only itself", req.PID, peer)
	case req.Start == 0:
		return nil, refuse("register: the start time of pid %d is missing", req.PID)
	}
	p, err := s.sys.Read(req.PID)
	if err != nil {
		return nil, fmt.Errorf("process %d: %w", req.PID, err)
	}
	if p.Start != req.Start {
		return nil, fmt.Errorf("process %d: %w", req.PID, proc.ErrGone)
	}
	if s.protected(p.Identity) {
		return nil, refuse("register: pid %d is the session, its owner or one of its ancestors", req.PID)
	}
	fd, err := s.sys.OpenPidfd(p.Identity)
	if err != nil {
		return nil, fmt.Errorf("watching process %d: %w", req.PID, err)
	}
	s.startMu.RLock()
	defer s.startMu.RUnlock()
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		fd.Close()
		return nil, errStopping
	}
	s.addTokenLocked(p.Identity)
	s.nextRun++
	info := proto.RunInfo{ID: s.nextRun, Argv: proto.CapArgv(append([]string(nil), req.Argv...), proto.MaxStoredArgv), Cwd: req.Cwd, PID: req.PID, StartedAt: now()}
	e := s.addRunLocked(info, p.Identity, nil)
	s.mu.Unlock()
	s.log.Info("foreground program registered", "run", info.ID, "pid", req.PID)
	s.savePIDs()
	s.registration().Run(info)
	go s.track()
	go func() {
		defer fd.Close()
		if err := fd.Wait(s.life); err != nil {
			return
		}
		s.endRun(e, nil)
	}()
	return proto.Empty{}, nil
}

func (s *server) target() ctl.Target {
	s.mu.Lock()
	info := s.info
	s.mu.Unlock()
	return ctl.TargetFor(info, s.o.Paths, s.o.Config.Session.MaxSize)
}

func (s *server) clipSet(ctx context.Context, req proto.Request) (any, error) {
	if err := s.ctl.ClipboardServe(ctx, s.target(), req.Text); err != nil {
		return nil, err
	}
	return proto.Empty{}, nil
}

// focus doesn't record human input itself: when the dashboard focuses a
// window for a person, it sends an "input" registration message first.
func (s *server) focus(ctx context.Context, req proto.Request) (any, error) {
	if err := s.ctl.Focus(ctx, s.target(), req.ID); err != nil {
		return nil, err
	}
	return proto.Empty{}, nil
}

func (s *server) windows(ctx context.Context) (any, error) {
	ws, err := s.ctl.Windows(ctx, s.target())
	if err != nil {
		return nil, err
	}
	if ws == nil {
		ws = []proto.Window{}
	}
	return proto.WindowsReply{Windows: ws}, nil
}

// resize sets the desktop size, then records the live size in
// session.json and tells the dashboard before it replies.
//
// It holds the desktop's input lock while it resizes, so a resize (the
// dashboard putting a viewer's size back, say) never lands between an
// agent's move and click. It must never wait on a lock the requester
// itself holds (the CLI's resize command holds it while it asks). For
// anyone else it waits at most resizeLockWait, then answers
// proto.CodeBusy without resizing.
func (s *server) resize(ctx context.Context, req proto.Request) (any, error) {
	if err := s.checkSize(req.Width, req.Height); err != nil {
		return nil, &proto.RemoteError{Code: proto.CodeBadRequest, Message: err.Error()}
	}
	if s.isStopping() {
		return nil, errStopping
	}
	unlock, err := s.lockInputFor(ctx, peerFrom(ctx))
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.sizeMu.Lock()
	err = s.disp.Resize(ctx, req.Width, req.Height)
	s.sizeMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("resizing the desktop: %w", err)
	}
	if _, _, err := s.refreshSize(ctx); err != nil {
		return nil, fmt.Errorf("reading the desktop size: %w", err)
	}
	s.log.Info("desktop resized by request", "size", fmt.Sprintf("%dx%d", req.Width, req.Height))
	return proto.Empty{}, nil
}

// resizeLockWait bounds resize's wait for the input lock.
const resizeLockWait = 3 * time.Second

// lockInputFor takes the desktop's input lock for an op requested by
// peer, unless peer holds it already. It returns the release function.
func (s *server) lockInputFor(ctx context.Context, peer int) (func(), error) {
	t := s.target()
	if t.SessionDir == "" {
		return func() {}, nil
	}
	if peer > 0 && peerHoldsLock(peer, filepath.Join(t.SessionDir, ctl.InputLockFile)) {
		return func() {}, nil
	}
	lctx, cancel := context.WithTimeout(ctx, resizeLockWait)
	defer cancel()
	l, err := lockInput(lctx, t)
	if err != nil {
		return nil, &proto.RemoteError{Code: proto.CodeBusy, Message: busyMessage(err)}
	}
	return l.Unlock, nil
}

// busyMessage words resize's busy reply. A wait that ran out is a
// timeout, not a stop: ctl reports it as a cancelled wait.
func busyMessage(err error) string {
	var wc *ctl.WaitCancelledError
	if errors.As(err, &wc) && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("the desktop's input is in use by %s; the resize waited %v and was not done", wc.Holder, resizeLockWait)
	}
	return "the desktop's input is in use: " + err.Error() + "; the resize was not done"
}

// lockInput is ctl.LockInput; peerHoldsLock is holdsFlockOn.
// Tests replace them.
var (
	lockInput     = func(ctx context.Context, t ctl.Target) (*ctl.InputLock, error) { return ctl.LockInput(ctx, t, nil) }
	peerHoldsLock = holdsFlockOn
)

// stop begins shutdown after the reply has been written.
// The reason names the process behind the request, for the log and the
// action log's stopping entry.
func (s *server) stop(ctx context.Context) (any, error) {
	why := "agent-display stop from " + whoText(s.who(peerFrom(ctx)))
	return proto.AfterReply(proto.Empty{}, func() { s.requestStop(why) }), nil
}

// addToken records the sessenv.EnvRun value for id and returns it.
func (s *server) addToken(id proc.Identity) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addTokenLocked(id)
}

func (s *server) addTokenLocked(id proc.Identity) string {
	t := sessenv.RunToken(id)
	if s.tokens == nil {
		s.tokens = map[string]bool{}
	}
	switch {
	case s.tokens[t]:
	case len(s.tokens) < maxTracked:
		s.tokens[t] = true
		s.tokensChanged = true
	case !s.tokensFull:
		// Tokens of ended runs are pruned (pruneTokensLocked), so this
		// takes thousands of runs whose programs all still run.
		s.tokensFull = true
		s.log.Warn("too many runs with live programs; programs of new runs that leave their run are not tracked", "max", maxTracked)
	}
	return t
}

// serve accepts control connections on l until ctx ends, like
// proto.Serve, and passes each connection's peer pid (proto.PeerCred) to the
// handlers in its context (peerPID), which register needs.
func (s *server) serve(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		cctx := context.WithValue(ctx, peerKey{}, peerPID(c))
		go proto.HandleConn(cctx, c, s.handle, s.log)
	}
}

type peerKey struct{}

// peerPID returns the pid of the process that connected c, or 0.
func peerPID(c net.Conn) int {
	cred, err := proto.ConnPeerCred(c)
	if err != nil {
		return 0
	}
	return cred.PID
}

// peerFrom returns the connecting process's pid stored by serve.
func peerFrom(ctx context.Context) int {
	pid, _ := ctx.Value(peerKey{}).(int)
	return pid
}
