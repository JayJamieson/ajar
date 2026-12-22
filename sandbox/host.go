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

// Installer adds globals to a fresh sandbox. A sandbox runs the installers in
// Config.Globals in order and installs nothing else, so a sandbox with no
// Globals has only the ECMAScript built-ins.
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
// during Install and inside the host functions and callbacks the VM calls,
// never from another goroutine. To wait on Go work, use Go.
type Host interface {
	// VM returns the sandbox's VM.
	VM() *ekuma.VM
	// Clock returns the configured clock, which Date already reads. In a
	// sandbox with a Config.Journal, read it only on the owner goroutine,
	// never from Go work, because the journal records readings in the order
	// the owner makes them.
	Clock() clock.Clock
	// Rand returns the configured source of random bytes. In a sandbox with
	// a Config.Journal, read it only on the owner goroutine, as for Clock.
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
	// as by ekuma.VM.ValueOf) or rejected with the error. work's context is
	// derived from ctx and carries its values. It ends when ctx ends, with
	// ctx's cause, or when the sandbox is closed or poisoned, with ErrClosed
	// or the poisoned error, and work must then return promptly. It is also
	// cancelled once work returns. A host function usually passes the context
	// it was called with, so that the work ends with the Call or Run that made
	// it. If only ctx has ended, the promise still settles with what work
	// returns. Once the sandbox has ended, nothing settles it. A pending Go
	// operation keeps Run going and a waiting Call from reporting ErrStalled.
	Go(ctx context.Context, work func(ctx context.Context) (any, error)) ekuma.Value
	// GoWait is Go for work that waits on something only this sandbox's
	// JavaScript can change, such as a lock the sandbox holds itself. While
	// no JavaScript runs, the owner goroutine calls blocked to ask whether
	// work is stuck until JavaScript acts. blocked must be quick, and must
	// report false once work has finished or is about to. Once ctx has ended,
	// the sandbox counts work as about to return and stops calling blocked.
	// When no timer is pending and every pending Go operation is GoWait work
	// whose blocked reports true, a waiting Call or Load returns ErrStalled
	// and Run returns, instead of waiting for a deadline. A journal records
	// the answer, and Replay never calls blocked.
	GoWait(ctx context.Context, work func(ctx context.Context) (any, error), blocked func() bool) ekuma.Value
	// Cleanup registers f to run once, on the owner goroutine, when the
	// sandbox is closed or poisoned: after Go work's contexts have ended and
	// before Close, or the call that poisoned the sandbox, returns. Cleanups
	// run newest first. f must not use the VM, which may be unusable, and
	// must not block on anything that needs the sandbox. A panic in f is
	// logged and does not stop the other cleanups.
	Cleanup(f func())
	// Effect reports something the script did to the world outside the VM,
	// such as a console line or a host call and its argument. Call it on the
	// owner goroutine when the effect happens. A sandbox with a
	// Config.Journal records it, and Replay checks that the replayed run
	// reports the same effect at the same point. Otherwise it does nothing.
	Effect(name, data string)
	// Unreplayable declares that the calling installer's natives read state
	// a journal cannot capture, such as Go-side state that its Host.Go work
	// also changes. Call it from Install. A sandbox with a Config.Journal, or
	// one that Replay runs, then fails to start with reason once the entry of
	// Config.Globals that made the call, directly or through installers it
	// runs, returns. Otherwise it does nothing.
	Unreplayable(reason string)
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
func (h host) Go(ctx context.Context, work func(ctx context.Context) (any, error)) ekuma.Value {
	return h.s.goAsync(ctx, work, nil)
}
func (h host) GoWait(ctx context.Context, work func(ctx context.Context) (any, error), blocked func() bool) ekuma.Value {
	return h.s.goAsync(ctx, work, blocked)
}
func (h host) Cleanup(f func())         { h.s.cleanups = append(h.s.cleanups, f) }
func (h host) Effect(name, data string) { h.s.effect(name, data) }
func (h host) Unreplayable(reason string) {
	if (h.s.rec != nil || h.s.rep != nil) && h.s.refusal == "" {
		h.s.refusal = reason
	}
}
