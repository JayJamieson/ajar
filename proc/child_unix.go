// SPDX-License-Identifier: MIT

//go:build unix

package proc

import (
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
}
