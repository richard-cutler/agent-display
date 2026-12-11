package proto

import "golang.org/x/sys/unix"

// readHost takes the boot id from kern.bootsessionuuid, a UUID the
// kernel picks at each boot. macOS has no pid namespaces, so PIDNS
// stays "".
func readHost() {
	if id, err := unix.Sysctl("kern.bootsessionuuid"); err == nil {
		hostBootID = id
	}
}
