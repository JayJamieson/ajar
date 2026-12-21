// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"os"
	"strings"
	"sync"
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

// An interrupt cancels a command other than ajar repl.
func TestInterruptCancelsRun(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `setInterval(() => {}, 5); console.log("started");`})
	interrupts := make(chan os.Signal, 1)
	cmd := start(t, dir, []Option{withInterrupts(interrupts)}, "run")
	waitFor(t, &cmd.stdout, "started")
	interrupts <- os.Interrupt
	if code := cmd.wait(t); code != 1 || !strings.Contains(cmd.stderr.String(), "context canceled") {
		t.Fatalf("exit %d, stderr %q; want 1 with the cancellation", code, cmd.stderr.String())
	}
}
