// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

// Stress tests from the adversarial review: races between Close, replies,
// poisoning and contexts, and leaks of goroutines, processes and fds on
// every path. These held up on the code under review; they stay as
// regression tests.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
)

// childPids returns the live child processes of this process.
func childPids(t testing.TB) []string {
	t.Helper()
	var pids []string
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", os.Getpid()))
	for _, f := range tasks {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		pids = append(pids, strings.Fields(string(b))...)
	}
	return pids
}

func openFds(t testing.TB) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

// noLeftovers fails t if a child process or an fd that was not there before
// is still around once the test's other cleanups have run.
func noLeftovers(t *testing.T) {
	t.Helper()
	fds := openFds(t)
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			kids, now := childPids(t), openFds(t)
			if len(kids) == 0 && now <= fds {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("left over: child processes %v, %d fds (was %d)", kids, now, fds)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// Close from several goroutines races calls, replies, cancellations that
// poison, and the child's own death. Every call must end with a result or
// an error, never (nil, nil), and nothing may outlive Close.
func TestReviewStressCloseRacesEverything(t *testing.T) {
	noLeftovers(t)
	leakcheck.Check(t)
	dir := writeScripts(t)
	for round := range 12 {
		func() {
			raw, _ := json.Marshal(params{Dir: dir, Deadline: 200 * time.Millisecond})
			sb, err := proc.New(sbtest.Context(t), proc.Options{Params: raw, Grace: 100 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			if err := sb.Load(sbtest.Context(t), "main.js"); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for g := range 8 {
				wg.Go(func() {
					for i := 0; ; i++ {
						ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.IntN(30))*time.Millisecond)
						fn := []string{"count", "count", "sleepy", "spin", "blockVM", "boom"}[rand.IntN(6)]
						if g == 0 && i == 3 && round%3 == 0 {
							fn = "exitNow"
						}
						var args []json.RawMessage
						switch fn {
						case "sleepy":
							args = sbtest.Args(t, rand.IntN(20))
						case "exitNow":
							args = sbtest.Args(t, 4)
						}
						out, err := sb.Call(ctx, fn, args...)
						cancel()
						if err == nil && out == nil {
							t.Errorf("round %d: %s returned (nil, nil)", round, fn)
						}
						if errors.Is(err, sandbox.ErrClosed) {
							return
						}
						if err != nil && !errors.Is(err, sandbox.ErrPoisoned) && !errors.Is(err, context.DeadlineExceeded) && !errors.As(err, new(*sandbox.ScriptError)) {
							t.Errorf("round %d: %s: unexpected error %v", round, fn, err)
						}
						if sb.Poisoned() && i > 20 {
							return
						}
					}
				})
			}
			time.Sleep(time.Duration(rand.IntN(80)) * time.Millisecond)
			for range 3 {
				wg.Go(func() { sb.Close() })
			}
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("round %d: calls or Close still running 10s after Close", round)
			}
		}()
	}
}

// A context that ends at any point during New leaves no goroutine, process
// or fd behind.
func TestReviewStressNewContextEnds(t *testing.T) {
	noLeftovers(t)
	leakcheck.Check(t)
	raw, _ := json.Marshal(params{Dir: writeScripts(t)})
	ok, failed := 0, 0
	for i := range 40 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i)*2*time.Millisecond)
		sb, err := proc.New(ctx, proc.Options{Params: raw, Grace: 100 * time.Millisecond})
		cancel()
		if err != nil {
			failed++
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("New with a %v context: %v", time.Duration(i)*2*time.Millisecond, err)
			}
			continue
		}
		ok++
		sb.Close()
	}
	t.Logf("%d started, %d stopped by their context", ok, failed)
}

// Every way a child ends releases its fds and process.
func TestReviewNoFdOrProcessLeaks(t *testing.T) {
	noLeftovers(t)
	leakcheck.Check(t)
	dir := writeScripts(t)
	newSB := func(p params, opts proc.Options) (sandbox.Sandbox, error) {
		p.Dir = dir
		raw, _ := json.Marshal(p)
		opts.Params = raw
		return proc.New(sbtest.Context(t), opts)
	}
	for range 3 {
		// Closed.
		sb, err := newSB(params{}, proc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		sb.Close()
		// Builder error and Builder exit.
		if _, err := newSB(params{Fail: "no"}, proc.Options{}); err == nil {
			t.Fatal("no error")
		}
		if _, err := newSB(params{Exit: 5}, proc.Options{}); err == nil {
			t.Fatal("no error")
		}
		// Poisoned by its own deadline and never closed.
		sb, err = newSB(params{Deadline: 20 * time.Millisecond}, proc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		sbtest.Load(t, sb, "main.js")
		sb.Call(sbtest.Context(t), "spin")
		// Killed after a missed deadline, never closed.
		sb, err = newSB(params{}, proc.Options{Grace: 50 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		sbtest.Load(t, sb, "main.js")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		sb.Call(ctx, "blockVM")
		cancel()
		// Out of memory, never closed.
		sb, err = newSB(params{}, proc.Options{MemoryLimit: 256 << 20})
		if err != nil {
			t.Fatal(err)
		}
		sbtest.Load(t, sb, "main.js")
		if _, err := sb.Call(sbtest.Context(t), "hungry"); !errors.Is(err, proc.ErrMemoryLimit) {
			t.Errorf("hungry: %v", err)
		}
	}
}
