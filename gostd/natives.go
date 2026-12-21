// SPDX-License-Identifier: MIT

package gostd

import (
	"context"
	"time"

	"github.com/hajimehoshi/ekuma"
)

// The natives are the Go side of shim.js. Only the shim calls them, after it
// has checked argument types and element kinds. The first argument is the
// handle object, or for a constructor the object to attach to.

func (st *state) natives() map[string]native {
	return map[string]native{
		"free": st.nFree,

		"newSlice":      st.newSlice,
		"slicePush":     st.slicePush,
		"slicePop":      st.slicePop,
		"sliceAt":       st.sliceAt,
		"sliceSet":      st.sliceSet,
		"sliceRemoveAt": st.sliceRemoveAt,
		"sliceClear":    st.sliceClear,
		"sliceLen":      st.sliceLen,
		"sliceToArray":  st.sliceToArray,

		"newMap":     st.newMap,
		"mapGet":     st.mapGet,
		"mapSet":     st.mapSet,
		"mapDelete":  st.mapDelete,
		"mapHas":     st.mapHas,
		"mapSize":    st.mapSize,
		"mapKeys":    st.mapKeys,
		"mapEntries": st.mapEntries,

		"newChan":     st.newChan,
		"chanSend":    st.chanSend,
		"chanTrySend": st.chanTrySend,
		"chanRecv":    st.chanRecv,
		"chanTryRecv": st.chanTryRecv,
		"chanClose":   st.chanClose,
		"chanLen":     st.chanLen,
		"chanCap":     st.chanCap,
		"select":      st.nSelect,

		"newMutex":     st.newMutex,
		"newRWMutex":   st.newRWMutex,
		"newSemaphore": st.newSemaphore,
		"lock":         st.lockAcquire(writeLock),
		"tryLock":      st.lockTry(writeLock),
		"unlock":       st.lockRelease(writeLock),
		"rLock":        st.lockAcquire(readLock),
		"tryRLock":     st.lockTry(readLock),
		"rUnlock":      st.lockRelease(readLock),
		"acquire":      st.lockAcquire(permits),
		"tryAcquire":   st.lockTry(permits),
		"release":      st.lockRelease(permits),

		"newWaitGroup": st.newWaitGroup,
		"wgAdd":        st.wgAdd,
		"wgWait":       st.wgWait,

		"newOnce":    st.newOnce,
		"onceStart":  st.onceStart,
		"onceFinish": st.onceFinish,
		"onceFail":   st.onceFail,

		"newContext":     st.newContext,
		"ctxCancel":      st.ctxCancel,
		"ctxWithTimeout": st.ctxWithTimeout,
		"ctxDone":        st.ctxDone,
	}
}

var undefined = ekuma.Undefined()

func (st *state) nFree(_ context.Context, args []ekuma.Value) (any, error) {
	if h, ok := arg(args, 0).HostData().(*handle); ok && h.st == st && h.freed {
		return undefined, nil // a double free does nothing
	}
	h, err := st.handleOf(arg(args, 0))
	if err != nil {
		return nil, err
	}
	st.free(h)
	return undefined, nil
}

// optional returns s, or undefined when ok is false.
func optional(s string, ok bool, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if !ok {
		return undefined, nil
	}
	return s, nil
}

func (st *state) newSlice(_ context.Context, args []ekuma.Value) (any, error) {
	kind, err := parseKind(arg(args, 1).String())
	if err != nil {
		return nil, err
	}
	acct := st.newAccount()
	_, err = st.allocate(arg(args, 0), &sliceView[string]{s: NewSlice[string](), c: localCodec(kind), acct: acct}, acct)
	return undefined, err
}

func (st *state) slice(args []ekuma.Value) (jsSlice, error) {
	_, v, err := viewOf[jsSlice](st, arg(args, 0), "slice")
	return v, err
}

func (st *state) slicePush(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return v.push(arg(args, 1).String())
}

func (st *state) slicePop(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return optional(v.pop())
}

