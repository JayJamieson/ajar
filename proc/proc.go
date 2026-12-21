// SPDX-License-Identifier: MIT

// Package proc runs a sandbox in a child process, so that a script that uses
// too much memory, or a VM that does not stop, takes down only its own
// process and never the program or its other sandboxes.
//
// The child is the consumer's own program, started again from its own
// binary: installers and host modules are Go code, so only the
// consumer's binary can rebuild them. Call Main first in main, or in
// TestMain. In a child it builds the sandbox's Config with the consumer's
// Builder from the parameters New sent, serves the parent until it is
// closed, and exits. In any other process it returns at once.
//
//	func main() {
//		proc.Main(func(params json.RawMessage) (sandbox.Config, error) {
//			var p struct{ Tenant, Version string }
//			if err := json.Unmarshal(params, &p); err != nil {
//				return sandbox.Config{}, err
//			}
//			return sandbox.Config{
//				Source:  source.Dir(filepath.Join("hooks", p.Tenant, p.Version)),
//				Globals: []sandbox.Installer{platform.Core(), inputs},
//				Limits:  limits.Call{Deadline: time.Second},
//			}, nil
//		})
//		// The program as usual, which makes child sandboxes with:
//		sb, err := proc.New(ctx, proc.Options{
//			Params:      json.RawMessage(`{"Tenant":"acme","Version":"v7"}`),
//			MemoryLimit: 256 << 20,
//		})
//	}
//
// The sandbox New returns keeps the contracts of sandbox.New's: requests run
// one at a time in FIFO order, a Call made while Run is active is served
// between Run's events, a deadline or an ended context poisons a Load or
// Call but not Run, and errors match sandbox.ErrDeadline, ErrPoisoned,
// ErrClosed and ErrStalled, with *sandbox.ScriptError and *limits.Error
// found by errors.As. It differs in these ways:
//
//   - A child that maps more than MemoryLimit beyond its start-up size dies.
//     The request it was serving, and every later one, fail with an error
//     that matches ErrMemoryLimit, ErrExited and sandbox.ErrPoisoned.
//   - A child that ends for any other reason without Close poisons the
//     sandbox with an error that matches ErrExited.
//   - A Load or Call whose context or Limits.Deadline has ended, and whose
//     child has not answered Grace later, is killed, so deadlines hold even
//     when the VM is stuck in Go code. Run is not. A Load or Call made
//     while Run is active is killed only for its context, not for
//     Limits.Deadline: it may wait in the child for Run's current event,
//     and its deadline starts only after that.
//   - Context values do not reach the child. A context's cancellation and
//     deadline do, and an error that a context caused carries the caller's
//     own cause.
//   - The Config, its Clock, Rand and host modules live in the child. A fake
//     clock in the parent cannot move the child's time, and a host function
//     cannot reach the parent's state.
//   - Console records reach Options.Log with the child's times, and with
//     the message and each attribute's text cut to 64 KiB. An error's text,
//     and a *sandbox.ScriptError's Message and Stack, are cut the same way.
//   - A request, or a result, over 64 MiB fails without reaching the other
//     side, and the sandbox stays usable. Arguments and results cross byte
//     for byte, and a result costs the parent one copy.
//   - A child does not end on SIGINT, SIGTERM or SIGHUP, so a Ctrl-C leaves
//     the parent to shut its sandboxes down. It ends when the parent closes
//     it or exits.
//   - It costs a process. On linux/amd64 a small child took 9 to 17 ms to
//     start, kept about 16 MiB resident, and answered a Call in about
//     150 µs against 25 µs in-process.
//
// Memory limits need Linux. Elsewhere New fails when MemoryLimit is set.
package proc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/JayJamieson/ajar/internal/safelog"
	"github.com/JayJamieson/ajar/sandbox"
)

// Builder builds the sandbox's Config in the child from Options.Params. It
// runs once per child, inside the memory limit, before any JavaScript. If it
// leaves Log nil, console records go to the parent's Options.Log. If it
// leaves Name empty, Options.Name is used, or else "proc-" and the child's
// process id.
type Builder func(params json.RawMessage) (sandbox.Config, error)

