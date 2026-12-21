// SPDX-License-Identifier: MIT

package proc

import (
	"bytes"
	"fmt"
	"io"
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

// outOfMemory reports whether a child's fatal line is the Go runtime, or the
// race detector's runtime, failing to get memory. Under RLIMIT_DATA it was
// measured as "fatal error: runtime: out of memory", "fatal error: runtime:
// cannot allocate memory" and "fatal error: out of memory allocating heap
// arena metadata" in normal builds, and "==PID==ERROR: ThreadSanitizer
// failed to allocate 0x… bytes at address … (errno: 12)" with exit status 66
// in race builds. Every memory throw in the Go runtime says "out of memory"
// or "cannot allocate memory", except "too many address space collisions for
// -race mode".
func outOfMemory(line string) bool {
	if strings.HasPrefix(line, "fatal error:") {
		return strings.Contains(line, "out of memory") ||
			strings.Contains(line, "cannot allocate memory") ||
			strings.Contains(line, "address space collisions")
	}
	return strings.Contains(line, "ThreadSanitizer") &&
		(strings.Contains(line, "errno: 12") || strings.Contains(line, "error code: 12") || strings.Contains(line, "out of memory"))
}

// fatalLine reports whether a line of the child's stderr is the first line
// of a fatal runtime error, from the Go runtime or the race detector.
func fatalLine(line string) bool {
	return strings.HasPrefix(line, "fatal error:") || strings.Contains(line, "ERROR: ThreadSanitizer")
}

// tapScan is how much of the child's stderr the tap scans for a fatal line.
// A fatal error is the last thing a process prints, but the program may
// have printed a lot before it.
const tapScan = 1 << 20

// stderrTap forwards the child's stderr and keeps its first fatal line. Its
// stdout method gives the child's stdout a writer that shares the lock, so
// the consumer's Options.Stderr is never written from two goroutines.
type stderrTap struct {
	w io.Writer

	mu      sync.Mutex
	scanned int
	partial []byte // the current line, until its newline
	fatal   string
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
	if t.fatal == "" && t.scanned < tapScan {
		t.scanned += len(p)
		rest := p
		for len(rest) > 0 && t.fatal == "" {
			line, after, complete := bytes.Cut(rest, []byte("\n"))
			t.partial = append(t.partial, line...)
			if !complete {
				break
			}
			if s := string(t.partial); fatalLine(s) {
				t.fatal = s
			}
			t.partial, rest = t.partial[:0], after
		}
		if len(t.partial) > 4096 {
			t.partial = t.partial[:0] // an overlong line is not a fatal line
		}
	}
	return t.w.Write(p)
}

// fatalLine returns the first fatal line, or a fatal line the child did not
// end with a newline before it died.
func (t *stderrTap) fatalLine() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fatal == "" && fatalLine(string(t.partial)) {
		return string(t.partial)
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
