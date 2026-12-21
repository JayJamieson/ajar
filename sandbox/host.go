// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/hajimehoshi/ekuma"
)

// Installer adds globals to a fresh sandbox. Config.Globals lists the
// installers a sandbox runs, in order; the sandbox installs nothing else, so a
// sandbox with no Globals has only the ECMAScript built-ins.
type Installer interface {
	Install(h Host) error
}

// InstallerFunc adapts a function to Installer.
type InstallerFunc func(h Host) error

// Install calls f(h).
func (f InstallerFunc) Install(h Host) error { return f(h) }

// Host is what an Installer works with: the sandbox's VM and its event loop.
//
// A Host and the VM belong to the sandbox's owner goroutine. Use them only
// during Install and inside the host functions and callbacks that the VM
// calls; never from another goroutine. To wait on Go work, use Go.
type Host interface {
	// VM returns the sandbox's VM.
	VM() *ekuma.VM
	// Clock returns the configured clock, which Date already reads.
	Clock() clock.Clock
	// Rand returns the configured source of random bytes.
	Rand() io.Reader
	// Log returns the configured logger, with the "sandbox" attribute set.
	Log() *slog.Logger
	// SetTimer schedules fn, a JavaScript function, to be called with no
	// arguments after delay, and every delay after that if repeat is set. It
	// returns an id for ClearTimer. A negative delay counts as zero, a delay
	// is capped at 2^31-1 ms, and a repeating delay is at least 1 ms.
	SetTimer(fn ekuma.Value, delay time.Duration, repeat bool) int
	// ClearTimer cancels a timer. An unknown or finished id is ignored.
	ClearTimer(id int)
	// NextTimer returns when the earliest pending timer is due, or false if
	// no timer is pending. A test clock uses it to move time from one due
	// timer to the next.
	NextTimer() (time.Time, bool)
	// DefineModule makes m, a module of VM(), importable under the bare
	// specifier name, such as "app:geo". Defining a name twice is an error.
	DefineModule(name string, m *ekuma.Module) error
	// Module returns the module defined under name, or nil.
	Module(name string) *ekuma.Module
	// Go runs work on a new goroutine and returns a promise that the owner
	// goroutine settles with work's result: fulfilled with the value (converted
	// as by ekuma.VM.ValueOf) or rejected with the error. work's context ends
	// when the sandbox is closed or poisoned, and work must then return
	// promptly. A pending Go operation keeps Run going and a waiting Call from
	// reporting ErrStalled.
	Go(work func(ctx context.Context) (any, error)) ekuma.Value
	// Cleanup registers f to run once, on the owner goroutine, when the
	// sandbox is closed or poisoned: after Go work's contexts have ended and
	// before Close, or the call that poisoned the sandbox, returns. Cleanups
	// run newest first. f must not use the VM, which may be unusable, and
	// must not block on anything that needs the sandbox. A panic in f is
	// logged and does not stop the other cleanups.
	Cleanup(f func())
}

// host implements Host for one sandbox.
type host struct{ s *sandbox }

func (h host) VM() *ekuma.VM      { return h.s.vm }
func (h host) Clock() clock.Clock { return h.s.cfg.Clock }
func (h host) Rand() io.Reader    { return h.s.cfg.Rand }
func (h host) Log() *slog.Logger  { return h.s.log }
func (h host) ClearTimer(id int)  { h.s.clearTimer(id) }
func (h host) NextTimer() (time.Time, bool) {
	if len(h.s.timers) == 0 {
		return time.Time{}, false
	}
	return h.s.timers[0].due, true
}
func (h host) SetTimer(fn ekuma.Value, delay time.Duration, repeat bool) int {
	return h.s.addTimer(fn, delay, repeat)
}
func (h host) DefineModule(name string, m *ekuma.Module) error { return h.s.defineModule(name, m) }
func (h host) Module(name string) *ekuma.Module                { return h.s.hostModules[name] }
func (h host) Go(work func(ctx context.Context) (any, error)) ekuma.Value {
	return h.s.goAsync(work)
}
func (h host) Cleanup(f func()) { h.s.cleanups = append(h.s.cleanups, f) }
