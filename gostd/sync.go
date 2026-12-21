// SPDX-License-Identifier: MIT

package gostd

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// weighted is a weighted semaphore that grants waiters in FIFO order and
// whose waits can be cancelled. A large waiter at the head of the queue holds
// back smaller ones behind it, so a writer waiting on an RWMutex is not
// starved by a stream of readers. Mutex, RWMutex and Semaphore are built on it.
type weighted struct {
	mu      sync.Mutex
	size    int64
	cur     int64
	waiters list.List // of *waiter
}

type waiter struct {
	n     int64
	ready chan struct{} // closed when the units are granted
	op    *acquireOp
}

// acquireOp follows one acquire for a stall check: whether it has been
// granted, is queued, or has failed. Its fields are guarded by weighted.mu,
// so the check sees the same state the grant does.
type acquireOp struct{ granted, queued, failed bool }

var (
	errTooLarge = errors.New("gostd: request exceeds the semaphore's size")
	errNegative = errors.New("gostd: negative count")
)

func (s *weighted) acquire(ctx context.Context, n int64) error {
	return s.acquireOp(ctx, n, &acquireOp{})
}

// acquireOp is acquire, recording its progress in op.
func (s *weighted) acquireOp(ctx context.Context, n int64, op *acquireOp) error {
	if n < 0 {
		return errNegative
	}
	s.mu.Lock()
	if n > s.size {
		op.failed = true
		s.mu.Unlock()
		return errTooLarge
	}
	if s.size-s.cur >= n && s.waiters.Len() == 0 {
		s.cur += n
		op.granted = true
		s.mu.Unlock()
		return nil
	}
	w := &waiter{n: n, ready: make(chan struct{}), op: op}
	elem := s.waiters.PushBack(w)
	op.queued = true
	s.mu.Unlock()

	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	op.queued, op.granted, op.failed = false, false, true
	select {
	case <-w.ready:
		// Granted just as ctx ended: give the units back.
		s.cur -= n
		s.grant()
	default:
		front := s.waiters.Front() == elem
		s.waiters.Remove(elem)
		if front {
			s.grant() // the waiters behind this one may fit now
		}
	}
	return context.Cause(ctx)
}

// blocked reports whether the acquire that op follows can only wait: it is
// queued, or has not started and would queue. Only a release or a cancelled
// waiter can change that.
func (s *weighted) blocked(op *acquireOp, n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case op.granted, op.failed:
		return false
	case op.queued:
		return true
	}
	return n <= s.size && !(s.size-s.cur >= n && s.waiters.Len() == 0)
}

func (s *weighted) tryAcquire(n int64) bool {
	if n < 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.size-s.cur >= n && s.waiters.Len() == 0 {
		s.cur += n
		return true
	}
	return false
}

// release gives back n units, failing without change if fewer are held.
func (s *weighted) release(n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 0 {
		return errNegative
	}
	if n > s.cur {
		return fmt.Errorf("gostd: released %d but only %d held", n, s.cur)
	}
	s.cur -= n
	s.grant()
	return nil
}

// releaseIf gives back n units if ok(cur) holds for the current count.
func (s *weighted) releaseIf(n int64, ok func(cur int64) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok(s.cur) {
		return false
	}
	s.cur -= n
	s.grant()
	return true
}

// grant hands units to waiters at the head of the queue while they fit.
// s.mu is held.
func (s *weighted) grant() {
	for {
		front := s.waiters.Front()
		if front == nil {
			return
		}
		w := front.Value.(*waiter)
		if s.size-s.cur < w.n {
			return
		}
		s.cur += w.n
		s.waiters.Remove(front)
		w.op.queued, w.op.granted = false, true
		close(w.ready)
	}
}

// Mutex is a mutual-exclusion lock whose Lock can be cancelled. It is safe
// to share between goroutines and sandboxes. The zero value is not usable.
// Call NewMutex.
type Mutex struct{ s weighted }

// NewMutex returns an unlocked mutex.
func NewMutex() *Mutex { return &Mutex{s: weighted{size: 1}} }

// Lock waits for the lock, or returns ctx's cause if ctx ends first.
func (m *Mutex) Lock(ctx context.Context) error { return m.s.acquire(ctx, 1) }

// TryLock takes the lock if it is free and reports whether it did.
func (m *Mutex) TryLock() bool { return m.s.tryAcquire(1) }

