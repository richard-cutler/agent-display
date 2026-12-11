package proc

import "syscall"

// SetParentDeathSignal makes a child started with attr get sig when the
// process that started it dies (PR_SET_PDEATHSIG). Start the child with
// StartLocked, since the kernel ties the signal to the forking thread.
func SetParentDeathSignal(attr *syscall.SysProcAttr, sig syscall.Signal) {
	attr.Pdeathsig = sig
}