func (st *state) sliceAt(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return optional(v.at(arg(args, 1).Int()))
}

func (st *state) sliceSet(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return undefined, v.set(arg(args, 1).Int(), arg(args, 2).String())
}

func (st *state) sliceRemoveAt(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return v.removeAt(arg(args, 1).Int())
}

func (st *state) sliceClear(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	v.clear()
	return undefined, nil
}

func (st *state) sliceLen(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return v.len(), nil
}

func (st *state) sliceToArray(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.slice(args)
	if err != nil {
		return nil, err
	}
	return v.toArray()
}

func (st *state) newMap(_ context.Context, args []ekuma.Value) (any, error) {
	kind, err := parseKind(arg(args, 1).String())
	if err != nil {
		return nil, err
	}
	acct := st.newAccount()
	v := &mapView[string, string]{m: NewMap[string, string](), kc: localCodec("key"), vc: localCodec(kind), acct: acct}
	_, err = st.allocate(arg(args, 0), v, acct)
	return undefined, err
}

func (st *state) gomap(args []ekuma.Value) (jsMap, error) {
	_, v, err := viewOf[jsMap](st, arg(args, 0), "map")
	return v, err
}

func (st *state) mapGet(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return optional(v.get(arg(args, 1).String()))
}

func (st *state) mapSet(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return undefined, v.set(arg(args, 1).String(), arg(args, 2).String())
}

func (st *state) mapDelete(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return v.delete(arg(args, 1).String())
}

func (st *state) mapHas(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return v.has(arg(args, 1).String())
}

func (st *state) mapSize(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return v.size(), nil
}

func (st *state) mapKeys(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return v.keys()
}

func (st *state) mapEntries(_ context.Context, args []ekuma.Value) (any, error) {
	v, err := st.gomap(args)
	if err != nil {
		return nil, err
	}
	return v.entries()
}

// maxChanCap bounds a channel's capacity even without limits, because Go
// allocates the whole buffer at once.
const maxChanCap = 1 << 24

func (st *state) newChan(_ context.Context, args []ekuma.Value) (any, error) {
	capacity := arg(args, 1).Int()
	if capacity < 0 || capacity > maxChanCap {
		return nil, rangeError("channel capacity %d is outside [0, %d]", capacity, maxChanCap)
	}
	kind, err := parseKind(arg(args, 2).String())
	if err != nil {
		return nil, err
	}
	acct := st.newAccount()
	if err := acct.charge(int64(capacity), 0); err != nil {
		return nil, err
	}
	if _, err := st.allocate(arg(args, 0), &chanView[string]{ch: NewChan[string](capacity), c: localCodec(kind), acct: acct}, acct); err != nil {
		acct.refundAll()
		return nil, err
	}
	return undefined, nil
}

func (st *state) channel(args []ekuma.Value) (*handle, jsChan, error) {
	return viewOf[jsChan](st, arg(args, 0), "channel")
}

// chanSend charges the value's bytes, tries to send at once, and otherwise
// waits on a goroutine. A failed send refunds the bytes.
func (st *state) chanSend(_ context.Context, args []ekuma.Value) (any, error) {
	h, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	uctx, err := st.ctxArg(arg(args, 2))
	if err != nil {
		return nil, err
	}
	x, size, err := v.in(arg(args, 1).String())
	if err != nil {
		return nil, err
	}
	acct := v.account()
	if err := acct.charge(0, size); err != nil {
		return nil, err
	}
	if ok, err := v.trySend(x); ok || err != nil {
		if err != nil {
			acct.charge(0, -size)
			return envError(err), nil
		}
		return envEmpty, nil
	}
	return st.wait([]*handle{h}, uctx, nil, func(ctx context.Context) string {
		if err := v.send(ctx, x); err != nil {
			acct.charge(0, -size)
			return envError(err)
		}
		return envEmpty
	}), nil
}

