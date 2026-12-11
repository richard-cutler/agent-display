package cdp

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strconv"
	"syscall"
)

// ListenLoopback listens on 127.0.0.1:port over IPv4; port 0 picks a
// free one.
func ListenLoopback(port int) (net.Listener, error) {
	return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
}

// ListenFirstFree listens on the first port from base to base+count-1
// on 127.0.0.1 that is not in use.
func ListenFirstFree(base, count int) (net.Listener, error) {
	for port := base; port < base+count; port++ {
		l, err := ListenLoopback(port)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("no free port on 127.0.0.1 from %d to %d", base, base+count-1)
}

// ListenUnix listens on a Unix socket at path with mode 0600, replacing
// a stale socket there but no other kind of file. Put it in a 0700
// directory: the mode is set just after the socket is created. On
// Linux and darwin, connections from another uid are closed at accept.
func ListenUnix(path string) (net.Listener, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return &peerListener{Listener: l, uid: os.Getuid()}, nil
}

// peerListener closes Unix connections from a uid other than uid.
type peerListener struct {
	net.Listener
	uid int
}

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uc, ok := c.(*net.UnixConn)
		if !ok {
			return c, nil
		}
		uid, err := peerUID(uc)
		if errors.Is(err, errors.ErrUnsupported) || err == nil && uid == l.uid {
			return c, nil
		}
		c.Close()
	}
}
