// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/JayJamieson/ajar/limits"
	"github.com/hajimehoshi/ekuma"
)

// method names the Sandbox method a request serves.
type method string

const (
	methodLoad method = "Load"
	methodCall method = "Call"
	methodRun  method = "Run"
)

// request is one Sandbox method call queued for the owner goroutine, held as
// data so a replay can rebuild it from the journal.
type request struct {
	ctx  context.Context
	m    method
	name string // Load's entry or Call's function
	args []json.RawMessage
	out  json.RawMessage // Call's result
	err  error
	done chan struct{}
	n    int // number in the order the owner took requests, from 1

	cancel context.CancelCauseFunc // set by a replay to end ctx where the journal says
}

func newRequest(ctx context.Context, m method, name string, args []json.RawMessage) *request {
	return &request{ctx: ctx, m: m, name: name, args: args, done: make(chan struct{})}
}

// do queues r for the owner goroutine and waits for it.
func (s *sandbox) do(r *request) error {
	ctx := r.ctx
	if err := s.state(); err != nil {
		return err
	}
	select {
	case s.reqs <- r:
	case <-s.closing:
		return ErrClosed
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	// The owner always finishes a request it has received, because Close
	// cancels the request's context before waiting for the owner to exit.
	<-r.done
	return r.err
}

// own is the owner goroutine.
func (s *sandbox) own(ready chan<- error) {
	defer close(s.exited)
	defer s.release()
	if err := s.setup(); err != nil {
		if s.rep != nil {
			s.rep.stop(err)
		}
		ready <- err
		return
	}
	ready <- nil
	if s.rep != nil {
		s.rep.drive()
		return
	}
	for {
		select {
		case r := <-s.reqs:
			s.handle(r, viaTop)
		case <-s.closing:
			return
		}
	}
}

// handle runs r on the owner goroutine. A panic, from a host function or from
// Ekuma, poisons the sandbox. v says how the owner took r.
func (s *sandbox) handle(r *request, v via) {
	s.lastN++
	r.n = s.lastN
	outer := s.cur
	s.cur = r
	// The journal says why r was refused only when a replay cannot tell: when
	// Close came or a context ended. A replay poisons itself again.
	var refusal, cause error
	switch {
	case s.closed():
		refusal, cause = ErrClosed, ErrClosed
	case s.Poisoned():
		refusal = s.poisonErr.Load()
	case r.ctx.Err() != nil:
		refusal = context.Cause(r.ctx)
		cause = refusal
	}
	if s.rec != nil {
		s.rec.request(r, v, s.cfg.Limits.Deadline, cause)
	}
	defer func() {
		switch {
		case s.rec != nil:
			s.rec.done(r)
			s.rec.flush()
		case s.rep != nil:
			s.rep.done(r)
		}
		s.cur = outer
		close(r.done)
	}()
	if refusal != nil {
		r.err = refusal
		return
	}
	defer func() {
		if p := recover(); p != nil {
			r.err = s.poison(fmt.Errorf("panic: %v", p))
		}
	}()
	r.err = s.serve(r)
}

// serve runs r's method on the owner goroutine.
func (s *sandbox) serve(r *request) error {
	switch r.m {
	case methodLoad:
		ctx, cancel := s.callContext(r.ctx)
		defer cancel()
		return s.load(ctx, r.name)
	case methodCall:
		ctx, cancel := s.callContext(r.ctx)
		defer cancel()
		var err error
		r.out, err = s.call(ctx, r.name, r.args)
		return err
	case methodRun:
		if s.running {
			return errors.New("sandbox: Run is already active")
		}
		ctx, cancel := s.runContext(r.ctx)
		defer cancel()
		return s.run(ctx)
	}
	panic("sandbox: unknown request method " + string(r.m))
}

// release drops everything the VM holds once the owner goroutine is done.
func (s *sandbox) release() {
	// Close closes s.closing before it ends s.life, so that a request it
	// stops returns ErrClosed rather than poisoning the sandbox. The owner
	// may get here in between, and cleanups must see Go work ended.
	s.endLife(ErrClosed)
	s.runCleanups()
	switch {
	case s.rec != nil:
		s.rec.emit(event{K: kClose})
		s.rec.flush()
	case s.rep != nil:
		s.rep.close()
	}
	s.vm = nil
	s.jsonParse, s.jsonStr, s.entry = ekuma.Value{}, ekuma.Value{}, ekuma.Value{}
	clear(s.modules)
	clear(s.hostModules)
	s.timers = nil
	clear(s.timerByID)
	s.held = nil
	s.awaiting, s.rejections = nil, nil
	clear(s.waits)
}

// state returns the error for a request made now, or nil.
func (s *sandbox) state() error {
	select {
	case <-s.closing:
		return ErrClosed
	default:
	}
	if pe := s.poisonErr.Load(); pe != nil {
		return pe
	}
	return nil
}

func (s *sandbox) closed() bool {
	select {
	case <-s.closing:
		return true
	default:
		return false
	}
}

// poison marks the sandbox unusable, cancels its pending Go work and returns
// the poisoned error. Only the first cause is kept.
func (s *sandbox) poison(cause error) error {
	if s.poisonErr.CompareAndSwap(nil, &poisonedError{cause: cause}) {
		pe := s.poisonErr.Load()
		s.endLife(pe)
		s.log.Warn("sandbox poisoned", "cause", cause)
		// Timers belong to the dead VM. Drop them now so a poisoned sandbox
		// that is never closed does not hold them.
		s.timers = nil
		clear(s.timerByID)
		s.runCleanups()
	}
	return s.poisonErr.Load()
}

// runCleanups runs the Host.Cleanup functions, newest first, once.
func (s *sandbox) runCleanups() {
	fs := s.cleanups
	s.cleanups = nil
	for i := len(fs) - 1; i >= 0; i-- {
		func() {
			defer func() {
				if p := recover(); p != nil {
					s.log.Error("panic in a sandbox cleanup", "panic", fmt.Sprint(p))
				}
			}()
			fs[i]()
		}()
	}
}

// callContext derives the context of a Load or Call: ctx, ended by Close or
// poisoning, with limits.Call.Deadline starting now and a fresh limits.Budget.
func (s *sandbox) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := s.runContext(limits.NewContext(ctx, limits.NewBudget(s.cfg.Limits)))
	if d := s.cfg.Limits.Deadline; d > 0 && s.rep == nil { // a replay ends calls where the journal says
		var cancelT context.CancelFunc
		ctx, cancelT = context.WithDeadlineCause(ctx, time.Now().Add(d), ErrDeadline)
		return ctx, func() { cancelT(); cancel() }
	}
	return ctx, cancel
}

