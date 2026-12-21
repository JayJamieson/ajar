// SPDX-License-Identifier: MIT

package sandbox

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hajimehoshi/ekuma"
)

// timer is a pending setTimeout or setInterval callback.
type timer struct {
	id       int
	due      time.Time
	seq      uint64        // scheduling order: ties on due fire in this order
	interval time.Duration // zero for setTimeout
	fn       ekuma.Value
	index    int // position in the heap, or -1 when not in it
}

// timerHeap orders timers by due time, then by scheduling order.
type timerHeap []*timer

func (h timerHeap) Len() int { return len(h) }
func (h timerHeap) Less(i, j int) bool {
	if !h[i].due.Equal(h[j].due) {
		return h[i].due.Before(h[j].due)
	}
	return h[i].seq < h[j].seq
}
func (h timerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *timerHeap) Push(x any) {
	t := x.(*timer)
	t.index = len(*h)
	*h = append(*h, t)
}
func (h *timerHeap) Pop() any {
	old := *h
	t := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	t.index = -1
	return t
}

// maxDelay caps timer delays, as browsers do at 2^31-1 ms.
const maxDelay = (1<<31 - 1) * time.Millisecond

// addTimer schedules fn after delay and returns its id.
func (s *sandbox) addTimer(fn ekuma.Value, delay time.Duration, repeat bool) int {
	delay = min(max(delay, 0), maxDelay)
	s.lastTimerID++
	s.timerSeq++
	t := &timer{id: s.lastTimerID, due: s.cfg.Clock.Now().Add(delay), seq: s.timerSeq, fn: fn}
	if repeat {
		t.interval = max(delay, time.Millisecond)
	}
	heap.Push(&s.timers, t)
	s.timerByID[t.id] = t
	return t.id
}

func (s *sandbox) clearTimer(id int) {
	t, ok := s.timerByID[id]
	if !ok {
		return
	}
	delete(s.timerByID, id)
	if t.index >= 0 {
		heap.Remove(&s.timers, t.index)
	}
}

// fireDue runs one pass over the timers that are due now and were scheduled
// before the pass began, in due order. A timer scheduled during the pass waits
// for the next one, so a zero-delay chain cannot spin forever inside a pass.
// An interval that has fallen behind skips its missed occurrences.
func (s *sandbox) fireDue(ctx context.Context) (fired bool, err error) {
	if len(s.timers) == 0 {
		return false, nil
	}
	now := s.cfg.Clock.Now()
	limit := s.timerSeq
	for len(s.timers) > 0 {
		t := s.timers[0]
		if t.due.After(now) || t.seq > limit {
			break
		}
		heap.Pop(&s.timers)
		if t.interval > 0 {
			t.due = t.due.Add(t.interval)
			if !t.due.After(now) {
				t.due = now.Add(t.interval)
			}
			s.timerSeq++
			t.seq = s.timerSeq
			heap.Push(&s.timers, t)
		} else {
			delete(s.timerByID, t.id)
		}
		fired = true
		if _, err := t.fn.Invoke(ctx); err != nil {
			if err := s.jsErr(ctx, err); !isScriptError(err) {
				return true, err
			} else {
				s.uncaught(err, "exception in timer")
			}
		}
	}
	return fired, nil
}

func isScriptError(err error) bool {
	_, ok := errors.AsType[*ScriptError](err)
	return ok
}

// completion settles a promise on the owner goroutine once Go work finishes.
// wait is the operation's key in sandbox.waits, or zero for Host.Go work.
type completion struct {
	settle func(ctx context.Context) error
	wait   uint64
}

// goAsync runs work on a new goroutine and returns a promise that the owner
// goroutine settles with its result. work's context ends when the sandbox is
// closed or poisoned; work must return promptly then. This is how a host
// function waits on Go without blocking the VM.
// A non-nil blocked makes the operation a wait that only this sandbox's
// JavaScript can end; see stalled.
func (s *sandbox) goAsync(work func(ctx context.Context) (any, error), blocked func() bool) ekuma.Value {
	p, res := s.vm.NewPromise()
	s.pending++
	var wait uint64
	if blocked != nil {
		s.lastWait++
		wait = s.lastWait
		s.waits[wait] = blocked
	}
	life := s.life
	go func() {
		v, err, panicked := runWork(work, life)
		if life.Err() != nil {
			return // the sandbox is closed or poisoned; nobody will run c
		}
		settle := func(ctx context.Context) error {
			if panicked != nil {
				// Re-raise on the owner goroutine, where handle poisons the
				// sandbox, as for a panic in a host function.
				panic(panicked)
			}
			if err != nil {
				return res.Reject(ctx, err)
			}
			return res.Resolve(ctx, v)
		}
		select {
		case s.completions <- completion{settle, wait}:
		case <-life.Done():
		}
	}()
	return p
}

// runWork calls work, recovering a panic so that it poisons the sandbox
// instead of crashing the program.
func runWork(work func(context.Context) (any, error), ctx context.Context) (v any, err error, panicked any) {
	defer func() {
		if p := recover(); p != nil {
			panicked = fmt.Sprintf("in Host.Go work: %v", p)
		}
	}()
	v, err = work(ctx)
	return v, err, nil
}

