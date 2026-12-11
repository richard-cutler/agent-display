package ctl

import (
	"context"
	"fmt"
	"time"

	"github.com/richard-cutler/agent-display/internal/rfb"
)

// WatchTimeout bounds connecting to the desktop and reading its first
// frame in WatchScreen.
const WatchTimeout = 10 * time.Second

// WatchScreen connects to t.VNCSocket and returns a watcher holding the
// desktop's framebuffer, for `wait --settle` and `wait --change`. Close
// it when done.
func WatchScreen(ctx context.Context, t Target) (*rfb.Watcher, error) {
	ctx, cancel := context.WithTimeout(ctx, WatchTimeout)
	defer cancel()
	c, err := rfb.DialSocket(ctx, t.VNCSocket)
	if err != nil {
		return nil, fmt.Errorf("connecting to the desktop: %w", err)
	}
	w, err := rfb.Watch(ctx, c, rfb.WatchOptions{MaxScreenWidth: t.MaxWidth, MaxScreenHeight: t.MaxHeight})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("reading the screen: %w", err)
	}
	return w, nil
}
