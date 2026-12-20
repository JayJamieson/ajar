// SPDX-License-Identifier: MIT

// Package limits holds the per-call budgets a sandbox enforces.
package limits

import "time"

// Call bounds a single Sandbox.Call or Load. A zero field means no limit.
//
// M0 enforces Deadline only. MaxHostCalls and MaxBridgeBytes are enforced by
// the host bindings and JSON bridge that arrive in M1.
type Call struct {
	Deadline       time.Duration // wall time per call; on expiry the VM is poisoned
	MaxHostCalls   int           // host-function calls per call
	MaxBridgeBytes int           // JSON bytes crossing in either direction per call
}
