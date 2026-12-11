//go:build !linux && !darwin

package main

import (
	"fmt"
	"os"
)

// main stands in for the real program on systems it can't run on, so
// that building or installing there gives one clear message. Without
// it the build fails on undefined symbols deep in the internal
// packages.
func main() {
	fmt.Fprintln(os.Stderr, "agent-display runs on Linux and macOS only")
	os.Exit(1)
}
