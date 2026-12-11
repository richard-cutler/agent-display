package cli

import (
	"errors"
	"syscall"
)

// badExecutable reports an execve error for a file the kernel can't run
// (a corrupt shared library).
func badExecutable(err error) bool { return errors.Is(err, syscall.ELIBBAD) }
