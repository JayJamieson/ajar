// SPDX-License-Identifier: MIT

package proc

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Reason says why a child process ended.
type Reason int

const (
	// Closed: the program called Close.
	Closed Reason = iota + 1
	// Poisoned: the sandbox was poisoned, by its Limits.Deadline, a
	// stall or a host panic, so the child shut down. Exit.Err says which.
	Poisoned
	// Killed: the parent killed the child, because a Load or Call did not
	// end Grace after its context or deadline, the child broke the wire
	// protocol, or it did not call Main within StartTimeout.
	Killed
	// OutOfMemory: the kernel killed the child for going over
	// Cgroup.Memory.
	OutOfMemory
	// PidsLimit: the child died because it could not start a thread or
	// process under Cgroup.Pids.
	PidsLimit
	// Crashed: the child's Go runtime, race detector or cgo reported a
	// fatal error, which Exit.Fatal holds.
	Crashed
	// Exited: the child exited by itself, or a signal from outside the
	// program killed it.
	Exited
)

var reasonNames = [...]string{Closed: "closed", Poisoned: "poisoned", Killed: "killed", OutOfMemory: "out of memory", PidsLimit: "pids limit", Crashed: "crashed", Exited: "exited"}

func (r Reason) String() string {
	if r > 0 && int(r) < len(reasonNames) {
		return reasonNames[r]
	}
	return "Reason(" + strconv.Itoa(int(r)) + ")"
}

// Exit is how a child process ended.
type Exit struct {
	Reason Reason
	// Err is the error every request fails with from now on:
	// sandbox.ErrClosed after Close, or the poisoned error, which matches
	// ErrExited when the child ended without Close.
	Err error
	// State is the process's end as os.ProcessState reports it, such as
	// "exit status 3" or "signal: killed".
	State string
	// Fatal is the first fatal error line the child's Go runtime, race
	// detector or cgo wrote, if any.
	Fatal string
}

// exited is the cause of a poisoned error when the child process is gone and
// the parent did not close it.
type exited struct {
	why    Reason
	reason error  // why the parent killed it, or nil if it ended by itself
	state  string // os.ProcessState.String(), such as "exit status 2"
	fatal  string // the child's first fatal error line, if any
	limit  string // the cgroup limit a memory or pids death hit
}

func (e *exited) Error() string {
	switch {
	case e.reason != nil:
		return e.reason.Error()
	case e.why == OutOfMemory:
		return fmt.Sprintf("proc: memory limit exceeded: the kernel killed the child process (%s)", e.limit)
	case e.why == PidsLimit:
		return fmt.Sprintf("proc: pids limit exceeded: the child process (%s) could not start a thread: %s", e.limit, e.fatal)
	case e.fatal != "":
		return fmt.Sprintf("proc: child process exited (%s): %s", e.state, e.fatal)
	default:
		return fmt.Sprintf("proc: child process exited (%s)", e.state)
	}
}

func (e *exited) Is(target error) bool {
	return target == ErrExited || (target == ErrMemoryLimit && e.why == OutOfMemory) || (target == ErrPidsLimit && e.why == PidsLimit)
}

func (e *exited) Unwrap() error { return e.reason }

// killed is the reason for a kill after a Load or Call's context or deadline
// ended and the child did not answer within Grace.
type killed struct {
	cause error
	grace time.Duration
}

func (e *killed) Error() string {
	return fmt.Sprintf("%v; proc: the child process did not stop within %v and was killed", e.cause, e.grace)
}

func (e *killed) Unwrap() error { return e.cause }

// protocolError is the reason for a kill when the child broke the wire
// protocol, such as with a frame over maxFrame.
type protocolError struct{ err error }

func (e *protocolError) Error() string {
	return fmt.Sprintf("proc: protocol error: %v; the child process was killed", e.err)
}

func (e *protocolError) Unwrap() error { return e.err }

var tsanError = regexp.MustCompile(`^==\d+==ERROR: ThreadSanitizer`)

// fatalLine reports whether a line of the child's runtime output is the
// first line of a fatal error, from the Go runtime, cgo or the race
// detector: a throw, a fatal signal or an unrecovered panic.
func fatalLine(line string) bool {
	return strings.HasPrefix(line, "fatal error: ") || strings.HasPrefix(line, "runtime/cgo: ") ||
		strings.HasPrefix(line, "panic: ") || fatalSignal.MatchString(line) || tsanError.MatchString(line)
}

var fatalSignal = regexp.MustCompile(`^SIG[A-Z0-9]+: `)

// maxLine is how much of each line of the child's runtime output the tap
// keeps to classify it. The patterns match at the start of a line.
const maxLine = 4096

// stderrTap forwards the child's standard error, which is the runtime's
// alone (see isolate), and keeps its first fatal line. Its stdout method
// gives the program's output a writer that shares the lock, so the
// consumer's Options.Stderr is never written from two goroutines.
type stderrTap struct {
	w io.Writer

	mu    sync.Mutex
	line  []byte // the start of the current line, up to maxLine bytes
	fatal string // the first fatal line
}

func newStderrTap(w io.Writer) *stderrTap {
	if w == nil {
		w = io.Discard
	}
	return &stderrTap{w: w}
}

func (t *stderrTap) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for rest := p; len(rest) > 0 && t.fatal == ""; {
		part, after, complete := bytes.Cut(rest, []byte("\n"))
		t.line = append(t.line, part[:min(len(part), maxLine-len(t.line))]...)
		if !complete {
			break
		}
		if s := string(t.line); fatalLine(s) {
			t.fatal = s
		}
		t.line, rest = t.line[:0], after
	}
	return t.w.Write(p)
}

// fatalLine returns the first fatal line, or a fatal line the child did not
// end with a newline before it died.
func (t *stderrTap) fatalLine() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fatal == "" && fatalLine(string(t.line)) {
		return string(t.line)
	}
	return t.fatal
}

// stdout returns a writer for the child's stdout that shares the tap's lock.
func (t *stderrTap) stdout() io.Writer { return tapStdout{t} }

type tapStdout struct{ t *stderrTap }

func (s tapStdout) Write(p []byte) (int, error) {
	s.t.mu.Lock()
	defer s.t.mu.Unlock()
	return s.t.w.Write(p)
}
