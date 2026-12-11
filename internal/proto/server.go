package proto

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Handler answers one validated control request. It returns the op's
// reply value (Empty{} for ops without one) or an error, which Serve
// sends as an ErrorReply: a *RemoteError keeps its code, anything else
// gets CodeFailed. ctx ends at the request's deadline.
//
// To do something after the reply is written (stop's shutdown), return
// AfterReply(reply, f).
type Handler func(ctx context.Context, req Request) (any, error)

type afterReply struct {
	reply any
	then  func()
}

// AfterReply wraps a reply so Serve runs then after writing it.
func AfterReply(reply any, then func()) any { return afterReply{reply: reply, then: then} }

type heldReply struct {
	reply any
	hold  func(c net.Conn)
}

// Hold wraps a reply so that, after writing it, Serve clears the
// connection's deadline and calls hold with the connection instead of
// closing it. The connection closes when hold returns. attach uses it to
// last as long as its client.
func Hold(reply any, hold func(c net.Conn)) any { return heldReply{reply: reply, hold: hold} }

// Serve accepts control connections on l until ctx ends or l fails, and
// handles each in its own goroutine with HandleConn. It closes l when ctx
// ends and returns nil then.
func Serve(ctx context.Context, l net.Listener, h Handler, log *slog.Logger) error {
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
		go HandleConn(ctx, c, h, log)
	}
}

// HandleConn serves one request on c and closes it: peer uid check,
// RequestTimeout deadline, line limit by op (RequestLimit), strict
// decoding, Request.Validate, then h.
func HandleConn(ctx context.Context, c net.Conn, h Handler, log *slog.Logger) {
	defer c.Close()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	_ = c.SetDeadline(time.Now().Add(RequestTimeout))
	reply := func(v any) {
		if err := WriteLine(c, v); err != nil {
			log.Debug("control reply", "err", err)
		}
	}
	fail := func(err error) {
		if re, ok := errors.AsType[*RemoteError](err); ok {
			reply(ErrorReply{Error: re.Message, Code: re.Code})
			return
		}
		reply(ErrorReply{Error: err.Error(), Code: CodeFailed})
	}
	if err := CheckPeerUID(c); err != nil {
		log.Warn("control connection refused", "err", err)
		return
	}
	line, err := NewLineReader(c, MaxControlLine).Next()
	if err != nil {
		fail(&RemoteError{Code: CodeBadRequest, Message: "reading the request: " + err.Error()})
		return
	}
	var req Request
	if err := DecodeStrict(line, &req); err != nil {
		fail(&RemoteError{Code: CodeBadRequest, Message: "bad request: " + err.Error()})
		return
	}
	if len(line)+1 > RequestLimit(req.Op) {
		fail(&RemoteError{Code: CodeBadRequest, Message: fmt.Sprintf("%s request over %d bytes", req.Op, RequestLimit(req.Op))})
		return
	}
	if err := req.Validate(); err != nil {
		if _, ok := errors.AsType[*RemoteError](err); !ok {
			err = &RemoteError{Code: CodeBadRequest, Message: err.Error()}
		}
		fail(err)
		return
	}
	// A client that gave up (its RequestTimeout passed while the session
	// was stopped, or it was killed) has closed its end; its request
	// must not take effect late, a run starting minutes after the
	// caller reported failure, say.
	if PeerGone(c) {
		log.Info("dropping a request whose client has gone", "op", req.Op)
		return
	}
	out, err := h(ctx, req)
	if err != nil {
		fail(err)
		return
	}
	if a, ok := out.(afterReply); ok {
		reply(a.reply)
		if a.then != nil {
			a.then()
		}
		return
	}
	if hr, ok := out.(heldReply); ok {
		reply(hr.reply)
		_ = c.SetDeadline(time.Time{})
		hr.hold(c)
		return
	}
	reply(out)
}

// PeerGone reports whether the other end of the Unix socket c has
// closed its socket (POLLHUP or POLLERR, without blocking). A peer that
// only shut down its write side after sending its request (as socat and
// `nc -N` do) only raises POLLRDHUP; it is still waiting for the reply,
// so that doesn't count. The kernel sets POLLHUP on a Unix stream socket
// once its peer is closed.
func PeerGone(c net.Conn) bool {
	sc, ok := c.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		return false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	gone := false
	raw.Control(func(fd uintptr) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: peerGoneEvents}}
		for {
			n, err := unix.Poll(fds, 0)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			gone = err == nil && n > 0 && fds[0].Revents&(unix.POLLHUP|unix.POLLERR) != 0
			return
		}
	})
	return gone
}

// CheckPeerUID returns an error unless c is a Unix socket connection
// whose peer (PeerCred) runs as the calling user.
func CheckPeerUID(c net.Conn) error {
	cred, err := ConnPeerCred(c)
	if err != nil {
		return err
	}
	if int(cred.UID) != os.Getuid() {
		return fmt.Errorf("peer uid %d is not %d", cred.UID, os.Getuid())
	}
	return nil
}

// Cred is the process at the other end of a Unix socket connection, as
// the kernel recorded it when the connection was made.
type Cred struct {
	UID uint32
	PID int
}

// ConnPeerCred returns PeerCred for a Unix socket connection.
func ConnPeerCred(c net.Conn) (Cred, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return Cred{}, errors.New("not a Unix socket connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Cred{}, err
	}
	var cred Cred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = PeerCred(int(fd))
	}); err != nil {
		return Cred{}, err
	}
	return cred, cerr
}