// Unlock releases the lock. Unlocking an unlocked Mutex panics, as it does
// for sync.Mutex.
func (m *Mutex) Unlock() {
	if !m.unlock() {
		panic("gostd: unlock of unlocked mutex")
	}
}

func (m *Mutex) unlock() bool { return m.s.release(1) == nil }

// maxReaders is the RWMutex's size: a reader takes one unit, a writer all.
const maxReaders = 1 << 30

// RWMutex is a reader/writer lock whose waits can be cancelled. A waiting
// writer holds back readers that arrive after it. It is safe to share between
// goroutines and sandboxes. Call NewRWMutex.
type RWMutex struct{ s weighted }

// NewRWMutex returns an unlocked RWMutex.
func NewRWMutex() *RWMutex { return &RWMutex{s: weighted{size: maxReaders}} }

// RLock waits for a read lock, or returns ctx's cause if ctx ends first.
func (m *RWMutex) RLock(ctx context.Context) error { return m.s.acquire(ctx, 1) }

// Lock waits for the write lock, or returns ctx's cause if ctx ends first.
func (m *RWMutex) Lock(ctx context.Context) error { return m.s.acquire(ctx, maxReaders) }

// TryRLock takes a read lock if no writer holds or waits for the lock.
func (m *RWMutex) TryRLock() bool { return m.s.tryAcquire(1) }

// TryLock takes the write lock if the lock is free.
func (m *RWMutex) TryLock() bool { return m.s.tryAcquire(maxReaders) }

// RUnlock releases a read lock. It panics if no read lock is held.
func (m *RWMutex) RUnlock() {
	if !m.rUnlock() {
		panic("gostd: RUnlock of unlocked RWMutex")
	}
}

// Unlock releases the write lock. It panics if the write lock is not held.
func (m *RWMutex) Unlock() {
	if !m.unlock() {
		panic("gostd: Unlock of unlocked RWMutex")
	}
}

func (m *RWMutex) rUnlock() bool {
	return m.s.releaseIf(1, func(cur int64) bool { return cur > 0 && cur < maxReaders })
}

func (m *RWMutex) unlock() bool {
	return m.s.releaseIf(maxReaders, func(cur int64) bool { return cur == maxReaders })
}

// Semaphore is a counting semaphore of n permits that grants waiters in FIFO
// order and whose waits can be cancelled. It is safe to share between
// goroutines and sandboxes. Call NewSemaphore.
type Semaphore struct{ s weighted }

// NewSemaphore returns a semaphore with n free permits.
func NewSemaphore(n int) *Semaphore { return &Semaphore{s: weighted{size: int64(n)}} }

// Acquire waits for k permits, or returns ctx's cause if ctx ends first. It
// fails at once if k exceeds the semaphore's size.
func (s *Semaphore) Acquire(ctx context.Context, k int) error { return s.s.acquire(ctx, int64(k)) }

// TryAcquire takes k permits if they are free and no one is waiting.
func (s *Semaphore) TryAcquire(k int) bool { return s.s.tryAcquire(int64(k)) }

// Release gives back k permits. It panics if fewer than k are held.
func (s *Semaphore) Release(k int) {
	if err := s.s.release(int64(k)); err != nil {
		panic(err.Error())
	}
}

// Size returns the semaphore's number of permits.
func (s *Semaphore) Size() int { return int(s.s.size) }

// WaitGroup waits for a collection of tasks to finish, like sync.WaitGroup,
// but Wait can be cancelled. It is safe to share between goroutines and
// sandboxes. Call NewWaitGroup.
type WaitGroup struct {
	mu       sync.Mutex
	n        int
	forgiven int           // Done calls to absorb, for adds an ended sandbox released
	zero     chan struct{} // closed while n is zero
}

// NewWaitGroup returns a WaitGroup with a zero counter.
func NewWaitGroup() *WaitGroup {
	z := make(chan struct{})
	close(z)
	return &WaitGroup{zero: z}
}

var errNegativeCounter = errors.New("gostd: negative WaitGroup counter")

// Add adds delta to the counter. If the counter would go negative, Add
// panics, as sync.WaitGroup does.
func (wg *WaitGroup) Add(delta int) {
	if err := wg.add(delta); err != nil {
		panic(err.Error())
	}
}

// Done decrements the counter by one.
func (wg *WaitGroup) Done() { wg.Add(-1) }

func (wg *WaitGroup) add(delta int) error {
	wg.mu.Lock()
	defer wg.mu.Unlock()
	n := wg.n + delta
	if n < 0 && wg.forgiven >= -n {
		wg.forgiven -= -n
		n = 0
	}
	return wg.set(n)
}

