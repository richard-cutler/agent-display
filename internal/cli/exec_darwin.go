package cli

import (
	"errors"
	"syscall"
)

// badExecutable reports an execve error for a file the kernel can't run:
// a bad or wrong-architecture Mach-O, or a shared library of the wrong
// version.
func badExecutable(err error) bool {
	return errors.Is(err, syscall.EBADEXEC) || errors.Is(err, syscall.EBADARCH) ||
		errors.Is(err, syscall.EBADMACHO) || errors.Is(err, syscall.ESHLIBVERS)
}