func (st *state) chanTrySend(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	x, size, err := v.in(arg(args, 1).String())
	if err != nil {
		return nil, err
	}
	acct := v.account()
	if err := acct.charge(0, size); err != nil {
		return nil, err
	}
	ok, err := v.trySend(x)
	if !ok {
		acct.charge(0, -size)
	}
	return ok, err
}

// received encodes a receive as { value, ok }, refunding the value's bytes.
func received(v jsChan, x any, ok bool) (string, error) {
	if !ok {
		return recvJSON("", false), nil
	}
	s, size, err := v.out(x)
	v.account().charge(0, -size)
	if err != nil {
		return "", err
	}
	return recvJSON(s, true), nil
}

func (st *state) chanRecv(_ context.Context, args []ekuma.Value) (any, error) {
	h, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	uctx, err := st.ctxArg(arg(args, 1))
	if err != nil {
		return nil, err
	}
	env := func(x any, ok bool) string {
		s, err := received(v, x, ok)
		if err != nil {
			return envError(err)
		}
		return envValue(s)
	}
	if x, ok, ready := v.tryRecv(); ready {
		return env(x, ok), nil
	}
	return st.wait([]*handle{h}, uctx, nil, func(ctx context.Context) string {
		x, ok, err := v.recv(ctx)
		if err != nil {
			return envError(err)
		}
		return env(x, ok)
	}), nil
}

func (st *state) chanTryRecv(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	x, ok, ready := v.tryRecv()
	if !ready {
		return undefined, nil
	}
	return received(v, x, ok)
}

func (st *state) chanClose(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	if err := v.close(); err != nil {
		return nil, typeError("close of closed channel")
	}
	return undefined, nil
}

func (st *state) chanLen(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	return v.len(), nil
}

func (st *state) chanCap(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.channel(args)
	if err != nil {
		return nil, err
	}
	return v.cap(), nil
}

func (st *state) newMutex(_ context.Context, args []ekuma.Value) (any, error) {
	_, err := st.allocate(arg(args, 0), &lockView{w: &NewMutex().s, write: 1}, nil)
	return undefined, err
}

func (st *state) newRWMutex(_ context.Context, args []ekuma.Value) (any, error) {
	_, err := st.allocate(arg(args, 0), &lockView{w: &NewRWMutex().s, write: maxReaders}, nil)
	return undefined, err
}

func (st *state) newSemaphore(_ context.Context, args []ekuma.Value) (any, error) {
	_, err := st.allocate(arg(args, 0), &lockView{w: &NewSemaphore(arg(args, 1).Int()).s}, nil)
	return undefined, err
}

// lockMode is which side of a lockView a native uses.
type lockMode int

const (
	writeLock lockMode = iota // Mutex and RWMutex lock, tryLock and unlock
	readLock                  // RWMutex rLock, tryRLock and rUnlock
	permits                   // Semaphore acquire, tryAcquire and release, with a count
)

// lockOf returns the lock handle in args[0] if it supports mode, and the
// number of units the call takes.
func (st *state) lockOf(mode lockMode, args []ekuma.Value) (*handle, *lockView, int64, error) {
	h, v, err := viewOf[*lockView](st, arg(args, 0), "lock")
	if err != nil {
		return nil, nil, 0, err
	}
	switch {
	case mode == writeLock && v.write > 0:
		return h, v, v.write, nil
	case mode == readLock && v.write == maxReaders:
		return h, v, 1, nil
	case mode == permits && v.write == 0:
		return h, v, int64(arg(args, 1).Int()), nil
	}
	return nil, nil, 0, typeError("the gostd handle does not support this method")
}

// record notes n more units held through mode. state.mu is held.
func (v *lockView) record(mode lockMode, n int64) {
	if mode == writeLock {
		v.writes++
	} else {
		v.units += n
	}
}

