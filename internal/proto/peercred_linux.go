package proto

import "golang.org/x/sys/unix"

// peerGoneEvents is what PeerGone polls for. Linux reports POLLHUP and
// POLLERR whether or not any event is requested.
const peerGoneEvents = 0

// PeerCred reads the peer of the connected Unix socket fd through
// SO_PEERCRED.
func PeerCred(fd int) (Cred, error) {
	c, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return Cred{}, err
	}
	return Cred{UID: c.Uid, PID: int(c.Pid)}, nil
}
