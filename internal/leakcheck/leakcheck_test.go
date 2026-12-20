// SPDX-License-Identifier: MIT

package leakcheck

import (
	"testing"
	"time"
)

type fakeTB struct {
	testing.TB
	cleanups []func()
	failed   bool
}

func (f *fakeTB) Helper()               {}
func (f *fakeTB) Cleanup(fn func())     { f.cleanups = append(f.cleanups, fn) }
func (f *fakeTB) Errorf(string, ...any) { f.failed = true }
func (f *fakeTB) runCleanups() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

func TestCheckCatchesALeak(t *testing.T) {
	defer func(p time.Duration) { patience = p }(patience)
	patience = 50 * time.Millisecond

	stop := make(chan struct{})
	defer close(stop)
	tb := &fakeTB{TB: t}
	Check(tb)
	go func() { <-stop }()
	tb.runCleanups()
	if !tb.failed {
		t.Fatal("Check missed a goroutine that was still running")
	}
}

func TestCheckPassesWhenGoroutinesExit(t *testing.T) {
	tb := &fakeTB{TB: t}
	Check(tb)
	done := make(chan struct{})
	go func() { time.Sleep(10 * time.Millisecond); close(done) }()
	tb.runCleanups()
	<-done
	if tb.failed {
		t.Fatal("Check reported a goroutine that exited")
	}
}