// runContext derives the context of Run: ctx, ended by Close or poisoning.
func (s *sandbox) runContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.life, func() { cancel(context.Cause(s.life)) })
	return ctx, func() { stop(); cancel(nil) }
}

// workContexts are the contexts of running Go work. Each is derived from the
// context its caller passed, and the sandbox's end cancels them all before
// it returns, so the cleanups that run next see them ended. Merging the
// sandbox's life in with context.AfterFunc would cancel them later, on
// goroutines of its own.
type workContexts struct {
	mu    sync.Mutex
	cause error // why the sandbox ended, once it has
	live  map[context.Context]context.CancelCauseFunc
}

// derive returns a context for Go work that ends with ctx or with the
// sandbox, and a function to call once the work returns.
func (w *workContexts) derive(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cause != nil {
		cancel(w.cause)
		return ctx, func() {}
	}
	w.live[ctx] = cancel
	return ctx, func() {
		w.mu.Lock()
		delete(w.live, ctx)
		w.mu.Unlock()
		cancel(nil)
	}
}

// end cancels every context derive has made, and every one it will make,
// with cause. Only the first cause counts.
func (w *workContexts) end(cause error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cause != nil {
		return
	}
	w.cause = cause
	for _, cancel := range w.live {
		cancel(cause)
	}
	clear(w.live)
}

// stopped returns the error for an operation that ended because ctx did,
// which the owner saw at site at. Stopping a Load or Call poisons the sandbox
// even if no JavaScript was running, because its promise is left
// half-finished in the VM.
func (s *sandbox) stopped(ctx context.Context, at endSite) error {
	if s.rep != nil {
		return s.rep.end()
	}
	if s.closed() {
		s.journalEnd(at, ErrClosed, false)
		return ErrClosed
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, context.DeadlineExceeded) {
		cause = ErrDeadline
	}
	s.journalEnd(at, cause, true)
	return s.poison(cause)
}

func (s *sandbox) journalEnd(at endSite, cause error, poison bool) {
	if s.rec != nil {
		s.rec.end(s.cur, at, cause, poison)
	}
}

// jsErr classifies an error from an Ekuma operation. A JavaScript exception
// becomes a *ScriptError and leaves the VM usable. A stopped context or an
// internal engine failure leaves the VM unusable and poisons the sandbox.
func (s *sandbox) jsErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if se, ok := errors.AsType[*ekuma.ScriptError](err); ok {
		return s.scriptError(ctx, se)
	}
	if syn, ok := errors.AsType[*ekuma.SyntaxError](err); ok {
		return &ScriptError{Name: "SyntaxError", Message: syn.Message, Stack: syn.Error()}
	}
	if ctx.Err() != nil {
		return s.stopped(ctx, atJS)
	}
	if _, ok := errors.AsType[*ekuma.InternalError](err); ok {
		return s.poison(err)
	}
	return err
}

// scriptError converts a thrown value, reading name, message and stack from an
// object. Reading them can run getters, and if ctx stops one the sandbox is
// poisoned.
func (s *sandbox) scriptError(ctx context.Context, se *ekuma.ScriptError) error {
	v := se.Value
	if t := v.Type(); t != ekuma.TypeObject && t != ekuma.TypeFunction {
		return &ScriptError{Message: se.Error()}
	}
	var stop error // a failed read leaves the VM unusable for the next one
	str := func(key string) string {
		if stop != nil {
			return ""
		}
		x, err := v.Get(ctx, key)
		if _, thrown := errors.AsType[*ekuma.ScriptError](err); err != nil && !thrown {
			stop = err
		}
		if err != nil || x.Type() != ekuma.TypeString {
			return ""
		}
		return x.String()
	}
	out := &ScriptError{Name: str("name"), Message: str("message"), Stack: str("stack")}
	if stop != nil {
		return s.jsErr(ctx, stop)
	}
	if ctx.Err() != nil {
		return s.stopped(ctx, atJS)
	}
	if out.Name == "" && out.Message == "" && out.Stack == "" {
		out.Message = se.Error()
	}
	return out
}

// uncaught reports an exception nothing in JavaScript caught: a throwing timer
// callback or an unhandled rejection. While Run is active, the first one ends
// Run.
func (s *sandbox) uncaught(err error, what string) {
	s.effect("uncaught "+what, err.Error())
	s.log.Error("uncaught "+what, "error", err.Error())
	if s.running && s.runErr == nil {
		s.runErr = err
	}
}

// effect is Host.Effect.
func (s *sandbox) effect(name, data string) {
	switch {
	case s.rec != nil:
		s.rec.emit(event{K: kEffect, Name: name, Data: data})
	case s.rep != nil:
		s.rep.effect(name, data)
	}
}
