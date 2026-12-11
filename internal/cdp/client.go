package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/coder/websocket"
)

// maxReply bounds one message read by Call.
const maxReply = 16 << 20

// Call sends one browser-level command to the proxy that info
// describes, over its Unix socket when it has one, else over TCP, and
// returns the result. Events that arrive first are skipped.
func Call(ctx context.Context, info Info, method string, params any) (json.RawMessage, error) {
	var url string
	opts := &websocket.DialOptions{}
	switch {
	case info.Socket != "":
		sock := info.Socket
		opts.HTTPClient = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
		url = "ws://cdp/" + info.Token + "/devtools/browser"
	case info.URL != "":
		url = info.URL
	default:
		return nil, errors.New("the CDP endpoint has neither a socket nor a URL")
	}
	c, _, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		return nil, fmt.Errorf("connecting to the browser's CDP endpoint: %w", err)
	}
	defer c.CloseNow()
	c.SetReadLimit(maxReply)
	msg := map[string]any{"id": 1, "method": method}
	if params != nil {
		msg["params"] = params
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		return nil, fmt.Errorf("sending %s: %w", method, err)
	}
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("waiting for the reply to %s: %w", method, err)
		}
		var r struct {
			ID     *int64          `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *callError      `json:"error"`
		}
		if json.Unmarshal(data, &r) != nil || r.ID == nil || *r.ID != 1 {
			continue
		}
		if r.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		return r.Result, nil
	}
}

// OpenTab opens url in a new tab of the browser behind info.
func OpenTab(ctx context.Context, info Info, url string) error {
	_, err := Call(ctx, info, "Target.createTarget", map[string]any{"url": url})
	return err
}
