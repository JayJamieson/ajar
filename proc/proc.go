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
//			Params: json.RawMessage(`{"Tenant":"acme","Version":"v7"}`),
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
//   - With Options.Cgroup, a child the kernel kills for going over its
//     memory limit fails the request it was serving, and every later one,
//     with an error that matches ErrMemoryLimit, ErrExited and
//     sandbox.ErrPoisoned. One that dies at its pids limit matches
//     ErrPidsLimit instead of ErrMemoryLimit.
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
//   - It costs a process. On linux/amd64 a small child starts in 9 to 17 ms,
//     keeps about 16 MiB resident, and answers a Call in about 150 µs,
//     against 25 µs in-process.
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
	// Params is passed to the child's Builder. It must be JSON, or nil.
	Params json.RawMessage
	// Name is the child sandbox's Config.Name when the Builder leaves it
	// empty.
	Name string
	// Grace is how long a child has to answer after a Load or Call's
	// context or deadline ends, and to exit after Close or after its parent
	// dies, before it is killed. Zero means one second.
	Grace time.Duration
	// StartTimeout bounds the time from starting a child to its call to Main,
	// whatever New's context allows. It covers package init and main up to
	// Main, but not the Builder. A child that takes longer is killed. Zero
	// means three seconds.
	StartTimeout time.Duration
	// Log receives the child's console records. Nil means slog.Default().
	// A record whose handler panics is dropped, and the first such panic
	// is reported on os.Stderr. A Builder's Config.Log in the child gets the
	// same treatment and reports to Stderr.
	Log *slog.Logger
	// Stderr receives the child's standard output and standard error. Nil
	// discards them. In the child, Main points os.Stderr and the log
	// package at standard output and leaves fd 2 to the Go runtime, the race
	// detector and cgo. Their first fatal error line goes into the child's
	// exit error either way. Go code that writes to fd 2 itself, or holds
	// os.Stderr from before Main, can make that line wrong.
	Stderr io.Writer
	// Cgroup, if set, starts the child in a cgroup v2 of its own with
	// memory, CPU and process limits. It needs Linux, and elsewhere New
	// fails with an error that matches errors.ErrUnsupported.
	Cgroup *Cgroup
	// Path is the program to start. It must call Main. Empty means this
	// program's own binary. On Linux that is the file the process started
	// from, even if it has since been replaced on disk. Elsewhere it is
	// os.Executable().
	Path string
}

var (
	// ErrExited matches the errors of a sandbox whose child process ended
	// without being closed: crashed, killed from outside, or killed by the
	// parent after a missed deadline. Those errors also match
	// sandbox.ErrPoisoned.
	ErrExited = errors.New("proc: child process exited")
	// ErrMemoryLimit matches the ErrExited errors of a child the kernel
	// killed for going over Cgroup.Memory.
	ErrMemoryLimit = errors.New("proc: memory limit exceeded")
	// ErrPidsLimit matches the ErrExited errors of a child that died
	// because it could not start a thread or process under Cgroup.Pids.
	ErrPidsLimit = errors.New("proc: pids limit exceeded")
)

// childEnv marks a process that New started. Main unsets it. A process that
// still has it never called Main, so New refuses to start children from it.
const childEnv = "AJAR_PROC_CHILD"

var errNoMain = errors.New("proc: New was called in a child process that did not call proc.Main; call proc.Main first in main (or TestMain)")

// serving is set in a child that Main serves. New refuses to run while it is
// set, so a Builder or host function cannot start an endless chain of
// children.
var serving atomic.Bool

var errNested = errors.New("proc: New was called in a child process that proc.Main serves; a child sandbox cannot start children of its own")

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
// child that has not called Main within Options.StartTimeout is killed,
// whatever ctx allows. If the child exits before it is ready, the error
// matches ErrExited. New fails in a child process, so a child sandbox cannot
// start children of its own.
//
// The returned Sandbox is a sandbox.Sandbox. Its Done and Exit methods tell
// the program when the child ended and why.
func New(ctx context.Context, opts Options) (*Sandbox, error) {
	switch {
	case os.Getenv(childEnv) != "":
		return nil, errNoMain
	case serving.Load():
		return nil, errNested
	case opts.Grace < 0:
		return nil, fmt.Errorf("proc: Options.Grace is negative (%v)", opts.Grace)
	case opts.StartTimeout < 0:
		return nil, fmt.Errorf("proc: Options.StartTimeout is negative (%v)", opts.StartTimeout)
	case len(opts.Params) > 0 && !json.Valid(opts.Params):
		return nil, errors.New("proc: Options.Params is not JSON")
	}
	if opts.Cgroup != nil {
		cg := *opts.Cgroup
		if err := cg.check(); err != nil {
			return nil, err
		}
		opts.Cgroup = &cg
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
	// Records reach the handler on the reader goroutine, where a panic would
	// crash the program.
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
// is /proc/self/exe, which still names the file the process started from
// after a deploy replaces or removes it, so every child runs the parent's
// code.
func self() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}
