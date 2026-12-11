package docker

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
)

// The container's Xvnc takes VNC authentication (any local user can
// reach its TCP port), while the dashboard's bridge, `shot` and the
// resize code speak RFB to an Xvnc with security type None over
// vnc.sock. The display bridges the two: it serves vnc.sock (0600, in
// the 0700 session directory) itself, authenticates to Xvnc with the
// session's password for each connection, and then plays the None
// handshake to the client, so everything after ClientInit passes
// through unchanged. DialVNC returns the same kind of connection.

const rfbVersion = "RFB 003.008\n"

// RFB security types.
const (
	secNone    = 1
	secVNCAuth = 2
)

// handshakeTimeout bounds each handshake.
const handshakeTimeout = 10 * time.Second

// AuthError is Xvnc refusing the password or the connection.
type AuthError struct{ Reason string }

func (e *AuthError) Error() string { return "VNC authentication failed: " + e.Reason }

// vncAuth does the client side of an RFB 3.8 handshake with VNC
// authentication on c, up to and including the security result. Xvnc
// then waits for ClientInit.
func vncAuth(c net.Conn, password string) error {
	c.SetDeadline(time.Now().Add(handshakeTimeout))
	defer c.SetDeadline(time.Time{})
	r := bufio.NewReaderSize(c, 64)
	v := make([]byte, 12)
	if _, err := io.ReadFull(r, v); err != nil {
		return fmt.Errorf("reading the RFB version: %w", err)
	}
	if string(v[:4]) != "RFB " {
		return fmt.Errorf("not an RFB server (%q)", v)
	}
	if _, err := io.WriteString(c, rfbVersion); err != nil {
		return err
	}
	n, err := r.ReadByte()
	if err != nil {
		return err
	}
	if n == 0 {
		return &AuthError{Reason: readReason(r)}
	}
	types := make([]byte, n)
	if _, err := io.ReadFull(r, types); err != nil {
		return err
	}
	offered := false
	for _, t := range types {
		offered = offered || t == secVNCAuth
	}
	if !offered {
		return &AuthError{Reason: fmt.Sprintf("the server does not offer VNC authentication (types %v)", types)}
	}
	if _, err := c.Write([]byte{secVNCAuth}); err != nil {
		return err
	}
	challenge := make([]byte, 16)
	if _, err := io.ReadFull(r, challenge); err != nil {
		return err
	}
	resp, err := helper.AuthResponse(challenge, password)
	if err != nil {
		return err
	}
	if _, err := c.Write(resp); err != nil {
		return err
	}
	var res [4]byte
	if _, err := io.ReadFull(r, res[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(res[:]) != 0 {
		return &AuthError{Reason: readReason(r)}
	}
	if r.Buffered() > 0 {
		return errors.New("the RFB server sent data before ClientInit")
	}
	return nil
}

// readReason reads an RFB reason string, capped.
func readReason(r *bufio.Reader) string {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return "no reason given"
	}
	l := min(binary.BigEndian.Uint32(n[:]), 1024)
	b := make([]byte, l)
	k, _ := io.ReadFull(r, b)
	out := make([]byte, 0, k)
	for _, c := range b[:k] {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return "no reason given"
	}
	return string(out)
}

// serveNone does the server side of an RFB 3.8 handshake offering only
// security type None on c, up to the security result; the client's
// ClientInit is the next thing it sends.
func serveNone(c net.Conn) error {
	c.SetDeadline(time.Now().Add(handshakeTimeout))
	defer c.SetDeadline(time.Time{})
	if _, err := io.WriteString(c, rfbVersion); err != nil {
		return err
	}
	v := make([]byte, 12)
	if _, err := io.ReadFull(c, v); err != nil {
		return err
	}
	if string(v) != rfbVersion {
		reason := "only RFB 3.8 is served"
		msg := append([]byte{0}, binary.BigEndian.AppendUint32(nil, uint32(len(reason)))...)
		c.Write(append(msg, reason...))
		return fmt.Errorf("client protocol version %q", v)
	}
	if _, err := c.Write([]byte{1, secNone}); err != nil {
		return err
	}
	var t [1]byte
	if _, err := io.ReadFull(c, t[:]); err != nil {
		return err
	}
	if t[0] != secNone {
		return fmt.Errorf("client chose security type %d", t[0])
	}
	_, err := c.Write([]byte{0, 0, 0, 0})
	return err
}

// splice copies both ways between a and b until either side ends, then
// closes both.
func splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	a.Close()
	b.Close()
	<-done
}

// dialAuthenticated connects to the RFB port on 127.0.0.1 and
// authenticates with password.
func dialAuthenticated(ctx context.Context, port int, password string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	if err := vncAuth(c, password); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// bridgeNone returns a connection on which a client sees an RFB server
// with security None, backed by the authenticated connection up.
func bridgeNone(up net.Conn) net.Conn {
	client, server := net.Pipe()
	go func() {
		if err := serveNone(server); err != nil {
			server.Close()
			up.Close()
			return
		}
		splice(server, up)
	}()
	return client
}
