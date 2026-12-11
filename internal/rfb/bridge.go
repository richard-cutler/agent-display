package rfb

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// HandshakeTimeout bounds the RFB handshake of a stream.
const HandshakeTimeout = 30 * time.Second

// handshakeTimeout is HandshakeTimeout; tests shorten it.
var handshakeTimeout = HandshakeTimeout

// BridgeOptions configure one stream.
type BridgeOptions struct {
	ViewOnly bool
	// MaxWidth and MaxHeight bound SetDesktopSize.
	MaxWidth, MaxHeight int
	// MinWidth and MinHeight are the smallest SetDesktopSize passed on;
	// smaller ones are dropped. 0 means 1.
	MinWidth, MinHeight int
	// Resize, if set, is called from the client filter with the
	// requested size of each SetDesktopSize forwarded to the desktop,
	// before it is forwarded.
	Resize func(w, h int)
	// NoResize drops every SetDesktopSize.
	NoResize bool
	// Input is called for each key or pointer event that reaches the
	// screen.
	Input func()
	// Interacting, if set, reports whether the person at the viewer is
	// using the desktop. While it is false, a pointer event with no
	// buttons or wheel (a hover) is dropped: it neither reaches the
	// screen nor calls Input. Nil means always interacting.
	Interacting func() bool
}

// Bridge relays one viewer's RFB stream between client (whose first
// bytes may already sit in buffered) and the desktop's VNC connection,
// filtering the client's messages and checking the server's, until
// either side ends, a message is refused or ctx is done. It closes both
// connections.
func Bridge(ctx context.Context, client net.Conn, buffered io.Reader, vnc net.Conn, o BridgeOptions) error {
	var once sync.Once
	closeAll := func() {
		once.Do(func() {
			client.Close()
			vnc.Close()
		})
	}
	defer closeAll()
	stop := context.AfterFunc(ctx, closeAll)
	defer stop()

	var shook atomic.Bool
	timer := time.AfterFunc(handshakeTimeout, func() {
		if !shook.Load() {
			closeAll()
		}
	})
	defer timer.Stop()

	if buffered == nil {
		buffered = client
	} else {
		buffered = io.MultiReader(buffered, client)
	}
	fb := &fbSize{}
	f := &clientFilter{viewOnly: o.ViewOnly, noResize: o.NoResize, maxW: o.MaxWidth, maxH: o.MaxHeight,
		minW: max(o.MinWidth, 1), minH: max(o.MinHeight, 1), resize: o.Resize, input: o.Input,
		interacting: o.Interacting, ready: func() { shook.Store(true) }, fb: fb}
	s := &serverCheck{fb: fb}
	errc := make(chan error, 2)
	go func() { errc <- f.run(buffered, vnc); closeAll() }()
	go func() { errc <- s.run(vnc, client); closeAll() }()
	errs := []error{<-errc, <-errc}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	// The side that didn't fail first only saw its connection closed.
	for _, err := range errs {
		if _, ok := errors.AsType[*ProtocolError](err); ok {
			return err
		}
	}
	return nil
}
