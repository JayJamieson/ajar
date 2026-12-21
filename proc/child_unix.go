// SPDX-License-Identifier: MIT

//go:build unix

package proc

import (
	"log"
	"os"
	"os/signal"
	"syscall"
)

// isolate keeps a child apart from its parent before it serves.
func isolate() {
	// A terminal's Ctrl-C, or a signal to the parent's process group, must
	// leave the parent to shut down its sandboxes as it chooses. The child
	// ends when its request pipe does, or on SIGKILL. Catching the signals,
	// rather than ignoring them, leaves the defaults to processes the
	// child starts.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	// Processes the child starts must not inherit the pipes: one that holds
	// the reply pipe hides the child's death from the parent.
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	// fd 2 is left to the Go runtime, the race detector and cgo, whose
	// fatal errors tell the parent whether the child died of memory. The
	// program's own standard error, which a script may reach through a
	// logger, goes with its standard output instead, so it can neither forge
	// such an error nor hide one.
	if fd, err := syscall.Dup(1); err == nil {
		syscall.CloseOnExec(fd)
		runtimeStderr = os.Stderr
		os.Stderr = os.NewFile(uintptr(fd), "/dev/stderr")
		log.SetOutput(os.Stderr)
	}
}

// runtimeStderr keeps the *os.File for fd 2 reachable once isolate has
// replaced os.Stderr. Its finalizer would close fd 2, and the runtime's
// fatal errors would be lost, or written to whatever file took fd 2 next.
var runtimeStderr *os.File
