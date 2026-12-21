// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

// The M5 demo for the child-process helper: a memory-hungry script is
// killed without affecting other sandboxes.

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
)

func TestDemoHungryChildIsKilled(t *testing.T) {
	leakcheck.Check(t)
	p := params{Dir: writeScripts(t)}
	opts := proc.Options{MemoryLimit: 256 << 20}
	ctx := sbtest.Context(t)

	hungry := newChild(t, p, opts)
	other := newChild(t, p, opts)
	local := sbtest.New(t, p.config())
	for _, sb := range []sandbox.Sandbox{hungry, other, local} {
		sbtest.Load(t, sb, "main.js")
	}
	pids := []int{pidOf(t, hungry), pidOf(t, other)}

	// Keep the other child and the in-process sandbox busy throughout, and
	// count the calls each served after the hungry child died.
	var died atomic.Bool
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var served, servedAfter, failed [2]int
	for i, sb := range []sandbox.Sandbox{other, local} {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				after := died.Load()
				if _, err := sb.Call(ctx, "count"); err != nil {
					failed[i]++
					t.Errorf("sandbox %d failed while the hungry child ran: %v", i, err)
					return
				}
				served[i]++
				if after {
					servedAfter[i]++
				}
			}
		})
	}

	// Live heap, after a collection, so garbage an earlier test left does
	// not count against this one.
	runtime.GC()
	before := heapBytes()
	start := time.Now()
	_, err := hungry.Call(ctx, "hungry")
	died.Store(true)
	t.Logf("hungry: %v, after %v", err, time.Since(start))
	if !errors.Is(err, proc.ErrMemoryLimit) || !errors.Is(err, proc.ErrExited) || !errors.Is(err, sandbox.ErrPoisoned) {
		t.Fatalf("hungry call: %v, want ErrMemoryLimit, ErrExited and ErrPoisoned", err)
	}
	if !hungry.Poisoned() {
		t.Fatal("the hungry sandbox is not poisoned")
	}
	if _, again := hungry.Call(ctx, "count"); again == nil || again.Error() != err.Error() {
		t.Errorf("a later call returned %v, want the same error", again)
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
	runtime.GC()
	grew := int64(heapBytes()) - int64(before)
	t.Logf("meanwhile the other child served %d calls (%d after the kill) and the in-process sandbox %d (%d after); %d and %d failed; the parent's heap grew by %d KiB",
		served[0], servedAfter[0], served[1], servedAfter[1], failed[0], failed[1], grew>>10)
	if servedAfter[0] == 0 || servedAfter[1] == 0 {
		t.Error("the other sandboxes did not serve after the kill")
	}
	if grew > 16<<20 {
		t.Errorf("the parent's heap grew by %d bytes", grew)
	}

	replacement := newChild(t, p, opts)
	sbtest.Load(t, replacement, "main.js")
	if got := sbtest.Call(t, replacement, "count"); got != "1" {
		t.Fatalf("replacement: count() = %s", got)
	}
	pids = append(pids, pidOf(t, replacement))

	for _, sb := range []sandbox.Sandbox{hungry, other, replacement} {
		if err := sb.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
	for _, pid := range pids {
		if !gone(pid) {
			t.Errorf("child %d outlived Close", pid)
		}
	}
}
