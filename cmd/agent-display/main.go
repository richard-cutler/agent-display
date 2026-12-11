//go:build linux || darwin

// Command agent-display gives an agent a private X11 desktop, routes its
// GUI programs there, and shows every running desktop in a local web
// dashboard. See README.md.
//
// It runs on Linux and macOS, since it depends on each system's process
// table and process primitives (package proc). Built for another
// system, the program only prints "agent-display runs on Linux and
// macOS only" and exits 1 (main_other.go).
package main

import (
	"os"

	"github.com/richard-cutler/agent-display/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
