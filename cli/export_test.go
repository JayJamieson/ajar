// SPDX-License-Identifier: MIT

package cli

import (
	"os"

	"github.com/JayJamieson/ajar/proc"
)

// ServeChild is what Main does first: serve ajar run's child process when
// this program is one.
func ServeChild() { proc.Main(childBuilder(nil)) }

// SignalCause is the cause Main ends a command's context with for sig.
func SignalCause(sig os.Signal) error { return signalError{sig} }