func (s *sandbox) complete(ctx context.Context, c completion, serving bool) error {
	s.pending--
	delete(s.waits, c.wait)
	if ctx.Err() != nil {
		// The completion raced with the end of the call; the end wins, so a
		// closing sandbox reports ErrClosed rather than a rejected promise.
		return s.ended(ctx, serving)
	}
	// Resolve and Reject run the promise jobs themselves; no AwaitJobs needed.
	if err := s.jsErr(ctx, c.settle(ctx)); err != nil && !isScriptError(err) {
		return err
	} else if err != nil {
		s.uncaught(err, "exception settling a Go result")
	}
	return nil
}

// step makes one unit of progress: it fires the due timers, runs one ready Go
// completion and, when serve is true, handles one queued request. If none of
// those was ready it blocks until one is. It reports idle when nothing
// is pending, so nothing could ever happen without a new request.
func (s *sandbox) step(ctx context.Context, serve bool) (idle bool, err error) {
	if err := s.state(); err != nil {
		return false, err
	}
	if ctx.Err() != nil {
		return false, s.ended(ctx, serve)
	}
	s.flushRejections(ctx)
	// Take one of each kind of ready work, so that timers that are always due
	// cannot starve Go completions or queued requests.
	progressed, err := s.fireDue(ctx)
	if err != nil {
		return false, err
	}
	select {
	case c := <-s.completions:
		if err := s.complete(ctx, c, serve); err != nil {
			return false, err
		}
		progressed = true
	default:
	}
	if serve {
		select {
		case r := <-s.reqs:
			s.handle(r)
			progressed = true
		default:
		}
	}
	if progressed {
		return false, nil
	}
	if s.stalled() {
		return true, nil
	}
	var due <-chan time.Time
	if len(s.timers) > 0 {
		t := s.cfg.Clock.NewTimer(s.timers[0].due.Sub(s.cfg.Clock.Now()))
		defer t.Stop()
		due = t.C()
	}
	var reqs chan *request
	if serve {
		reqs = s.reqs
	}
	select {
	case <-due:
		return false, nil
	case c := <-s.completions:
		return false, s.complete(ctx, c, serve)
	case r := <-reqs:
		s.handle(r)
		return false, nil
	case <-ctx.Done():
		return false, s.ended(ctx, serve)
	}
}

// stalled reports that nothing pending can make progress without a new
// request: no timer is pending, and every pending Go operation is a
// Host.GoWait whose blocked function reports that only this sandbox's
// JavaScript could end it. With no Go operation pending at all, that is
// simply true.
func (s *sandbox) stalled() bool {
	if len(s.timers) > 0 || s.pending != len(s.waits) {
		return false
	}
	for _, blocked := range s.waits {
		if !blocked() {
			return false
		}
	}
	return true
}

// ended returns the error for a step whose context ended while no JavaScript
// was running. Run (serving) just stops; a Load or Call is poisoned.
func (s *sandbox) ended(ctx context.Context, serving bool) error {
	if serving {
		if s.closed() {
			return ErrClosed
		}
		return context.Cause(ctx)
	}
	return s.stopped(ctx)
}

// settle waits for the promise p, running timers and completions meanwhile.
// A rejection returns the reason as an error.
func (s *sandbox) settle(ctx context.Context, p ekuma.Value) (ekuma.Value, error) {
	s.awaiting = append(s.awaiting, p)
	defer func() {
		s.flushRejections(ctx) // while p is still excluded from reports
		s.awaiting = s.awaiting[:len(s.awaiting)-1]
	}()
	for {
		switch st, v := p.PromiseState(); st {
		case ekuma.PromiseFulfilled:
			return v, nil
		case ekuma.PromiseRejected:
			return ekuma.Value{}, s.jsErr(ctx, &ekuma.ScriptError{Value: v})
		}
		idle, err := s.step(ctx, false)
		if err != nil {
			return ekuma.Value{}, err
		}
		if idle {
			return ekuma.Value{}, ErrStalled
		}
	}
}

// run is Run on the owner goroutine.
func (s *sandbox) run(ctx context.Context) error {
	s.running, s.runErr = true, nil
	defer func() { s.running, s.runErr = false, nil }()
	for {
		idle, err := s.step(ctx, true)
		if err != nil {
			return err
		}
		if s.runErr != nil {
			return s.runErr
		}
		if idle {
			s.flushRejections(ctx)
			return s.runErr
		}
	}
}

// rejection is an unhandled rejection reported by Ekuma, checked later
// against the promises the sandbox itself is awaiting.
type rejection struct{ promise, reason ekuma.Value }

func (s *sandbox) onUnhandledRejection(_ context.Context, promise, reason ekuma.Value) {
	s.rejections = append(s.rejections, rejection{promise, reason})
}

// flushRejections reports the unhandled rejections of promises the sandbox is
// not awaiting itself. A promise the sandbox awaits is rejected into Go.
func (s *sandbox) flushRejections(ctx context.Context) {
	if len(s.rejections) == 0 || s.poisonErr.Load() != nil || ctx.Err() != nil {
		return
	}
	pending := s.rejections
	s.rejections = nil
next:
	for _, r := range pending {
		for _, p := range s.awaiting {
			if p.Equal(r.promise) {
				continue next
			}
		}
		err := s.jsErr(ctx, &ekuma.ScriptError{Value: r.reason})
		if !isScriptError(err) {
			return
		}
		s.uncaught(err, "promise rejection")
	}
}
