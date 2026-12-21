// SPDX-License-Identifier: MIT

package proc

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

// exited is the cause of a poisoned error when the child process is gone and
// the parent did not close it.
type exited struct {
	reason error  // why the parent killed it, or nil if it ended by itself
	state  string // os.ProcessState.String(), such as "exit status 2"
	fatal  string // the child's first fatal error line, if any
	memory bool   // it ran out of memory under Options.MemoryLimit
}

func (e *exited) Error() string {
	switch {
	case e.reason != nil:
		return e.reason.Error()
	case e.memory:
		return fmt.Sprintf("proc: memory limit exceeded: child process %s: %s", e.state, e.fatal)
	case e.fatal != "":
		return fmt.Sprintf("proc: child process exited (%s): %s", e.state, e.fatal)
	default:
		return fmt.Sprintf("proc: child process exited (%s)", e.state)
	}
}

func (e *exited) Is(target error) bool {
	return target == ErrExited || (target == ErrMemoryLimit && e.memory)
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

// outOfMemory reports whether a child's fatal line is the Go runtime, the
// race detector's runtime, or cgo failing to get memory. Under RLIMIT_DATA
// it was measured as "fatal error: runtime: out of memory", "fatal error:
// runtime: cannot allocate memory" and "fatal error: out of memory
// allocating heap arena metadata" in normal builds, and "==PID==ERROR:
// ThreadSanitizer failed to allocate 0x… bytes at address … (errno: 12)"
// with exit status 66, or "runtime/cgo: pthread_create failed: Resource
// temporarily unavailable" with exit status 2, in race builds. Every memory
// throw in the Go runtime says "out of memory" or "cannot allocate memory",
// except "too many address space collisions for -race mode". A
// pthread_create failure can also be a limit on threads; the parent counts
// it only for a child with a memory limit.
func outOfMemory(line string) bool {
	// The Go runtime writes "fatal error: " and its message apart, so the
	// race detector's runtime, failing at the same time in another thread,
	// can write its own error between them (measured under -race).
	if rest, ok := strings.CutPrefix(line, "fatal error: "); ok && tsanError.MatchString(rest) {
		line = rest
	}
	switch {
	case strings.HasPrefix(line, "fatal error: "):
		return strings.Contains(line, "out of memory") ||
			strings.Contains(line, "cannot allocate memory") ||
			strings.Contains(line, "address space collisions")
	case strings.HasPrefix(line, "runtime/cgo: "):
		return strings.HasPrefix(line, "runtime/cgo: pthread_create failed") ||
			strings.Contains(line, "out of memory")
	case tsanError.MatchString(line):
		return strings.Contains(line, "errno: 12") || strings.Contains(line, "error code: 12") || strings.Contains(line, "out of memory")
	case strings.HasPrefix(line, "SIGSEGV: "):
		// Go 1.27's GC does not check the sysAlloc in newSpanSPMC
		// (runtime/mgcmark_greenteagc.go), so when the limit refuses that
		// memory the GC writes through a nil ring in tryDrain. Measured once
		// in 48 deaths at a 64 MiB limit without -race. Tracked as
		// https://go.dev/issue/82667, fixed by CL 867802 for Go 1.29. Remove
		// this case once ajar's minimum Go has the fix, which throws "fatal
		// error: out of memory allocating GC span queue" instead.
		return strings.HasSuffix(line, " in runtime.(*spanQueue).tryDrain")
	}
	return false
}

var tsanError = regexp.MustCompile(`^==\d+==ERROR: ThreadSanitizer`)

// fatalLine reports whether a line of the child's runtime output is the
// first line of a fatal error, from the Go runtime, cgo or the race
// detector.
func fatalLine(line string) bool {
	return strings.HasPrefix(line, "fatal error: ") || strings.HasPrefix(line, "runtime/cgo: ") ||
		strings.HasPrefix(line, "SIGSEGV: ") || tsanError.MatchString(line)
}

// faultingFrame reports whether a line after a signal line is the function
// that took the signal: the first line that is not the signal's details, a
// goroutine header or blank. It returns the function's name without its
// arguments.
func faultingFrame(line string) (string, bool) {
	if line == "" || strings.HasPrefix(line, "PC=") || strings.HasPrefix(line, "goroutine ") ||
		strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "signal ") {
		return "", false
	}
	if i := strings.LastIndexByte(line, '('); i > 0 {
		line = line[:i]
	}
	return line, true
}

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
	fatal string // the first fatal line; for a signal, with " in " and the function that took it
	frame bool   // fatal is a signal line still waiting for its function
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
	for rest := p; len(rest) > 0 && (t.fatal == "" || t.frame); {
		part, after, complete := bytes.Cut(rest, []byte("\n"))
		t.line = append(t.line, part[:min(len(part), maxLine-len(t.line))]...)
		if !complete {
			break
		}
		s := string(t.line)
		switch {
		case t.frame:
			if fn, ok := faultingFrame(s); ok {
				t.fatal, t.frame = t.fatal+" in "+fn, false
			}
		case fatalLine(s):
			t.fatal, t.frame = s, strings.HasPrefix(s, "SIGSEGV: ")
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