func (st *state) lockAcquire(mode lockMode) native {
	ctxIndex := 1
	if mode == permits {
		ctxIndex = 2
	}
	return func(_ context.Context, args []ekuma.Value) (any, error) {
		h, v, n, err := st.lockOf(mode, args)
		if err != nil {
			return nil, err
		}
		uctx, err := st.ctxArg(arg(args, ctxIndex))
		if err != nil {
			return nil, err
		}
		if v.w.tryAcquire(n) {
			h.keep(func() { v.record(mode, n) }) // h is live: no JavaScript runs after it ends
			return envEmpty, nil
		}
		op := &acquireOp{}
		blocked := func() bool { return v.w.blocked(op, n) }
		return st.wait([]*handle{h}, uctx, blocked, func(ctx context.Context) string {
			if err := v.w.acquireOp(ctx, n, op); err != nil {
				return envError(err)
			}
			if !h.keep(func() { v.record(mode, n) }) {
				v.w.release(n) // the handle ended while this waited
				return envError(context.Cause(h.ctx))
			}
			return envEmpty
		}), nil
	}
}

func (st *state) lockTry(mode lockMode) native {
	return func(_ context.Context, args []ekuma.Value) (any, error) {
		h, v, n, err := st.lockOf(mode, args)
		if err != nil {
			return nil, err
		}
		if !v.w.tryAcquire(n) {
			return false, nil
		}
		h.keep(func() { v.record(mode, n) })
		return true, nil
	}
}

