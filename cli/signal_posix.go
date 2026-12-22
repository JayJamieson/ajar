// SPDX-License-Identifier: MIT

//go:build !plan9 && !js && !wasip1

package cli

import (
	"os"
	"syscall"
)

// terminateSignals end a command, as SIGINT does through the interrupts.
var terminateSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP}

// signalStatus is the shell's exit status for a process sig killed.
func signalStatus(sig os.Signal) int {
	if n, ok := sig.(syscall.Signal); ok {
		return 128 + int(n)
	}
	return 1
}
