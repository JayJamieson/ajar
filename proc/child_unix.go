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
	// A Ctrl-C or a signal to the process group must not end the child
	// before its parent shuts it down. Catching the signals, rather than
	// ignoring them, leaves the defaults to processes the child starts.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	// A process the child starts must not inherit the reply pipe, or it
	// hides the child's death from the parent.
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	// fd 2 stays with the Go runtime, the race detector and cgo, whose fatal
	// errors tell the parent whether the child ran out of memory. os.Stderr
	// and the log package go to standard output, so a script cannot forge
	// or hide such an error.
	if fd, err := syscall.Dup(1); err == nil {
		syscall.CloseOnExec(fd)
		runtimeStderr = os.Stderr
		os.Stderr = os.NewFile(uintptr(fd), "/dev/stderr")
		log.SetOutput(os.Stderr)
	}
}

// runtimeStderr keeps the *os.File for fd 2 reachable after isolate replaces
// os.Stderr. Its finalizer would otherwise close fd 2, and the runtime's
// fatal errors would be lost or land in whatever file took fd 2 next.
var runtimeStderr *os.File
