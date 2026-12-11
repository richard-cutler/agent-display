//go:build !linux && !darwin

package cdp

import (
	"errors"
	"net"
)

// peerUID is unsupported here; the socket's mode is the only check.
func peerUID(*net.UnixConn) (int, error) {
	return -1, errors.ErrUnsupported
}
