// SPDX-License-Identifier: MIT

// Package clock is the time source a sandbox reads: the real clock, or a fake
// one that moves only when told to.
package clock

import (
	"sort"
	"sync"
	"time"
)

// Clock tells the time and makes timers. Implementations are safe for use from
// any goroutine.
type Clock interface {
	Now() time.Time
	// NewTimer returns a timer whose channel receives the time once the clock
	// has moved d past Now. A d of zero or less fires at once.
	NewTimer(d time.Duration) Timer
}

// Timer is a one-shot timer from a Clock.
type Timer interface {
	// C returns the channel that receives the time when the timer fires.
	C() <-chan time.Time
	// Stop prevents the timer from firing. It reports whether it stopped the
	// timer before it fired.
	Stop() bool
}

// Real returns the system clock.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) Timer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ t *time.Timer }

func (t realTimer) C() <-chan time.Time { return t.t.C }
func (t realTimer) Stop() bool          { return t.t.Stop() }

// Fake is a Clock whose time changes only through Advance and Set. Its timers
// fire during the Advance or Set call that moves the clock to or past their
// due time, in due order.
type Fake struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

// NewFake returns a fake clock reading start.
func NewFake(start time.Time) *Fake { return &Fake{now: start} }

// Now returns the fake time.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Advance moves the clock forward by d and fires the timers that are now due.
// A negative d panics.
func (f *Fake) Advance(d time.Duration) {
	if d < 0 {
		panic("clock: Fake.Advance with a negative duration")
	}
	f.mu.Lock()
	f.setLocked(f.now.Add(d))
}

// Set moves the clock to t, which must not be before the current fake time,
// and fires the timers that are now due.
func (f *Fake) Set(t time.Time) {
	f.mu.Lock()
	if t.Before(f.now) {
		f.mu.Unlock()
		panic("clock: Fake.Set would move time backwards")
	}
	f.setLocked(t)
}

// setLocked is called with f.mu held and releases it.
func (f *Fake) setLocked(t time.Time) {
	f.now = t
	var due []*fakeTimer
	keep := f.timers[:0]
	for _, ft := range f.timers {
		if !ft.when.After(t) {
			due = append(due, ft)
		} else {
			keep = append(keep, ft)
		}
	}
	clear(f.timers[len(keep):])
	f.timers = keep
	f.mu.Unlock()
	sort.SliceStable(due, func(i, j int) bool { return due[i].when.Before(due[j].when) })
	for _, ft := range due {
		ft.c <- t // never blocks: the channel holds one and each timer fires once
	}
}

// NewTimer returns a timer that fires when the fake clock reaches Now()+d.
func (f *Fake) NewTimer(d time.Duration) Timer {
	f.mu.Lock()
	ft := &fakeTimer{f: f, when: f.now.Add(d), c: make(chan time.Time, 1)}
	if d <= 0 {
		now := f.now
		f.mu.Unlock()
		ft.c <- now
		return ft
	}
	f.timers = append(f.timers, ft)
	f.mu.Unlock()
	return ft
}

// Timers returns the number of timers waiting for the fake clock. Tests use it
// to wait until a sandbox is blocked on the clock before advancing it.
func (f *Fake) Timers() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.timers)
}

type fakeTimer struct {
	f    *Fake
	when time.Time
	c    chan time.Time
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }

func (t *fakeTimer) Stop() bool {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	for i, ft := range t.f.timers {
		if ft == t {
			t.f.timers = append(t.f.timers[:i], t.f.timers[i+1:]...)
			return true
		}
	}
	return false
}
