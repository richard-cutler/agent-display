package cdp

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// UIDListener wraps a loopback TCP listener so that connections from a
// uid other than uid are closed at accept, before a byte is read. The
// client's socket is looked up in /proc/net/tcp and tcp6, so this only
// works when the client is on this host in this network namespace; a
// client whose socket can't be found is refused. Don't use it where
// clients come through a VM or a port forwarder (Docker on a Mac).
func UIDListener(l net.Listener, uid int, log *slog.Logger) (net.Listener, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &uidListener{Listener: l, uid: uid, log: log, lookup: loopbackPeerUID}, nil
}

type uidListener struct {
	net.Listener
	uid    int
	log    *slog.Logger
	lookup func(remote, local netip.AddrPort) (int, error)
}

func (l *uidListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		remote, rerr := netip.ParseAddrPort(c.RemoteAddr().String())
		local, lerr := netip.ParseAddrPort(c.LocalAddr().String())
		if err := errors.Join(rerr, lerr); err != nil {
			l.log.Warn("CDP connection with an unreadable address refused", "err", err)
			c.Close()
			continue
		}
		remote = netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
		local = netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
		uid, err := l.lookup(remote, local)
		if err != nil || uid != l.uid {
			l.log.Warn("CDP connection from another uid refused", "remote", remote.String(), "uid", uid, "err", err)
			c.Close()
			continue
		}
		return c, nil
	}
}

// loopbackPeerUID finds the client's socket: the row whose local
// address is the connection's remote address and whose remote address
// is its local one.
func loopbackPeerUID(remote, local netip.AddrPort) (int, error) {
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		uid, err := findTCPUID(f, remote, local)
		f.Close()
		if err == nil {
			return uid, nil
		}
	}
	return -1, fmt.Errorf("no socket from %s to %s in /proc/net/tcp", remote, local)
}

var errNoRow = errors.New("no matching socket")

// findTCPUID scans a /proc/net/tcp table for a socket with the given
// local and remote addresses and returns its uid.
func findTCPUID(r io.Reader, local, remote netip.AddrPort) (int, error) {
	sc := bufio.NewScanner(r)
	sc.Scan() // header
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 8 {
			continue
		}
		l, err1 := parseProcAddr(f[1])
		rm, err2 := parseProcAddr(f[2])
		if err1 != nil || err2 != nil || l != local || rm != remote {
			continue
		}
		uid, err := strconv.Atoi(f[7])
		if err != nil {
			return -1, err
		}
		return uid, nil
	}
	if err := sc.Err(); err != nil {
		return -1, err
	}
	return -1, errNoRow
}

// parseProcAddr decodes "0100007F:1F90": the address is hex in 32-bit
// host-order (little-endian) words, the port plain hex. A v4-mapped
// IPv6 address comes back as IPv4.
func parseProcAddr(s string) (netip.AddrPort, error) {
	h, p, ok := strings.Cut(s, ":")
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("bad address %q", s)
	}
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != 4 && len(b) != 16 {
		return netip.AddrPort{}, fmt.Errorf("bad address %q", s)
	}
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	port, err := strconv.ParseUint(p, 16, 16)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("bad port in %q", s)
	}
	addr, _ := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)), nil
}
