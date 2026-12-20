// SPDX-License-Identifier: MIT

package clock_test

import (
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
)

var epoch = time.Unix(0, 0)

func fired(t clock.Timer) bool {
	select {
	case <-t.C():
		return true
	default:
		return false
	}
}

func TestFakeAdvanceFiresDueTimers(t *testing.T) {
	c := clock.NewFake(epoch)
	a := c.NewTimer(10 * time.Second)
	b := c.NewTimer(20 * time.Second)

	c.Advance(9 * time.Second)
	if fired(a) || fired(b) {
		t.Fatal("timer fired before it was due")
	}
	c.Advance(time.Second)
	if !fired(a) {
		t.Fatal("timer due at exactly 10s did not fire")
	}
	if fired(b) {
		t.Fatal("20s timer fired at 10s")
	}
	if got := c.Now(); !got.Equal(epoch.Add(10 * time.Second)) {
		t.Fatalf("Now = %v", got)
	}
	if c.Timers() != 1 {
		t.Fatalf("Timers = %d, want 1", c.Timers())
	}
	c.Advance(time.Hour)
	if !fired(b) {
		t.Fatal("20s timer did not fire")
	}
	if c.Timers() != 0 {
		t.Fatalf("Timers = %d, want 0", c.Timers())
	}
}

func TestFakeStopAndImmediate(t *testing.T) {
	c := clock.NewFake(epoch)
	a := c.NewTimer(time.Second)
	if !a.Stop() {
		t.Fatal("Stop of a pending timer reported false")
	}
	c.Advance(time.Minute)
	if fired(a) {
		t.Fatal("stopped timer fired")
	}
	if a.Stop() {
		t.Fatal("second Stop reported true")
	}
	if !fired(c.NewTimer(0)) {
		t.Fatal("zero-duration timer did not fire at once")
	}
}

func TestFakeSetBackwardsPanics(t *testing.T) {
	c := clock.NewFake(epoch.Add(time.Hour))
	defer func() {
		if recover() == nil {
			t.Fatal("Set into the past did not panic")
		}
	}()
	c.Set(epoch)
}

func TestReal(t *testing.T) {
	c := clock.Real()
	start := c.Now()
	tm := c.NewTimer(time.Millisecond)
	got := <-tm.C()
	if got.Before(start) {
		t.Fatalf("timer fired at %v, before %v", got, start)
	}
}
