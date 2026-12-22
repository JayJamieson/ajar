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

// completion is the result of Go work, which the owner goroutine settles
// the operation's promise with.
type completion struct {
	op    uint64 // the operation's number, in the order Go work started
	res   *ekuma.PromiseResolver
	v     any
	err   error
	panic any
}

func (c completion) settle(ctx context.Context) error {
	switch {
	case c.panic != nil:
		// Re-raise on the owner goroutine, where handle poisons the sandbox,
		// as for a panic in a host function.
		panic(c.panic)
	case c.err != nil:
		return c.res.Reject(ctx, c.err)
	}
	return c.res.Resolve(ctx, c.v)
}

// goAsync implements Host.Go, and Host.GoWait when blocked is non-nil.
func (s *sandbox) goAsync(ctx context.Context, work func(ctx context.Context) (any, error), blocked func() bool) ekuma.Value {
	p, res := s.vm.NewPromise()
	s.pending++
	s.lastOp++
	c := completion{op: s.lastOp, res: res}
	if blocked != nil {
		// Work whose ctx has ended is about to return, though its goroutine
		// may not have seen it yet and blocked may still report it waiting.
		s.waits[c.op] = func() bool { return ctx.Err() == nil && blocked() }
	}
	if s.rep != nil {
		// A replay never runs Go work. The journal says when the operation
		// settled, and with what.
		s.rep.ops[c.op] = res
		return p
	}
	life := s.life
	go func() {
		c.v, c.err, c.panic = s.runWork(ctx, work)
		if life.Err() != nil {
			return // closed or poisoned, so nothing will receive c
		}
		select {
		case s.completions <- c:
		case <-life.Done():
		}
	}()
	return p
}

// runWork calls work with a context that ends with ctx or with the sandbox,
// recovering a panic so that it poisons the sandbox instead of crashing the
// program.
func (s *sandbox) runWork(ctx context.Context, work func(context.Context) (any, error)) (v any, err error, panicked any) {
	defer func() {
		if p := recover(); p != nil {
			panicked = fmt.Sprintf("in Host.Go work: %v", p)
		}
	}()
	ctx, done := s.work.derive(ctx)
	defer done()
	v, err = work(ctx)
	return v, err, nil
}

// complete settles a Go operation's promise. v says how the owner took c. If
// the step's context has ended, c is kept for the next step instead.
func (s *sandbox) complete(ctx context.Context, c completion, f stepFor, v via) error {
	if s.rep != nil {
		s.rep.observe(atOp)
	}
	if ctx.Err() != nil {
		// The end wins a race with the completion, so a closing sandbox reports
		// ErrClosed rather than a rejected promise. c has no op line yet, so
		// the end is journaled where a replay that has no c to take looks for
		// it: before the ready op, or while waiting.
		s.held = &c
		at := atOp
		if v == viaWait {
			at = atWait
		}
		return s.ended(ctx, f, at)
	}
	if s.rec != nil {
		s.rec.op(c, v)
	}
	s.pending--
	delete(s.waits, c.op)
	// Ekuma's Resolve and Reject run the promise jobs themselves.
	if err := s.jsErr(ctx, c.settle(ctx)); err != nil && !isScriptError(err) {
		return err
	} else if err != nil {
		s.uncaught(err, "exception settling a Go result")
	}
	return nil
}

// stepFor is what the event loop steps for. It decides whether a step serves
// queued requests, and whether the end of its context poisons the sandbox.
type stepFor int

const (
	// forRun is Run. It serves requests, and an end stops it without
	// poisoning.
	forRun stepFor = iota
	// forPromise is a Load or Call awaiting a promise. An end poisons,
	// because the promise is left half-finished in the VM.
	forPromise
	// forFetch is a Load fetching its entry module. No JavaScript ran, so an
	// end does not poison.
	forFetch
)

