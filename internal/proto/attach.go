package proto

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"
)

// The attach op. The client sends {"op":"attach"} and the session answers
// with an AttachReply, then keeps the connection open, writing nothing
// more. The client stays attached until it closes the connection or
// exits; the session closes the connection when it stops. While the
// connection is open the session counts the client process as an attach
// process (identified by the connection's peer pid, never by a field of
// the request) and the agent above it as a co-owner.

// AttachReply is the reply to attach.
type AttachReply struct {
	// Name is the session's name.
	Name string `json:"name"`
	// CoOwner is the agent the session found above the attach process.
	// Its Attaches counts this attach too.
	CoOwner CoOwner `json:"co_owner"`
	// IsOwner is set when that agent is the session's owner, which then
	// doesn't become a co-owner.
	IsOwner bool `json:"is_owner,omitempty"`
}

// Attach sends the attach request to the control socket at sock and
// returns the reply and the open connection, which has no deadline. The
// caller stays attached until it closes the connection; a read from it
// returns an error (io.EOF) once the session closes it. ctx bounds only
// the request and its reply.
func Attach(ctx context.Context, sock string) (net.Conn, AttachReply, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	c, err := Dial(ctx, sock)
	if err != nil {
		return nil, AttachReply{}, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	fail := func(err error) (net.Conn, AttachReply, error) {
		stop()
		c.Close()
		return nil, AttachReply{}, err
	}
	if err := WriteLine(c, Request{Op: OpAttach}); err != nil {
		return fail(fmt.Errorf("sending attach: %w", err))
	}
	// The session writes nothing after the reply, so a line reader can't
	// buffer past it.
	line, err := NewLineReader(c, MaxReplyBytes).Next()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fail(fmt.Errorf("attach: no reply: %w", err))
	}
	var e ErrorReply
	if err := json.Unmarshal(line, &e); err != nil {
		return fail(fmt.Errorf("attach: bad reply: %w", err))
	}
	if e.Error != "" {
		return fail(&RemoteError{Code: e.Code, Message: e.Error})
	}
	var r AttachReply
	if err := json.Unmarshal(line, &r); err != nil {
		return fail(fmt.Errorf("attach: bad reply: %w", err))
	}
	if !stop() {
		c.Close()
		return nil, AttachReply{}, fmt.Errorf("attach: %w", ctx.Err())
	}
	_ = c.SetDeadline(time.Time{})
	return c, r, nil
}