func (st *state) lockRelease(mode lockMode) native {
	return func(_ context.Context, args []ekuma.Value) (any, error) {
		_, v, n, err := st.lockOf(mode, args)
		if err != nil {
			return nil, err
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		switch {
		case mode == writeLock && v.writes == 0:
			return nil, typeError("unlock of a lock this sandbox does not hold")
		case mode == readLock && v.units == 0:
			return nil, typeError("rUnlock of a read lock this sandbox does not hold")
		case mode == permits && n > v.units:
			return nil, typeError("release of %d permits, but this sandbox holds %d", n, v.units)
		}
		if mode == writeLock {
			v.writes--
		} else {
			v.units -= n
		}
		v.w.release(n)
		return undefined, nil
	}
}

func (st *state) newWaitGroup(_ context.Context, args []ekuma.Value) (any, error) {
	_, err := st.allocate(arg(args, 0), &waitGroupView{wg: NewWaitGroup()}, nil)
	return undefined, err
}

func (st *state) wgAdd(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := viewOf[*waitGroupView](st, arg(args, 0), "WaitGroup")
	if err != nil {
		return nil, err
	}
	n := arg(args, 1).Int()
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := v.wg.add(n); err != nil {
		return nil, typeError("negative WaitGroup counter")
	}
	v.added += n
	return undefined, nil
}

func (st *state) wgWait(_ context.Context, args []ekuma.Value) (any, error) {
	h, v, err := viewOf[*waitGroupView](st, arg(args, 0), "WaitGroup")
	if err != nil {
		return nil, err
	}
	uctx, err := st.ctxArg(arg(args, 1))
	if err != nil {
		return nil, err
	}
	// Take the zero channel now, on the owner goroutine. The wait then ends
	// when the counter reaches zero after this call, even if an add reopens it
	// before the goroutine runs, and the stall probe asks the same channel.
	zero := v.wg.zeroChan()
	reached := func() bool {
		select {
		case <-zero:
			return true
		default:
			return false
		}
	}
	if reached() {
		return envEmpty, nil
	}
	return st.wait([]*handle{h}, uctx, func() bool { return !reached() }, func(ctx context.Context) string {
		select {
		case <-zero:
			return envEmpty
		case <-ctx.Done():
			return envError(context.Cause(ctx))
		}
	}), nil
}

func (st *state) newOnce(_ context.Context, args []ekuma.Value) (any, error) {
	_, err := st.allocate(arg(args, 0), &onceView{o: NewOnce()}, nil)
	return undefined, err
}

func onceEnvelope(o *Once) string {
	if o.err != nil {
		return envError(o.err)
	}
	return envValue(string(o.result))
}

// onceStart returns true if the caller must run the function, and otherwise
// the envelope, or a promise of it, of the first function's result.
func (st *state) onceStart(_ context.Context, args []ekuma.Value) (any, error) {
	h, v, err := viewOf[*onceView](st, arg(args, 0), "Once")
	if err != nil {
		return nil, err
	}
	if v.o.start() {
		h.keep(func() { v.running = true })
		return true, nil
	}
	select {
	case <-v.o.done:
		return onceEnvelope(v.o), nil
	default:
	}
	blocked := func() bool {
		select {
		case <-v.o.done:
			return false
		default:
			return true
		}
	}
	return st.wait([]*handle{h}, nil, blocked, func(ctx context.Context) string {
		select {
		case <-v.o.done:
			return onceEnvelope(v.o)
		case <-ctx.Done():
			return envError(context.Cause(ctx))
		}
	}), nil
}

func (st *state) onceSettle(args []ekuma.Value, result string, err error) (any, error) {
	_, v, verr := viewOf[*onceView](st, arg(args, 0), "Once")
	if verr != nil {
		return nil, verr
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !v.running {
		return nil, typeError("the Once is not running a function in this sandbox")
	}
	v.running = false
	v.o.finish([]byte(result), err)
	return undefined, nil
}

func (st *state) onceFinish(_ context.Context, args []ekuma.Value) (any, error) {
	return st.onceSettle(args, arg(args, 1).String(), nil)
}

func (st *state) onceFail(_ context.Context, args []ekuma.Value) (any, error) {
	return st.onceSettle(args, "", &jsError{arg(args, 1).String(), arg(args, 2).String()})
}

func (st *state) newContext(_ context.Context, args []ekuma.Value) (any, error) {
	parent, err := st.ctxArg(arg(args, 1))
	if err != nil {
		return nil, err
	}
	_, err = st.allocate(arg(args, 0), &contextView{c: newContext(parent, false), local: true}, nil)
	return undefined, err
}

func (st *state) context(args []ekuma.Value) (*handle, *contextView, error) {
	return viewOf[*contextView](st, arg(args, 0), "context")
}

func (st *state) ctxCancel(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.context(args)
	if err != nil {
		return nil, err
	}
	v.c.Cancel()
	return undefined, nil
}

// ctxWithTimeout attaches args[1] as a child of args[0] that a goroutine
// cancels once the sandbox's clock has moved args[2] milliseconds.
func (st *state) ctxWithTimeout(_ context.Context, args []ekuma.Value) (any, error) {
	_, v, err := st.context(args)
	if err != nil {
		return nil, err
	}
	d := millis(arg(args, 2).Float())
	child := newContext(v.c, true) // a timeout can cancel it
	ch, err := st.allocate(arg(args, 1), &contextView{c: child, local: true}, nil)
	if err != nil {
		child.Cancel()
		return nil, err
	}
	t := st.clock.NewTimer(d)
	st.ops.Add(1)
	ch.ops.Add(1)
	go func() {
		defer st.ops.Done()
		defer ch.ops.Done()
		defer t.Stop()
		select {
		case <-t.C():
			child.cancel(context.DeadlineExceeded)
		case <-child.Done():
		case <-ch.ctx.Done():
		}
	}()
	return undefined, nil
}

// ctxDone settles once the context is cancelled or its handle ends.
func (st *state) ctxDone(_ context.Context, args []ekuma.Value) (any, error) {
	h, v, err := st.context(args)
	if err != nil {
		return nil, err
	}
	if v.c.Err() != nil {
		return envEmpty, nil
	}
	var blocked func() bool
	if !v.c.external {
		blocked = func() bool { return v.c.Err() == nil }
	}
	return st.wait([]*handle{h}, nil, blocked, func(ctx context.Context) string {
		select {
		case <-v.c.Done():
		case <-ctx.Done():
		}
		return envEmpty
	}), nil
}

// millis converts a delay in milliseconds, which the shim has made finite
// and non-negative, to a Duration.
func millis(ms float64) time.Duration {
	return time.Duration(min(ms, 1<<31-1) * float64(time.Millisecond))
}