// step makes one unit of progress: it fires the due timers, runs one ready Go
// completion and, for Run, handles one queued request. If none was ready it
// blocks until one is. It reports idle when nothing pending can make progress
// without a new request.
func (s *sandbox) step(ctx context.Context, f stepFor) (idle bool, err error) {
	if s.rep != nil {
		s.rep.observe(atStep)
	}
	// Close is seen through ended, as a context's end is, so that the journal
	// records where the owner saw it.
	if s.closed() {
		return false, s.ended(ctx, f, atStep)
	}
	if pe := s.poisonErr.Load(); pe != nil {
		return false, pe
	}
	if ctx.Err() != nil {
		return false, s.ended(ctx, f, atStep)
	}
	if err := s.flushRejections(ctx); err != nil {
		return false, err
	}
	// Take one of each kind of ready work, so that timers that are always due
	// cannot starve Go completions or queued requests.
	progressed, err := s.fireDue(ctx)
	if err != nil {
		return false, err
	}
	if s.rep != nil {
		return s.rep.step(ctx, f, progressed)
	}
	if s.held == nil {
		select {
		case c := <-s.completions:
			s.held = &c
		default:
		}
	}
	if c := s.held; c != nil {
		s.held = nil
		if err := s.complete(ctx, *c, f, viaReady); err != nil {
			return false, err
		}
		progressed = true
	}
	if f == forRun {
		select {
		case r := <-s.reqs:
			s.handle(r, viaReady)
			progressed = true
		default:
		}
	}
	if progressed {
		return false, nil
	}
	if s.stalled() {
		if s.rec != nil {
			s.rec.emit(event{K: kIdle})
		}
		return true, nil
	}
	var due <-chan time.Time
	if len(s.timers) > 0 {
		t := s.cfg.Clock.NewTimer(s.timers[0].due.Sub(s.cfg.Clock.Now()))
		defer t.Stop()
		due = t.C()
	}
	var reqs chan *request
	if f == forRun {
		reqs = s.reqs
	}
	select {
	case <-due:
		if s.rec != nil {
			s.rec.emit(event{K: kWake})
		}
		return false, nil
	case c := <-s.completions:
		return false, s.complete(ctx, c, f, viaWait)
	case r := <-reqs:
		s.handle(r, viaWait)
		return false, nil
	case <-ctx.Done():
		return false, s.ended(ctx, f, atWait)
	}
}

// stalled reports that nothing pending can make progress without a new
// request: no timer is pending, and every pending Go operation is a
// Host.GoWait whose blocked function reports true.
func (s *sandbox) stalled() bool {
	if len(s.timers) > 0 || s.pending != len(s.waits) {
		return false
	}
	if s.rec != nil && len(s.waits) > 0 {
		// A replay takes the answer from the journal's idle line and never
		// asks, so the asking must leave nothing in the journal.
		s.rec.mute(true)
		defer s.rec.mute(false)
	}
	for _, blocked := range s.waits {
		if !blocked() {
			return false
		}
	}
	return true
}

// ended returns the error for a step whose context ended, or whose sandbox
// closed, while no JavaScript was running. The owner saw it at site at, while
// stepping for f.
func (s *sandbox) ended(ctx context.Context, f stepFor, at endSite) error {
	if s.rep != nil {
		return s.rep.end()
	}
	if f == forPromise {
		return s.stopped(ctx, at)
	}
	err := context.Cause(ctx)
	switch {
	case s.closed():
		err = ErrClosed
	case f == forFetch && errors.Is(err, context.DeadlineExceeded):
		err = ErrDeadline
	}
	s.journalEnd(at, err, false)
	return err
}

// settle waits for the promise p, running timers and completions meanwhile.
// A rejection returns the reason as an error.
func (s *sandbox) settle(ctx context.Context, p ekuma.Value) (v ekuma.Value, err error) {
	s.awaiting = append(s.awaiting, p)
	defer func() {
		ferr := s.flushRejections(ctx) // while p is still excluded from reports
		s.awaiting = s.awaiting[:len(s.awaiting)-1]
		if ferr != nil {
			v, err = ekuma.Value{}, ferr
		}
	}()
	for {
		switch st, v := p.PromiseState(); st {
		case ekuma.PromiseFulfilled:
			return v, nil
		case ekuma.PromiseRejected:
			return ekuma.Value{}, s.jsErr(ctx, &ekuma.ScriptError{Value: v})
		}
		idle, err := s.step(ctx, forPromise)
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
		idle, err := s.step(ctx, forRun)
		if err != nil {
			return err
		}
		if s.runErr != nil {
			return s.runErr
		}
		if idle {
			if err := s.flushRejections(ctx); err != nil {
				return err
			}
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
// not awaiting itself. A promise the sandbox awaits is rejected into Go. It
// returns the error that stopped it if reading a rejection's reason did.
func (s *sandbox) flushRejections(ctx context.Context) error {
	if len(s.rejections) == 0 || s.poisonErr.Load() != nil {
		return nil
	}
	if s.rep != nil {
		s.rep.keep()
	}
	if ctx.Err() != nil {
		// The rejections stay for a later flush. Leaving them is a decision
		// that depends on when the context ended, so the journal records it.
		if s.rec != nil {
			s.rec.keep(s.cur, context.Cause(ctx))
		}
		return nil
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
			return err
		}
		s.uncaught(err, "promise rejection")
	}
	return nil
}