// forgive takes up to k off the counter for a sandbox that ended with k adds
// unmatched, and lets that many later Done calls, from whoever the work was
// handed to, pass without driving the counter negative.
func (wg *WaitGroup) forgive(k int) {
	wg.mu.Lock()
	defer wg.mu.Unlock()
	sub := min(k, wg.n)
	wg.forgiven += sub
	wg.set(wg.n - sub)
}

// set moves the counter to n. wg.mu is held.
func (wg *WaitGroup) set(n int) error {
	switch {
	case n < 0:
		return errNegativeCounter
	case wg.n == 0 && n > 0:
		wg.zero = make(chan struct{})
	case wg.n > 0 && n == 0:
		close(wg.zero)
	}
	wg.n = n
	return nil
}

// zeroChan returns the channel that closes when the counter next reaches
// zero, or a closed one if it is zero now.
func (wg *WaitGroup) zeroChan() <-chan struct{} {
	wg.mu.Lock()
	defer wg.mu.Unlock()
	return wg.zero
}

// Wait waits until the counter is zero, or returns ctx's cause if ctx ends
// first.
func (wg *WaitGroup) Wait(ctx context.Context) error {
	wg.mu.Lock()
	zero := wg.zero
	wg.mu.Unlock()
	select {
	case <-zero:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Once runs one function a single time across Go and every sandbox it is
// granted to, and gives every caller that function's JSON result or error.
// Call NewOnce.
type Once struct {
	mu      sync.Mutex
	started bool
	done    chan struct{} // closed once the result is set
	result  json.RawMessage
	err     error
}

// NewOnce returns a Once that has not run.
func NewOnce() *Once { return &Once{done: make(chan struct{})} }

// Do runs f if no caller has started a function on o, and waits for the
// result of whichever function started first. If ctx ends first, Do returns
// ctx's cause, and a function already running keeps running.
func (o *Once) Do(ctx context.Context, f func() (json.RawMessage, error)) (json.RawMessage, error) {
	if o.start() {
		o.run(f)
	}
	select {
	case <-o.done:
		return o.result, o.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// run calls f and finishes o with its result. If f panics, o finishes with
// an error naming the panic, so other callers do not wait forever, and the
// panic continues.
func (o *Once) run(f func() (json.RawMessage, error)) {
	finished := false
	defer func() {
		if finished {
			return
		}
		p := recover()
		o.finish(nil, fmt.Errorf("gostd: the Once function panicked: %v", p))
		if p != nil {
			panic(p)
		}
	}()
	v, err := f()
	finished = true
	o.finish(v, err)
}

// start reports whether the caller is the first and must call finish.
func (o *Once) start() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	first := !o.started
	o.started = true
	return first
}

// finish sets the result. Only the caller that start chose may call it.
func (o *Once) finish(v json.RawMessage, err error) {
	if v == nil && err == nil {
		v = json.RawMessage("null")
	}
	o.result, o.err = v, err
	close(o.done)
}

// Context is a cancellable context that Go and sandboxes can share. A
// sandbox passes it as { ctx } to a blocking call, which then rejects with
// GoContextDone when the context is cancelled. Call NewContext.
type Context struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	// external is set when something other than one sandbox's JavaScript
	// can cancel the context: Go code, a timeout, or an ancestor with either.
	external bool
}

// errCancelled is the cause of a Context cancelled through Cancel.
var errCancelled = errors.New("gostd: context cancelled")

// NewContext returns a context that is cancelled when Cancel is called or
// when parent is cancelled. A nil parent means none.
func NewContext(parent *Context) *Context { return newContext(parent, true) }

// newContext makes a child of parent, external if asked or if parent is.
func newContext(parent *Context, external bool) *Context {
	p := context.Background()
	if parent != nil {
		p = parent.ctx
		external = external || parent.external
	}
	ctx, cancel := context.WithCancelCause(p)
	return &Context{ctx: ctx, cancel: cancel, external: external}
}

// Cancel cancels the context and its children. Later calls do nothing.
func (c *Context) Cancel() { c.cancel(errCancelled) }

// Done returns a channel that is closed when the context is cancelled.
func (c *Context) Done() <-chan struct{} { return c.ctx.Done() }

// Err returns nil until the context is cancelled, then a non-nil error.
func (c *Context) Err() error { return c.ctx.Err() }

// Context returns the context as a context.Context, for Go code.
func (c *Context) Context() context.Context { return c.ctx }
