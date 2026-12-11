package proc

import "syscall"

// SetParentDeathSignal does nothing on macOS, which has no parent death
// signal. Each caller covers the gap its own way: the session ends its
// programs by process group and tracked identity at teardown, and the
// next session with the same name ends what a killed one left (its pids
// file); a desktop tool is killed through its context on every exit of
// the command that started it except SIGKILL.
func SetParentDeathSignal(attr *syscall.SysProcAttr, sig syscall.Signal) {}
