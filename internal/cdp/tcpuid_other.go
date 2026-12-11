//go:build !linux

package cdp

import (
	"errors"
	"log/slog"
	"net"
)

// UIDListener needs /proc/net/tcp, which only Linux has. Elsewhere the
// token is the only guard on TCP.
func UIDListener(net.Listener, int, *slog.Logger) (net.Listener, error) {
	return nil, errors.ErrUnsupported
}
