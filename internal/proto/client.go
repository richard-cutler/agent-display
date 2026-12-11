package proto

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"
)

// Dial connects to a control socket. The connection's deadline is ctx's
// deadline, or RequestTimeout from now when ctx has none.
func Dial(ctx context.Context, sock string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(RequestTimeout)
	}
	_ = c.SetDeadline(deadline)
	return c, nil
}

// Call sends req to the control socket at sock and decodes the reply
// into reply (a pointer to the op's reply type, or nil to discard it). An
// error reply is returned as a *RemoteError. Call gives up after
// RequestTimeout unless ctx ends sooner.
func Call(ctx context.Context, sock string, req Request, reply any) error {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	c, err := Dial(ctx, sock)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if err := WriteLine(c, req); err != nil {
		return fmt.Errorf("sending %s: %w", req.Op, err)
	}
	line, err := NewLineReader(c, MaxReplyBytes).Next()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: no reply: %w", req.Op, ctx.Err())
		}
		return fmt.Errorf("%s: no reply: %w", req.Op, err)
	}
	var e ErrorReply
	if err := json.Unmarshal(line, &e); err != nil {
		return fmt.Errorf("%s: bad reply: %w", req.Op, err)
	}
	if e.Error != "" {
		return &RemoteError{Code: e.Code, Message: e.Error}
	}
	if reply == nil {
		return nil
	}
	if err := json.Unmarshal(line, reply); err != nil {
		return fmt.Errorf("%s: bad reply: %w", req.Op, err)
	}
	return nil
}
