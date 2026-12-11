package proto

import "sync"

// The boot and pid namespace a session.json was written in. A pid and
// start time identify a process only within one boot and one pid
// namespace, so readers check these before trusting SessionInfo.ID.

var (
	hostOnce   sync.Once
	hostBootID string
	hostPIDNS  string
)

// BootID is this machine's current boot id, or "" when it can't be read.
func BootID() string {
	hostOnce.Do(readHost)
	return hostBootID
}

// PIDNamespace is the calling process's pid namespace ("pid:[N]"), or
// "" when it can't be read.
func PIDNamespace() string {
	hostOnce.Do(readHost)
	return hostPIDNS
}

// Foreign values.
const (
	ForeignBoot  = "another boot"
	ForeignPIDNS = "another pid namespace"
)

// Foreign reports why s's PID and Start can't be checked from this
// process: ForeignBoot when it was written before a reboot (its pid
// can't be running any more, so the directory is stale), ForeignPIDNS
// when it was written in another pid namespace (the session may be
// running there and must be left alone). "" means the identity can be
// checked here; files without the fields count as local.
func (s SessionInfo) Foreign() string {
	if s.BootID != "" && BootID() != "" && s.BootID != BootID() {
		return ForeignBoot
	}
	if s.PIDNS != "" && PIDNamespace() != "" && s.PIDNS != PIDNamespace() {
		return ForeignPIDNS
	}
	return ""
}
