// SPDX-License-Identifier: MIT

//go:build plan9 || js || wasip1

package cli

import "os"

var terminateSignals []os.Signal

func signalStatus(os.Signal) int { return 130 }
