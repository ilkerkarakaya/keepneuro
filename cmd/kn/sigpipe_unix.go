//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// ignoreHookSIGPIPE prevents Go's default SIGPIPE termination on closed stdout pipes so
// HandleHookWithRegistration observes EPIPE from stdout.Write and atomically unreserves the turn.
func ignoreHookSIGPIPE() {
	signal.Ignore(syscall.SIGPIPE)
}
