package proto

import "golang.org/x/sys/unix"

// peerGoneEvents is what PeerGone polls for. macOS's poll reports
// nothing, POLLHUP included, for a descriptor with no events requested.
// Asked about writing, it sets POLLHUP once this end can no longer
// send, which is when the peer has closed its socket; a peer that only
// shut down its write side leaves this end writable.
const peerGoneEvents = unix.POLLOUT

// PeerCred reads the peer of the connected Unix socket fd: the effective
// uid through LOCAL_PEERCRED and the pid through LOCAL_PEERPID. Both are
// recorded by the kernel when the connection is made.
func PeerCred(fd int) (Cred, error) {
	x, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return Cred{}, err
	}
	pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	if err != nil {
		return Cred{}, err
	}
	return Cred{UID: x.Uid, PID: pid}, nil
}
