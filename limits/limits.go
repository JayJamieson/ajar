// SPDX-License-Identifier: MIT

// Package limits holds the per-call budgets a sandbox enforces.
package limits

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// Call bounds a single Sandbox.Call or Load. A zero field means no limit.
type Call struct {
	Deadline       time.Duration // wall time per call; on expiry the VM is poisoned
	MaxHostCalls   int           // host-function calls per call
	MaxBridgeBytes int           // JSON bytes crossing in either direction per call
}

// Budget counts one call's use against its Call limits. The sandbox puts a
// Budget in the context of each Load and Call; host bindings charge it. It is
// safe for concurrent use, and a nil *Budget has no limits.
type Budget struct {
	limits      Call
	hostCalls   atomic.Int64
	bridgeBytes atomic.Int64
}

// NewBudget returns an unused budget for limits.
func NewBudget(limits Call) *Budget { return &Budget{limits: limits} }

type budgetKey struct{}

// NewContext returns a copy of ctx carrying b.
func NewContext(ctx context.Context, b *Budget) context.Context {
	return context.WithValue(ctx, budgetKey{}, b)
}

// FromContext returns the budget in ctx, or nil if it has none.
func FromContext(ctx context.Context) *Budget {
	b, _ := ctx.Value(budgetKey{}).(*Budget)
	return b
}

// HostCall charges one host-function call. It returns an *Error, and charges
// nothing, if the call would exceed MaxHostCalls.
func (b *Budget) HostCall() error {
	if b == nil || b.limits.MaxHostCalls <= 0 {
		return nil
	}
	if n := b.hostCalls.Add(1); n > int64(b.limits.MaxHostCalls) {
		b.hostCalls.Add(-1) // a refused call is not charged
		return &Error{Limit: HostCalls, Max: int64(b.limits.MaxHostCalls)}
	}
	return nil
}

// Bridge charges n bytes of JSON crossing the bridge. It returns an *Error,
// and charges nothing, if the bytes would exceed MaxBridgeBytes.
func (b *Budget) Bridge(n int) error {
	if b == nil || b.limits.MaxBridgeBytes <= 0 {
		return nil
	}
	if total := b.bridgeBytes.Add(int64(n)); total > int64(b.limits.MaxBridgeBytes) {
		b.bridgeBytes.Add(-int64(n)) // refused bytes are not charged
		return &Error{Limit: BridgeBytes, Max: int64(b.limits.MaxBridgeBytes)}
	}
	return nil
}

// Kind names a limit.
type Kind string

const (
	HostCalls   Kind = "host calls"
	BridgeBytes Kind = "bridge bytes"
)

// Error reports a call over one of its limits. Its Code is what JavaScript
// sees as HostError.code.
type Error struct {
	Limit Kind
	Max   int64
}

func (e *Error) Error() string {
	return fmt.Sprintf("limits: over %d %s for this call", e.Max, e.Limit)
}

// Code returns ERR_LIMIT_HOST_CALLS or ERR_LIMIT_BRIDGE_BYTES.
func (e *Error) Code() string {
	if e.Limit == HostCalls {
		return "ERR_LIMIT_HOST_CALLS"
	}
	return "ERR_LIMIT_BRIDGE_BYTES"
}