// Options configures a child-process sandbox.
type Options struct {
	// Params is passed to the child's Builder. It must be JSON, or nil. It
	// counts against MemoryLimit.
	Params json.RawMessage
	// Name is the child sandbox's Config.Name when the Builder leaves it
	// empty.
	Name string
	// MemoryLimit is how many bytes the child may map beyond what it had
	// mapped when Main started (about 72 MiB for a small program on linux/amd64, measured as
	// RLIMIT_DATA counts it). Going over kills the child. Zero means no
	// limit.
	MemoryLimit int64
	// Grace is how long a child has to answer after a Load or Call's
	// context or deadline ends, and to exit after Close or after its parent
	// dies, before it is killed. Zero means one second.
	Grace time.Duration
	// StartTimeout bounds the time from starting a child to its Main's first
	// frame, whatever New's context allows: package init and main up to
	// Main, but not the Builder. A child that takes longer is killed. Zero
	// means three seconds, 12 times the slowest start measured (250 ms
	// under -race with 16 children starting at once).
	StartTimeout time.Duration
	// Log receives the child's console records. Nil means slog.Default().
	// A record whose handler panics is dropped, and the first such panic
	// is reported on os.Stderr; a Builder's Config.Log in the child is
	// treated the same way, reporting to Stderr.
	Log *slog.Logger
	// Stderr receives the child's standard output and standard error. Nil
	// discards them. In the child, Main points os.Stderr and the log
	// package at a copy of standard output, and leaves fd 2 to the Go
	// runtime, the race detector and cgo, whose first fatal error line is
	// kept for the errors either way. Go code that writes to fd 2 itself,
	// or kept os.Stderr from before Main, can make that line wrong.
	Stderr io.Writer
	// Path is the program to start. It must call Main. Empty means this
	// program's own binary: on Linux the one the process was started from,
	// even if it has since been replaced on disk, and elsewhere
	// os.Executable().
	Path string
}

var (
	// ErrExited matches the errors of a sandbox whose child process ended
	// without being closed: out of memory, crashed, killed from outside, or
	// killed by the parent after a missed deadline. Those errors also match
	// sandbox.ErrPoisoned.
	ErrExited = errors.New("proc: child process exited")
	// ErrMemoryLimit matches the ErrExited errors of a child that ran out
	// of memory under Options.MemoryLimit.
	ErrMemoryLimit = errors.New("proc: memory limit exceeded")
)

// childEnv marks a process that New started. Main removes it, so a child
// that serves does not pass it on, and New refuses to run in a process that
// still has it: that child did not call Main and is running the program's
// ordinary main, which must not start children of its own.
const childEnv = "AJAR_PROC_CHILD"

var errNoMain = errors.New("proc: New was called in a child process that did not call proc.Main; call proc.Main first in main (or TestMain)")

// serving is set in a child that Main serves. It refuses New: a Builder or
// host function that asked for a child of its own could start a chain of
// processes without end.
var serving atomic.Bool

var errNested = errors.New("proc: New was called in a child process that proc.Main serves; a child sandbox cannot start children of its own")

var errMemoryLimitUnsupported = fmt.Errorf("proc: Options.MemoryLimit needs Linux, not %s", runtime.GOOS)

// Main serves a sandbox and exits if New started this process, and returns
// at once otherwise. Call it before the program does anything else.
func Main(build Builder) {
	if os.Getenv(childEnv) == "" {
		return
	}
	os.Unsetenv(childEnv)
	serving.Store(true)
	os.Exit(serveChild(build))
}

// New starts a child process running Options.Path, which must call Main,
// and returns a sandbox served by it once the child's Builder and
// sandbox.New have succeeded. ctx bounds the start, not the sandbox. A
// child that has not called Main within Options.StartTimeout (3 s by
// default) is killed, whatever ctx allows. If the child exits before it is ready, the error matches
// ErrExited. New fails in a child process, so a child sandbox cannot start
// children of its own.
func New(ctx context.Context, opts Options) (sandbox.Sandbox, error) {
	switch {
	case os.Getenv(childEnv) != "":
		return nil, errNoMain
	case serving.Load():
		return nil, errNested
	case opts.MemoryLimit < 0:
		return nil, fmt.Errorf("proc: Options.MemoryLimit is negative (%d)", opts.MemoryLimit)
	case opts.MemoryLimit > 0 && !memoryLimitSupported:
		return nil, errMemoryLimitUnsupported
	case opts.Grace < 0:
		return nil, fmt.Errorf("proc: Options.Grace is negative (%v)", opts.Grace)
	case opts.StartTimeout < 0:
		return nil, fmt.Errorf("proc: Options.StartTimeout is negative (%v)", opts.StartTimeout)
	case len(opts.Params) > 0 && !json.Valid(opts.Params):
		return nil, errors.New("proc: Options.Params is not JSON")
	}
	if opts.Grace == 0 {
		opts.Grace = time.Second
	}
	if opts.StartTimeout == 0 {
		opts.StartTimeout = defaultStartTimeout
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	// The child's records reach the handler on the parent's reader
	// goroutine, where a panic would crash the program.
	opts.Log = safelog.Logger(opts.Log)
	argv0 := opts.Path
	if opts.Path == "" {
		exe, err := self()
		if err != nil {
			return nil, fmt.Errorf("proc: finding the program to start: %w", err)
		}
		opts.Path, argv0 = exe, os.Args[0]
	}
	return start(ctx, opts, argv0)
}

// self returns the path that starts this program's own binary. On Linux it
// is /proc/self/exe, which names the file the process was started from even
// after a deploy has replaced or removed it, so every child runs the
// parent's code. os.Executable() names whatever is at the path now.
func self() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}
