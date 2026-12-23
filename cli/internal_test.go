// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
)

// syncBuffer is a buffer that a command may write while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// waitFor waits until b holds want.
func waitFor(t *testing.T, b *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(b.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output never held %q; it is %q", want, b.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// started is a command running on its own goroutine.
type started struct {
	stdout, stderr syncBuffer
	done           chan int
}

func start(t *testing.T, dir string, opts []Option, args ...string) *started {
	t.Helper()
	s := &started{done: make(chan int, 1)}
	ctx := sbtest.Context(t)
	go func() { s.done <- Run(ctx, append([]string{"-C", dir}, args...), &s.stdout, &s.stderr, opts...) }()
	return s
}

// wait returns the command's exit status.
func (s *started) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-s.done:
		return code
	case <-time.After(15 * time.Second):
		t.Fatalf("the command did not return\nstdout: %s\nstderr: %s", s.stdout.String(), s.stderr.String())
		return 0
	}
}

// An interrupt cancels a command other than ajar repl, which exits 130 as
// a shell reports SIGINT, and gives later interrupts their default action.
func TestInterruptCancelsRun(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `setInterval(() => {}, 5); console.log("started");`})
	interrupts := make(chan os.Signal, 1)
	var released atomic.Int32
	release := func(o *options) { o.release = func() { released.Add(1) } }
	cmd := start(t, dir, []Option{withInterrupts(interrupts), release}, "run")
	waitFor(t, &cmd.stdout, "started")
	interrupts <- os.Interrupt
	if code := cmd.wait(t); code != 130 || !strings.HasSuffix(cmd.stderr.String(), "ajar: interrupt\n") {
		t.Fatalf("exit %d, stderr %q; want 130 and the signal", code, cmd.stderr.String())
	}
	if n := released.Load(); n != 1 {
		t.Errorf("release called %d times, want once", n)
	}
}

// In ajar repl every interrupt stops only the evaluation, and SIGTERM, which
// Main sends through the context, ends the REPL with 143.
func TestReplKeepsInterruptsAndEndsOnSIGTERM(t *testing.T) {
	leakcheck.Check(t)
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	interrupts := make(chan os.Signal, 1)
	release := func(o *options) { o.release = func() { t.Error("ajar repl gave interrupts their default action") } }
	ctx, cancel := context.WithCancelCause(sbtest.Context(t))
	defer cancel(nil)
	s := &started{done: make(chan int, 1)}
	go func() {
		s.done <- Run(ctx, []string{"-C", t.TempDir(), "repl"}, &s.stdout, &s.stderr, withStdin(r), withInterrupts(interrupts), release)
	}()
	for i := range 2 {
		io.WriteString(w, `console.log("spinning"); while (true) {}`+"\n")
		waitFor(t, &s.stdout, strings.Repeat("spinning\n", i+1))
		interrupts <- os.Interrupt
		for deadline := time.Now().Add(10 * time.Second); strings.Count(s.stderr.String(), "ajar: interrupted. Started a new sandbox") < i+1; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("interrupt %d did not stop the evaluation; stderr %q", i+1, s.stderr.String())
			}
		}
	}
	io.WriteString(w, "1 + 1\n")
	waitFor(t, &s.stdout, "2\n")
	cancel(signalError{syscall.SIGTERM})
	if code := s.wait(t); code != 143 || !strings.HasSuffix(s.stderr.String(), "ajar: terminated\n") {
		t.Fatalf("exit %d, stderr %q; want 143 and the signal", code, s.stderr.String())
	}
}
